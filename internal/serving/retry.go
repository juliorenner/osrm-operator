package serving

import (
	"context"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// decideFailedSwap is decideSwap for a target whose swap already failed. The order
// is the contract:
//
//  1. A retry under way whose rollout stalled is one more failed attempt: go back
//     to the served dataset and relay why. Only a retry under way counts, so a stall
//     still in view right after a revert is not counted twice.
//  2. A retry under way whose rollout completed ended the failed swap.
//  3. A retry under way with no serving Deployment, or at zero, is cut short and not
//     counted: the pods must start on the served dataset, never on one that already
//     failed.
//  4. A retry under way keeps the target while its template is on it.
//  5. A retry under way whose template is back on the served dataset failed, and the
//     pass that reverted it lost its status write. Count that attempt now, so the
//     target is never applied again behind the record's back. The caller confirms
//     the template with an uncached read, so a cache that lags the retry's own apply
//     does not land here.
//  6. A due retry starts once the pods serve the served dataset and are available,
//     so a retry that fails again costs no serving pod.
//  7. Otherwise keep serving, silently.
//
// The limit is read only when an attempt fails or a retry is due, so a retry
// already under way finishes even when the limit is lowered meanwhile.
func decideFailedSwap(dep *osrmv1alpha1.OSRMDeployment, served, target *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment, now time.Time) swapDecision {
	attempts := dep.Status.DatasetSwap.Attempts
	underWay := retryUnderWay(dep)
	onTarget := templateRestoresFrom(live, target)
	switch {
	case underWay && onTarget && RolloutStalled(live):
		return failedAttempt(dep, served, attempts+1, revertDetail(live))
	case underWay && onTarget && RolloutComplete(live):
		return swapDecision{payload: target, phase: SwapProceeding}
	case underWay && (live == nil || dep.Spec.Serving.WantsZeroReplicas()):
		return heldOnServed(dep, served)
	case underWay && onTarget:
		return swapDecision{payload: target, phase: SwapRetrying, attempts: attempts}
	case underWay:
		return failedAttempt(dep, served, attempts+1, "")
	case retryDue(dep, now) && servingSettled(dep, served, live):
		return swapDecision{payload: target, phase: SwapRetrying, attempts: attempts}
	}
	return heldOnServed(dep, served)
}

// failurePhase is the phase of a failed swap after attempts failed attempts: a retry is
// pending while 1 <= attempts <= spec.swapRetry.limit. A count of 0 is a failed swap
// recorded by an operator version that kept no count; its failure time is unknown,
// so it is never retried.
func failurePhase(dep *osrmv1alpha1.OSRMDeployment, attempts int32) SwapPhase {
	if retryLeft(dep, attempts) {
		return SwapRetryPending
	}
	return SwapFailed
}

func retryLeft(dep *osrmv1alpha1.OSRMDeployment, attempts int32) bool {
	return attempts >= 1 && attempts <= dep.Spec.SwapRetry.LimitOrDefault()
}

// retryUnderWay reports whether a retry's rollout was started and has not ended.
func retryUnderWay(dep *osrmv1alpha1.OSRMDeployment) bool {
	return dep.Status.DatasetSwap.RetryStartTime != nil
}

// retryDue reports whether the recorded failed swap's next retry is due at now.
func retryDue(dep *osrmv1alpha1.OSRMDeployment, now time.Time) bool {
	next := nextRetryTime(dep, dep.Status.DatasetSwap)
	return next != nil && !now.Before(next.Time)
}

// nextRetryTime is when swap's next retry is due: its last failure plus
// spec.swapRetry.interval, read on every pass so an interval edit moves it at once.
// nil when no retry is left, or one is under way.
func nextRetryTime(dep *osrmv1alpha1.OSRMDeployment, swap osrmv1alpha1.DatasetSwapStatus) *metav1.Time {
	if swap.RetryStartTime != nil || swap.LastFailureTime == nil || !retryLeft(dep, swap.Attempts) {
		return nil
	}
	next := metav1.NewTime(swap.LastFailureTime.Add(dep.Spec.SwapRetry.IntervalOrDefault()))
	return &next
}

// servingSettled reports whether every pod the spec asks for runs the served dataset
// and is available: pods are asked for, and the serving Deployment's rollout onto the
// served dataset is complete. A retry competes for the same capacity as that
// rollout, so it waits for it rather than for a single available pod.
func servingSettled(dep *osrmv1alpha1.OSRMDeployment, served *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) bool {
	return !dep.Spec.Serving.WantsZeroReplicas() && templateRestoresFrom(live, served) && RolloutComplete(live)
}

// confirmRetryTemplate re-reads the serving Deployment past the cache when a retry
// is under way and the cached template is not on the target: the cache may lag the
// retry's own apply. decideFailedSwap counts an attempt from what this returns, so the
// count must not rest on a stale read.
func (h *ServingHandler) confirmRetryTemplate(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	target *osrmv1alpha1.OSRMDataset, live *appsv1.Deployment) (*appsv1.Deployment, error) {
	if target == nil || recordedFailedSwapDataset(dep) != target.Name || !retryUnderWay(dep) ||
		templateRestoresFrom(live, target) {
		return live, nil
	}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	fresh, _, err := h.k8s.getDeploymentUncached(ctx, key)
	return fresh, err
}

// failedSwapOutlivesBlock reports whether a recorded failed swap is kept while no
// target is servable: as long as its dataset is still the target and still built. A
// missing prerequisite does not end it; deleting the dataset does, since its rebuild
// is a fresh start.
func (h *ServingHandler) failedSwapOutlivesBlock(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	phase SwapPhase) (bool, error) {
	targetName := dataset.GetTargetDatasetName(dep)
	if phase != SwapBlocked || recordedFailedSwapDataset(dep) != targetName {
		return false, nil
	}
	built, err := h.getBuiltDataset(ctx, dep, targetName)
	return built != nil, err
}

// nextDatasetSwapStatus is status.datasetSwap once this pass is done. A failed swap
// takes the decision's count, and its failure time when an attempt failed this pass.
// A retry that starts stamps its start and has no next retry. A blocked pass keeps
// the record only when keepWhileBlocked; any other phase ends it.
func nextDatasetSwapStatus(dep *osrmv1alpha1.OSRMDeployment, d swapDecision, keepWhileBlocked bool,
	now time.Time) osrmv1alpha1.DatasetSwapStatus {
	targetName := dataset.GetTargetDatasetName(dep)
	swap := osrmv1alpha1.DatasetSwapStatus{}
	if recordedFailedSwapDataset(dep) == targetName {
		swap = dep.Status.DatasetSwap
	}
	swap.FailedDataset = targetName
	stamp := metav1.NewTime(now)

	switch d.phase {
	case SwapFailed, SwapRetryPending:
		swap.Attempts = d.attempts
		if d.failedAttempt {
			swap.LastFailureTime = &stamp
		}
	case SwapRetrying:
		if swap.RetryStartTime == nil {
			swap.RetryStartTime = &stamp
		}
		swap.NextRetryTime = nil
		return swap
	case SwapBlocked:
		if !keepWhileBlocked {
			return osrmv1alpha1.DatasetSwapStatus{}
		}
	default:
		return osrmv1alpha1.DatasetSwapStatus{}
	}
	swap.RetryStartTime = nil
	swap.NextRetryTime = nextRetryTime(dep, swap)
	return swap
}

// retryAfter is how long until swap's next retry is due; zero when none is pending
// or it is due already.
func retryAfter(dep *osrmv1alpha1.OSRMDeployment, swap osrmv1alpha1.DatasetSwapStatus, now time.Time) time.Duration {
	next := nextRetryTime(dep, swap)
	if next == nil {
		return 0
	}
	return max(next.Sub(now), 0)
}
