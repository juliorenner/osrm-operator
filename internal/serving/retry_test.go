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
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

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
		LastFailureTime: ptr.To(metav1.NewTime(lastFailure)),
	}
	return dep
}

// withRetryUnderWay seeds a retry that started at start, after attempts failed tries.
func withRetryUnderWay(dep *osrmv1alpha1.OSRMDeployment, attempts int32,
	start time.Time) *osrmv1alpha1.OSRMDeployment {
	withRetryPending(dep, attempts, start.Add(-osrmv1alpha1.DefaultSwapRetryInterval))
	dep.Status.DatasetSwap.RetryStartTime = ptr.To(metav1.NewTime(start))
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
	notDue := testNow.Add(-time.Hour)
	due := testNow.Add(-osrmv1alpha1.DefaultSwapRetryInterval)
	cause := progressDeadlineExceededReason + ": " + stalledMessage

	for _, tc := range []struct {
		name        string
		dep         *osrmv1alpha1.OSRMDeployment
		live        *appsv1.Deployment
		wantPayload *osrmv1alpha1.OSRMDataset
		wantPhase   SwapPhase
		wantDetail  string
		// wantAttempts is the count after the pass, wantFailed whether it counted one.
		wantAttempts int32
		wantFailed   bool
	}{
		{"a first failure with retries left is pending",
			newDeployment(), stalledOnTarget, served, SwapRetryPending, cause, 1, true},
		{"a first failure with retries off is final",
			withRetryLimit(newDeployment(), 0), stalledOnTarget, served, SwapFailed, cause, 1, true},
		{"a pending retry waits for its time",
			withRetryPending(newDeployment(), 1, notDue), settledOnServed, served, SwapRetryPending, "", 1, false},
		{"a due retry starts once the pods settle on the served dataset",
			withRetryPending(newDeployment(), 1, due), settledOnServed, target, SwapRetrying, "", 1, false},
		{"a due retry waits while the served pods are not available",
			withRetryPending(newDeployment(), 1, due), startingOnServed, served, SwapRetryPending, "", 1, false},
		{"a due retry waits at zero",
			atZero(withRetryPending(newDeployment(), 1, due)), settledOnServed, served, SwapRetryPending, "", 1, false},
		{"a stall still in view after the revert is not a new failure",
			withRetryPending(newDeployment(), 1, notDue), stalledOnTarget, served, SwapRetryPending, "", 1, false},
		{"a retry under way keeps the target",
			withRetryUnderWay(newDeployment(), 1, testNow), rollingOnTarget, target, SwapRetrying, "", 1, false},
		{"a retry under way that stalls fails with the cause",
			withRetryUnderWay(newDeployment(), 1, testNow), stalledOnTarget, served, SwapRetryPending, cause, 2, true},
		{"the last retry that stalls gives up",
			withRetryUnderWay(withRetryLimit(newDeployment(), 2), 2, testNow), stalledOnTarget,
			served, SwapFailed, cause, 3, true},
		{"a retry under way is cut short at zero",
			atZero(withRetryUnderWay(newDeployment(), 1, testNow)), rollingOnTarget, served, SwapRetryPending, "", 1, false},
		{"a retry whose rollout completed ends the failed swap",
			withRetryUnderWay(newDeployment(), 1, testNow), completeOnTarget, target, SwapProceeding, "", 0, false},
		{"no retry is left after the limit",
			withRetryPending(withRetryLimit(newDeployment(), 1), 2, due), settledOnServed, served, SwapFailed, "", 2, false},
		{"a raised limit makes a retry due again",
			withRetryPending(withRetryLimit(newDeployment(), 1), 1, due), settledOnServed, target, SwapRetrying, "", 1, false},
		{"a retry under way whose template is back on the served dataset failed, its revert unrecorded",
			withRetryUnderWay(newDeployment(), 1, testNow), settledOnServed, served, SwapRetryPending, "", 2, true},
		{"the last retry found reverted gives up",
			withRetryUnderWay(withRetryLimit(newDeployment(), 1), 1, testNow), settledOnServed,
			served, SwapFailed, "", 2, true},
		{"a retry under way with no serving Deployment is cut short",
			withRetryUnderWay(newDeployment(), 1, testNow), nil, served, SwapRetryPending, "", 1, false},
		{"a lowered limit lets a retry under way finish",
			withRetryUnderWay(withRetryLimit(newDeployment(), 0), 1, testNow), rollingOnTarget,
			target, SwapRetrying, "", 1, false},
		{"a retry under way that stalls after the limit was lowered gives up",
			withRetryUnderWay(withRetryLimit(newDeployment(), 0), 1, testNow), stalledOnTarget,
			served, SwapFailed, cause, 2, true},
		{"a failed swap with no count is never retried",
			withSwapFailed(newDeployment()), settledOnServed, served, SwapFailed, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decideSwap(tc.dep, served, target, tc.live, testNow)
			payload, phase, detail := d.payload, d.phase, d.detail
			if d.attempts != tc.wantAttempts || d.failedAttempt != tc.wantFailed {
				t.Errorf("attempts = %d, failedAttempt = %v; want %d, %v",
					d.attempts, d.failedAttempt, tc.wantAttempts, tc.wantFailed)
			}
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
	lastFailure := testNow.Add(-time.Hour)
	due := testNow.Add(-interval)
	started := testNow.Add(-time.Minute)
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
				LastFailureTime: ptr.To(metav1.NewTime(testNow)), NextRetryTime: ptr.To(metav1.NewTime(testNow.Add(interval)))},
			interval},
		{"a pending retry keeps its plan",
			withRetryPending(newDeployment(), 1, lastFailure), liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(lastFailure)), NextRetryTime: ptr.To(metav1.NewTime(lastFailure.Add(interval)))},
			interval - time.Hour},
		{"an interval edit moves the next retry",
			shortInterval, liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(lastFailure)), NextRetryTime: ptr.To(metav1.NewTime(lastFailure.Add(90 * time.Minute)))},
			30 * time.Minute},
		{"a retry that starts records its start",
			withRetryPending(newDeployment(), 1, due), liveDeployment(t, dep, served, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(due)), RetryStartTime: ptr.To(metav1.NewTime(testNow))},
			0},
		{"a retry under way keeps its start",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, incompleteRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))), RetryStartTime: ptr.To(metav1.NewTime(started))},
			0},
		{"a failed retry counts the try",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, stalledRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2,
				LastFailureTime: ptr.To(metav1.NewTime(testNow)), NextRetryTime: ptr.To(metav1.NewTime(testNow.Add(interval)))},
			interval},
		{"the last failed retry leaves no next retry",
			withRetryUnderWay(withRetryLimit(newDeployment(), 1), 1, started),
			liveDeployment(t, dep, target, stalledRollout), target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2, LastFailureTime: ptr.To(metav1.NewTime(testNow))},
			0},
		{"a retry cut short at zero is due again, with the same count",
			atZero(withRetryUnderWay(newDeployment(), 1, started)), liveDeployment(t, dep, target, incompleteRollout),
			target,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))), NextRetryTime: ptr.To(metav1.NewTime(started))},
			0},
		{"a retry whose rollout completed clears the record",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, completeRollout), target,
			osrmv1alpha1.DatasetSwapStatus{}, 0},
		{"a missing prerequisite keeps the plan and ends a retry under way",
			withRetryUnderWay(newDeployment(), 1, started), liveDeployment(t, dep, target, incompleteRollout), nil,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))), NextRetryTime: ptr.To(metav1.NewTime(started))},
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
		!got.LastFailureTime.Equal(want.LastFailureTime) ||
		!got.NextRetryTime.Equal(want.NextRetryTime) ||
		!got.RetryStartTime.Equal(want.RetryStartTime) {
		t.Errorf("DatasetSwap = %s, want %s", describeDatasetSwap(got), describeDatasetSwap(want))
	}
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

// ---------------------------------------------------------------------------
// A retry under way whose cached template is not on the target: the cache may lag
// the retry's own apply, or the revert of a failed attempt went out in a pass whose
// status write was lost. An uncached read tells them apart, so the attempt is
// counted once and the target is never applied again behind the record's back.
// ---------------------------------------------------------------------------

func TestReconcileConfirmsARetryTemplateUncached(t *testing.T) {
	dep := newDeployment()
	targetName := dataset.GetTargetDatasetName(dep)
	served := builtDatasetNamed(dep, servedDatasetName)
	target := builtDatasetNamed(dep, targetName)
	interval := osrmv1alpha1.DefaultSwapRetryInterval
	started := testNow.Add(-time.Minute)
	settledOnServed := func() *appsv1.Deployment { return liveDeployment(t, dep, served, completeRollout) }
	rollingOnTarget := func() *appsv1.Deployment { return liveDeployment(t, dep, target, incompleteRollout) }

	for _, tc := range []struct {
		name              string
		cached, uncached  *appsv1.Deployment
		wantApplied       string
		wantPhase         SwapPhase
		wantFailedAttempt bool
		want              osrmv1alpha1.DatasetSwapStatus
	}{
		{"a cache that lags the retry's apply keeps the retry going",
			settledOnServed(), rollingOnTarget(), targetName, SwapRetrying, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))),
				RetryStartTime:  ptr.To(metav1.NewTime(started))}},
		{"a revert whose record was lost counts the failed attempt once",
			settledOnServed(), settledOnServed(), servedDatasetName, SwapRetryPending, true,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2,
				LastFailureTime: ptr.To(metav1.NewTime(testNow)),
				NextRetryTime:   ptr.To(metav1.NewTime(testNow.Add(interval)))}},
		{"a deleted serving Deployment cuts the retry short onto the served dataset",
			nil, nil, servedDatasetName, SwapRetryPending, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))),
				NextRetryTime:   ptr.To(metav1.NewTime(started))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := withRetryUnderWay(newDeployment(), 1, started)
			dep.Status.Served.Dataset = served.Name
			c := fakeServingClient(t, dep, served, target.DeepCopy(), tc.cached)
			uncached := fakeServingClient(t, dep, served, target.DeepCopy(), tc.uncached)
			h := New(c, uncached, clocktesting.NewFakeClock(testNow))

			outcome := reconcileOutcome(t, h, dep, target)
			if outcome.Applied == nil || outcome.Applied.Name != tc.wantApplied {
				t.Errorf("applied %v, want %q", nameOf(outcome.Applied), tc.wantApplied)
			}
			if outcome.Phase != tc.wantPhase {
				t.Errorf("phase = %q, want %q", outcome.Phase, tc.wantPhase)
			}
			if outcome.FailedAttempt != tc.wantFailedAttempt {
				t.Errorf("FailedAttempt = %v, want %v", outcome.FailedAttempt, tc.wantFailedAttempt)
			}
			assertDatasetSwap(t, outcome.DatasetSwap, tc.want)
		})
	}
}

// fakeServingClient is a fake client holding objs, skipping a nil serving Deployment.
func fakeServingClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	var present []client.Object
	for _, obj := range objs {
		if d, ok := obj.(*appsv1.Deployment); ok && d == nil {
			continue
		}
		present = append(present, obj)
	}
	return fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(present...).Build()
}

func TestNextDatasetSwapStatus(t *testing.T) {
	targetName := dataset.GetTargetDatasetName(newDeployment())
	interval := osrmv1alpha1.DefaultSwapRetryInterval
	lastFailure := testNow.Add(-time.Hour)
	started := testNow.Add(-time.Minute)
	pending := func() *osrmv1alpha1.OSRMDeployment { return withRetryPending(newDeployment(), 1, lastFailure) }
	otherDataset := withRetryPending(newDeployment(), 3, lastFailure)
	otherDataset.Status.DatasetSwap.FailedDataset = "another-dataset"

	for _, tc := range []struct {
		name             string
		dep              *osrmv1alpha1.OSRMDeployment
		decision         swapDecision
		keepWhileBlocked bool
		want             osrmv1alpha1.DatasetSwapStatus
	}{
		{"a failed attempt takes the count and the failure time", pending(),
			swapDecision{phase: SwapRetryPending, attempts: 2, failedAttempt: true}, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 2,
				LastFailureTime: ptr.To(metav1.NewTime(testNow)),
				NextRetryTime:   ptr.To(metav1.NewTime(testNow.Add(interval)))}},
		{"a held failed swap keeps its failure time", pending(),
			swapDecision{phase: SwapRetryPending, attempts: 1}, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(lastFailure)),
				NextRetryTime:   ptr.To(metav1.NewTime(lastFailure.Add(interval)))}},
		{"a failed swap of another dataset starts a new record", otherDataset,
			swapDecision{phase: SwapRetryPending, attempts: 1, failedAttempt: true}, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(testNow)),
				NextRetryTime:   ptr.To(metav1.NewTime(testNow.Add(interval)))}},
		{"a retry that starts stamps its start", pending(),
			swapDecision{phase: SwapRetrying, attempts: 1}, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(lastFailure)),
				RetryStartTime:  ptr.To(metav1.NewTime(testNow))}},
		{"a retry under way keeps its start", withRetryUnderWay(newDeployment(), 1, started),
			swapDecision{phase: SwapRetrying, attempts: 1}, false,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(started.Add(-interval))),
				RetryStartTime:  ptr.To(metav1.NewTime(started))}},
		{"a blocked pass keeps a record it is told to keep", pending(),
			swapDecision{phase: SwapBlocked}, true,
			osrmv1alpha1.DatasetSwapStatus{FailedDataset: targetName, Attempts: 1,
				LastFailureTime: ptr.To(metav1.NewTime(lastFailure)),
				NextRetryTime:   ptr.To(metav1.NewTime(lastFailure.Add(interval)))}},
		{"a blocked pass drops a record it is not told to keep", pending(),
			swapDecision{phase: SwapBlocked}, false, osrmv1alpha1.DatasetSwapStatus{}},
		{"a swap that proceeds ends the record", pending(),
			swapDecision{phase: SwapProceeding}, false, osrmv1alpha1.DatasetSwapStatus{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nextDatasetSwapStatus(tc.dep, tc.decision, tc.keepWhileBlocked, testNow)
			assertDatasetSwap(t, got, tc.want)
		})
	}
}
