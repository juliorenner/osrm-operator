package serving

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// progressDeadlineExceededReason is the reason the Deployment controller stamps
// on Progressing once progressDeadlineSeconds elapses without progress. The
// upstream constant lives in an internal package, so it is mirrored here rather
// than imported.
const progressDeadlineExceededReason = "ProgressDeadlineExceeded"

// RolloutComplete checks the same conditions `kubectl rollout status` waits for.
// Availability alone is not enough: with maxUnavailable 0, old pods keep
// AvailableReplicas at the desired count for the whole rollout, so a dataset swap
// can look done while pods still serve the old dataset. So every replica must be
// on the new template (UpdatedReplicas) and no old pod may be left (Replicas ==
// desired). A Deployment at 0 replicas meets all four with no pod ever running the
// template, so it proves nothing and is never complete. Nil-safe: no Deployment
// means nothing has rolled out.
func RolloutComplete(deploy *appsv1.Deployment) bool {
	if deploy == nil {
		return false
	}
	desired := DesiredReplicas(deploy)
	return desired > 0 &&
		deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas >= desired &&
		deploy.Status.Replicas == desired &&
		deploy.Status.AvailableReplicas >= desired
}

// RolloutStalled reports whether the current rollout was given up on. A stale
// "timed out" condition from an earlier rollout can survive until new pods appear,
// so it only counts once the Deployment has seen the new template and at least one
// of its pods exists. Available replicas are ignored on purpose: a stalled rollout
// still has old pods available, which is exactly why the deployment stays Ready
// while stuck. Nil-safe: the serving Deployment is absent until the first apply.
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
	return deploymentCondition(deploy, appsv1.DeploymentProgressing)
}

// deploymentCondition returns the Deployment's condition of type condType, or nil.
func deploymentCondition(deploy *appsv1.Deployment,
	condType appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range deploy.Status.Conditions {
		if deploy.Status.Conditions[i].Type == condType {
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

// ReplicaFailure returns the Deployment's ReplicaFailure condition as "Reason: Message"
// while it is True, and "" otherwise. The Deployment controller copies it from a
// ReplicaSet the cluster refuses pods to (a ResourceQuota, an admission policy), which
// RolloutStalled cannot see: with no pod created the rollout never counts as stalled.
// Nil-safe: no Deployment has no failure to relay.
func ReplicaFailure(deploy *appsv1.Deployment) string {
	if deploy == nil {
		return ""
	}
	cond := deploymentCondition(deploy, appsv1.DeploymentReplicaFailure)
	if cond == nil || cond.Status != corev1.ConditionTrue {
		return ""
	}
	return fmt.Sprintf("%s: %s", cond.Reason, cond.Message)
}

// DesiredReplicas returns the Deployment's desired replica count, defaulting a nil
// spec.replicas exactly as the API server would. Single owner of that default so
// rollout completion and availability messages can never disagree on "desired".
func DesiredReplicas(deploy *appsv1.Deployment) int32 {
	return ptr.Deref(deploy.Spec.Replicas, defaultReplicas)
}

// ScaledToZero reports whether the Deployment was applied asking for no pod.
// Nil-safe: no Deployment was applied. Read from the applied Deployment, not the
// spec: with nothing built, the spec says 0 and nothing was applied.
func ScaledToZero(deploy *appsv1.Deployment) bool {
	return deploy != nil && DesiredReplicas(deploy) == 0
}

// OtherDatasetsUnused reports whether no pod can restore from a dataset other than
// the one deploy's template is on: DatasetUpToDate is True and the rollout is
// complete, or the Deployment was applied at 0 replicas, so no pod runs or starts.
func OtherDatasetsUnused(deploy *appsv1.Deployment, datasetUpToDate bool) bool {
	return (datasetUpToDate && RolloutComplete(deploy)) || ScaledToZero(deploy)
}

// Availability reports how many serving replicas are available and how many are
// wanted, so a caller reads the shortfall off this package instead of off the
// Deployment's raw status (ADR-0013 §5).
func Availability(deploy *appsv1.Deployment) (available, desired int32) {
	return deploy.Status.AvailableReplicas, DesiredReplicas(deploy)
}
