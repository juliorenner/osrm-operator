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
	"slices"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/metrics"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDatasetReconciler reconciles a OSRMDataset object
type OSRMDatasetReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for the CR read at the top of every
	// pass. See Reconcile for why the cache cannot be trusted there.
	APIReader       client.Reader
	StorageHandler  *storage.StorageHandler
	CompilerHandler *compiler.CompilerHandler
	SnapshotHandler *snapshot.SnapshotHandler
	Recorder        events.EventRecorder
	Metrics         *metrics.Observer
}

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
	EventCompilePodCleanupFailed   OSRMDatasetEvent = "CompilePodCleanupFailed"
)

// compilePodRetention keeps a finished compile Job's pods around for a while before
// they are deleted, so a log collector — or a person running kubectl logs — still has
// them. The window is short because the pods pin the build PVC, and the disk behind
// it, through kubernetes.io/pvc-protection for as long as they exist.
const compilePodRetention = time.Hour

// snapshotAPIMissingMsg is the condition message for a cluster without the
// external-snapshotter CRDs.
const snapshotAPIMissingMsg = "The snapshot.storage.k8s.io API is not installed; install the " +
	"external-snapshotter CRDs and controller"

// compileOOMKilledMsg names the dataset's own field to raise — the deployment
// controller appends its own field path when relaying this to OSRMDeployment
// users, so each audience sees the field on the CR it edits.
const compileOOMKilledMsg = "Compile job failed: the compile container was OOMKilled by its " +
	"memory limit; raise spec.job.resources.limits.memory"

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get;update;patch
// osrmdatasets/finalizers (update) is required even though we run no finalizer logic:
// SetControllerReference stamps children with blockOwnerDeletion=true, and the
// OwnerReferencesPermissionEnforcement admission plugin rejects creating such children unless
// the controller can update the owner's finalizers subresource. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/finalizers,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create
// pods let the controller attribute a compile Job failure stamped with the podFailurePolicy
// reason: every fail-fast rule shares that Job reason, so the cause is read from the newest
// failed pod's container termination states (source extract missing vs OOMKilled). Delete is
// for reclaiming those pods once the dataset is terminal, which releases the build PVC they
// pin. Still no watch: a cached pod read would start a cluster-wide informer this RBAC forbids.
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;delete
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

	logger.V(1).Info("Reconciling OSRMDataset")

	// Read with the API reader, not the cache: right after the pass that finished the
	// build, the cache can still show it unfinished, and a pass on that copy would count it again.
	ds := &osrmv1alpha1.OSRMDataset{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, ds); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("OSRMDataset resource not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get OSRMDataset", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	// Terminal short-circuit: once the dataset is Finished — either a successful build
	// (Ready, build PVC reclaimed) or a non-retried failure (e.g. SourceNotFound) — the
	// controller runs one last cleanup and nothing else. Return before arming the deferred
	// status patch so a terminal dataset writes no status. This absorbs the self-wakes from
	// the Owns(PVC)/Owns(Job) deletes and the compile Job's TTL expiry — including a failed
	// Job's TTL, which would otherwise re-trigger a compile.
	if finished := meta.FindStatusCondition(ds.Status.Conditions,
		string(osrmv1alpha1.ConditionFinished)); finished != nil && finished.Status == metav1.ConditionTrue {
		return r.reclaimCompilePods(ctx, ds, finished.LastTransitionTime.Time)
	}

	before := ds.DeepCopy()
	statusBase := client.MergeFrom(before)
	ds.Status.ObservedGeneration = ds.Generation
	defer func() {
		if err := r.Status().Patch(ctx, ds, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDataset status")
			if retErr == nil {
				retErr = err
			}
			return
		}
		r.Metrics.ObserveDataset(before, ds)
	}()

	// Step 0 — build-prereq gate: the dataset validates the build-time
	// prerequisites it consumes — StorageClass existence for the build PVC, and a
	// resolvable VolumeSnapshotClass for the snapshot — before provisioning anything,
	// so a standalone dataset fails fast instead of waiting through a Pending PVC or a
	// long compile. Scoped to the pre-provisioning window: skipped once the build PVC
	// exists, so a StorageClass deleted mid-build cannot stall a running build.
	pvcExists, err := r.StorageHandler.HasBuildPVC(ctx, ds)
	if err != nil {
		r.failWithWarning(ds, osrmv1alpha1.ReasonBuildVolumeSyncFailed, EventBuildVolumeSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("checking build PVC: %w", err)
	}
	if !pvcExists {
		failed, err := r.checkBuildPrereqs(ctx, ds)
		if err != nil {
			return ctrl.Result{}, err
		}
		if failed {
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		}
	}

	// Step 1 — Create PVC (RWO, requested size).
	if err := r.StorageHandler.Reconcile(ctx, ds); err != nil {
		switch {
		case errors.Is(err, storage.ErrBuildVolumeConflict):
			r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonBuildVolumeConflict, err.Error())
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		case errors.Is(err, storage.ErrBuildVolumeInvalid):
			r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonBuildVolumeInvalid, err.Error())
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		}

		r.failWithWarning(ds, osrmv1alpha1.ReasonBuildVolumeSyncFailed, EventBuildVolumeSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing build PVC: %w", err)
	}

	// Step 2 — Create the compile Job.
	jobOutcome, err := r.CompilerHandler.Reconcile(ctx, ds)
	if err != nil {
		if errors.Is(err, compiler.ErrCompileJobConflict) {
			r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonCompileJobConflict, err.Error())
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		}
		r.failWithWarning(ds, osrmv1alpha1.ReasonCompileJobSyncFailed, EventCompileJobSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing compile job: %w", err)
	}

	switch jobOutcome.Phase {
	case compiler.JobRunning:
		r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonCompiling, "Compiling data")
		return ctrl.Result{}, nil
	case compiler.JobFailed:
		return ctrl.Result{}, r.failBuild(ctx, ds, osrmv1alpha1.ReasonCompileJobFailed, EventCompileJobFailed,
			compileJobFailedMsg(jobOutcome.FailureDetail))
	case compiler.JobCompileOOMKilled:
		return ctrl.Result{}, r.failBuild(ctx, ds, osrmv1alpha1.ReasonCompileOOMKilled, EventCompileOOMKilled, compileOOMKilledMsg)
	case compiler.JobSourceNotFound:
		return ctrl.Result{}, r.failBuild(ctx, ds, osrmv1alpha1.ReasonSourceNotFound, EventSourceNotFound,
			fmt.Sprintf("No source extract found for region %q at date %q", ds.Spec.Region, ds.Spec.SourceDate))
	}

	// Step 3 — Snapshot the build PVC once the Job has succeeded. The snapshot is the
	// dataset's durable artifact; the controller wakes on the VolumeSnapshot via Owns and
	// waits for readyToUse before marking the dataset Ready.
	snapOutcome, err := r.SnapshotHandler.Reconcile(ctx, ds)
	if err != nil {
		if errors.Is(err, snapshot.ErrSnapshotClassNotFound) {
			r.failWithWarning(ds, osrmv1alpha1.ReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
				snapshotClassNotFoundMsg(ds.Spec.Storage))
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		}
		if errors.Is(err, snapshot.ErrSnapshotConflict) {
			r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonSnapshotConflict, err.Error())
			return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
		}
		r.failWithWarning(ds, osrmv1alpha1.ReasonSnapshotSyncFailed, EventSnapshotSyncFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("syncing snapshot: %w", err)
	}

	switch snapOutcome.Phase {
	case snapshot.SnapshotPending:
		r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonCreatingSnapshot, "Waiting for the snapshot to be ready")
		return ctrl.Result{}, nil
	case snapshot.SnapshotRetrying:
		// The build PVC stays: it is the only copy of the data until the snapshot is ready.
		// The wake makes the deadline fire even when no watch event comes.
		r.setReady(ds, metav1.ConditionFalse, osrmv1alpha1.ReasonCreatingSnapshot,
			snapshotRetryingMsg(snapOutcome.FailureDetail))
		return ctrl.Result{RequeueAfter: snapOutcome.WakeAfter}, nil
	case snapshot.SnapshotFailed:
		return ctrl.Result{}, r.failBuild(ctx, ds, osrmv1alpha1.ReasonSnapshotFailed, EventSnapshotFailed,
			snapshotFailedMsg(snapOutcome.FailureDetail))
	}

	// Step 4 — Snapshot is readyToUse, so the data is durably captured and independent of the
	// source PVC. Reclaim the build PVC, then mark the dataset terminal. On a delete failure we
	// back off and retry — the snapshot still exists, so the next reconcile returns
	// SnapshotReady again.
	if err := r.reclaimBuildPVC(ctx, ds); err != nil {
		return ctrl.Result{}, err
	}

	r.setReady(ds, metav1.ConditionTrue, osrmv1alpha1.ReasonSucceeded, "Dataset is ready")
	return ctrl.Result{}, nil
}

// reclaimBuildPVC deletes the build PVC ahead of the terminal condition, on success and
// failure alike. Delete *before* setting Finished: if Finished were set first and the
// delete failed, the terminal short-circuit above would block any retry and the PVC — and
// the cloud disk behind it, sized for a whole region — would leak. A failed delete
// surfaces as BuildVolumeCleanupFailed (not terminal) and returns an error so the pass
// is retried with backoff.
func (r *OSRMDatasetReconciler) reclaimBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	if err := r.StorageHandler.DeleteBuildPVC(ctx, ds); err != nil {
		r.failWithWarning(ds, osrmv1alpha1.ReasonBuildVolumeCleanupFailed, EventBuildVolumeCleanupFailed, err.Error())
		return fmt.Errorf("deleting build PVC: %w", err)
	}
	return nil
}

// reclaimCompilePods is the one piece of work a terminal dataset still does: it frees
// the build PVC that the finished compile Job's pods pin. It runs post-terminal rather
// than in the pass that fails the build, and that ordering is the point — reading
// Finished=True back from the API server proves the attributed failure reason
// (CompileOOMKilled, SourceNotFound) was persisted, so deleting the pod cannot lose
// the only copy of the diagnosis. Deleting it in-pass could: the status patch is
// deferred, so no in-pass moment comes after the write.
//
// The delay is measured from the condition rather than held in memory, so a manager
// that restarts inside the window still reclaims on its next wake instead of forgetting.
func (r *OSRMDatasetReconciler) reclaimCompilePods(ctx context.Context,
	ds *osrmv1alpha1.OSRMDataset, finishedAt time.Time) (ctrl.Result, error) {
	if waited := time.Since(finishedAt); waited < compilePodRetention {
		return ctrl.Result{RequeueAfter: compilePodRetention - waited}, nil
	}

	pending, err := r.CompilerHandler.ReclaimPods(ctx, ds)
	if err != nil {
		// A terminal dataset writes no status, so the condition every other cleanup
		// failure sets is not available here — without an event, a missing pods/delete
		// permission would leak every build's disk with nothing visible on the CR.
		r.triggerWarningEvent(ds, EventCompilePodCleanupFailed, err.Error())
		return ctrl.Result{}, fmt.Errorf("reclaiming compile pods: %w", err)
	}
	if !pending {
		return ctrl.Result{}, nil
	}

	// Deleted, not yet gone: a pod can sit Terminating — a node that stopped
	// reporting, say — while it still pins the volume. Poll until a pass finds none,
	// so a pod that never goes keeps the reclaim trying instead of being forgotten.
	logf.FromContext(ctx).Info("Deleted the finished compile Job's pods, releasing the build volume")
	return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
}

// failBuild records a terminal build failure: the build PVC is reclaimed first, then the
// named Ready=False reason (which isTerminal turns into Finished=True) and its warning
// event. The partial data on the PVC is never reused — recovery from a terminal failure
// is always delete + recreate — and a failed target dataset stays around as the swap's
// tombstone until a human acts, so without this the disk would be held indefinitely. The
// compile Job stays: its logs and exit code are the diagnosis.
func (r *OSRMDatasetReconciler) failBuild(ctx context.Context, ds *osrmv1alpha1.OSRMDataset,
	reason osrmv1alpha1.OSRMDatasetConditionReason, event OSRMDatasetEvent, msg string) error {
	if err := r.reclaimBuildPVC(ctx, ds); err != nil {
		return err
	}
	r.failWithWarning(ds, reason, event, msg)
	return nil
}

// checkBuildPrereqs validates the build-time prerequisites the dataset consumes —
// ownership follows consumption: the dataset validates build prerequisites; each
// deployment type validates its own consumption prerequisites. On a failed
// prerequisite it records the named Ready=False condition and returns true — the
// caller polls with blockedPollInterval until the operator's user corrects the
// cluster. These reasons never yield Finished=True (isTerminal returns false for
// them), so a corrected cluster resumes the build on the next poll without any CR
// edits. The checks live with their owning domain packages (ADR-0002); this
// controller only maps sentinels to condition reasons and messages (ADR-0001).
func (r *OSRMDatasetReconciler) checkBuildPrereqs(ctx context.Context,
	ds *osrmv1alpha1.OSRMDataset) (bool, error) {
	if err := r.StorageHandler.CheckBuildStorageClass(ctx, ds.Spec.Storage.StorageClassName); err != nil {
		if errors.Is(err, storage.ErrStorageClassNotFound) {
			r.failWithWarning(ds, osrmv1alpha1.ReasonStorageClassNotFound, EventBuildStorageClassNotFound,
				fmt.Sprintf("StorageClass %q not found", ds.Spec.Storage.StorageClassName))
			return true, nil
		}
		r.failWithWarning(ds, osrmv1alpha1.ReasonBuildVolumeSyncFailed, EventBuildVolumeSyncFailed, err.Error())
		return false, fmt.Errorf("checking storage class: %w", err)
	}

	err := r.SnapshotHandler.CheckSnapshotPrereqs(ctx, ds.Spec.Storage)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, snapshot.ErrSnapshotAPIMissing):
		r.failWithWarning(ds, osrmv1alpha1.ReasonSnapshotAPIMissing, EventSnapshotAPIMissing, snapshotAPIMissingMsg)
		return true, nil
	case errors.Is(err, snapshot.ErrSnapshotClassNotFound):
		r.failWithWarning(ds, osrmv1alpha1.ReasonSnapshotClassNotFound, EventSnapshotClassNotFound,
			snapshotClassNotFoundMsg(ds.Spec.Storage))
		return true, nil
	}
	r.failWithWarning(ds, osrmv1alpha1.ReasonSnapshotSyncFailed, EventSnapshotSyncFailed, err.Error())
	return false, fmt.Errorf("checking snapshot prerequisites: %w", err)
}

// failWithWarning records a failure the way every step of this controller does:
// Ready=False with the named reason, plus the matching warning event. Whether it is
// terminal follows from the reason alone (isTerminal), so a caller that also returns
// an error keeps retrying.
func (r *OSRMDatasetReconciler) failWithWarning(ds *osrmv1alpha1.OSRMDataset,
	reason osrmv1alpha1.OSRMDatasetConditionReason, event OSRMDatasetEvent, msg string) {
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

// snapshotRetryingMsg shows the error the snapshot reports while it is still waited
// for, so a person can see why the snapshot is slow.
func snapshotRetryingMsg(detail string) string {
	return withSnapshotDetail(fmt.Sprintf("Waiting for the snapshot to be ready; it reports an error, "+
		"and the build fails if it still does %d minutes after its creation",
		int(snapshot.SnapshotReadyDeadline.Minutes())), detail)
}

func snapshotFailedMsg(detail string) string {
	return withSnapshotDetail(fmt.Sprintf("Snapshot failed: it reported an error and was not ready "+
		"more than %d minutes after its creation", int(snapshot.SnapshotReadyDeadline.Minutes())), detail)
}

// withSnapshotDetail appends the snapshot's own error text when it has one.
func withSnapshotDetail(msg, detail string) string {
	if detail == "" {
		return msg
	}
	return msg + ": " + detail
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

func (r *OSRMDatasetReconciler) setReady(ds *osrmv1alpha1.OSRMDataset,
	status metav1.ConditionStatus, reason osrmv1alpha1.OSRMDatasetConditionReason, msg string) {
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.ConditionReady),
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
		Type:               string(osrmv1alpha1.ConditionFinished),
		Reason:             string(reason),
		Message:            msg,
		Status:             finished,
		ObservedGeneration: ds.Generation,
	})
}

// isTerminal reports whether a (status, reason) is a resting terminal state the controller
// will not advance on its own: a successful build, or one of the failures that returns
// without a requeue. In-progress states and the auto-retrying failures (the *SyncFailed
// error-returns and the blockedPollInterval-driven config errors) are not terminal — they
// must stay Finished=False so the short-circuit never strands a dataset that would otherwise
// recover once its cluster-side cause is fixed.
func isTerminal(status metav1.ConditionStatus, reason osrmv1alpha1.OSRMDatasetConditionReason) bool {
	if status == metav1.ConditionTrue { // success (ReasonSucceeded)
		return true
	}
	return slices.Contains(osrmv1alpha1.TerminalFailureReasons(), reason)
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
