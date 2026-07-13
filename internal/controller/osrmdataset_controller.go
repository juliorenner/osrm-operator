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

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDatasetReconciler reconciles a OSRMDataset object
type OSRMDatasetReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	StorageHandler *storage.StorageHandler
}

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;delete;create;list
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=  get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the OSRMDataset object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.24.1/pkg/reconcile
func (r *OSRMDatasetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	logger.Info("starting")

	ds := &v1alpha1.OSRMDataset{}
	if err := r.Get(ctx, req.NamespacedName, ds); err != nil {
		if apierrors.IsNotFound(err) {
			// If the custom resource is not found then it usually means that it was deleted or not created
			// In this way, we will stop the reconciliation
			logger.Info("OSRMDataset resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get OSRMDataset: %s", req.NamespacedName)
		return ctrl.Result{}, err
	}

	// Step 1 — Create PVC (RWO, requested size).
	if err := r.StorageHandler.SyncBuildPVC(ctx, ds); err != nil {
		logger.Error(err, "failed to sync build PVC")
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

	// Step 3 — Create the VolumeSnapshot when the Job succeeds.

	// Correct, with one critical caveat: you must wait for snapshot.status.readyToUse:
	// true before considering this step done. Creating the VolumeSnapshot object triggers
	// the CSI driver to start snapshotting, but the actual snapshot takes time (seconds to
	//  minutes, depending on dataset size).

	// Details:
	// - Name: <datasetName>-snap.
	// - spec.source.persistentVolumeClaimName: the build PVC name.
	// - spec.volumeSnapshotClassName: from resolved SnapshotClassName (spec-provided or
	// cluster default).
	// - Owner ref: OSRMDataset owns the VolumeSnapshot (namespaced object). The underlying
	//  VolumeSnapshotContent is cluster-scoped and can't be directly owner-ref'd — it's
	// created by the snapshot controller and its lifecycle is bound to the
	// VolumeSnapshot's deletionPolicy.
	// - Owns(&snapshotv1.VolumeSnapshot{}) in SetupWithManager — wake up when readyToUse
	// flips true.
	// - Condition during this step: Ready=False, Reason=CreatingSnapshot.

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

// SetupWithManager sets up the controller with the Manager.
func (r *OSRMDatasetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&osrmv1alpha1.OSRMDataset{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Named("osrmdataset").
		Complete(r)
}
