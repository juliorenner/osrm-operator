package serving

import (
	"fmt"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// retryNow is the fixed time every serving test's clock reads.
var retryNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func timeAt(t time.Time) *metav1.Time {
	mt := metav1.NewTime(t)
	return &mt
}

// withRetryPending seeds a failed swap of the target with attempts failed tries, the
// last one at lastFailure, and no retry under way.
func withRetryPending(dep *osrmv1alpha1.OSRMDeployment, attempts int32,
	lastFailure time.Time) *osrmv1alpha1.OSRMDeployment {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:    string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Status:  metav1.ConditionFalse,
		Reason:  string(osrmv1alpha1.DeployReasonSwapRetryPending),
		Message: "Swap to the target dataset failed; a retry is planned",
	})
	dep.Status.DatasetSwap = osrmv1alpha1.DatasetSwapStatus{
		FailedDataset:   dataset.GetTargetDatasetName(dep),
		Attempts:        attempts,
		LastFailureTime: timeAt(lastFailure),
	}
	return dep
}

// withRetryUnderWay seeds a retry that started at start, after attempts failed tries.
func withRetryUnderWay(dep *osrmv1alpha1.OSRMDeployment, attempts int32,
	start time.Time) *osrmv1alpha1.OSRMDeployment {
	withRetryPending(dep, attempts, start.Add(-osrmv1alpha1.DefaultSwapRetryInterval))
	dep.Status.DatasetSwap.RetryStartTime = timeAt(start)
	return dep
}

func atZero(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDeployment {
	dep.Spec.Serving.Replicas = ptr.To(int32(0))
	return dep
}

func withRetryLimit(dep *osrmv1alpha1.OSRMDeployment, limit int32) *osrmv1alpha1.OSRMDeployment {
	dep.Spec.SwapRetry.Limit = ptr.To(limit)
	return dep
}

// ---------------------------------------------------------------------------
// decideSwap with a failed swap recorded for the target: when a retry starts,
// keeps going, fails, or waits.
// ---------------------------------------------------------------------------

func TestDecideSwapRetries(t *testing.T) {
	dep := newDeployment()
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	settledOnServed := liveDeployment(t, dep, served, completeRollout)
	startingOnServed := liveDeployment(t, dep, served, appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 0})
	rollingOnTarget := liveDeployment(t, dep, target, incompleteRollout)
	stalledOnTarget := liveDeployment(t, dep, target, stalledRollout)
	completeOnTarget := liveDeployment(t, dep, target, completeRollout)
	notDue := retryNow.Add(-time.Hour)
	due := retryNow.Add(-osrmv1alpha1.DefaultSwapRetryInterval)
	cause := progressDeadlineExceededReason + ": " + stalledMessage

	for _, tc := range []struct {
		name        string
		dep         *osrmv1alpha1.OSRMDeployment
		live        *appsv1.Deployment
		wantPayload *osrmv1alpha1.OSRMDataset
		wantPhase   SwapPhase
		wantDetail  string
	}{
		{"a first failure with retries left is pending",
			newDeployment(), stalledOnTarget, served, SwapRetryPending, cause},
		{"a first failure with retries off is final",
			withRetryLimit(newDeployment(), 0), stalledOnTarget, served, SwapFailed, cause},
		{"a pending retry waits for its time",
			withRetryPending(newDeployment(), 1, notDue), settledOnServed, served, SwapRetryPending, ""},
		{"a due retry starts once the pods settle on the served dataset",
			withRetryPending(newDeployment(), 1, due), settledOnServed, target, SwapRetrying, ""},
		{"a due retry waits while the served pods are not available",
			withRetryPending(newDeployment(), 1, due), startingOnServed, served, SwapRetryPending, ""},
		{"a due retry waits at zero",
			atZero(withRetryPending(newDeployment(), 1, due)), settledOnServed, served, SwapRetryPending, ""},
		{"a stall still in view after the revert is not a new failure",
			withRetryPending(newDeployment(), 1, notDue), stalledOnTarget, served, SwapRetryPending, ""},
		{"a retry under way keeps the target",
			withRetryUnderWay(newDeployment(), 1, retryNow), rollingOnTarget, target, SwapRetrying, ""},
		{"a retry under way that stalls fails with the cause",
			withRetryUnderWay(newDeployment(), 1, retryNow), stalledOnTarget, served, SwapRetryPending, cause},
		{"the last retry that stalls gives up",
			withRetryUnderWay(withRetryLimit(newDeployment(), 2), 2, retryNow), stalledOnTarget,
			served, SwapFailed, cause},
		{"a retry under way is cut short at zero",
			atZero(withRetryUnderWay(newDeployment(), 1, retryNow)), rollingOnTarget, served, SwapRetryPending, ""},
		{"a retry whose rollout completed ends the failed swap",
			withRetryUnderWay(newDeployment(), 1, retryNow), completeOnTarget, target, SwapProceeding, ""},
		{"no retry is left after the limit",
			withRetryPending(withRetryLimit(newDeployment(), 1), 2, due), settledOnServed, served, SwapFailed, ""},
		{"a raised limit makes a retry due again",
			withRetryPending(withRetryLimit(newDeployment(), 1), 1, due), settledOnServed, target, SwapRetrying, ""},
		{"a failed swap with no count is never retried",
			withSwapFailed(newDeployment()), settledOnServed, served, SwapFailed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, phase, detail := decideSwap(tc.dep, served, target, tc.live, retryNow)
			if payload != tc.wantPayload {
				t.Errorf("payload = %v, want %v", nameOf(payload), nameOf(tc.wantPayload))
			}
			if phase != tc.wantPhase {
				t.Errorf("phase = %q, want %q", phase, tc.wantPhase)
			}
			if detail != tc.wantDetail {
				t.Errorf("detail = %q, want %q", detail, tc.wantDetail)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The record a pass leaves in status.datasetSwap, and when the operator wakes.
// ---------------------------------------------------------------------------

func TestReconcileRecordsTheRetryPlan(t *testing.T) {
	dep := newDeployment()
	targetName := dataset.GetTargetDatasetName(dep)
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, targetName)
	interval := osrmv1alpha1.DefaultSwapRetryInterval
	lastFailure := retryNow.Add(-time.Hour)
	due := retryNow.Add(-interval)
	started := retryNow.Add(-time.Minute)
	shortInterval := withRetryPending(newDeployment(), 1, lastFailure)
	shortInterval.Spec.SwapRetry.Interval = &metav1.Duration{Duration: 90 * time.Minute}

	for _, tc := range []struct {
		name           string
		dep            *osrmv1alpha1.OSRMDeployment
		live           *appsv1.Deployment
		servable       *osrmv1alpha1.OSRMDataset
		want           osrmv1alpha1.DatasetSwapStatus
		wantRetryAfter time.Duration
	}{
		{"a first failure records one try and the next retry",
			newDeployment(), liveDeployment(t, dep, target, stalledRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(retryNow), NextRetryTime: timeAt(retryNow.Add(interval))},
			interval},
		{"a pending retry keeps its plan",
			withRetryPending(newDeployment(), 1, lastFailure), liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(lastFailure), NextRetryTime: timeAt(lastFailure.Add(interval))},
			interval - time.Hour},
		{"an interval edit moves the next retry",
			shortInterval, liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(lastFailure), NextRetryTime: timeAt(lastFailure.Add(90 * time.Minute))},
			30 * time.Minute},
		{"a retry that starts records its start",
			withRetryPending(newDeployment(), 1, due), liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(due), RetryStartTime: timeAt(retryNow)},
			0},
		{"a retry under way keeps its start",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, incompleteRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(started.Add(-interval)), RetryStartTime: timeAt(started)},
			0},
		{"a failed retry counts the try",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, stalledRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2,
				LastFailureTime: timeAt(retryNow), NextRetryTime: timeAt(retryNow.Add(interval))},
			interval},
		{"the last failed retry leaves no next retry",
			withRetryUnderWay(withRetryLimit(newDeployment(), 1), 1, started),
			liveDeployment(t, dep, target, stalledRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2, LastFailureTime: timeAt(retryNow)},
			0},
		{"a retry cut short at zero is due again, with the same count",
			atZero(withRetryUnderWay(newDeployment(), 1, started)), liveDeployment(t, dep, target, incompleteRollout),
			target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(started.Add(-interval)), NextRetryTime: timeAt(started)},
			0},
		{"a retry whose rollout completed clears the record",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{}, 0},
		{"a missing prerequisite keeps the plan and ends a retry under way",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, incompleteRollout), nil,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: timeAt(started.Add(-interval)), NextRetryTime: timeAt(started)},
			0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.dep.Status.Served.Dataset = served.Name
			h := setup(t, []client.Object{tc.dep, served, target.DeepCopy(), tc.live}...)

			outcome := reconcileOutcome(t, h, tc.dep, tc.servable)
			assertDatasetSwap(t, outcome.DatasetSwap, tc.want)
			if outcome.RetryAfter != tc.wantRetryAfter {
				t.Errorf("RetryAfter = %v, want %v (phase %q)", outcome.RetryAfter, tc.wantRetryAfter, outcome.Phase)
			}
		})
	}
}

func assertDatasetSwap(t *testing.T, got, want osrmv1alpha1.DatasetSwapStatus) {
	t.Helper()
	if got.FailedDataset != want.FailedDataset || got.Attempts != want.Attempts ||
		!sameTime(got.LastFailureTime, want.LastFailureTime) ||
		!sameTime(got.NextRetryTime, want.NextRetryTime) ||
		!sameTime(got.RetryStartTime, want.RetryStartTime) {
		t.Errorf("DatasetSwap = %s, want %s", describeDatasetSwap(got), describeDatasetSwap(want))
	}
}

func sameTime(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(b)
}

func describeDatasetSwap(s osrmv1alpha1.DatasetSwapStatus) string {
	format := func(t *metav1.Time) string {
		if t == nil {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("{%s attempts=%d last=%s next=%s start=%s}", s.FailedDataset, s.Attempts,
		format(s.LastFailureTime), format(s.NextRetryTime), format(s.RetryStartTime))
}
