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
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/storage"

	appsv1 "k8s.io/api/apps/v1"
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

// OSRMDeploymentReconciler reconciles a OSRMDeployment object
type OSRMDeploymentReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for the CR read at the top of every
	// pass. See Reconcile for why the cache cannot be trusted there.
	APIReader      client.Reader
	Scheme         *runtime.Scheme
	StorageHandler *storage.StorageHandler
	DatasetHandler *dataset.Handler
	ServingHandler *serving.ServingHandler
	Recorder       events.EventRecorder
}

// ConditionDatasetUpToDate is the OSRMDeployment-only condition tracking dataset
// currency: True when the served dataset matches the spec's computed target, False
// while a swap is pending, in progress, or blocked. It exists so target-side state
// never leaks into Ready while something is served — Ready means "serving traffic".
const ConditionDatasetUpToDate OSRMDatasetConditionName = "DatasetUpToDate"

type OSRMDeploymentConditionReason string

const (
	DeployReasonDatasetNotReady           OSRMDeploymentConditionReason = "DatasetNotReady"
	DeployReasonDatasetFailed             OSRMDeploymentConditionReason = "DatasetFailed"
	DeployReasonDatasetConflict           OSRMDeploymentConditionReason = "DatasetConflict"
	DeployReasonStorageClassNotFound      OSRMDeploymentConditionReason = "StorageClassNotFound"
	DeployReasonStorageClassMisconfigured OSRMDeploymentConditionReason = "StorageClassMisconfigured"
	DeployReasonDeploymentConflict        OSRMDeploymentConditionReason = "DeploymentConflict"
	DeployReasonServiceConflict           OSRMDeploymentConditionReason = "ServiceConflict"
	DeployReasonDeploying                 OSRMDeploymentConditionReason = "Deploying"
	DeployReasonReady                     OSRMDeploymentConditionReason = "Ready"

	// DeployReasonUnavailable marks the mid-life not-Ready serving state: a
	// previously-serving Deployment with zero available replicas. It is the only
	// availability-driven Ready=False once something has been served — partial
	// shortfalls are relayed in the Ready=True message instead.
	DeployReasonUnavailable OSRMDeploymentConditionReason = "Unavailable"

	// DatasetUpToDate reasons naming the swap phase (BuildingDataset, RollingOut,
	// UpToDate) or the swap-blocking failure (TargetDatasetFailed; the shared
	// DatasetConflict and StorageClass* reasons above cover the rest).
	DeployReasonUpToDate            OSRMDeploymentConditionReason = "UpToDate"
	DeployReasonBuildingDataset     OSRMDeploymentConditionReason = "BuildingDataset"
	DeployReasonRollingOut          OSRMDeploymentConditionReason = "RollingOut"
	DeployReasonTargetDatasetFailed OSRMDeploymentConditionReason = "TargetDatasetFailed"

	// DeployReasonSwapFailed marks a swap rollout the Deployment controller gave up
	// on: the serving pods were pointed back at the dataset they were already
	// serving. It doubles as the retry suppression — while it is the persisted
	// reason for the current target, the swap is not attempted again.
	DeployReasonSwapFailed OSRMDeploymentConditionReason = "SwapFailed"
)

type OSRMDeploymentEvent string

const (
	EventDatasetConflict           OSRMDeploymentEvent = "DatasetConflict"
	EventDatasetFailed             OSRMDeploymentEvent = "DatasetFailed"
	EventDeploymentConflict        OSRMDeploymentEvent = "DeploymentConflict"
	EventServiceConflict           OSRMDeploymentEvent = "ServiceConflict"
	EventStorageClassNotFound      OSRMDeploymentEvent = "StorageClassNotFound"
	EventStorageClassMisconfigured OSRMDeploymentEvent = "StorageClassMisconfigured"

	// EventDatasetDeleteFailed reports a failed garbage-collection delete of a
	// superseded dataset; the reconcile backs off with an error and retries.
	EventDatasetDeleteFailed OSRMDeploymentEvent = "DatasetDeleteFailed"

	// EventSwapReverted reports the one-time revert of a stalled swap. Only the pass
	// that reverts carries it; later suppressed passes leave the blocker's event
	// empty, so a single action is not re-announced on every terminal poll.
	EventSwapReverted OSRMDeploymentEvent = "SwapReverted"
)

// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments/status,verbs=get;update;patch
// osrmdeployments/finalizers (update) is required even though we run no finalizer logic:
// children are stamped with an owner reference carrying blockOwnerDeletion=true, and the
// OwnerReferencesPermissionEnforcement admission plugin rejects creating such children unless
// the controller can update the owner's finalizers subresource. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdeployments/finalizers,verbs=update
// osrmdatasets delete: garbage collection removes owned datasets outside the
// served/target keep-set once the serving rollout is observed complete; each delete
// cascades the dataset's compile Job and VolumeSnapshot via owner references
// (ADR-0009). The controller deletes no other kind. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives an OSRMDeployment toward serving its target dataset while never
// interrupting what it already serves: resolve which owned dataset is currently
// served, prepare the target side (storage prereqs, get-or-create, build state), then
// reconcile the serving resources fed by the served dataset — flipping to the target
// only once it is built — and finally surface Ready ("serving traffic") and
// DatasetUpToDate (swap state) through their single-writer chokepoints. Unlike the
// one-shot OSRMDataset there is no terminal short-circuit: the OSRMDeployment is
// long-lived and keeps reconciling for as long as it exists (ADR-0001's Finished
// convention applies only to one-shot resources).
func (r *OSRMDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	logger := logf.FromContext(ctx)

	logger.Info("Reconciling OSRMDeployment")

	// Read through the API reader, never the cache. The serving apply happens before
	// the deferred status patch below, so the Deployment's watch event can wake the
	// next pass before that patch reaches the informer. A stale CR would hide a
	// just-written SwapFailed — the pass would repoint at the dataset that just
	// failed — and, because the patch base is a MergeFrom of that stale object with
	// no optimistic lock, would silently overwrite the verdict it failed to see.
	dep := &osrmv1alpha1.OSRMDeployment{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, dep); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("OSRMDeployment resource not found, ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get OSRMDeployment", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	statusBase := client.MergeFrom(dep.DeepCopy())
	dep.Status.ObservedGeneration = dep.Generation
	defer func() {
		if err := r.Status().Patch(ctx, dep, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDeployment status")
			if retErr == nil {
				retErr = err
			}
		}
	}()

	// The pass-wide cluster reads, taken once: the owned datasets and the current
	// serving Deployment feed served-dataset resolution, the serving apply's
	// ownership guard, and the GC keep-set, so every step decides from the same
	// view instead of re-reading mid-pass.
	view, err := r.readPassState(ctx, dep)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Step 1 — resolve what is currently served: match the live serving Deployment's
	// snapshot reference (falling back to the recorded status) against the owned
	// datasets. This decides the mode of the whole pass: something-served keeps Ready
	// on the serving side, nothing-served keeps the original initial-deploy semantics.
	served := resolveServedDataset(dep, view)

	// Step 2 — prepare the target side: storage prereqs, get-or-create of the target
	// dataset under its deterministic hash name, and its build classification. A
	// blocker never interrupts serving; it only decides which condition carries it.
	target, blocker, err := r.prepareTargetDataset(ctx, dep)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The target may have been created just now, after the owned list was read;
	// grow the pass's view so the GC keep-set sees it like any other owned dataset.
	if target != nil && ownedDatasetNamed(view.owned, target.Name) == nil {
		view.owned = append(view.owned, *target)
	}

	// The previously recorded target must be captured before updateSwapState rewrites
	// it below: a rollout toward it may still be in flight, so garbage collection has
	// to retain it even when the spec already names a newer target.
	priorTargetDataset := dep.Status.TargetDataset

	if served == nil {
		return r.reconcileInitialDeploy(ctx, dep, view, target, blocker, priorTargetDataset)
	}
	return r.reconcileWhileServing(ctx, dep, view, served, target, blocker, priorTargetDataset)
}

// passState is the cluster state a pass reads once up front and every later step
// shares: the owned datasets (grown with a target created mid-pass) and the current
// serving Deployment. One read per pass keeps resolution, the serving apply's
// ownership guard, and the GC keep-set judging the same objects.
type passState struct {
	owned      []osrmv1alpha1.OSRMDataset
	liveDeploy *appsv1.Deployment
	liveFound  bool
}

func (r *OSRMDeploymentReconciler) readPassState(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (passState, error) {
	owned, err := r.DatasetHandler.ListOwned(ctx, dep)
	if err != nil {
		return passState{}, fmt.Errorf("listing owned datasets: %w", err)
	}
	liveDeploy, liveFound, err := r.ServingHandler.GetServingDeployment(ctx, dep)
	if err != nil {
		return passState{}, fmt.Errorf("retrieving serving deployment: %w", err)
	}
	return passState{owned: owned, liveDeploy: liveDeploy, liveFound: liveFound}, nil
}

// resolveServedDataset resolves the OSRMDataset the deployment currently serves, or
// nil when nothing is served (initial-deploy semantics). The live serving
// Deployment's pod-template snapshot reference is the primary source; the recorded
// status.served.dataset is the fallback when the live reference resolves to no owned
// dataset (e.g. the Deployment was deleted). Both sources resolve against the listed
// owned datasets, so a payload can never be built from a dataset object that no
// longer exists.
func resolveServedDataset(dep *osrmv1alpha1.OSRMDeployment,
	view passState) *osrmv1alpha1.OSRMDataset {
	if ds := datasetServedByDeployment(dep, view.owned, view.liveDeploy); ds != nil {
		return ds
	}
	return ownedDatasetNamed(view.owned, dep.Status.Served.Dataset)
}

// datasetServedByDeployment maps the live serving Deployment's pod-template snapshot
// reference to the owned dataset it restores from, or nil when the Deployment is
// absent, foreign, or references no owned dataset.
func datasetServedByDeployment(dep *osrmv1alpha1.OSRMDeployment,
	owned []osrmv1alpha1.OSRMDataset, liveDeploy *appsv1.Deployment) *osrmv1alpha1.OSRMDataset {
	if liveDeploy == nil || !metav1.IsControlledBy(liveDeploy, dep) {
		return nil
	}
	snapshotName, ok := serving.ServedSnapshotName(liveDeploy)
	if !ok {
		return nil
	}
	ds := ownedDatasetForSnapshot(owned, snapshotName)
	if ds == nil {
		return nil
	}
	// The pod template repoints to the target at apply time, before any target pod
	// runs; with maxUnavailable 0 the old ReplicaSet keeps serving the previous
	// dataset until the rollout completes. Only a completed rollout makes the
	// template's dataset the served one — until then the caller falls back to the
	// recorded served dataset.
	if ds.Name == dataset.GetTargetDatasetName(dep) && !serving.RolloutComplete(liveDeploy) {
		return nil
	}
	return ds
}

func ownedDatasetNamed(owned []osrmv1alpha1.OSRMDataset, name string) *osrmv1alpha1.OSRMDataset {
	if name == "" {
		return nil
	}
	i := slices.IndexFunc(owned, func(ds osrmv1alpha1.OSRMDataset) bool {
		return ds.Name == name
	})
	if i < 0 {
		return nil
	}
	return &owned[i]
}

func ownedDatasetForSnapshot(owned []osrmv1alpha1.OSRMDataset,
	snapshotName string) *osrmv1alpha1.OSRMDataset {
	i := slices.IndexFunc(owned, func(ds osrmv1alpha1.OSRMDataset) bool {
		return snapshot.GetSnapshotName(ds.Name) == snapshotName
	})
	if i < 0 {
		return nil
	}
	return &owned[i]
}

// targetBlocker captures why the target dataset is not (yet) servable, carrying the
// condition reason each serving mode maps it onto: Ready while nothing is served
// (initial deploy — unchanged pre-swap semantics) and DatasetUpToDate while something
// is served (target-side state never touches Ready mid-life).
type targetBlocker struct {
	readyReason    OSRMDeploymentConditionReason
	upToDateReason OSRMDeploymentConditionReason
	event          OSRMDeploymentEvent // "" when the state warrants no warning event
	message        string
	// poll is true for terminal-until-corrected states no watch recovers from
	// (storage prereqs, conflicts, failed builds): the caller re-checks with
	// terminalRequeueAfter. Build progress instead wakes the Owns(OSRMDataset)
	// watch, so it does not poll.
	poll bool
}

// prepareTargetDataset drives the target side of a pass: storage prereqs first, then
// get-or-create of the target dataset, then its build classification. It returns
// either the built target (nil blocker) or the blocker explaining why the target is
// not servable. A storage-prereq failure skips creation entirely — prereqs are
// target-scoped and must never stop serving what already runs.
func (r *OSRMDeploymentReconciler) prepareTargetDataset(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (*osrmv1alpha1.OSRMDataset, *targetBlocker, error) {
	blocker, err := r.checkStoragePrereqs(ctx, dep)
	if err != nil || blocker != nil {
		return nil, blocker, err
	}

	// Get-or-create is idempotent by construction, and a same-named dataset this
	// deployment doesn't own is a conflict, never an adoption.
	target, err := r.DatasetHandler.Reconcile(ctx, dep)
	if err != nil {
		if errors.Is(err, dataset.ErrDatasetConflict) {
			return nil, &targetBlocker{
				readyReason:    DeployReasonDatasetConflict,
				upToDateReason: DeployReasonDatasetConflict,
				event:          EventDatasetConflict,
				message:        err.Error(),
				poll:           true,
			}, nil
		}
		return nil, nil, err
	}
	return target, classifyTargetDataset(target), nil
}

// checkStoragePrereqs validates the serving-mode prerequisite every serving pod
// depends on: the referenced StorageClass exists and binds WaitForFirstConsumer,
// which per-pod snapshot restores require. Build-time prerequisites (the snapshot
// API and class) are validated by the dataset that consumes them. The check lives
// with its owning domain package (ADR-0002); this controller only maps sentinels to
// condition reasons and messages.
func (r *OSRMDeploymentReconciler) checkStoragePrereqs(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (*targetBlocker, error) {
	scName := dep.Spec.Storage.StorageClassName
	err := r.StorageHandler.CheckServingStorageClass(ctx, scName)
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, storage.ErrStorageClassNotFound):
		return &targetBlocker{
			readyReason:    DeployReasonStorageClassNotFound,
			upToDateReason: DeployReasonStorageClassNotFound,
			event:          EventStorageClassNotFound,
			message:        fmt.Sprintf("StorageClass %q not found", scName),
			poll:           true,
		}, nil
	case errors.Is(err, storage.ErrStorageClassNotWFFC):
		// Snapshot-per-pod restores the dataset volume where each pod lands, so the
		// class must delay binding until the pod is scheduled; Immediate binding can
		// provision the restored disk in a zone the pod can never reach.
		return &targetBlocker{
			readyReason:    DeployReasonStorageClassMisconfigured,
			upToDateReason: DeployReasonStorageClassMisconfigured,
			event:          EventStorageClassMisconfigured,
			message: fmt.Sprintf(
				"StorageClass %q must set volumeBindingMode: WaitForFirstConsumer for per-pod snapshot restores",
				scName),
			poll: true,
		}, nil
	}
	return nil, err
}

// classifyTargetDataset maps the target dataset's own conditions to a blocker: nil
// when built and servable, a terminal blocker when it Finished without becoming
// Ready (recovery is a spec edit that changes the dataset identity and mints a fresh
// dataset, ADR-0003), a building blocker otherwise. Messages relay the dataset's own
// reason and message so the deployment stays diagnosable without inspecting the
// dataset.
func classifyTargetDataset(target *osrmv1alpha1.OSRMDataset) *targetBlocker {
	if meta.IsStatusConditionTrue(target.Status.Conditions, string(ConditionReady)) {
		return nil
	}

	readyCond := meta.FindStatusCondition(target.Status.Conditions, string(ConditionReady))
	if meta.IsStatusConditionTrue(target.Status.Conditions, string(ConditionFinished)) {
		msg := fmt.Sprintf("Dataset %q failed terminally", target.Name)
		if readyCond != nil {
			msg = fmt.Sprintf("Dataset %q failed terminally: %s: %s",
				target.Name, readyCond.Reason, readyCond.Message)
		}
		return &targetBlocker{
			readyReason:    DeployReasonDatasetFailed,
			upToDateReason: DeployReasonTargetDatasetFailed,
			event:          EventDatasetFailed,
			message:        msg,
			poll:           true,
		}
	}

	msg := fmt.Sprintf("Waiting for dataset %q to be built", target.Name)
	if readyCond != nil {
		msg = fmt.Sprintf("Waiting for dataset %q to be built (dataset: %s: %s)",
			target.Name, readyCond.Reason, readyCond.Message)
	}
	return &targetBlocker{
		readyReason:    DeployReasonDatasetNotReady,
		upToDateReason: DeployReasonBuildingDataset,
		message:        msg,
	}
}

// reconcileInitialDeploy handles the nothing-served mode with the original pre-swap
// semantics: target-side blockers land on Ready, and the serving resources are only
// applied once the target dataset is built.
func (r *OSRMDeploymentReconciler) reconcileInitialDeploy(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, view passState, target *osrmv1alpha1.OSRMDataset,
	blocker *targetBlocker, priorTargetDataset string) (ctrl.Result, error) {
	if blocker != nil {
		r.updateSwapState(dep, blocker)
		r.setReady(dep, metav1.ConditionFalse, blocker.readyReason, blocker.message)
		r.emitBlockerEvent(dep, blocker)
		return r.finishWithDatasetGC(ctx, dep, view, nil, priorTargetDataset, blockerResult(blocker))
	}

	deploy, ok, res, err := r.applyServing(ctx, dep, view, target)
	if !ok {
		return res, err
	}
	if !serving.RolloutComplete(deploy) {
		r.updateSwapState(dep, nil)
		r.setReady(dep, metav1.ConditionFalse, DeployReasonDeploying, initialDeployMessage(deploy))
		// No requeue: the Owns(Deployment) watch wakes us on rollout progress.
		return r.finishWithDatasetGC(ctx, dep, view, deploy, priorTargetDataset, ctrl.Result{})
	}

	r.recordServed(dep, target)
	r.updateSwapState(dep, nil)
	r.setReady(dep, metav1.ConditionTrue, DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", target.Name))
	return r.finishWithDatasetGC(ctx, dep, view, deploy, priorTargetDataset, ctrl.Result{})
}

// initialDeployMessage describes a first rollout that has not converged. There is
// nothing served to revert to, so a timed-out first rollout keeps the Deploying reason
// — but relays the Deployment's own Progressing reason and message, so a rollout that
// is going nowhere is distinguishable from one still on its way.
func initialDeployMessage(deploy *appsv1.Deployment) string {
	if reason, message := serving.RolloutProgress(deploy); serving.RolloutStalled(deploy) {
		return fmt.Sprintf("The serving Deployment is not progressing (%s: %s)", reason, message)
	}
	return "Waiting for the serving Deployment to become available"
}

// reconcileWhileServing handles the something-is-served mode: the serving apply
// always runs — fed by the built target when it is ready to swap in, by the served
// dataset otherwise — Ready reflects only the serving side, and target-side blockers
// land on DatasetUpToDate.
func (r *OSRMDeploymentReconciler) reconcileWhileServing(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, view passState, served, target *osrmv1alpha1.OSRMDataset,
	blocker *targetBlocker, priorTargetDataset string) (ctrl.Result, error) {
	applyDataset, blocker := classifyServingPayload(dep, view, served, target, blocker)

	deploy, ok, res, err := r.applyServing(ctx, dep, view, applyDataset)
	if !ok {
		return res, err
	}
	if serving.RolloutComplete(deploy) {
		r.recordServed(dep, applyDataset)
	}

	r.updateSwapState(dep, blocker)
	r.setReadyFromServing(dep, deploy, served)
	r.emitBlockerEvent(dep, blocker)
	// No requeue when nothing blocks: the Owns watches wake us on dataset and
	// rollout progress.
	result := ctrl.Result{}
	if blocker != nil {
		result = blockerResult(blocker)
	}
	return r.finishWithDatasetGC(ctx, dep, view, deploy, priorTargetDataset, result)
}

// classifyServingPayload picks the dataset the serving apply is fed while something
// is already served, and the blocker (if any) explaining why it is not the target.
// The branch order is the contract, not an implementation detail:
//
//  1. A target-side blocker keeps serving what already runs. Its reason write is also
//     what releases a previous SwapFailed suppression — deliberately no reset code,
//     because updateSwapState is the single writer of that state (ADR-0001).
//  2. A suppression recorded against this same target keeps serving, silently: the
//     swap was already given up on and retrying it would restart a doomed rollout.
//  3. A rollout toward the target that the Deployment controller gave up on reverts
//     the pod template to the served dataset, once, with a warning event.
//  4. Otherwise the built target is applied and the rollout proceeds.
func classifyServingPayload(dep *osrmv1alpha1.OSRMDeployment, view passState,
	served, target *osrmv1alpha1.OSRMDataset,
	blocker *targetBlocker) (*osrmv1alpha1.OSRMDataset, *targetBlocker) {
	if blocker != nil {
		return served, blocker
	}
	if cond := revertedSwapCondition(dep); cond != nil {
		return served, suppressedSwapBlocker(cond)
	}
	if servingTemplateTargets(view.liveDeploy, target) && serving.RolloutStalled(view.liveDeploy) {
		return served, revertingSwapBlocker(view.liveDeploy, served, target)
	}
	// The target is built: repoint the pod template, starting the rollout. The old
	// ReplicaSet keeps serving until it completes (maxUnavailable 0).
	return target, nil
}

// revertedSwapCondition returns the persisted DatasetUpToDate condition when it
// records a swap to this pass's target that a previous pass already gave up on and
// that nothing has since invited us to retry, and nil otherwise. Three clauses:
//
//   - the reason carries the verdict;
//   - the condition's observedGeneration still matches the spec, so any spec edit
//     re-arms the swap.
//
// The generation check also scopes the verdict to the dataset it was about, with no
// separate comparison: the target's name is a pure function of the spec, so it cannot
// name a different dataset without the generation having moved.
//
// The generation clause is what makes a stall the user can actually fix recoverable.
// A rollout can be given up on for reasons that have nothing to do with the dataset —
// unschedulable pods, a scheduling constraint that matches no node — and the repair is
// a spec edit that leaves dataset identity untouched, so nothing else here would
// release the suppression. Without it the user fixes the real cause and the operator
// keeps serving the old dataset until someone pays a full recompile.
func revertedSwapCondition(dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	cond := meta.FindStatusCondition(dep.Status.Conditions, string(ConditionDatasetUpToDate))
	if cond != nil &&
		cond.Reason == string(DeployReasonSwapFailed) &&
		cond.ObservedGeneration == dep.Generation {
		return cond
	}
	return nil
}

// servingTemplateTargets reports whether the live pod template already restores from
// the target's snapshot — i.e. a rollout toward the target is what is under way. Without
// it, a timeout belonging to some earlier rollout would condemn a swap that has not
// started.
func servingTemplateTargets(liveDeploy *appsv1.Deployment, target *osrmv1alpha1.OSRMDataset) bool {
	// No serving Deployment means no rollout toward the target is under way — and
	// ServedSnapshotName dereferences its argument.
	if liveDeploy == nil {
		return false
	}
	name, ok := serving.ServedSnapshotName(liveDeploy)
	return ok && name == snapshot.GetSnapshotName(target.Name)
}

// revertingSwapBlocker builds the SwapFailed state on the pass that performs the
// revert. It is the only pass that carries the event, so a one-time action is not
// re-announced on every terminal poll, and the only one that reads the Deployment's
// Progressing condition — by the next pass the reverted rollout has succeeded and that
// condition no longer describes the failure.
func revertingSwapBlocker(liveDeploy *appsv1.Deployment,
	served, target *osrmv1alpha1.OSRMDataset) *targetBlocker {
	cause := "the rollout timed out"
	if reason, message := serving.RolloutProgress(liveDeploy); reason != "" {
		cause = fmt.Sprintf("%s: %s", reason, message)
	}
	return &targetBlocker{
		upToDateReason: DeployReasonSwapFailed,
		event:          EventSwapReverted,
		message: fmt.Sprintf(
			"Swap to dataset %q was given up on (%s); serving dataset %q instead. "+
				"Inspect the serving Deployment's pods for the cause, then fix it and edit "+
				"the spec: any edit retries this dataset with no rebuild. Deleting dataset "+
				"%q also retries it, at the cost of a full recompile.",
			target.Name, cause, served.Name, target.Name),
		poll: true,
	}
}

// suppressedSwapBlocker restates the verdict a previous pass already persisted, rather
// than recomputing it. Recomputing would rewrite the message from the Deployment's
// current Progressing condition, which after the revert reports the *successful*
// rollout back to the served dataset — naming the recovery as the reason the swap was
// abandoned and discarding the evidence.
func suppressedSwapBlocker(persisted *metav1.Condition) *targetBlocker {
	return &targetBlocker{
		upToDateReason: DeployReasonSwapFailed,
		message:        persisted.Message,
		poll:           true,
	}
}

// applyServing runs the serving apply both modes share: reconcile the serving
// Deployment/Service fed by ds. ok=false means a serving-side conflict ended the
// pass — the returned result and error come from failServingConflict and must be
// returned unchanged. Serving-side conflicts skip garbage collection: ownership of
// the serving resources — and of the pods they protect — is unclear, so delete
// nothing.
func (r *OSRMDeploymentReconciler) applyServing(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, view passState,
	ds *osrmv1alpha1.OSRMDataset) (deploy *appsv1.Deployment, ok bool, res ctrl.Result, err error) {
	deploy, serveErr := r.ServingHandler.Reconcile(ctx, dep, ds, view.liveDeploy, view.liveFound)
	if serveErr != nil {
		res, err = r.failServingConflict(dep, serveErr)
		return nil, false, res, err
	}
	return deploy, true, ctrl.Result{}, nil
}

// setReadyFromServing derives mid-life Ready from the serving Deployment's own
// counters: zero available replicas is the only availability-driven not-Ready state
// (reason Unavailable); a partial shortfall keeps Ready=True and relays the
// Deployment's counters in the message — relayed, never recomputed into a new field.
func (r *OSRMDeploymentReconciler) setReadyFromServing(dep *osrmv1alpha1.OSRMDeployment,
	deploy *appsv1.Deployment, served *osrmv1alpha1.OSRMDataset) {
	available := deploy.Status.AvailableReplicas
	if available == 0 {
		r.setReady(dep, metav1.ConditionFalse, DeployReasonUnavailable,
			"No serving replicas are available")
		return
	}

	// Name what is served right now: the recorded served dataset (just flipped on a
	// completed rollout), falling back to the resolved one when the status was never
	// recorded.
	servedName := dep.Status.Served.Dataset
	if servedName == "" {
		servedName = served.Name
	}

	desired := serving.DesiredReplicas(deploy)
	if available < desired {
		r.setReady(dep, metav1.ConditionTrue, DeployReasonReady,
			fmt.Sprintf("Serving dataset %q with %d/%d desired replicas available",
				servedName, available, desired))
		return
	}
	r.setReady(dep, metav1.ConditionTrue, DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", servedName))
}

// recordServed flips the served* status triple (plus the service name) to the dataset
// a completed rollout serves — its single writer, and only called on completion, so
// the triple never mixes the new dataset's name with the old dataset's metadata
// while a retargeted dataset is still building or rolling out.
func (r *OSRMDeploymentReconciler) recordServed(dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) {
	dep.Status.Served.Dataset = ds.Name
	dep.Status.Served.SourceDate = ds.Spec.SourceDate
	dep.Status.Served.BackendVersion = ds.Spec.BackendVersion
	dep.Status.ServiceName = serving.GetServiceName(dep)
}

// updateSwapState is the single writer of the DatasetUpToDate condition and the
// status.targetDataset field: up to date when the recorded served dataset is the
// computed target, otherwise the blocker's reason — or RollingOut when nothing
// blocks the swap but the rollout has not completed. Callers invoke it after any
// served* flip so a completed swap reads as up to date in the same pass.
func (r *OSRMDeploymentReconciler) updateSwapState(dep *osrmv1alpha1.OSRMDeployment,
	blocker *targetBlocker) {
	targetName := dataset.GetTargetDatasetName(dep)
	if dep.Status.Served.Dataset == targetName {
		dep.Status.TargetDataset = ""
		r.setDatasetUpToDate(dep, metav1.ConditionTrue, DeployReasonUpToDate,
			fmt.Sprintf("Serving the target dataset %q", targetName))
		return
	}

	dep.Status.TargetDataset = targetName
	if blocker != nil {
		r.setDatasetUpToDate(dep, metav1.ConditionFalse, blocker.upToDateReason, blocker.message)
		return
	}
	r.setDatasetUpToDate(dep, metav1.ConditionFalse, DeployReasonRollingOut,
		fmt.Sprintf("Rolling out target dataset %q", targetName))
}

// failServingConflict maps serving-side ownership conflicts to Ready=False in both
// modes — ownership of the serving resources is unclear, so the pass records the
// conflict and touches nothing else.
func (r *OSRMDeploymentReconciler) failServingConflict(dep *osrmv1alpha1.OSRMDeployment,
	err error) (ctrl.Result, error) {
	switch {
	case errors.Is(err, serving.ErrDeploymentConflict):
		r.failTerminal(dep, DeployReasonDeploymentConflict, EventDeploymentConflict, err.Error())
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	case errors.Is(err, serving.ErrServiceConflict):
		r.failTerminal(dep, DeployReasonServiceConflict, EventServiceConflict, err.Error())
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	}
	return ctrl.Result{}, fmt.Errorf("syncing serving resources: %w", err)
}

func (r *OSRMDeploymentReconciler) emitBlockerEvent(dep *osrmv1alpha1.OSRMDeployment,
	blocker *targetBlocker) {
	if blocker == nil || blocker.event == "" {
		return
	}
	r.triggerWarningEvent(dep, blocker.event, blocker.message)
}

// blockerResult picks the requeue for a blocked pass: poll for terminal-until-
// corrected states no watch recovers from, rely on the Owns watches otherwise.
func blockerResult(blocker *targetBlocker) ctrl.Result {
	if blocker.poll {
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}
	}
	return ctrl.Result{}
}

// finishWithDatasetGC ends a serving pass: it garbage-collects superseded owned
// datasets and folds GC's retry interval into the pass result. Every branch of both
// serving modes ends here except serving-side conflicts, which skip GC entirely.
// servingDeploy is the apply response when the serving step ran this pass, nil on
// blocked passes. A GC failure backs off with an error without touching Ready — the
// pass's conditions are already set and the deferred status patch still persists them.
func (r *OSRMDeploymentReconciler) finishWithDatasetGC(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, view passState, servingDeploy *appsv1.Deployment,
	priorTargetDataset string, result ctrl.Result) (ctrl.Result, error) {
	gcResult, err := r.collectDatasetGarbage(ctx, dep, view, servingDeploy, priorTargetDataset)
	if err != nil {
		return ctrl.Result{}, err
	}
	return earlierRequeue(result, gcResult), nil
}

// earlierRequeue merges two pass results into whichever re-checks sooner: a pending
// GC retry must not be postponed behind a longer blocker poll, and vice versa.
func earlierRequeue(a, b ctrl.Result) ctrl.Result {
	switch {
	case a.RequeueAfter == 0:
		return b
	case b.RequeueAfter == 0 || a.RequeueAfter < b.RequeueAfter:
		return a
	}
	return b
}

// gcRequeueAfter is the retry interval while dataset garbage collection holds orphans
// pending a serving rollout still in flight. The GC release gate reads the API server
// directly (never the informer cache), so a watch-triggered pass can observe the gate
// still closed moments before the rollout converges; a short poll guarantees the
// pending deletes run soon after it does.
const gcRequeueAfter = 30 * time.Second

// collectDatasetGarbage deletes every owned dataset outside the keep-set — at most
// the served and target generations (plus the transient rollout inputs, see
// datasetGCKeepSet) survive; superseded and abandoned mid-build datasets are removed,
// cascading their compile Job and VolumeSnapshot through owner references (ADR-0009).
// Deletion is gated on the serving rollout being observed complete on a fresh
// uncached read (datasetGCReleased); while the gate is closed the orphans are
// retained and re-checked after gcRequeueAfter. The keep-set inputs may be stale —
// staleness only ever enlarges the set — but the release gate never trusts the
// informer cache.
func (r *OSRMDeploymentReconciler) collectDatasetGarbage(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, view passState, servingDeploy *appsv1.Deployment,
	priorTargetDataset string) (ctrl.Result, error) {
	templateSnapshot := servingTemplateSnapshot(servingDeploy, view.liveDeploy)
	orphans := datasetGCOrphans(view.owned,
		datasetGCKeepSet(dep, view.owned, templateSnapshot, priorTargetDataset))
	if len(orphans) == 0 {
		return ctrl.Result{}, nil
	}

	released, err := r.datasetGCReleased(ctx, dep)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !released {
		return ctrl.Result{RequeueAfter: gcRequeueAfter}, nil
	}

	logger := logf.FromContext(ctx)
	for i := range orphans {
		if err := r.DatasetHandler.Delete(ctx, dep, &orphans[i]); err != nil {
			wrapped := fmt.Errorf("garbage-collecting dataset %q: %w", orphans[i].Name, err)
			r.triggerWarningEvent(dep, EventDatasetDeleteFailed, wrapped.Error())
			return ctrl.Result{}, wrapped
		}
		logger.Info("Deleted superseded OSRMDataset", "dataset", orphans[i].Name)
	}
	return ctrl.Result{}, nil
}

// datasetGCKeepSet names the owned datasets a pass must retain: the computed target,
// the recorded served dataset, the dataset whose snapshot the serving pod template
// currently references (pods mid-rollout may still be restoring from it), and the
// previous pass's recorded target — captured before this pass rewrote it, covering
// the window where a rollout toward it is still in flight while the spec already
// names a newer target. Members that no longer exist are harmless: retention never
// requires the object.
func datasetGCKeepSet(dep *osrmv1alpha1.OSRMDeployment, owned []osrmv1alpha1.OSRMDataset,
	templateSnapshot, priorTargetDataset string) map[string]struct{} {
	keep := make(map[string]struct{}, 4)
	insert := func(name string) {
		if name != "" {
			keep[name] = struct{}{}
		}
	}
	insert(dataset.GetTargetDatasetName(dep))
	insert(dep.Status.Served.Dataset)
	insert(priorTargetDataset)
	if ds := ownedDatasetForSnapshot(owned, templateSnapshot); ds != nil {
		insert(ds.Name)
	}
	return keep
}

// datasetGCOrphans returns the owned datasets outside the keep-set — the deletion
// candidates.
func datasetGCOrphans(owned []osrmv1alpha1.OSRMDataset,
	keep map[string]struct{}) []osrmv1alpha1.OSRMDataset {
	var orphans []osrmv1alpha1.OSRMDataset
	for _, ds := range owned {
		if _, kept := keep[ds.Name]; !kept {
			orphans = append(orphans, ds)
		}
	}
	return orphans
}

// servingTemplateSnapshot returns the VolumeSnapshot name the serving Deployment's
// pod template restores from — read off the apply response when the serving step ran
// this pass, off the pass's earlier cached read otherwise (a blocked pass applies
// nothing). Empty when the Deployment or its snapshot reference is absent, which is
// fine for the keep-set: an absent input only leaves more datasets protected by the
// other members.
func servingTemplateSnapshot(servingDeploy, liveDeploy *appsv1.Deployment) string {
	deploy := servingDeploy
	if deploy == nil {
		deploy = liveDeploy
	}
	if deploy == nil {
		return ""
	}
	name, _ := serving.ServedSnapshotName(deploy)
	return name
}

// datasetGCReleased is the deletion release gate: a fresh uncached read of the
// serving Deployment shows a complete rollout — Replicas == UpdatedReplicas ==
// desired implies every old ReplicaSet is drained, and with revisionHistoryLimit 0 a
// retained zero-replica ReplicaSet cannot mint pods against an old snapshot. An
// uncached NotFound also releases: no Deployment, no pods to protect. The informer
// cache never decides here — a stale cached Deployment can report a previous rollout
// complete while the cluster is mid-swap.
func (r *OSRMDeploymentReconciler) datasetGCReleased(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (bool, error) {
	deploy, found, err := r.ServingHandler.GetServingDeploymentUncached(ctx, dep)
	if err != nil {
		return false, fmt.Errorf("reading serving Deployment for the GC release gate: %w", err)
	}
	if !found {
		return true, nil
	}
	return serving.RolloutComplete(deploy), nil
}

// failTerminal records a terminal-until-corrected failure: Ready=False with the named
// reason plus a warning event. The caller returns terminalRequeueAfter so the state is
// re-checked once the operator's user fixes the cause.
func (r *OSRMDeploymentReconciler) failTerminal(dep *osrmv1alpha1.OSRMDeployment,
	reason OSRMDeploymentConditionReason, event OSRMDeploymentEvent, msg string) {
	r.setReady(dep, metav1.ConditionFalse, reason, msg)
	r.triggerWarningEvent(dep, event, msg)
}

func (r *OSRMDeploymentReconciler) triggerWarningEvent(dep *osrmv1alpha1.OSRMDeployment,
	event OSRMDeploymentEvent, msg string) {
	triggerWarningEvent(r.Recorder, dep, string(event), msg)
}

// setReady is the single writer of the OSRMDeployment's Ready condition. There is no
// Finished condition and no terminal derivation: a long-lived resource's "terminal"
// states persist only until the spec or the cluster changes.
func (r *OSRMDeploymentReconciler) setReady(dep *osrmv1alpha1.OSRMDeployment,
	status metav1.ConditionStatus, reason OSRMDeploymentConditionReason, msg string) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(ConditionReady),
		Reason:             string(reason),
		Message:            msg,
		Status:             status,
		ObservedGeneration: dep.Generation,
	})
}

// setDatasetUpToDate is the single writer of the DatasetUpToDate condition,
// mirroring setReady's chokepoint role (ADR-0001). Only updateSwapState calls it, so
// swap state has exactly one derivation.
func (r *OSRMDeploymentReconciler) setDatasetUpToDate(dep *osrmv1alpha1.OSRMDeployment,
	status metav1.ConditionStatus, reason OSRMDeploymentConditionReason, msg string) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(ConditionDatasetUpToDate),
		Reason:             string(reason),
		Message:            msg,
		Status:             status,
		ObservedGeneration: dep.Generation,
	})
}

// SetupWithManager sets up the controller with the Manager.
func (r *OSRMDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&osrmv1alpha1.OSRMDeployment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&osrmv1alpha1.OSRMDataset{}).
		Named("osrmdeployment").
		Complete(r)
}
