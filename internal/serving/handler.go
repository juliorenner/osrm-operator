package serving

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrDeploymentConflict means a Deployment with the serving name already exists but is
// not owned by this OSRMDeployment — the operator won't adopt a resource it doesn't
// control.
var ErrDeploymentConflict = errors.New("deployment exists but is not owned by OSRMDeployment")

// ErrServiceConflict means a Service with the service name already exists but is not
// owned by this OSRMDeployment.
var ErrServiceConflict = errors.New("service exists but is not owned by OSRMDeployment")

type ServingHandler struct {
	k8s *k8sHandler
}

// New builds a ServingHandler over the manager's cached client.
func New(c client.Client) *ServingHandler {
	return &ServingHandler{newK8sHandler(c)}
}

// Reconcile runs the Deployment-side pass for an OSRMDeployment: read the live
// serving Deployment, resolve what it serves, decide the swap toward target, and
// apply the chosen dataset when there is one. target is the dataset the deployment
// may swap to this pass, or nil when there is none; why is the controller's concern,
// and it is the one input serving cannot derive from the CR (the storage
// prerequisite is not a property of the dataset). The Deployment and Service are
// server-side applied toward the built spec on every pass (ADR-0011). Same-named
// resources not owned by the OSRMDeployment are never adopted (ErrDeploymentConflict
// / ErrServiceConflict).
func (h *ServingHandler) Reconcile(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	target *v1alpha1.OSRMDataset) (ServingOutcome, error) {
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live, _, err := h.k8s.getDeployment(ctx, key)
	if err != nil {
		return ServingOutcome{}, fmt.Errorf("retrieving serving deployment: %w", err)
	}
	served, err := h.resolveServed(ctx, dep, live)
	if err != nil {
		return ServingOutcome{}, fmt.Errorf("resolving served dataset: %w", err)
	}

	payload, phase, detail := decideSwap(dep, served, target, live)
	outcome := ServingOutcome{Phase: phase, FailureDetail: detail, Served: served}
	if payload == nil {
		return outcome, nil
	}
	if outcome.Deploy, err = h.apply(ctx, dep, payload, live); err != nil {
		return ServingOutcome{}, err
	}
	return outcome, nil
}

// resolveServed returns the dataset the pods run now, or nil when nothing is served.
// The live pod template's snapshot reference is the primary source; the recorded
// status.served.dataset is the fallback (e.g. after the Deployment was deleted).
// Either way the candidate must be servable (see servableDataset): a payload is never
// built from a dataset that is gone, foreign, or — deleted by hand and recreated under
// the same name — not built yet.
func (h *ServingHandler) resolveServed(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	live *appsv1.Deployment) (*v1alpha1.OSRMDataset, error) {
	ds, err := h.datasetServedByDeployment(ctx, dep, live)
	if err != nil || ds != nil {
		return ds, err
	}
	return h.servableDataset(ctx, dep, dep.Status.Served.Dataset)
}

// datasetServedByDeployment maps the live serving Deployment's pod-template snapshot
// reference to the dataset it restores from, or nil when the Deployment is absent,
// foreign, or references no servable dataset of ours. A VolumeSnapshot is named after
// its dataset, so the reference names the dataset; checking the name back through
// snapshot.GetSnapshotName keeps this reader and the snapshot writer agreeing.
func (h *ServingHandler) datasetServedByDeployment(ctx context.Context,
	dep *v1alpha1.OSRMDeployment, live *appsv1.Deployment) (*v1alpha1.OSRMDataset, error) {
	if live == nil || !metav1.IsControlledBy(live, dep) {
		return nil, nil
	}
	snapshotName, ok := ServedSnapshotName(live)
	if !ok {
		return nil, nil
	}
	ds, err := h.servableDataset(ctx, dep, snapshotName)
	if err != nil || ds == nil || snapshot.GetSnapshotName(ds.Name) != snapshotName {
		return nil, err
	}
	// The pod template repoints to the target at apply time, before any target pod
	// runs; with maxUnavailable 0 the old ReplicaSet keeps serving the previous
	// dataset until the rollout completes. Only a completed rollout makes the
	// template's dataset the served one — until then the recorded one is.
	if ds.Name == dataset.GetTargetDatasetName(dep) && !RolloutComplete(live) {
		return nil, nil
	}
	return ds, nil
}

// servableDataset returns the dataset called name when the serving pods can run
// from it — it exists, is controlled by dep, and its build succeeded, so its
// VolumeSnapshot exists — and nil otherwise.
func (h *ServingHandler) servableDataset(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	name string) (*v1alpha1.OSRMDataset, error) {
	ds, err := h.k8s.getOwnedDataset(ctx, dep, name)
	if err != nil || ds == nil {
		return nil, err
	}
	if phase, _ := dataset.BuildPhaseOf(ds); phase != dataset.BuildSucceeded {
		return nil, nil
	}
	return ds, nil
}

// apply reconciles the serving Deployment and Service toward the spec built from ds
// and returns the applied Deployment — the server's merged view, carrying the live
// rollout counters, so the caller needs no second, possibly stale, read. live is the
// serving Deployment as read at the start of the pass, so the ownership guard judges
// the same object every other step saw.
func (h *ServingHandler) apply(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset, live *appsv1.Deployment) (*appsv1.Deployment, error) {
	// Force ownership only over an object verified as ours: with no object an
	// unforced apply still creates it, and a foreign same-named object that raced in
	// between the read and the apply fails with an apply conflict instead of being
	// silently adopted (ADR-0011).
	if live != nil && !metav1.IsControlledBy(live, dep) {
		return nil, ErrDeploymentConflict
	}
	deploy, err := h.k8s.applyDeployment(ctx, dep, ds, live != nil)
	if err != nil {
		return nil, fmt.Errorf("applying deployment: %w", err)
	}

	svcKey := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	svc, exists, err := h.k8s.getService(ctx, svcKey)
	if err != nil {
		return nil, fmt.Errorf("retrieving service: %w", err)
	}
	if exists && !metav1.IsControlledBy(svc, dep) {
		return nil, ErrServiceConflict
	}
	if err := h.k8s.applyService(ctx, dep, exists); err != nil {
		return nil, fmt.Errorf("applying service: %w", err)
	}

	return deploy, nil
}

// RolloutComplete reports whether the Deployment's rollout has fully converged on its
// current pod template, mirroring the conditions `kubectl rollout status` uses for
// completion. Availability alone is not enough: with maxUnavailable 0, old-ReplicaSet
// pods keep AvailableReplicas >= desired through the whole rollout, so a dataset swap
// would look complete while pods still serve the old dataset. Completion therefore
// also requires every replica to be updated to the current spec (UpdatedReplicas) and
// old/surge pods to be gone (Replicas == desired). This single predicate feeds both
// the serving phase and the release decision that gates snapshot garbage collection —
// one owner, so the two can never diverge on what "rolled out" means. Nil-safe: no
// Deployment means nothing has rolled out.
func RolloutComplete(deploy *appsv1.Deployment) bool {
	if deploy == nil {
		return false
	}
	desired := DesiredReplicas(deploy)
	return deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas >= desired &&
		deploy.Status.Replicas == desired &&
		deploy.Status.AvailableReplicas >= desired
}

// RolloutStalled reports whether the Deployment's *current* rollout has been given
// up on by the Deployment controller. Reading the ProgressDeadlineExceeded condition
// alone is not enough, because the condition belongs to the Deployment rather than to
// a rollout: upstream latches it (DeploymentTimedOut short-circuits on its own reason)
// and only clears it once replica counters move upward, which a pod-template repoint
// momentarily prevents — the new ReplicaSet reports zero replicas until its first pod
// object exists. A timeout from an earlier, unrelated event therefore survives into
// the next swap, and the very status write that latches it is what wakes this
// controller's Deployment watch. Two further clauses scope the verdict: the Deployment
// must have observed the current template, and at least one pod object must exist for
// it — once one does, upstream has re-evaluated and cleared any stale timeout, so a
// timeout still standing belongs to this rollout. Available replicas are deliberately
// not consulted: a stalled rollout still has the previous ReplicaSet's replicas
// available, which is precisely why the deployment stays Ready. Nil-safe: the
// serving Deployment is absent until the first apply.
func RolloutStalled(deploy *appsv1.Deployment) bool {
	if deploy == nil {
		return false
	}
	if deploy.Status.ObservedGeneration < deploy.Generation || deploy.Status.UpdatedReplicas == 0 {
		return false
	}
	cond := progressingCondition(deploy)
	return cond != nil &&
		cond.Status == corev1.ConditionFalse &&
		cond.Reason == progressDeadlineExceededReason
}

// progressingCondition returns the Deployment's Progressing condition, or nil. One
// owner for the lookup, so the stall predicate and the message explaining it can never
// end up matching different conditions.
func progressingCondition(deploy *appsv1.Deployment) *appsv1.DeploymentCondition {
	for i := range deploy.Status.Conditions {
		if deploy.Status.Conditions[i].Type == appsv1.DeploymentProgressing {
			return &deploy.Status.Conditions[i]
		}
	}
	return nil
}

// RolloutProgress returns the Deployment's own Progressing reason and message, so a
// caller can relay why a rollout is not advancing instead of inventing a cause. Both
// are empty when the Deployment or the condition is absent. The Deployment controller
// only ever reports a timeout notice here (e.g. `ReplicaSet "x" has timed out
// progressing.`), never a root cause — the pod events carry that.
func RolloutProgress(deploy *appsv1.Deployment) (reason, message string) {
	if deploy == nil {
		return "", ""
	}
	if cond := progressingCondition(deploy); cond != nil {
		return cond.Reason, cond.Message
	}
	return "", ""
}

// DesiredReplicas returns the Deployment's desired replica count, defaulting a nil
// spec.replicas exactly as the API server would. Single owner of that default so
// rollout completion and availability messages can never disagree on "desired".
func DesiredReplicas(deploy *appsv1.Deployment) int32 {
	return ptr.Deref(deploy.Spec.Replicas, defaultReplicas)
}
