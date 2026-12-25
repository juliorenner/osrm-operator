package serving

import (
	"context"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// decideFailedSwap is decideSwap for a target whose swap already failed. The order
// is the contract:
//
//  1. A retry under way whose rollout stalled failed too: go back to the served
//     dataset and relay why. Only a retry under way counts, so a stall still in view
//     right after a revert is not counted twice.
//  2. A retry under way whose rollout completed ended the failed swap.
//  3. A retry under way keeps the target while pods are asked for. At zero it is cut
//     short: the scale-up must start the pods on the served dataset, never on one
//     that already failed.
//  4. A due retry starts once the pods serve the served dataset and are available,
//     so a retry that fails again costs no serving pod.
//  5. Otherwise keep serving, silently.
func decideFailedSwap(dep *osrmv1alpha1.OSRMDeployment, served, target *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment, now time.Time) (payload *osrmv1alpha1.OSRMDataset, phase SwapPhase, detail string) {
	attempts := dep.Status.DatasetSwap.Attempts
	retrying := retryUnderWay(dep) && templateRestoresFrom(live, target)
	switch {
	case retrying && RolloutStalled(live):
		return served, failurePhase(dep, attempts+1), revertDetail(live)
	case retrying && RolloutComplete(live):
		return target, SwapProceeding, ""
	case retryUnderWay(dep) && !dep.Spec.Serving.WantsZeroReplicas():
		return target, SwapRetrying, ""
	case retryDue(dep, now) && servingSettled(dep, served, live):
		return target, SwapRetrying, ""
	}
	return served, failurePhase(dep, attempts), ""
}

// failurePhase is the phase of a failed swap after attempts failed tries: a retry is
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

// datasetSwapAfter is status.datasetSwap once this pass is done. A failure this pass
// (detail set) counts one more try of the same dataset, or a first try of another.
// A held failed swap keeps its count and failure time; a retry that starts stamps
// its start. While no target is servable, a recorded failed swap is kept as long as
// its dataset is still the target and still built: a missing prerequisite does not
// end it, but deleting the dataset does, since its rebuild is a fresh start. A
// swap under way, or a retry that completed, ends it. Only a retry keeps its start;
// any other phase ends the retry.
func (h *ServingHandler) datasetSwapAfter(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	phase SwapPhase, detail string) (osrmv1alpha1.DatasetSwapStatus, error) {
	now := metav1.NewTime(h.clock.Now())
	targetName := dataset.GetTargetDatasetName(dep)
	recorded := recordedFailedSwapDataset(dep) == targetName
	swap := osrmv1alpha1.DatasetSwapStatus{}
	if recorded {
		swap = dep.Status.DatasetSwap
	}
	swap.FailedDataset = targetName

	switch phase {
	case SwapFailed, SwapRetryPending:
		if detail != "" {
			swap.Attempts++
			swap.LastFailureTime = &now
		}
	case SwapRetrying:
		if swap.RetryStartTime == nil {
			swap.RetryStartTime = &now
		}
		swap.NextRetryTime = nil
		return swap, nil
	case SwapBlocked:
		if !recorded {
			return osrmv1alpha1.DatasetSwapStatus{}, nil
		}
		built, err := h.getBuiltDataset(ctx, dep, targetName)
		if err != nil || built == nil {
			return osrmv1alpha1.DatasetSwapStatus{}, err
		}
	default:
		return osrmv1alpha1.DatasetSwapStatus{}, nil
	}
	swap.RetryStartTime = nil
	swap.NextRetryTime = nextRetryTime(dep, swap)
	return swap, nil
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
