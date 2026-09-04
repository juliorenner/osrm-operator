package serving

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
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

// New builds a ServingHandler. c is the manager's cached client for reconcile
// reads/writes; uncached is the manager's APIReader for the release decision that
// gates snapshot garbage collection (see GetServingDeploymentUncached).
func New(c client.Client, uncached client.Reader) *ServingHandler {
	return &ServingHandler{newK8sHandler(c, uncached)}
}

// GetServingDeployment fetches the OSRMDeployment's serving Deployment through the
// cached client — the reconcile-path read that feeds served-dataset resolution
// (matching the live pod template's snapshot reference against the owned datasets).
// found is false when the Deployment does not exist. The snapshot-GC release
// decision must use GetServingDeploymentUncached instead: the informer cache can
// lag mid-swap.
func (h *ServingHandler) GetServingDeployment(ctx context.Context,
	osrmDeployment *v1alpha1.OSRMDeployment) (deploy *appsv1.Deployment, found bool, err error) {
	key := client.ObjectKey{Name: GetServingName(osrmDeployment), Namespace: osrmDeployment.Namespace}
	return h.k8s.getDeployment(ctx, key)
}

// GetServingDeploymentUncached fetches the OSRMDeployment's serving Deployment
// straight from the API server, bypassing the informer cache: a stale cached
// Deployment can report a previous rollout complete (and reference the previous
// snapshot) while the cluster is mid-swap, so snapshot garbage collection must never
// decide from the cache. found is false when the Deployment does not exist.
func (h *ServingHandler) GetServingDeploymentUncached(ctx context.Context,
	osrmDeployment *v1alpha1.OSRMDeployment) (deploy *appsv1.Deployment, found bool, err error) {
	key := client.ObjectKey{Name: GetServingName(osrmDeployment), Namespace: osrmDeployment.Namespace}
	return h.k8s.getDeploymentUncached(ctx, key)
}

// Reconcile ensures the serving Deployment and Service exist and match the desired
// state derived from the OSRMDeployment and the dataset to serve, and returns the
// applied Deployment — the server's merged view, carrying the live status counters —
// so the controller derives rollout and availability state (RolloutComplete, available
// replicas) without a second, possibly stale, read. currentDeploy/deployFound are the
// caller's pre-fetched view of the serving Deployment (GetServingDeployment), so a
// pass reads it once and the ownership guard judges the same object every other step
// saw. Both resources are server-side applied toward the built spec on every pass —
// the explicit serving carve-out from ADR-0008's write-once rule (ADR-0011) — so
// drift on operator-asserted fields is corrected. Same-named resources not owned by
// the OSRMDeployment are never adopted (ErrDeploymentConflict / ErrServiceConflict).
func (h *ServingHandler) Reconcile(ctx context.Context, osrmDeployment *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset, currentDeploy *appsv1.Deployment,
	deployFound bool) (*appsv1.Deployment, error) {
	// Force ownership only over an object the guard verified as ours: on the
	// not-found branch an unforced apply still creates the object, but a foreign
	// same-named object raced in between the cached read and the apply fails with
	// an apply conflict instead of being silently adopted (ADR-0011).
	if deployFound && !metav1.IsControlledBy(currentDeploy, osrmDeployment) {
		return nil, ErrDeploymentConflict
	}
	forceDeploy := deployFound // verified ours above, so we may force-take ownership of its fields
	deploy, err := h.k8s.applyDeployment(ctx, osrmDeployment, ds, forceDeploy)
	if err != nil {
		return nil, fmt.Errorf("applying deployment: %w", err)
	}

	svcKey := client.ObjectKey{Name: GetServiceName(osrmDeployment), Namespace: osrmDeployment.Namespace}
	currentSvc, svcFound, err := h.k8s.getService(ctx, svcKey)
	if err != nil {
		return nil, fmt.Errorf("retrieving service: %w", err)
	}
	if svcFound && !metav1.IsControlledBy(currentSvc, osrmDeployment) {
		return nil, ErrServiceConflict
	}
	forceSvc := svcFound // verified ours above, so we may force-take ownership of its fields
	if err := h.k8s.applyService(ctx, osrmDeployment, forceSvc); err != nil {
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
// one owner, so the two can never diverge on what "rolled out" means.
func RolloutComplete(deploy *appsv1.Deployment) bool {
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
// available, which is precisely why the deployment stays Ready. Nil-safe: the caller's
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
