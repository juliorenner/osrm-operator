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
	"strconv"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/metrics"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/upgrade"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OSRMDeploymentReconciler reconciles a OSRMDeployment object
type OSRMDeploymentReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for the CR read at the top of every
	// pass. See Reconcile for why the cache cannot be trusted there.
	APIReader      client.Reader
	DatasetHandler *dataset.DatasetHandler
	ServingHandler *serving.ServingHandler
	UpgradeHandler *upgrade.UpgradeHandler
	Recorder       events.EventRecorder
	Metrics        *metrics.Observer
	// Clock stamps when a swap moved the serving pods off a dataset.
	Clock clock.PassiveClock
}

type OSRMDeploymentEvent string

const (
	EventDatasetConflict           OSRMDeploymentEvent = "DatasetConflict"
	EventDatasetFailed             OSRMDeploymentEvent = "DatasetFailed"
	EventDeploymentConflict        OSRMDeploymentEvent = "DeploymentConflict"
	EventServiceConflict           OSRMDeploymentEvent = "ServiceConflict"
	EventAutoscalerConflict        OSRMDeploymentEvent = "AutoscalerConflict"
	EventDisruptionBudgetConflict  OSRMDeploymentEvent = "DisruptionBudgetConflict"
	EventStorageClassNotFound      OSRMDeploymentEvent = "StorageClassNotFound"
	EventStorageClassMisconfigured OSRMDeploymentEvent = "StorageClassMisconfigured"

	// EventDatasetDeleteFailed reports a failed garbage-collection delete of a
	// superseded dataset; the reconcile backs off with an error and retries.
	EventDatasetDeleteFailed OSRMDeploymentEvent = "DatasetDeleteFailed"

	// EventUpstreamCheckFailed reports a failed upstream check: on the pass that
	// checked while serving, and on every poll while nothing is served yet.
	EventUpstreamCheckFailed OSRMDeploymentEvent = "UpstreamCheckFailed"

	// EventInvalidUpgradeSchedule reports a schedule with no next slot, once, on the
	// pass that first sees it.
	EventInvalidUpgradeSchedule OSRMDeploymentEvent = "InvalidUpgradeSchedule"

	// EventSwapReverted reports each failed attempt of a swap, once: on the pass
	// that reverts it, or that finds it reverted when that pass's record was lost. A
	// held failed swap is not re-announced on every poll.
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
// served/target/history keep-set once the serving rollout is observed complete; each delete
// cascades the dataset's compile Job and VolumeSnapshot via owner references
// (ADR-0009). The autoscaler and the disruption budget below are the only other
// kinds the controller deletes, each when its spec field goes away. See ADR-0006.
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=osrm.juliorenner,resources=osrmdatasets/status,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;patch
// horizontalpodautoscalers: one per OSRMDeployment while spec.serving.autoscaling is
// set, server-side applied (patch) and deleted when the field is removed. list;watch
// are required twice over: the handler reads the autoscaler by name through the
// manager's cached client, so a Get starts an informer for the kind, and the Owns
// watch on it needs the same two verbs. See ADR-0006.
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;patch;delete
// poddisruptionbudgets: one per OSRMDeployment while spec.serving.disruptionBudget is
// set, server-side applied (patch) and deleted when the field is removed. list;watch
// are required twice over: the handler reads through the manager's cached client, so a
// Get starts an informer for the kind, and the Owns watch on it needs the same two
// verbs. See ADR-0006.
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives an OSRMDeployment toward serving its target dataset while never
// interrupting what it already serves. Each step calls one handler and maps what
// comes back onto the two conditions: Ready ("the serving state matches the spec")
// and DatasetUpToDate (the swap state), each written through a single chokepoint
// (ADR-0001). Unlike the one-shot OSRMDataset there is no terminal short-circuit:
// the OSRMDeployment is long-lived and keeps reconciling for as long as it exists.
func (r *OSRMDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, retErr error) {
	logger := logf.FromContext(ctx)

	logger.V(1).Info("Reconciling OSRMDeployment")

	// Read with the API reader, not the cache: the cache can still show the old status
	// right after a pass wrote SwapFailed. A stale read would retry the same failed
	// swap, and its status patch would silently overwrite the verdict it never saw.
	dep := &osrmv1alpha1.OSRMDeployment{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, dep); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("OSRMDeployment resource not found, ignoring since object must be deleted")
			r.Metrics.ForgetDeployment(req.NamespacedName)
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Failed to get OSRMDeployment", "resource", req.NamespacedName)
		return ctrl.Result{}, err
	}

	before := dep.DeepCopy()
	statusBase := client.MergeFrom(before)
	defer func() {
		if err := r.Status().Patch(ctx, dep, statusBase); err != nil {
			logger.Error(err, "Failed to patch OSRMDeployment status")
			if retErr == nil {
				retErr = err
			}
			return
		}
		r.Metrics.ObserveDeployment(before, dep)
	}()

	// Step 1 — the tracked date: the pin, or the date the schedule follows, with an
	// upstream check when one is due. The handler reads the previous pass's
	// observedGeneration to spot an engine bump, so it is recorded after this step.
	tracked, err := r.UpgradeHandler.Reconcile(ctx, dep)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("resolving the tracked source date: %w", err)
	}
	if event, message := upstreamWarningFor(dep, tracked); event != "" {
		r.triggerWarningEvent(dep, event, message)
	}
	if tracked.Phase == upgrade.UpgradeUnresolved {
		r.setReady(dep, deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed,
			upgrade.FailureMessage(dep, tracked)})
		r.recordTracking(dep, tracked)
		dep.Status.ObservedGeneration = dep.Generation
		return ctrl.Result{RequeueAfter: tracked.WakeAfter}, nil
	}
	r.recordTracking(dep, tracked)
	dep.Status.ObservedGeneration = dep.Generation

	// Step 2 — the target dataset: storage prerequisite, get-or-create under the
	// deterministic name, build phase. A target that is not ready never interrupts
	// what is served; its phase only decides what the conditions say.
	target, err := r.DatasetHandler.Reconcile(ctx, dep)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("syncing the target dataset: %w", err)
	}

	// Step 3 — the serving side: what is served, the swap toward the target when it
	// is ready, the apply. A conflict means ownership of the serving resources is
	// unclear, so the pass records it, deletes nothing, and polls.
	outcome, err := r.ServingHandler.Reconcile(ctx, dep, target.Servable())
	if err != nil {
		r.recordAppliedDatasetSwap(dep, outcome)
	}
	switch {
	case errors.Is(err, serving.ErrDeploymentConflict):
		r.failBlocked(dep, osrmv1alpha1.DeployReasonDeploymentConflict, EventDeploymentConflict, err.Error())
		return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
	case errors.Is(err, serving.ErrServiceConflict):
		r.failBlocked(dep, osrmv1alpha1.DeployReasonServiceConflict, EventServiceConflict, err.Error())
		return ctrl.Result{RequeueAfter: blockedPollInterval}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("syncing serving resources: %w", err)
	}

	// Step 4 — status. The served triple flips only on a completed rollout, and
	// DatasetUpToDate compares recorded names, so a completed swap reads as up to
	// date in the same pass. The scale status is written on every pass that applied
	// the Deployment, rollout complete or not, because the subresource is part of the
	// API rather than a feature of a finished rollout.
	if outcome.Deploy != nil {
		r.recordScale(dep, outcome.Deploy)
	}
	if serving.RolloutComplete(outcome.Deploy) {
		r.recordServed(dep, outcome.Applied)
	}
	r.recordDatasetSwap(dep, outcome.DatasetSwap)
	r.setDatasetUpToDate(dep, classifyDatasetUpToDate(dep, target, outcome))
	r.setReady(dep, classifyReady(dep, target, outcome))
	if event, message := warningFor(dep, target, outcome); event != "" {
		r.triggerWarningEvent(dep, event, message)
	}

	// Step 5 — garbage-collect superseded datasets, then requeue for the earliest of
	// the terminal poll and the next scheduled check.
	if err := r.collectDatasetGarbage(ctx, dep, outcome); err != nil {
		return ctrl.Result{}, fmt.Errorf("collecting superseded datasets: %w", err)
	}
	return requeueFor(target, outcome, tracked.WakeAfter), nil
}

// deployCondition is what the condition classifiers return; setReady and
// setDatasetUpToDate, the single writers, take one.
type deployCondition struct {
	status  metav1.ConditionStatus
	reason  osrmv1alpha1.OSRMDeploymentConditionReason
	message string
}

// classifyDatasetUpToDate is the value for DatasetUpToDate. It compares dataset
// names, not live objects, so a swap that finished this pass already reads as up
// to date.
func classifyDatasetUpToDate(dep *osrmv1alpha1.OSRMDeployment, target dataset.TargetOutcome,
	outcome serving.ServingOutcome) deployCondition {
	targetName := dataset.GetTargetDatasetName(dep)
	switch {
	case serving.ScaledToZero(outcome.Deploy) && outcome.Applied.Name == targetName:
		return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate,
			fmt.Sprintf("Target dataset %q is in the pod template and serves once spec.serving.replicas is above 0",
				targetName)}
	case dep.Status.Served.Dataset == targetName:
		return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate,
			fmt.Sprintf("Serving the target dataset %q", targetName)}
	case target.Phase != dataset.TargetReady:
		return deployCondition{metav1.ConditionFalse, upToDateReason(target.Phase), targetMessage(dep, target)}
	case outcome.Phase == serving.SwapFailed:
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed, swapGivenUpMessage(dep, outcome)}
	case outcome.Phase == serving.SwapRetryPending:
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapRetryPending,
			retryPendingMessage(dep, outcome)}
	case outcome.Phase == serving.SwapRetrying:
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut,
			withReplicaFailure(retryingMessage(dep, outcome), outcome.Deploy)}
	}
	return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut,
		withReplicaFailure(fmt.Sprintf("Rolling out target dataset %q", targetName), outcome.Deploy)}
}

// withReplicaFailure appends why the serving Deployment cannot create or remove pods,
// when it says. A rollout or scale-up the cluster refuses pods to otherwise waits with
// no cause on the OSRMDeployment.
func withReplicaFailure(message string, deploy *appsv1.Deployment) string {
	if detail := serving.ReplicaFailure(deploy); detail != "" {
		return fmt.Sprintf("%s; the serving Deployment reports a replica failure (%s)", message, detail)
	}
	return message
}

// classifyReady is the value for Ready. Once something is served, only the serving
// Deployment's own counts matter; dataset currency is DatasetUpToDate's job. Before
// anything is served, Ready explains why not. A Deployment applied at 0 replicas
// reads True ScaledToZero: it is what the spec asks for.
//
// A contended autoscaler or disruption budget comes first, ahead of the serving
// verdict: the operator cannot own an object it is responsible for, which is the same
// class of failure as the Deployment and Service conflicts and the same remedy —
// remove or rename the foreign object. It is reported here rather than relied on to
// pass, because nothing in the cluster resolves it. The autoscaler leads when both
// stand at once, because a foreign autoscaler also drives the replica count the
// operator is responsible for, while a foreign budget only misstates the eviction
// floor.
func classifyReady(dep *osrmv1alpha1.OSRMDeployment, target dataset.TargetOutcome,
	outcome serving.ServingOutcome) deployCondition {
	if outcome.AutoscalerConflict {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonAutoscalerConflict,
			autoscalerConflictMessage(dep)}
	}
	if outcome.DisruptionBudgetConflict {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonDisruptionBudgetConflict,
			disruptionBudgetConflictMessage(dep)}
	}
	if serving.ScaledToZero(outcome.Deploy) {
		return scaledToZeroReady(outcome.Applied.Name)
	}
	recorded := dep.Status.Served.Dataset
	if outcome.Served != nil {
		return classifyServingReady(outcome.Deploy, outcome.Served, recorded)
	}
	if outcome.Deploy == nil {
		return deployCondition{metav1.ConditionFalse, firstServeReason(target.Phase), targetMessage(dep, target)}
	}
	if !serving.RolloutComplete(outcome.Deploy) {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonDeploying, initialDeployMessage(outcome.Deploy)}
	}
	return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", recorded)}
}

// scaledToZeroReady is Ready once the serving Deployment was applied at 0, as the
// spec asks. It is reported at once: pods still in their shutdown are not waited
// for.
func scaledToZeroReady(appliedName string) deployCondition {
	return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonScaledToZero,
		fmt.Sprintf("Scaled to zero by request: serving pods are stopped or stopping; "+
			"dataset %q serves when spec.serving.replicas is above 0", appliedName)}
}

// upToDateReason is the DatasetUpToDate reason for a target that is not ready.
func upToDateReason(phase dataset.TargetPhase) osrmv1alpha1.OSRMDeploymentConditionReason {
	switch phase {
	case dataset.TargetStorageClassNotFound:
		return osrmv1alpha1.DeployReasonStorageClassNotFound
	case dataset.TargetStorageClassMisconfigured:
		return osrmv1alpha1.DeployReasonStorageClassMisconfigured
	case dataset.TargetConflict:
		return osrmv1alpha1.DeployReasonDatasetConflict
	case dataset.TargetFailed:
		return osrmv1alpha1.DeployReasonTargetDatasetFailed
	}
	return osrmv1alpha1.DeployReasonBuildingDataset
}

// firstServeReason is the Ready reason for the same fact while nothing is served:
// the names a first deploy has always reported.
func firstServeReason(phase dataset.TargetPhase) osrmv1alpha1.OSRMDeploymentConditionReason {
	switch phase {
	case dataset.TargetBuilding:
		return osrmv1alpha1.DeployReasonDatasetNotReady
	case dataset.TargetFailed:
		return osrmv1alpha1.DeployReasonDatasetFailed
	}
	return upToDateReason(phase)
}

// targetMessage explains why the target is not ready. Build messages relay the
// dataset's own reason and message, so the deployment stays diagnosable without
// inspecting the dataset.
func targetMessage(dep *osrmv1alpha1.OSRMDeployment, target dataset.TargetOutcome) string {
	name := dataset.GetTargetDatasetName(dep)
	switch target.Phase {
	case dataset.TargetStorageClassNotFound:
		return fmt.Sprintf("StorageClass %q not found", dep.Spec.Storage.StorageClassName)
	case dataset.TargetStorageClassMisconfigured:
		// Snapshot-per-pod restores the dataset volume where each pod lands, so the
		// class must delay binding until the pod is scheduled; Immediate binding can
		// provision the restored disk in a zone the pod can never reach.
		return fmt.Sprintf(
			"StorageClass %q must set volumeBindingMode: WaitForFirstConsumer for per-pod snapshot restores",
			dep.Spec.Storage.StorageClassName)
	case dataset.TargetConflict:
		return notOwnedMessage("Dataset", name)
	case dataset.TargetFailed:
		return failedTargetMessage(name, target.ReadyCondition)
	}
	if target.ReadyCondition != nil {
		return fmt.Sprintf("Waiting for dataset %q to be built (dataset: %s: %s)",
			name, target.ReadyCondition.Reason, target.ReadyCondition.Message)
	}
	return fmt.Sprintf("Waiting for dataset %q to be built", name)
}

// failedTargetMessage relays a terminal build failure. The relayed OOM message names
// the dataset's own field (spec.job.resources.limits.memory), which does not exist
// on the OSRMDeployment, so the field this CR's audience can edit is appended.
func failedTargetMessage(name string, ready *metav1.Condition) string {
	if ready == nil {
		return fmt.Sprintf("Dataset %q failed terminally", name)
	}
	msg := fmt.Sprintf("Dataset %q failed terminally: %s: %s", name, ready.Reason, ready.Message)
	if ready.Reason == string(osrmv1alpha1.ReasonCompileOOMKilled) {
		msg += " (spec.dataset.job.resources.limits.memory on the OSRMDeployment)"
	}
	return msg
}

// failedAttemptMessage is the message for a failed attempt of a swap: a retry
// pending, or the swap given up on.
func failedAttemptMessage(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	if outcome.Phase == serving.SwapRetryPending {
		return retryPendingMessage(dep, outcome)
	}
	return swapGivenUpMessage(dep, outcome)
}

// swapGivenUpMessage explains why the swap was given up on, and how to move on. The
// pass that gives it up builds the message; later passes reuse the saved message as
// is, since recomputing it would describe the successful revert as the reason for the
// failure. When another reason showed in between, that message is gone, so the swap
// is reported as given up on in an earlier pass.
func swapGivenUpMessage(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	if persisted := serving.PersistedSwapFailure(dep); persisted != nil && !outcome.FailedAttempt {
		return persisted.Message
	}
	verdict := "was given up on " + failureWhen(outcome)
	if attempts := outcome.DatasetSwap.Attempts; attempts > 1 {
		verdict = fmt.Sprintf("was given up on after %d attempts %s", attempts, failureWhen(outcome))
	}
	targetName := dataset.GetTargetDatasetName(dep)
	return failedSwapSentence(dep, outcome, verdict) + " " + swapRetryAdvice(targetName)
}

// retryPendingMessage explains a failed swap that will be retried, and when. The
// plan is restated on every pass, because an interval edit or a scale to zero
// changes it.
func retryPendingMessage(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	return failedSwapSentence(dep, outcome, "failed "+failureWhen(outcome)) + " " + nextRetryText(dep, outcome)
}

// failedSwapSentence is the sentence every failed-swap message opens with. The
// serving pass only fails a swap while something is served, so outcome.Served is set.
func failedSwapSentence(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome, verdict string) string {
	return fmt.Sprintf("Swap to dataset %q %s; serving dataset %q instead.",
		dataset.GetTargetDatasetName(dep), verdict, outcome.Served.Name)
}

// failureWhen is the cause of the attempt that failed this pass, or, once the live
// Deployment no longer says, that it failed earlier.
func failureWhen(outcome serving.ServingOutcome) string {
	if outcome.FailureDetail != "" {
		return fmt.Sprintf("(%s)", outcome.FailureDetail)
	}
	return "in an earlier pass"
}

func swapRetryAdvice(targetName string) string {
	return fmt.Sprintf("Inspect the serving Deployment's pods for the cause. The dataset is not "+
		"tried again while it stays the target: raise spec.swapRetry.limit to retry it with no "+
		"rebuild, delete dataset %q to rebuild and retry it while pods are running (at zero the "+
		"rebuilt dataset starts every pod, with nothing to fall back to), or change spec.dataset "+
		"so it names another dataset.", targetName)
}

// nextRetryText says when the next retry starts: at its time, or, once due, as soon
// as the pods serve the served dataset again.
func nextRetryText(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	if outcome.RetryAfter == 0 {
		return fmt.Sprintf("Retry %s is due and starts once every serving pod runs dataset %q and is available.",
			retryNumber(dep, outcome.DatasetSwap), outcome.Served.Name)
	}
	return fmt.Sprintf("Retry %s at %s.", retryNumber(dep, outcome.DatasetSwap),
		outcome.DatasetSwap.NextRetryTime.UTC().Format(time.RFC3339))
}

// retryingMessage names the retry whose rollout is under way.
func retryingMessage(dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) string {
	return fmt.Sprintf("Retrying the swap to dataset %q (retry %s)", dataset.GetTargetDatasetName(dep),
		retryNumber(dep, outcome.DatasetSwap))
}

// retryNumber is "n of limit": the n-th retry follows the n-th failed attempt, so n
// is the attempts count. A retry under way finishes after the limit is lowered below
// n; then it is "n" alone.
func retryNumber(dep *osrmv1alpha1.OSRMDeployment, swap osrmv1alpha1.DatasetSwapStatus) string {
	limit := dep.Spec.SwapRetry.LimitOrDefault()
	if swap.Attempts > limit {
		return strconv.Itoa(int(swap.Attempts))
	}
	return fmt.Sprintf("%d of %d", swap.Attempts, limit)
}

func initialDeployMessage(deploy *appsv1.Deployment) string {
	if !serving.RolloutStalled(deploy) {
		return withReplicaFailure("Waiting for the serving Deployment to become available", deploy)
	}
	reason, message := serving.RolloutProgress(deploy)
	return fmt.Sprintf("The serving Deployment is not progressing (%s: %s)", reason, message)
}

// classifyServingReady is the value for Ready while something is served. Only zero available
// replicas counts as not ready; a partial shortfall still reports Ready=True with the
// replica counts in the message. The served name falls back to the resolved dataset
// only when status was never recorded.
func classifyServingReady(deploy *appsv1.Deployment, served *osrmv1alpha1.OSRMDataset,
	recorded string) deployCondition {
	available, desired := serving.Availability(deploy)
	if available == 0 {
		return deployCondition{metav1.ConditionFalse, osrmv1alpha1.DeployReasonUnavailable,
			withReplicaFailure("No serving replicas are available", deploy)}
	}

	servedName := recorded
	if servedName == "" {
		servedName = served.Name
	}
	if available < desired {
		return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
			withReplicaFailure(fmt.Sprintf("Serving dataset %q with %d/%d desired replicas available",
				servedName, available, desired), deploy)}
	}
	return deployCondition{metav1.ConditionTrue, osrmv1alpha1.DeployReasonReady,
		fmt.Sprintf("Serving dataset %q", servedName)}
}

// recordServed flips the served* status fields (plus the service name) to the dataset
// a completed rollout serves — its single writer, and only called on completion, so
// they never mix the new dataset's name with the old dataset's metadata while a
// retargeted dataset is still building or rolling out. The dataset a swap moved off
// goes into the history first, while status still names it.
func (r *OSRMDeploymentReconciler) recordServed(dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) {
	dep.Status.History = dataset.HistoryAfterServing(dep.Status.History, dep.Status.Served, ds.Name,
		metav1.NewTime(r.Clock.Now()))
	dep.Status.Served.Dataset = ds.Name
	dep.Status.Served.SourceDate = ds.Spec.SourceDate
	dep.Status.Served.BackendVersion = ds.Spec.BackendVersion
	dep.Status.Served.Algorithm = ds.Spec.AlgorithmOrDefault()
	dep.Status.ServiceName = serving.GetServiceName(dep)
}

// recordDatasetSwap writes status.datasetSwap — its single writer. The record can
// outlive a failed-swap reason: a missing prerequisite shows its own reason while the
// failed swap is still recorded (serving decides when it ends).
func (r *OSRMDeploymentReconciler) recordDatasetSwap(dep *osrmv1alpha1.OSRMDeployment,
	swap osrmv1alpha1.DatasetSwapStatus) {
	dep.Status.DatasetSwap = swap
}

// recordAppliedDatasetSwap records the failed swap of a pass that errored, or hit a
// conflict, after its Deployment apply went out (outcome.Deploy is set only then). That apply may have
// reverted a failed attempt or started a retry; unrecorded, the next pass would
// read a plan the cluster no longer matches.
func (r *OSRMDeploymentReconciler) recordAppliedDatasetSwap(dep *osrmv1alpha1.OSRMDeployment,
	outcome serving.ServingOutcome) {
	if outcome.Deploy == nil {
		return
	}
	r.recordDatasetSwap(dep, outcome.DatasetSwap)
	if outcome.FailedAttempt {
		r.triggerWarningEvent(dep, EventSwapReverted, failedAttemptMessage(dep, outcome))
	}
}

// recordScale writes the status half of the scale subresource — its single writer.
// Replicas is the serving Deployment's own count, the pods that exist, not the count
// the spec asks for: an autoscaler dividing a metric by it would otherwise divide by a
// number no pod backs yet. Selector must match the labels the serving pods carry, or
// the autoscaler finds no metrics at all.
func (r *OSRMDeploymentReconciler) recordScale(dep *osrmv1alpha1.OSRMDeployment,
	deploy *appsv1.Deployment) {
	dep.Status.Replicas = deploy.Status.Replicas
	dep.Status.Selector = osrmv1alpha1.DeploymentSelector(dep.Name)
}

// notOwnedMessage reports an object found under a name this OSRMDeployment generates
// but does not control. One wording for every kind: the operator adopts none of them,
// and the remedy is the same — remove or rename the foreign object.
func notOwnedMessage(kind, name string) string {
	return fmt.Sprintf("%s %q exists but is not owned by this OSRMDeployment", kind, name)
}

// autoscalerConflictMessage names the autoscaler the operator could not own.
func autoscalerConflictMessage(dep *osrmv1alpha1.OSRMDeployment) string {
	return notOwnedMessage("Autoscaler", serving.GetAutoscalerName(dep))
}

// disruptionBudgetConflictMessage is the same, for the budget.
func disruptionBudgetConflictMessage(dep *osrmv1alpha1.OSRMDeployment) string {
	return notOwnedMessage("Disruption budget", serving.GetDisruptionBudgetName(dep))
}

// warningFor is the warning event of this pass and its message, or "" when there is
// none: an object the operator cannot own, a target the user must fix, or a failed
// attempt of a swap counted this pass, whether a retry follows or not. A target that
// is not ready always blocks the swap, so the last two never happen together. The
// conflicts lead, in classifyReady's order, so the event names the same failure the
// Ready condition does.
func warningFor(dep *osrmv1alpha1.OSRMDeployment, target dataset.TargetOutcome,
	outcome serving.ServingOutcome) (OSRMDeploymentEvent, string) {
	if outcome.AutoscalerConflict {
		return EventAutoscalerConflict, autoscalerConflictMessage(dep)
	}
	if outcome.DisruptionBudgetConflict {
		return EventDisruptionBudgetConflict, disruptionBudgetConflictMessage(dep)
	}
	if event := targetEvent(target.Phase); event != "" {
		return event, targetMessage(dep, target)
	}
	if outcome.FailedAttempt {
		return EventSwapReverted, failedAttemptMessage(dep, outcome)
	}
	return "", ""
}

// targetEvent is the warning event for a target phase the user must act on, or ""
// for the phases that resolve on their own.
func targetEvent(phase dataset.TargetPhase) OSRMDeploymentEvent {
	switch phase {
	case dataset.TargetStorageClassNotFound:
		return EventStorageClassNotFound
	case dataset.TargetStorageClassMisconfigured:
		return EventStorageClassMisconfigured
	case dataset.TargetConflict:
		return EventDatasetConflict
	case dataset.TargetFailed:
		return EventDatasetFailed
	}
	return ""
}

// requeueFor polls for the states no watch recovers from — a storage prerequisite, a
// conflict, a failed build, a swap given up on — and relies on the Owns watches for
// build and rollout progress otherwise. A pending retry needs no poll: RetryAfter
// wakes the pass when it is due, and once due the rollout onto the served dataset
// that it waits for, or the scale-up, is a watched change.
func requeueFor(target dataset.TargetOutcome, outcome serving.ServingOutcome, wake time.Duration) ctrl.Result {
	return ctrl.Result{RequeueAfter: earliest(blockerPoll(target, outcome), wake, outcome.RetryAfter)}
}

// blockerPoll is the terminal poll for the states no watch recovers from, or zero.
// A contended autoscaler or disruption budget is one of them: the Owns watches only
// deliver events for objects this OSRMDeployment owns, and the object holding the
// generated name is by definition not one, so nothing wakes a pass when the user
// removes or renames it. Only this poll re-checks.
func blockerPoll(target dataset.TargetOutcome, outcome serving.ServingOutcome) time.Duration {
	if outcome.AutoscalerConflict || outcome.DisruptionBudgetConflict {
		return blockedPollInterval
	}
	switch target.Phase {
	case dataset.TargetBuilding:
		return 0
	case dataset.TargetReady:
		if outcome.Phase == serving.SwapFailed {
			return blockedPollInterval
		}
		return 0
	}
	return blockedPollInterval
}

// recordTracking writes what step 1 decided: the bookkeeping the dataset step reads
// the tracked date from, and the condition.
func (r *OSRMDeploymentReconciler) recordTracking(dep *osrmv1alpha1.OSRMDeployment, tracked upgrade.UpgradeOutcome) {
	dep.Status.Upgrade = tracked.Upgrade
	r.setUpstreamTracking(dep, tracked)
}

// upstreamWarningFor is the warning for a tracking failure. A failed check warns on
// the pass that checked, whether or not a known date keeps serving; an invalid
// schedule warns once, when it first appears.
func upstreamWarningFor(dep *osrmv1alpha1.OSRMDeployment, tracked upgrade.UpgradeOutcome) (OSRMDeploymentEvent, string) {
	switch tracked.Phase {
	case upgrade.UpgradeCheckFailed, upgrade.UpgradeUnresolved:
		if tracked.FailureDetail != "" {
			return EventUpstreamCheckFailed, tracked.FailureDetail
		}
	case upgrade.UpgradeInvalidSchedule:
		if cond := upgrade.PersistedTracking(dep); cond == nil || cond.Reason != string(osrmv1alpha1.DeployReasonInvalidSchedule) {
			return EventInvalidUpgradeSchedule, tracked.FailureDetail
		}
	}
	return "", ""
}

// setUpstreamTracking is the only writer of the UpstreamTracking condition. It
// removes the condition when there is no schedule to report on.
func (r *OSRMDeploymentReconciler) setUpstreamTracking(dep *osrmv1alpha1.OSRMDeployment, tracked upgrade.UpgradeOutcome) {
	if dep.Spec.Upgrade == nil {
		meta.RemoveStatusCondition(&dep.Status.Conditions, string(osrmv1alpha1.DeployConditionUpstreamTracking))
		return
	}
	status, reason, message := upgrade.Condition(dep, tracked)
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:               string(osrmv1alpha1.DeployConditionUpstreamTracking),
		Reason:             string(reason),
		Message:            message,
		Status:             status,
		ObservedGeneration: dep.Generation,
	})
}

// collectDatasetGarbage deletes the owned datasets this deployment no longer needs
// (see dataset.SupersededDatasets) and records the history it kept. Built datasets
// go only once serving.OtherDatasetsUnused: a target served by name alone is not
// enough, because a swap given up on mid-rollout can leave pods on the abandoned
// target. Until then superseded datasets stay, with no upper bound; the check can
// only delay a delete. A failure is reported as a warning event and returned so the
// pass backs off and retries.
func (r *OSRMDeploymentReconciler) collectDatasetGarbage(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, outcome serving.ServingOutcome) error {
	datasetUpToDate := meta.IsStatusConditionTrue(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
	garbage, err := r.DatasetHandler.CollectGarbage(ctx, dep, outcome.Applied,
		serving.OtherDatasetsUnused(outcome.Deploy, datasetUpToDate))
	dep.Status.History = garbage.History

	logger := logf.FromContext(ctx)
	for _, ds := range garbage.Deleted {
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

// failBlocked records a terminal-until-corrected failure: Ready=False with the named
// reason plus a warning event. The caller returns blockedPollInterval so the state is
// re-checked once the operator's user fixes the cause.
func (r *OSRMDeploymentReconciler) failBlocked(dep *osrmv1alpha1.OSRMDeployment,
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

// One deployment's upstream check can hold a worker for the whole check budget
// (upgrade.checkBudget); four workers keep the others moving.
const deploymentWorkers = 4

// SetupWithManager sets up the controller with the Manager.
func (r *OSRMDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&osrmv1alpha1.OSRMDeployment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&osrmv1alpha1.OSRMDataset{}).
		// The autoscaler and the disruption budget are owned, so their deletion has to
		// wake a pass: a pinned deployment that is already serving requeues after
		// nothing — the upgrade step returns no wake for a pinned date, and the
		// blocker poll is zero while the target is ready — so there is no later pass
		// to repair them with, and a deleted budget would leave the serving pods
		// unprotected for good.
		//
		// The cost is that both kinds have controllers writing their status — the
		// autoscaler's metrics, the budget's healthy-pod counts — and every such
		// write wakes a pass this watch has no way to filter out. That is accepted
		// rather than overlooked: a woken pass reads the CR, applies the same
		// payloads, and writes nothing, because an apply that changes no field bumps
		// no generation (ADR-0011) and the status patch is a no-op, so the extra
		// passes cost API calls and never feed themselves.
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		WithOptions(runtimecontroller.Options{MaxConcurrentReconciles: deploymentWorkers}).
		Named("osrmdeployment").
		Complete(r)
}
