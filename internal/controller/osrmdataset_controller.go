/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDatasetReconciler reconciles a OSRMDataset object
type OSRMDatasetReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	StorageHandler  *storage.StorageHandler
	CompilerHandler *compiler.CompilerHandler
	SnapshotHandler *snapshot.SnapshotHandler
	Recorder        events.EventRecorder
}

type OSRMDatasetConditionReason string

const (
	ReasonBuildVolumeSyncFailed OSRMDatasetConditionReason = "BuildVolumeSyncFailed"
	ReasonBuildVolumeConflict   OSRMDatasetConditionReason = "BuildVolumeConflict"
	ReasonBuildVolumeInvalid    OSRMDatasetConditionReason = "BuildVolumeInvalid"
	ReasonCompiling             OSRMDatasetConditionReason = "Compiling"
	ReasonCompileJobSyncFailed  OSRMDatasetConditionReason = "CompileJobSyncFailed"
	ReasonCompileJobFailed      OSRMDatasetConditionReason = "CompileJobFailed"
	ReasonCreatingSnapshot      OSRMDatasetConditionReason = "CreatingSnapshot"
	ReasonSnapshotClassNotFound OSRMDatasetConditionReason = "SnapshotClassNotFound"
	ReasonSnapshotSyncFailed    OSRMDatasetConditionReason = "SnapshotSyncFailed"
	ReasonSnapshotFailed        OSRMDatasetConditionReason = "SnapshotFailed"
	ReasonReady                 OSRMDatasetConditionReason = "Ready"
)

type OSRMDatasetEvent string

const (
	EventBuildVolumeSyncFailed OSRMDatasetEvent = "BuildVolumeSyncFailed"
	EventCompileJobSyncFailed  OSRMDatasetEvent = "CompileJobSyncFailed"
	EventCompileJobFailed      OSRMDatasetEvent = "CompileJobFailed"
	EventSnapshotSyncFailed    OSRMDatasetEvent = "SnapshotSyncFailed"
	EventSnapshotFailed        OSRMDatasetEvent = "SnapshotFailed"
)

type OSRMDatasetConditionName string

const (
	ConditionReady OSRMDatasetConditionName = "Ready"
)

// terminalRequeueAfter is the poll interval for terminal, human-fixable conditions
// (a conflicting build PVC, a missing snapshot class): we set a condition and re-check
// after this delay to recover once the operator's user fixes it, rather than backing off.
const terminalRequeueAfter = 5 * time.Minute

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the OSRMDataset object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/reconcile
func (r *OSRMDatasetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	logger := logf.FromContext(ctx)

	logger.Info("Reconciling OSRMDataset")

	ds := &osrmv1alpha1.OSRMDataset{}
	if err := r.Get(ctx, req.NamespacedName, ds); err != nil {
		if apierrors.IsNotFound(err) {
			// If the custom resource is not found then it usually means that it was deleted or not created
			// In this way, we will stop the reconciliation
			logger.Info("OSRMDataset resource not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}

		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get OSRMDataset", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	statusBase := client.MergeFrom(ds.DeepCopy())
	defer func() {
		if err := r.Status().Patch(ctx, ds, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDataset status")
			if retErr == nil {
				retErr = err
			}
		}
	}()

	// Step 1 — Create PVC (RWO, requested size).
	if err := r.StorageHandler.SyncBuildPVC(ctx, ds); err != nil {
		switch {
		case errors.Is(err, storage.ErrBuildVolumeConflict):
			r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeConflict, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		case errors.Is(err, storage.ErrBuildVolumeInvalid):
			r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeInvalid, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}

		r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventBuildVolumeSyncFailed, err.Error())
		logger.Error(err, "Failed to sync build PVC")
		return ctrl.Result{}, err
	}
	// Details:
	// - Access mode: ReadWriteOnce (compile Job is one pod on one node).
	// - StorageClass: from OSRMDataset.spec.storage.storageClassName
	// (WaitForFirstConsumer).
	// - Size: from OSRMDataset.spec.storage.size.
	// - Owner reference: OSRMDataset owns the PVC.
	// - Name: derived from dataset name — e.g. <datasetName>-build.
	// - Condition during this step: Ready=False, Reason=CreatingBuildVolume.

	// Step 2 — Create the compile Job.

	// Correct. Details:
	// - Mounts the PVC at /data.
	// - Script: curl the dated PBF + .md5, run md5sum -c, osrm-extract -p <profile>.lua,
	// osrm-contract. On any failure the Job exits non-zero.
	// - Owner ref: OSRMDataset owns the Job.
	// - Owns(&batchv1.Job{}) in SetupWithManager — controller wakes up on Job state
	// changes; no polling.
	// - Placement: compile node pool (from spec.placement).
	// - backoffLimit and activeDeadlineSeconds set to bound retries.
	// - Job is marked not-safe-to-evict so the autoscaler won't kill a multi-hour compile.
	// - Condition during this step: Ready=False, Reason=DownloadingData while downloading,
	//  Reason=Compiling while compiling. (Easiest to advance the reason by inspecting Job
	// pod status if you want the finer granularity, or just collapse to Reason=Compiling
	// for the whole Job.)

	jobPhase, err := r.CompilerHandler.SyncJob(ctx, ds)
	if err != nil {
		r.setReady(ds, metav1.ConditionFalse, ReasonCompileJobSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventCompileJobSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing compile job: %w", err)
	}

	switch jobPhase {
	case compiler.JobRunning:
		r.setReady(ds, metav1.ConditionFalse, ReasonCompiling, "Compiling data")
		return ctrl.Result{}, nil
	case compiler.JobFailed:
		r.setReady(ds, metav1.ConditionFalse, ReasonCompileJobFailed, "Compile job failed")
		r.triggerWarningEvent(ds, EventCompileJobFailed, "Compile job failed")
		return ctrl.Result{}, nil
	}

	// Step 3 — Snapshot the build PVC once the Job has succeeded. The snapshot is the
	// dataset's durable artifact; the controller wakes on the VolumeSnapshot via Owns and
	// waits for readyToUse before marking the dataset Ready.
	snapPhase, err := r.SnapshotHandler.SyncSnapshot(ctx, ds)
	if err != nil {
		if errors.Is(err, snapshot.ErrSnapshotClassNotFound) {
			r.setReady(ds, metav1.ConditionFalse, ReasonSnapshotClassNotFound, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
		r.setReady(ds, metav1.ConditionFalse, ReasonSnapshotSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventSnapshotSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing snapshot: %w", err)
	}

	switch snapPhase {
	case snapshot.SnapshotPending:
		r.setReady(ds, metav1.ConditionFalse, ReasonCreatingSnapshot, "Waiting for the snapshot to be ready")
		return ctrl.Result{}, nil
	case snapshot.SnapshotFailed:
		r.setReady(ds, metav1.ConditionFalse, ReasonSnapshotFailed, "Snapshot failed")
		r.triggerWarningEvent(ds, EventSnapshotFailed, "Snapshot failed")
		return ctrl.Result{}, nil
	}

	// Snapshot is ready — the dataset's data is durably captured.
	r.setReady(ds, metav1.ConditionTrue, ReasonReady, "Dataset is ready")

	// Step 4 — Delete the PVC

	// Correct — with a specific ordering and one important guardrail.

	// Once VolumeSnapshot.status.readyToUse == true, the snapshot content is stored
	// independently (in GCS/S3/blob on the cloud, or in the storage backend for on-prem).
	// Deleting the source PVC does not affect the snapshot. So yes, delete the PVC to free
	//  the underlying disk.

	// Guardrail: only delete the PVC after readyToUse: true. If you delete the PVC before
	// the snapshot is ready, some CSI drivers can fail the snapshot mid-flight because the
	//  source disappears. Order matters.

	// Also worth deleting the compile Job here (or letting the Job's TTL controller do it)
	//  — the Pod is long dead, but the Job object holds a pod reference and can pin logs.
	// Small housekeeping.

	// - Condition during this step: Ready=False, Reason=CleaningUp (briefly).
	// - Then Ready=True, Reason=Ready.

	return ctrl.Result{}, nil
}

func (r *OSRMDatasetReconciler) triggerWarningEvent(ds *osrmv1alpha1.OSRMDataset,
	event OSRMDatasetEvent, msg string) {
	r.Recorder.Eventf(ds, nil, corev1.EventTypeWarning, string(event), "Syncing", "%s", msg)
}

func (r *OSRMDatasetReconciler) setReady(ds *osrmv1alpha1.OSRMDataset,
	status metav1.ConditionStatus, reason OSRMDatasetConditionReason, msg string) {
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type:               string(ConditionReady),
		Reason:             string(reason),
		Message:            msg,
		Status:             status,
		ObservedGeneration: ds.Generation,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *OSRMDatasetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&osrmv1alpha1.OSRMDataset{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(&snapshotv1.VolumeSnapshot{}).
		Named("osrmdataset").
		Complete(r)
}
