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

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/serving"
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
// interrupting what it already serves. Each step calls one handler and maps what
// comes back onto the two conditions: Ready ("serving traffic") and DatasetUpToDate
// (the swap state), each written through a single chokepoint (ADR-0001). Unlike the
// one-shot OSRMDataset there is no terminal short-circuit: the OSRMDeployment is
// long-lived and keeps reconciling for as long as it exists.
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

	// Step 1 — the target side: storage prerequisite, get-or-create under the
	// deterministic name, build phase. A blocker says why the target cannot be
	// served yet; it never interrupts what is served.
	target, targetBlock, err := r.prepareTargetDataset(ctx, dep)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Step 2 — the serving side: what is served, the swap decision, the apply. A
	// conflict means ownership of the serving resources is unclear, so the pass
	// records it, deletes nothing, and polls.
	outcome, err := r.ServingHandler.Reconcile(ctx, dep, servableTarget(target, targetBlock))
	switch {
	case errors.Is(err, serving.ErrDeploymentConflict):
		r.failTerminal(dep, osrmv1alpha1.DeployReasonDeploymentConflict, EventDeploymentConflict, err.Error())
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	case errors.Is(err, serving.ErrServiceConflict):
		r.failTerminal(dep, osrmv1alpha1.DeployReasonServiceConflict, EventServiceConflict, err.Error())
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("syncing serving resources: %w", err)
	}

	// Step 3 — status. The served triple flips only on a completed rollout, and
	// DatasetUpToDate compares recorded names, so a completed swap reads as up to
	// date in the same pass.
	if applied := appliedDataset(outcome, target); applied != nil && serving.RolloutComplete(outcome.Deploy) {
		r.recordServed(dep, applied)
	}
	swapBlock := blockerFor(dep, outcome, targetBlock)
	r.setDatasetUpToDate(dep, classifySwapState(dataset.GetTargetDatasetName(dep), dep.Status.Served.Dataset, swapBlock))
	r.setReady(dep, classifyReady(outcome, targetBlock, dep.Status.Served.Dataset))
	r.emitBlockerEvent(dep, swapBlock)

	// Step 4 — garbage-collect superseded datasets, then poll only for the states no
	// watch recovers from.
	if err := r.collectDatasetGarbage(ctx, dep); err != nil {
		return ctrl.Result{}, err
	}
	return blockerResult(swapBlock), nil
}

// blocker says why the swap toward the target is not proceeding this pass, in the
// terms DatasetUpToDate, the warning event and the requeue read. While nothing is
// served, Ready reports the same fact under its own reason (firstServeReadyReason).
type blocker struct {
	reason  osrmv1alpha1.OSRMDeploymentConditionReason
	event   OSRMDeploymentEvent // "" when the state warrants no warning event
	message string
	// poll is true for terminal-until-corrected states no watch recovers from
	// (storage prereqs, conflicts, failed builds, a given-up swap): the pass
	// re-checks with terminalRequeueAfter. Build and rollout progress wake the Owns
	// watches instead.
	poll bool
}

// deployCondition is what the condition classifiers return; setReady and
// setDatasetUpToDate, the single writers, take one.
type deployCondition struct {
	status  metav1.ConditionStatus
	reason  osrmv1alpha1.OSRMDeploymentConditionReason
	message string
}

// prepareTargetDataset drives the target side of a pass: storage prereqs first, then
// get-or-create of the target dataset, then its build classification. It returns
// either the built target (nil blocker) or the blocker explaining why the target is
// not servable. A storage-prereq failure skips creation entirely — prereqs are
// target-scoped and must never stop serving what already runs.
func (r *OSRMDeploymentReconciler) prepareTargetDataset(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (*osrmv1alpha1.OSRMDataset, *blocker, error) {
	targetBlock, err := r.checkStoragePrereqs(ctx, dep)
	if err != nil || targetBlock != nil {
		return nil, targetBlock, err
	}

	// Get-or-create is idempotent by construction, and a same-named dataset this
	// deployment doesn't own is a conflict, never an adoption.
	target, err := r.DatasetHandler.Reconcile(ctx, dep)
	if err != nil {
		if errors.Is(err, dataset.ErrDatasetConflict) {
			return nil, &blocker{
				reason:  osrmv1alpha1.DeployReasonDatasetConflict,
				event:   EventDatasetConflict,
				message: err.Error(),
				poll:    true,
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
	dep *osrmv1alpha1.OSRMDeployment) (*blocker, error) {
	scName := dep.Spec.Storage.StorageClassName
	err := r.StorageHandler.CheckServingStorageClass(ctx, scName)
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, storage.ErrStorageClassNotFound):
		return &blocker{
			reason:  osrmv1alpha1.DeployReasonStorageClassNotFound,
			event:   EventStorageClassNotFound,
			message: fmt.Sprintf("StorageClass %q not found", scName),
			poll:    true,
		}, nil
	case errors.Is(err, storage.ErrStorageClassNotWFFC):
		// Snapshot-per-pod restores the dataset volume where each pod lands, so the
		// class must delay binding until the pod is scheduled; Immediate binding can
		// provision the restored disk in a zone the pod can never reach.
		return &blocker{
			reason: osrmv1alpha1.DeployReasonStorageClassMisconfigured,
			event:  EventStorageClassMisconfigured,
			message: fmt.Sprintf(
				"StorageClass %q must set volumeBindingMode: WaitForFirstConsumer for per-pod snapshot restores",
				scName),
			poll: true,
		}, nil
	}
	return nil, err
}

// classifyTargetDataset maps the target dataset's build phase to a blocker: nil when
// built and servable, a terminal blocker when it failed (recovery is a spec edit that
// changes the dataset identity and mints a fresh dataset, ADR-0003), a building
// blocker otherwise. Messages relay the dataset's own reason and message so the
// deployment stays diagnosable without inspecting the dataset.
func classifyTargetDataset(target *osrmv1alpha1.OSRMDataset) *blocker {
	phase, readyCond := dataset.BuildPhaseOf(target)
	switch phase {
	case dataset.BuildSucceeded:
		return nil
	case dataset.BuildFailed:
		msg := fmt.Sprintf("Dataset %q failed terminally", target.Name)
		if readyCond != nil {
			msg = fmt.Sprintf("Dataset %q failed terminally: %s: %s",
				target.Name, readyCond.Reason, readyCond.Message)
			// The relayed OOM message names the dataset's own field
			// (spec.job.resources.limits.memory), which does not exist on the
			// OSRMDeployment — append the field this CR's audience can edit.
			if readyCond.Reason == string(osrmv1alpha1.ReasonCompileOOMKilled) {
				msg += " (spec.dataset.job.resources.limits.memory on the OSRMDeployment)"
			}
		}
		return &blocker{
			reason:  osrmv1alpha1.DeployReasonTargetDatasetFailed,
			event:   EventDatasetFailed,
			message: msg,
			poll:    true,
		}
	default:
		msg := fmt.Sprintf("Waiting for dataset %q to be built", target.Name)
		if readyCond != nil {
			msg = fmt.Sprintf("Waiting for dataset %q to be built (dataset: %s: %s)",
				target.Name, readyCond.Reason, readyCond.Message)
		}
		return &blocker{
			reason:  osrmv1alpha1.DeployReasonBuildingDataset,
			message: msg,
		}
	}
}

// servableTarget is the dataset the deployment may swap to this pass: the target,
// unless step 1 found a reason it cannot be served yet.
func servableTarget(target *osrmv1alpha1.OSRMDataset, targetBlock *blocker) *osrmv1alpha1.OSRMDataset {
	if targetBlock != nil {
		return nil
	}
	return target
}

// appliedDataset returns the dataset the serving pass applied: the target while the
// swap proceeds, the served dataset otherwise, nil when nothing was applied.
func appliedDataset(outcome serving.ServingOutcome, target *osrmv1alpha1.OSRMDataset) *osrmv1alpha1.OSRMDataset {
	if outcome.Phase == serving.SwapProceeding {
		return target
	}
	return outcome.Served
}

// blockerFor maps the pass onto the blocker DatasetUpToDate reports, or nil when
// the swap is proceeding. A target-side blocker comes first: its reason is also what
// releases a previous SwapFailed suppression, with no reset code, because
// setDatasetUpToDate is the single writer of that state (ADR-0001). A given-up swap
// is SwapFailed: the pass that gives it up gets the cause from the outcome, composes
// the message and warns once; later passes keep the persisted message verbatim,
// since recomputing it would name the successful rollout back as the reason the
// swap was abandoned.
func blockerFor(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome,
	targetBlock *blocker) *blocker {
	if targetBlock != nil {
		return targetBlock
	}
	if outcome.Phase != serving.SwapFailed {
		return nil
	}
	if outcome.FailureDetail != "" {
		return &blocker{
			reason:  osrmv1alpha1.DeployReasonSwapFailed,
			event:   EventSwapReverted,
			message: revertMessage(dep, outcome),
			poll:    true,
		}
	}
	if persisted := serving.PersistedSwapFailure(dep); persisted != nil {
		return &blocker{
			reason:  osrmv1alpha1.DeployReasonSwapFailed,
			message: persisted.Message,
			poll:    true,
		}
	}
	return nil
}

// revertMessage explains a swap the pass just gave up on and how to retry it. The
// serving pass only reverts while something is served, so outcome.Served is set.
func revertMessage(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	targetName := dataset.GetTargetDatasetName(dep)
	return fmt.Sprintf(
		"Swap to dataset %q was given up on (%s); serving dataset %q instead. "+
			"Inspect the serving Deployment's pods for the cause, then fix it and edit "+
			"the spec: any edit retries this dataset with no rebuild. Deleting dataset "+
			"%q also retries it, at the cost of a full recompile.",
		targetName, outcome.FailureDetail, outcome.Served.Name, targetName)
}

// classifySwapState derives DatasetUpToDate: True when the recorded served dataset is the
// target, otherwise the blocker's reason, or RollingOut when nothing blocks the swap
// and the rollout has not completed. It compares recorded names, never resolved
// objects, so a completed swap reads as up to date in the pass that recorded it.
func classifySwapState(targetName, recordedName string, swapBlock *blocker) deployCondition {
	if recordedName == targetName {
		return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate,
			fmt.Sprintf("Serving the target dataset %q", targetName)}
	}
	if swapBlock != nil {
		return deployCondition{metav1.ConditionFalse, swapBlock.reason, swapBlock.message}
	}
	return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut,
		fmt.Sprintf("Rolling out target dataset %q", targetName)}
}

// classifyReady derives Ready. While something is served, Ready reflects only the
// serving side, the Deployment's own counters; target-side state lives on
// DatasetUpToDate. While nothing is served the target is all there is to report:
// its blocker, then the first rollout's progress.
func classifyReady(outcome serving.ServingOutcome, targetBlock *blocker,
	recordedName string) deployCondition {
	if outcome.Served != nil {
		return classifyServingReady(outcome.Deploy, outcome.Served, recordedName)
	}
	return classifyFirstServeReady(outcome.Deploy, targetBlock, recordedName)
}

// firstServeReadyReason is the Ready reason for a blocker while nothing is served:
// the same fact as DatasetUpToDate reports, under the reason names Ready has always
// used for a first deploy.
func firstServeReadyReason(reason osrmv1alpha1.OSRMDeploymentConditionReason) osrmv1alpha1.OSRMDeploymentConditionReason {
	switch reason {
	case osrmv1alpha1.DeployReasonBuildingDataset:
		return osrmv1alpha1.DeployReasonDatasetNotReady
	case osrmv1alpha1.DeployReasonTargetDatasetFailed:
		return osrmv1alpha1.DeployReasonDatasetFailed
	}
	return reason
}

// classifyFirstServeReady is Ready while nothing is served yet. No applied
// Deployment means the target blocked the apply, so its reason is relayed. A timed-out
// first rollout keeps the Deploying reason — there is nothing served to revert to —
// but relays the Deployment's own Progressing reason and message, so a rollout that
// is going nowhere is distinguishable from one still on its way.
func classifyFirstServeReady(deploy *appsv1.Deployment, targetBlock *blocker,
	recordedName string) deployCondition {
	if deploy == nil {
		if targetBlock == nil {
			// The serving pass saw no servable target, but the target-side step
			// found it built: a race the next pass, woken by the dataset watch, settles.
			return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonDatasetNotReady,
				"Waiting for the target dataset to be built"}
		}
		return deployCondition{metav1.ConditionFalse, firstServeReadyReason(targetBlock.reason), targetBlock.message}
	}
	if !serving.RolloutComplete(deploy) {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonDeploying, initialDeployMessage(deploy)}
	}
	return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", recordedName)}
}

func initialDeployMessage(deploy *appsv1.Deployment) string {
	if reason, message := serving.RolloutProgress(deploy); serving.RolloutStalled(deploy) {
		return fmt.Sprintf("The serving Deployment is not progressing (%s: %s)", reason, message)
	}
	return "Waiting for the serving Deployment to become available"
}

// classifyServingReady is Ready while something is served, derived from the applied
// Deployment's own counters: zero available replicas is the only availability-driven
// not-Ready state (reason Unavailable); a partial shortfall keeps Ready=True and
// relays the counters in the message — relayed, never recomputed into a new field.
// The served name is the recorded one, falling back to the resolved dataset when the
// status was never recorded.
func classifyServingReady(deploy *appsv1.Deployment, served *osrmv1alpha1.OSRMDataset,
	recordedName string) deployCondition {
	available := deploy.Status.AvailableReplicas
	if available == 0 {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonUnavailable,
			"No serving replicas are available"}
	}

	servedName := recordedName
	if servedName == "" {
		servedName = served.Name
	}
	desired := serving.DesiredReplicas(deploy)
	if available < desired {
		return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
			fmt.Sprintf("Serving dataset %q with %d/%d desired replicas available",
				servedName, available, desired)}
	}
	return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", servedName)}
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

func (r *OSRMDeploymentReconciler) emitBlockerEvent(dep *osrmv1alpha1.OSRMDeployment,
	swapBlock *blocker) {
	if swapBlock == nil || swapBlock.event == "" {
		return
	}
	r.triggerWarningEvent(dep, swapBlock.event, swapBlock.message)
}

// blockerResult picks the requeue: poll for terminal-until-corrected states no watch
// recovers from, rely on the Owns watches otherwise.
func blockerResult(swapBlock *blocker) ctrl.Result {
	if swapBlock != nil && swapBlock.poll {
		return ctrl.Result{RequeueAfter: terminalRequeueAfter}
	}
	return ctrl.Result{}
}

// collectDatasetGarbage deletes the owned datasets this deployment no longer needs
// (see dataset.SupersededDatasets for the rules). Finished datasets are only released
// once DatasetUpToDate is True: recordServed sets it on a completed rollout, which
// means no pod can still restore from any other dataset. A failure is reported as a
// warning event and returned so the pass backs off and retries.
func (r *OSRMDeploymentReconciler) collectDatasetGarbage(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) error {
	upToDate := meta.IsStatusConditionTrue(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
	deleted, err := r.DatasetHandler.CollectGarbage(ctx, dep, upToDate)

	logger := logf.FromContext(ctx)
	for _, ds := range deleted {
		// An unfinished dataset was still compiling: deleting it cancelled that build.
		if meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished)) {
			logger.Info("Deleted superseded OSRMDataset", "dataset", ds.Name)
		} else {
			logger.Info("Cancelled superseded OSRMDataset build", "dataset", ds.Name)
		}
	}
	if err != nil {
		r.triggerWarningEvent(dep, EventDatasetDeleteFailed, err.Error())
	}
	return err
}

// failTerminal records a terminal-until-corrected failure: Ready=False with the named
// reason plus a warning event. The caller returns terminalRequeueAfter so the state is
// re-checked once the operator's user fixes the cause.
func (r *OSRMDeploymentReconciler) failTerminal(dep *osrmv1alpha1.OSRMDeployment,
	reason osrmv1alpha1.OSRMDeploymentConditionReason, event OSRMDeploymentEvent, msg string) {
	r.setReady(dep, deployCondition{metav1.ConditionFalse, reason, msg})
	r.triggerWarningEvent(dep, event, msg)
}

func (r *OSRMDeploymentReconciler) triggerWarningEvent(dep *osrmv1alpha1.OSRMDeployment,
	event OSRMDeploymentEvent, msg string) {
	triggerWarningEvent(r.Recorder, dep, string(event), msg)
}

// setReady is the single writer of the OSRMDeployment's Ready condition. There is no
// Finished condition and no terminal derivation: a long-lived resource's "terminal"
// states persist only until the spec or the cluster changes.
func (r *OSRMDeploymentReconciler) setReady(dep *osrmv1alpha1.OSRMDeployment, c deployCondition) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionReady),
		Reason:             string(c.reason),
		Message:            c.message,
		Status:             c.status,
		ObservedGeneration: dep.Generation,
	})
}

// setDatasetUpToDate is the single writer of the DatasetUpToDate condition,
// mirroring setReady's chokepoint role (ADR-0001).
func (r *OSRMDeploymentReconciler) setDatasetUpToDate(dep *osrmv1alpha1.OSRMDeployment, c deployCondition) {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Reason:             string(c.reason),
		Message:            c.message,
		Status:             c.status,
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
