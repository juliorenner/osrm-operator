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
	ReasonStorageClassNotFound     OSRMDatasetConditionReason = "StorageClassNotFound"
	ReasonSnapshotAPIMissing       OSRMDatasetConditionReason = "SnapshotAPIMissing"
	ReasonBuildVolumeSyncFailed    OSRMDatasetConditionReason = "BuildVolumeSyncFailed"
	ReasonBuildVolumeConflict      OSRMDatasetConditionReason = "BuildVolumeConflict"
	ReasonBuildVolumeInvalid       OSRMDatasetConditionReason = "BuildVolumeInvalid"
	ReasonCompiling                OSRMDatasetConditionReason = "Compiling"
	ReasonCompileJobSyncFailed     OSRMDatasetConditionReason = "CompileJobSyncFailed"
	ReasonCompileJobConflict       OSRMDatasetConditionReason = "CompileJobConflict"
	ReasonCompileJobFailed         OSRMDatasetConditionReason = "CompileJobFailed"
	ReasonCompileOOMKilled         OSRMDatasetConditionReason = "CompileOOMKilled"
	ReasonCreatingSnapshot         OSRMDatasetConditionReason = "CreatingSnapshot"
	ReasonSnapshotClassNotFound    OSRMDatasetConditionReason = "SnapshotClassNotFound"
	ReasonSnapshotConflict         OSRMDatasetConditionReason = "SnapshotConflict"
	ReasonSnapshotSyncFailed       OSRMDatasetConditionReason = "SnapshotSyncFailed"
	ReasonSnapshotFailed           OSRMDatasetConditionReason = "SnapshotFailed"
	ReasonBuildVolumeCleanupFailed OSRMDatasetConditionReason = "BuildVolumeCleanupFailed"
	ReasonSourceNotFound           OSRMDatasetConditionReason = "SourceNotFound"
	ReasonSucceeded                OSRMDatasetConditionReason = "Succeeded"
)

type OSRMDatasetEvent string

const (
	// EventBuildStorageClassNotFound emits the reason string "StorageClassNotFound";
	// the Go identifier is prefixed to avoid colliding with the deployment
	// controller's same-named event in this shared package.
	EventBuildStorageClassNotFound OSRMDatasetEvent = "StorageClassNotFound"
	EventSnapshotAPIMissing        OSRMDatasetEvent = "SnapshotAPIMissing"
	EventSnapshotClassNotFound     OSRMDatasetEvent = "SnapshotClassNotFound"
	EventBuildVolumeSyncFailed     OSRMDatasetEvent = "BuildVolumeSyncFailed"
	EventCompileJobSyncFailed      OSRMDatasetEvent = "CompileJobSyncFailed"
	EventCompileJobFailed          OSRMDatasetEvent = "CompileJobFailed"
	EventCompileOOMKilled          OSRMDatasetEvent = "CompileOOMKilled"
	EventSnapshotSyncFailed        OSRMDatasetEvent = "SnapshotSyncFailed"
	EventSnapshotFailed            OSRMDatasetEvent = "SnapshotFailed"
	EventBuildVolumeCleanupFailed  OSRMDatasetEvent = "BuildVolumeCleanupFailed"
	EventSourceNotFound            OSRMDatasetEvent = "SourceNotFound"
)

type OSRMDatasetConditionName string

const (
	ConditionReady OSRMDatasetConditionName = "Ready"
	// ConditionFinished is True once the dataset reaches a resting terminal state —
	// either success or a failure the controller will not retry on its own. Combined
	// with Ready it disambiguates the outcome: Finished+Ready = success,
	// Finished+!Ready = terminal failure, !Finished = still in progress.
	ConditionFinished OSRMDatasetConditionName = "Finished"
)

// terminalRequeueAfter is the poll interval for terminal, human-fixable conditions
// (a conflicting build PVC, a missing snapshot class): we set a condition and re-check
// after this delay to recover once the operator's user fixes it, rather than backing off.
const terminalRequeueAfter = 5 * time.Minute

// snapshotAPIMissingMsg is the condition message for a cluster without the
// external-snapshotter CRDs.
const snapshotAPIMissingMsg = "The snapshot.storage.k8s.io API is not installed; install the " +
	"external-snapshotter CRDs and controller"

// compileOOMKilledMsg names the dataset's own field to raise — the deployment
// controller appends its own field path when relaying this to OSRMDeployment
// users, so each audience sees the field on the CR it edits.
const compileOOMKilledMsg = "Compile job failed: the compile container was OOMKilled by its " +
	"memory limit; raise spec.resources.limits.memory"

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get;update;patch
// osrmdatasets/finalizers (update) is required even though we run no finalizer logic:
// SetControllerReference stamps children with blockOwnerDeletion=true, and the
// OwnerReferencesPermissionEnforcement admission plugin rejects creating such children unless
// the controller can update the owner's finalizers subresource. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create
// pods (read-only) let the controller attribute a compile Job failure stamped with the
// podFailurePolicy reason: every fail-fast rule shares that Job reason, so the cause is read
// from the newest failed pod's container termination states (source extract missing vs OOMKilled).
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives an OSRMDataset through its lifecycle: provision the build PVC, run the
// compile Job, snapshot the result, then reclaim the build PVC and mark the dataset
// Ready (Reason=Finished). Once Finished it short-circuits and does no further work.
func (r *OSRMDatasetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	logger := logf.FromContext(ctx)

	logger.Info("Reconciling OSRMDataset")

	ds := &osrmv1alpha1.OSRMDataset{}
	if err := r.Get(ctx, req.NamespacedName, ds); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("OSRMDataset resource not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get OSRMDataset", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	// Terminal short-circuit: once the dataset is Finished — either a successful build
	// (Ready, build PVC reclaimed) or a non-retried failure (e.g. SourceNotFound) — the
	// controller has nothing left to do. Return before arming the deferred status patch so a
	// terminal dataset does no work and no writes. This absorbs the self-wakes from the
	// Owns(PVC)/Owns(Job) deletes and the compile Job's TTL expiry — including a failed Job's
	// TTL, which would otherwise re-trigger a compile.
	if meta.IsStatusConditionTrue(ds.Status.Conditions, string(ConditionFinished)) {
		return ctrl.Result{}, nil
	}

	statusBase := client.MergeFrom(ds.DeepCopy())
	ds.Status.ObservedGeneration = ds.Generation
	defer func() {
		if err := r.Status().Patch(ctx, ds, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDataset status")
			if retErr == nil {
				retErr = err
			}
		}
	}()

	// Step 0 — build-prereq gate: the dataset validates the build-time
	// prerequisites it consumes — StorageClass existence for the build PVC, and a
	// resolvable VolumeSnapshotClass for the snapshot — before provisioning anything,
	// so a standalone dataset fails fast instead of waiting through a Pending PVC or a
	// long compile. Scoped to the pre-provisioning window: skipped once the build PVC
	// exists, so a StorageClass deleted mid-build cannot stall a running build.
	pvcExists, err := r.StorageHandler.HasBuildPVC(ctx, ds)
	if err != nil {
		r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventBuildVolumeSyncFailed, err.Error())
		logger.Error(err, "Failed to check build PVC")
		return ctrl.Result{}, err
	}
	if !pvcExists {
		failed, err := r.checkBuildPrereqs(ctx, ds)
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed {
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
	}

	// Step 1 — Create PVC (RWO, requested size).
	if err := r.StorageHandler.Reconcile(ctx, ds); err != nil {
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

	// Step 2 — Create the compile Job.
	jobOutcome, err := r.CompilerHandler.Reconcile(ctx, ds)
	if err != nil {
		if errors.Is(err, compiler.ErrCompileJobConflict) {
			r.setReady(ds, metav1.ConditionFalse, ReasonCompileJobConflict, err.Error())
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
		r.setReady(ds, metav1.ConditionFalse, ReasonCompileJobSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventCompileJobSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing compile job: %w", err)
	}

	switch jobOutcome.Phase {
	case compiler.JobRunning:
		r.setReady(ds, metav1.ConditionFalse, ReasonCompiling, "Compiling data")
		return ctrl.Result{}, nil
	case compiler.JobFailed:
		msg := compileJobFailedMsg(jobOutcome.FailureDetail)
		r.setReady(ds, metav1.ConditionFalse, ReasonCompileJobFailed, msg)
		r.triggerWarningEvent(ds, EventCompileJobFailed, msg)
		return ctrl.Result{}, nil
	case compiler.JobCompileOOMKilled:
		r.setReady(ds, metav1.ConditionFalse, ReasonCompileOOMKilled, compileOOMKilledMsg)
		r.triggerWarningEvent(ds, EventCompileOOMKilled, compileOOMKilledMsg)
		return ctrl.Result{}, nil
	case compiler.JobSourceNotFound:
		msg := fmt.Sprintf("No source extract found for region %q at date %q", ds.Spec.Region, ds.Spec.SourceDate)
		r.setReady(ds, metav1.ConditionFalse, ReasonSourceNotFound, msg)
		r.triggerWarningEvent(ds, EventSourceNotFound, msg)
		return ctrl.Result{}, nil
	}

	// Step 3 — Snapshot the build PVC once the Job has succeeded. The snapshot is the
	// dataset's durable artifact; the controller wakes on the VolumeSnapshot via Owns and
	// waits for readyToUse before marking the dataset Ready.
	snapPhase, err := r.SnapshotHandler.Reconcile(ctx, ds)
	if err != nil {
		if errors.Is(err, snapshot.ErrSnapshotClassNotFound) {
			r.failPrereq(ds, ReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
				snapshotClassNotFoundMsg(ds.Spec.Storage))
			return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
		}
		if errors.Is(err, snapshot.ErrSnapshotConflict) {
			r.setReady(ds, metav1.ConditionFalse, ReasonSnapshotConflict, err.Error())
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

	// Step 4 — Snapshot is readyToUse, so the data is durably captured and independent of the
	// source PVC. Reclaim the build PVC, then mark the dataset terminal. Delete *before* setting
	// Finished: if we marked Finished first and failed the delete, the terminal short-circuit
	// above would block any retry and the PVC would leak. On a delete failure we back off and
	// retry — the snapshot still exists, so the next reconcile returns SnapshotReady again.
	if err := r.StorageHandler.DeleteBuildPVC(ctx, ds); err != nil {
		r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeCleanupFailed, err.Error())
		r.triggerWarningEvent(ds, EventBuildVolumeCleanupFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("deleting build PVC: %w", err)
	}

	r.setReady(ds, metav1.ConditionTrue, ReasonSucceeded, "Dataset is ready")
	return ctrl.Result{}, nil
}

// checkBuildPrereqs validates the build-time prerequisites the dataset consumes —
// ownership follows consumption: the dataset validates build prerequisites; each
// deployment type validates its own consumption prerequisites. On a failed
// prerequisite it records the named Ready=False condition and returns true — the
// caller polls with terminalRequeueAfter until the operator's user corrects the
// cluster. These reasons never yield Finished=True (isTerminal returns false for
// them), so a corrected cluster resumes the build on the next poll without any CR
// edits. The checks live with their owning domain packages (ADR-0002); this
// controller only maps sentinels to condition reasons and messages (ADR-0001).
func (r *OSRMDatasetReconciler) checkBuildPrereqs(ctx context.Context,
	ds *osrmv1alpha1.OSRMDataset) (bool, error) {
	if err := r.StorageHandler.CheckBuildStorageClass(ctx, ds.Spec.Storage.StorageClassName); err != nil {
		if errors.Is(err, storage.ErrStorageClassNotFound) {
			r.failPrereq(ds, ReasonStorageClassNotFound, EventBuildStorageClassNotFound,
				fmt.Sprintf("StorageClass %q not found", ds.Spec.Storage.StorageClassName))
			return true, nil
		}
		r.setReady(ds, metav1.ConditionFalse, ReasonBuildVolumeSyncFailed, err.Error())
		r.triggerWarningEvent(ds, EventBuildVolumeSyncFailed, err.Error())
		logf.FromContext(ctx).Error(err, "Failed to check storage class")
		return false, err
	}

	err := r.SnapshotHandler.CheckSnapshotPrereqs(ctx, ds.Spec.Storage)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, snapshot.ErrSnapshotAPIMissing):
		r.failPrereq(ds, ReasonSnapshotAPIMissing, EventSnapshotAPIMissing, snapshotAPIMissingMsg)
		return true, nil
	case errors.Is(err, snapshot.ErrSnapshotClassNotFound):
		r.failPrereq(ds, ReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
			snapshotClassNotFoundMsg(ds.Spec.Storage))
		return true, nil
	}
	r.setReady(ds, metav1.ConditionFalse, ReasonSnapshotSyncFailed, err.Error())
	r.triggerWarningEvent(ds, EventSnapshotSyncFailed, err.Error())
	logf.FromContext(ctx).Error(err, "Failed to check snapshot prerequisites")
	return false, err
}

// failPrereq records a gate-blocked prerequisite: Ready=False with the named reason
// plus a warning event. Never terminal — setReady derives Finished=False for these
// reasons, so the caller's poll resumes the build once the cluster is fixed.
func (r *OSRMDatasetReconciler) failPrereq(ds *osrmv1alpha1.OSRMDataset,
	reason OSRMDatasetConditionReason, event OSRMDatasetEvent, msg string) {
	r.setReady(ds, metav1.ConditionFalse, reason, msg)
	r.triggerWarningEvent(ds, event, msg)
}

// compileJobFailedMsg relays the failed Job's own condition ("BackoffLimitExceeded:
// ...", "DeadlineExceeded: ...") so a generic failure stays diagnosable from the
// dataset alone; without detail it falls back to the bare message.
func compileJobFailedMsg(detail string) string {
	if detail == "" {
		return "Compile job failed"
	}
	return fmt.Sprintf("Compile job failed: %s", detail)
}

// snapshotClassNotFoundMsg names the missing VolumeSnapshotClass precisely: the
// explicitly named class when set, otherwise the missing cluster default. Shared by
// the prereq gate and the snapshot step so the condition text is identical no matter
// which step detects the miss.
func snapshotClassNotFoundMsg(spec osrmv1alpha1.StorageSpec) string {
	if name := spec.SnapshotClassName; name != nil {
		return fmt.Sprintf("VolumeSnapshotClass %q not found", *name)
	}
	return "No default VolumeSnapshotClass found; set spec.storage.snapshotClassName or annotate one with " +
		snapshot.DefaultSnapshotClassAnnotation
}

func (r *OSRMDatasetReconciler) triggerWarningEvent(ds *osrmv1alpha1.OSRMDataset,
	event OSRMDatasetEvent, msg string) {
	triggerWarningEvent(r.Recorder, ds, string(event), msg)
}

// triggerWarningEvent emits a Warning event through the shared recorder shape both
// reconcilers use (ADR-0001: warning-only events, one helper).
func triggerWarningEvent(rec events.EventRecorder, obj runtime.Object, reason, msg string) {
	rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Syncing", "%s", msg)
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

	// Derive the Finished condition from the same (status, reason) so the two can never
	// drift — setReady is the only writer of either condition.
	finished := metav1.ConditionFalse
	if isTerminal(status, reason) {
		finished = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type:               string(ConditionFinished),
		Reason:             string(reason),
		Message:            msg,
		Status:             finished,
		ObservedGeneration: ds.Generation,
	})
}

// isTerminal reports whether a (status, reason) is a resting terminal state the controller
// will not advance on its own: a successful build, or one of the failures that returns
// without a requeue. In-progress states and the auto-retrying failures (the *SyncFailed
// error-returns and the terminalRequeueAfter-driven config errors) are not terminal — they
// must stay Finished=False so the short-circuit never strands a dataset that would otherwise
// recover once its cluster-side cause is fixed.
func isTerminal(status metav1.ConditionStatus, reason OSRMDatasetConditionReason) bool {
	if status == metav1.ConditionTrue { // success (ReasonSucceeded)
		return true
	}
	switch reason {
	case ReasonSourceNotFound, ReasonCompileJobFailed, ReasonCompileOOMKilled, ReasonSnapshotFailed:
		return true
	default:
		return false
	}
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
