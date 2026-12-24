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

package upgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	dailyAtThree = "0 3 * * *"
	servedDate   = "260905"
	newerDate    = "260910"
	olderDate    = "260901"
	servedEngine = "v6.0.0"
	bumpedEngine = "v6.1.0"
)

// now is a Saturday noon in UTC; the next daily slot at 03:00 is the following day.
var (
	now      = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	nextSlot = time.Date(2026, 9, 13, 3, 0, 0, 0, time.UTC)
)

type fakeResolver struct {
	date  string
	err   error
	calls int
}

func (f *fakeResolver) LatestSourceDate(_ context.Context, _ string) (string, error) {
	f.calls++
	return f.date, f.err
}

func newHandler(resolver *fakeResolver) *UpgradeHandler {
	return New(resolver, clocktesting.NewFakeClock(now))
}

func trackingDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Generation: 1},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{Region: "europe/monaco", BackendVersion: servedEngine},
			Upgrade: &osrmv1alpha1.UpgradeSpec{Schedule: dailyAtThree},
		},
		Status: osrmv1alpha1.OSRMDeploymentStatus{ObservedGeneration: 1},
	}
}

func servingDeployment() *osrmv1alpha1.OSRMDeployment {
	dep := trackingDeployment()
	dep.Status.Served = osrmv1alpha1.ServedStatus{Dataset: "dep-abc", SourceDate: servedDate, BackendVersion: servedEngine}
	dep.Status.Upgrade = osrmv1alpha1.UpgradeStatus{
		SourceDate:              servedDate,
		LastCheckTime:           metaTime(now.Add(-24 * time.Hour)),
		LastSuccessfulCheckTime: metaTime(now.Add(-24 * time.Hour)),
		NextCheckTime:           metaTime(nextSlot),
	}
	return dep
}

func metaTime(t time.Time) *metav1.Time {
	return &metav1.Time{Time: t}
}

func withUpToDateReason(dep *osrmv1alpha1.OSRMDeployment, reason osrmv1alpha1.OSRMDeploymentConditionReason) *osrmv1alpha1.OSRMDeployment {
	status := metav1.ConditionFalse
	if reason == osrmv1alpha1.DeployReasonUpToDate {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:   string(osrmv1alpha1.DeployConditionDatasetUpToDate),
		Status: status,
		Reason: string(reason),
	})
	return dep
}

// withTrackingCondition is the UpstreamTracking condition a pass under a schedule
// leaves behind. The controller removes it as soon as the schedule is gone.
func withTrackingCondition(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDeployment {
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type:   string(osrmv1alpha1.DeployConditionUpstreamTracking),
		Status: metav1.ConditionTrue,
		Reason: string(osrmv1alpha1.DeployReasonTracking),
	})
	return dep
}

func reconcile(t *testing.T, h *UpgradeHandler, dep *osrmv1alpha1.OSRMDeployment) UpgradeOutcome {
	t.Helper()
	out, err := h.Reconcile(context.Background(), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return out
}

func assertTime(t *testing.T, field string, got *metav1.Time, want time.Time) {
	t.Helper()
	if got == nil || !got.Time.Equal(want) {
		t.Errorf("%s = %v, want %s", field, got, want)
	}
}

func assertWakeAt(t *testing.T, out UpgradeOutcome, want time.Time) {
	t.Helper()
	if got := now.Add(out.WakeAfter); !got.Equal(want.Add(wakeSlack)) {
		t.Errorf("WakeAfter wakes at %s, want %s plus the slack", got, want)
	}
}

func TestReconcilePinnedIgnoresTheSchedule(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Spec.Dataset.SourceDate = olderDate

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradePinned {
		t.Errorf("phase = %s, want Pinned", out.Phase)
	}
	if out.Upgrade != (osrmv1alpha1.UpgradeStatus{}) {
		t.Errorf("Upgrade = %+v, want the block cleared", out.Upgrade)
	}
	if resolver.calls != 0 || out.WakeAfter != 0 {
		t.Errorf("pinned pass called upstream %d times and wakes after %s; want neither", resolver.calls, out.WakeAfter)
	}
}

func TestReconcileBootstrapResolvesOnceRegardlessOfSchedule(t *testing.T) {
	for _, tc := range []struct {
		name      string
		schedule  *osrmv1alpha1.UpgradeSpec
		wantPhase UpgradePhase
		wantNext  *time.Time
	}{
		{"no schedule freezes", nil, UpgradeFrozen, nil},
		{"schedule arms the next slot", &osrmv1alpha1.UpgradeSpec{Schedule: dailyAtThree}, UpgradeTracking, &nextSlot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := trackingDeployment()
			dep.Spec.Upgrade = tc.schedule

			out := reconcile(t, newHandler(resolver), dep)

			if out.Phase != tc.wantPhase {
				t.Errorf("phase = %s, want %s", out.Phase, tc.wantPhase)
			}
			if out.Upgrade.SourceDate != newerDate || resolver.calls != 1 {
				t.Errorf("sourceDate = %q after %d calls, want %q after one call", out.Upgrade.SourceDate, resolver.calls, newerDate)
			}
			assertTime(t, "lastCheckTime", out.Upgrade.LastCheckTime, now)
			assertTime(t, "lastSuccessfulCheckTime", out.Upgrade.LastSuccessfulCheckTime, now)
			if tc.wantNext == nil {
				if out.Upgrade.NextCheckTime != nil || out.WakeAfter != 0 {
					t.Errorf("frozen pass armed %v and wakes after %s; want neither", out.Upgrade.NextCheckTime, out.WakeAfter)
				}
				return
			}
			assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, *tc.wantNext)
			assertWakeAt(t, out, *tc.wantNext)
		})
	}
}

func TestReconcileBootstrapFailureRetriesForAnHourThenStops(t *testing.T) {
	transport := errors.New("dial tcp: connection refused")
	for _, tc := range []struct {
		name         string
		schedule     *osrmv1alpha1.UpgradeSpec
		err          error
		firstAttempt *metav1.Time
		wantNext     *time.Time
		wantWake     time.Duration
	}{
		{"first transport failure retries in five minutes", nil, transport, nil, &now, RetryInterval},
		{"transport failure after the hour stops without a schedule", nil, transport, metaTime(now.Add(-2 * time.Hour)), nil, 0},
		{"no dated file stops at once without a schedule", nil, ErrNoExtractFound, nil, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{err: tc.err}
			dep := trackingDeployment()
			dep.Spec.Upgrade = tc.schedule
			dep.Status.Upgrade.NextCheckTime = tc.firstAttempt

			out := reconcile(t, newHandler(resolver), dep)

			if out.Phase != UpgradeUnresolved || out.Upgrade.SourceDate != "" {
				t.Errorf("phase = %s with sourceDate %q, want Unresolved with no date", out.Phase, out.Upgrade.SourceDate)
			}
			if !strings.Contains(out.FailureDetail, tc.err.Error()) {
				t.Errorf("FailureDetail = %q, want it to carry %q", out.FailureDetail, tc.err)
			}
			assertTime(t, "lastCheckTime", out.Upgrade.LastCheckTime, now)
			if out.Upgrade.LastSuccessfulCheckTime != nil {
				t.Errorf("lastSuccessfulCheckTime = %v, want unset", out.Upgrade.LastSuccessfulCheckTime)
			}
			if tc.wantNext == nil && out.Upgrade.NextCheckTime != nil && !out.Upgrade.NextCheckTime.Equal(tc.firstAttempt) {
				t.Errorf("nextCheckTime = %v, want it left alone", out.Upgrade.NextCheckTime)
			}
			if tc.wantNext != nil {
				assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, *tc.wantNext)
			}
			if out.WakeAfter != tc.wantWake {
				t.Errorf("WakeAfter = %s, want %s", out.WakeAfter, tc.wantWake)
			}
		})
	}
}

func TestReconcileBootstrapFailureWithAScheduleWaitsForTheNextSlot(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		firstAttempt *metav1.Time
	}{
		{"no dated file", ErrNoExtractFound, nil},
		{"transport failure after the hour", errors.New("timeout"), metaTime(now.Add(-2 * time.Hour))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{err: tc.err}
			dep := trackingDeployment()
			dep.Status.Upgrade.NextCheckTime = tc.firstAttempt

			out := reconcile(t, newHandler(resolver), dep)

			if out.Phase != UpgradeUnresolved {
				t.Errorf("phase = %s, want Unresolved", out.Phase)
			}
			assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
			assertWakeAt(t, out, nextSlot)
		})
	}
}

func TestReconcileFrozenNeverCallsUpstream(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Spec.Upgrade = nil
	dep.Status.Upgrade.NextCheckTime = nil

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeFrozen || resolver.calls != 0 || out.WakeAfter != 0 {
		t.Errorf("phase %s, %d calls, wake %s; want Frozen, no call, no wake", out.Phase, resolver.calls, out.WakeAfter)
	}
	if out.Upgrade.SourceDate != servedDate {
		t.Errorf("sourceDate = %q, want the known date %q kept", out.Upgrade.SourceDate, servedDate)
	}
}

func TestReconcileUnpinnedSeedsFromTheServedDate(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade = osrmv1alpha1.UpgradeStatus{}

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeTracking || resolver.calls != 0 {
		t.Errorf("phase %s after %d calls; want Tracking with no call", out.Phase, resolver.calls)
	}
	if out.Upgrade.SourceDate != servedDate {
		t.Errorf("sourceDate = %q, want the served date %q", out.Upgrade.SourceDate, servedDate)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
	assertWakeAt(t, out, nextSlot)
}

func TestReconcileKnownDateNeverFallsBelowTheServedDate(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.SourceDate = olderDate

	out := reconcile(t, newHandler(resolver), dep)

	if out.Upgrade.SourceDate != servedDate || resolver.calls != 0 {
		t.Errorf("sourceDate = %q after %d calls, want the served date %q with no call", out.Upgrade.SourceDate, resolver.calls, servedDate)
	}
}

func TestReconcileTrackingNotDueOnlyWaits(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeTracking || resolver.calls != 0 {
		t.Errorf("phase %s after %d calls; want Tracking with no call", out.Phase, resolver.calls)
	}
	if out.Upgrade != dep.Status.Upgrade {
		t.Errorf("Upgrade = %+v, want it unchanged", out.Upgrade)
	}
	assertWakeAt(t, out, nextSlot)
}

func TestReconcileLowersNextCheckWhenTheScheduleMovesEarlier(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(nextSlot.Add(24 * time.Hour))

	out := reconcile(t, newHandler(resolver), dep)

	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
	if resolver.calls != 0 {
		t.Errorf("lowering the anchor called upstream %d times, want none", resolver.calls)
	}
}

func TestReconcileTickAdoptsANewerDate(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeTracking || resolver.calls != 1 {
		t.Errorf("phase %s after %d calls; want Tracking after one call", out.Phase, resolver.calls)
	}
	if out.Upgrade.SourceDate != newerDate {
		t.Errorf("sourceDate = %q, want %q", out.Upgrade.SourceDate, newerDate)
	}
	assertTime(t, "lastCheckTime", out.Upgrade.LastCheckTime, now)
	assertTime(t, "lastSuccessfulCheckTime", out.Upgrade.LastSuccessfulCheckTime, now)
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
	assertWakeAt(t, out, nextSlot)
	if out.FailureDetail != "" {
		t.Errorf("FailureDetail = %q, want empty", out.FailureDetail)
	}
}

func TestReconcileTickKeepsTheKnownDateWhenUpstreamIsNotNewer(t *testing.T) {
	for _, date := range []string{servedDate, olderDate} {
		resolver := &fakeResolver{date: date}
		dep := servingDeployment()
		dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))

		out := reconcile(t, newHandler(resolver), dep)

		if out.Upgrade.SourceDate != servedDate {
			t.Errorf("resolved %q: sourceDate = %q, want %q kept", date, out.Upgrade.SourceDate, servedDate)
		}
		assertTime(t, "lastSuccessfulCheckTime", out.Upgrade.LastSuccessfulCheckTime, now)
		assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
	}
}

func TestReconcileDueCheckWaitsWhileAnUpgradeIsInFlight(t *testing.T) {
	for _, tc := range []struct {
		reason    osrmv1alpha1.OSRMDeploymentConditionReason
		wantCalls int
	}{
		{osrmv1alpha1.DeployReasonBuildingDataset, 0},
		{osrmv1alpha1.DeployReasonRollingOut, 0},
		{osrmv1alpha1.DeployReasonSwapFailed, 1},
		{osrmv1alpha1.DeployReasonTargetDatasetFailed, 1},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := withUpToDateReason(servingDeployment(), tc.reason)
			due := now.Add(-time.Minute)
			dep.Status.Upgrade.NextCheckTime = metaTime(due)

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", resolver.calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 {
				assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, due)
				if out.WakeAfter != 0 || out.Phase != UpgradeTracking {
					t.Errorf("deferred check wakes after %s in phase %s; want no wake, Tracking", out.WakeAfter, out.Phase)
				}
			}
		})
	}
}

// At spec.serving.replicas 0 a due check is deferred, like one deferred by a build
// in flight: the slot stays armed.
func TestReconcileNoCheckAtZero(t *testing.T) {
	scheduledDue := func() *osrmv1alpha1.OSRMDeployment {
		dep := servingDeployment()
		dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))
		return dep
	}
	engineBump := func() *osrmv1alpha1.OSRMDeployment {
		dep := servingDeployment()
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = bumpedEngine
		dep.Spec.Upgrade = nil
		return dep
	}
	for _, tc := range []struct {
		name     string
		dep      func() *osrmv1alpha1.OSRMDeployment
		wantNext time.Time
	}{
		{"a due scheduled check is deferred", scheduledDue, now.Add(-time.Minute)},
		{"an engine bump's check is deferred", engineBump, now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := tc.dep()
			dep.Spec.Serving.Replicas = ptr.To(int32(0))

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != 0 {
				t.Errorf("calls = %d, want none at zero", resolver.calls)
			}
			assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, tc.wantNext)
		})
	}
}

// The first-date lookup of a deployment with nothing known is not a check, so it
// runs at zero too: there is nothing to build without it.
func TestReconcileFirstDateLookupRunsAtZero(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := trackingDeployment()
	dep.Spec.Serving.Replicas = ptr.To(int32(0))

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 1 || out.Upgrade.SourceDate != newerDate {
		t.Errorf("%d calls, sourceDate %q; want one call adopting %q", resolver.calls, out.Upgrade.SourceDate, newerDate)
	}
}

// A slot that came due at zero is checked on the first pass above zero, not at the
// slot after it.
func TestReconcileSlotMissedAtZeroIsCheckedOnTheScaleUp(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))
	dep.Spec.Serving.Replicas = ptr.To(int32(0))
	h := newHandler(resolver)

	dep.Status.Upgrade = reconcile(t, h, dep).Upgrade
	dep.Spec.Serving.Replicas = ptr.To(int32(1))
	out := reconcile(t, h, dep)

	if resolver.calls != 1 || out.Upgrade.SourceDate != newerDate {
		t.Errorf("calls = %d, sourceDate = %q; want one check adopting %s", resolver.calls,
			out.Upgrade.SourceDate, newerDate)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
}

func TestReconcileTickFailureRetriesForAnHourAfterItsSlot(t *testing.T) {
	transport := errors.New("dial tcp: i/o timeout")
	for _, tc := range []struct {
		name     string
		err      error
		slot     time.Time
		wantNext time.Time
		wantWake time.Duration
	}{
		{"transport failure inside the hour keeps the slot", transport, now.Add(-time.Minute), now.Add(-time.Minute), RetryInterval},
		{"no dated file moves to the next slot at once", ErrNoExtractFound, now.Add(-time.Minute), nextSlot, nextSlot.Sub(now) + wakeSlack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{err: tc.err}
			dep := servingDeployment()
			dep.Status.Upgrade.NextCheckTime = metaTime(tc.slot)
			lastSuccess := dep.Status.Upgrade.LastSuccessfulCheckTime

			out := reconcile(t, newHandler(resolver), dep)

			if out.Phase != UpgradeCheckFailed || !strings.Contains(out.FailureDetail, tc.err.Error()) {
				t.Errorf("phase %s with detail %q; want CheckFailed carrying %q", out.Phase, out.FailureDetail, tc.err)
			}
			if out.Upgrade.SourceDate != servedDate {
				t.Errorf("sourceDate = %q, want %q kept", out.Upgrade.SourceDate, servedDate)
			}
			assertTime(t, "lastCheckTime", out.Upgrade.LastCheckTime, now)
			assertTime(t, "lastSuccessfulCheckTime", out.Upgrade.LastSuccessfulCheckTime, lastSuccess.Time)
			assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, tc.wantNext)
			if out.WakeAfter != tc.wantWake {
				t.Errorf("WakeAfter = %s, want %s", out.WakeAfter, tc.wantWake)
			}
		})
	}
}

func TestReconcileMissedPeriodsRunOneCheck(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-72 * time.Hour))

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 1 {
		t.Errorf("calls = %d, want one for three missed slots", resolver.calls)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
}

func TestReconcileEngineBumpRunsACheckAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		specEngine  string
		generation  int64
		inFlight    bool
		wantCalls   int
		wantNewDate bool
	}{
		{"new generation with a different engine", bumpedEngine, 2, false, 1, true},
		{"new generation with the same engine", servedEngine, 2, false, 0, false},
		{"old generation with a different engine", bumpedEngine, 1, false, 0, false},
		{"engine bump while a build is in flight", bumpedEngine, 2, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := servingDeployment()
			dep.Generation = tc.generation
			dep.Spec.Dataset.BackendVersion = tc.specEngine
			if tc.inFlight {
				withUpToDateReason(dep, osrmv1alpha1.DeployReasonBuildingDataset)
			}

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", resolver.calls, tc.wantCalls)
			}
			if got := out.Upgrade.SourceDate == newerDate; got != tc.wantNewDate {
				t.Errorf("sourceDate = %q, adopted newer = %v, want %v", out.Upgrade.SourceDate, got, tc.wantNewDate)
			}
		})
	}
}

func TestReconcileInvalidScheduleArmsNothing(t *testing.T) {
	for _, schedule := range []string{"0 0 31 2 *", "TZ=UTC 0 3 * * *"} {
		resolver := &fakeResolver{date: newerDate}
		dep := servingDeployment()
		dep.Spec.Upgrade.Schedule = schedule

		out := reconcile(t, newHandler(resolver), dep)

		if out.Phase != UpgradeInvalidSchedule || out.FailureDetail == "" {
			t.Errorf("%q: phase %s with detail %q; want InvalidSchedule with a detail", schedule, out.Phase, out.FailureDetail)
		}
		if out.Upgrade.NextCheckTime != nil || out.WakeAfter != 0 || resolver.calls != 0 {
			t.Errorf("%q: armed %v, wake %s, calls %d; want none", schedule, out.Upgrade.NextCheckTime, out.WakeAfter, resolver.calls)
		}
		if out.Upgrade.SourceDate != servedDate {
			t.Errorf("%q: sourceDate = %q, want %q kept", schedule, out.Upgrade.SourceDate, servedDate)
		}
	}
}

func TestUpgradeInFlight(t *testing.T) {
	for reason, want := range map[osrmv1alpha1.OSRMDeploymentConditionReason]bool{
		osrmv1alpha1.DeployReasonBuildingDataset:     true,
		osrmv1alpha1.DeployReasonRollingOut:          true,
		osrmv1alpha1.DeployReasonUpToDate:            false,
		osrmv1alpha1.DeployReasonSwapFailed:          false,
		osrmv1alpha1.DeployReasonTargetDatasetFailed: false,
	} {
		if got := UpgradeInFlight(withUpToDateReason(trackingDeployment(), reason)); got != want {
			t.Errorf("UpgradeInFlight(%s) = %v, want %v", reason, got, want)
		}
	}
	if UpgradeInFlight(trackingDeployment()) {
		t.Error("UpgradeInFlight with no condition = true, want false")
	}
}

func TestReconcileFailedCheckWaitsForTheRetryInterval(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.LastCheckTime = metaTime(now.Add(-time.Minute))
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-6 * time.Minute))

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 0 || out.Phase != UpgradeCheckFailed || out.FailureDetail != "" {
		t.Errorf("%d calls, phase %s, detail %q; want no call, CheckFailed, no new detail", resolver.calls, out.Phase, out.FailureDetail)
	}
	if out.WakeAfter != RetryInterval-time.Minute {
		t.Errorf("WakeAfter = %s, want the rest of the retry interval", out.WakeAfter)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, now.Add(-6*time.Minute))
}

func TestReconcileFailedBootstrapWaitsForTheRetryInterval(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := trackingDeployment()
	dep.Status.Upgrade = osrmv1alpha1.UpgradeStatus{
		LastCheckTime: metaTime(now.Add(-time.Minute)), NextCheckTime: metaTime(now.Add(-time.Minute)),
	}

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 0 || out.Phase != UpgradeUnresolved || out.FailureDetail != "" {
		t.Errorf("%d calls, phase %s, detail %q; want no call, Unresolved, no new detail", resolver.calls, out.Phase, out.FailureDetail)
	}
	if out.WakeAfter != RetryInterval-time.Minute {
		t.Errorf("WakeAfter = %s, want the rest of the retry interval", out.WakeAfter)
	}
}

func TestReconcileNotDueAfterAFailedCheckStaysFailed(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Status.Upgrade.LastCheckTime = metaTime(now.Add(-2 * time.Hour))

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 0 || out.Phase != UpgradeCheckFailed || out.FailureDetail != "" {
		t.Errorf("%d calls, phase %s, detail %q; want no call, CheckFailed kept, no new detail", resolver.calls, out.Phase, out.FailureDetail)
	}
	assertWakeAt(t, out, nextSlot)
}

func TestReconcileEngineBumpSurvivesDeferralAndFailure(t *testing.T) {
	t.Run("deferred bump is checked on the next free pass", func(t *testing.T) {
		resolver := &fakeResolver{date: newerDate}
		dep := withUpToDateReason(servingDeployment(), osrmv1alpha1.DeployReasonBuildingDataset)
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = bumpedEngine

		out := reconcile(t, newHandler(resolver), dep)
		if resolver.calls != 0 {
			t.Fatalf("deferred bump called upstream %d times, want none", resolver.calls)
		}
		assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, now)

		dep.Status.Upgrade = out.Upgrade
		dep.Status.ObservedGeneration = 2
		dep.Status.Conditions = nil
		out = reconcile(t, newHandler(resolver), dep)
		if resolver.calls != 1 || out.Upgrade.SourceDate != newerDate {
			t.Errorf("%d calls, sourceDate %q; want one call adopting %q", resolver.calls, out.Upgrade.SourceDate, newerDate)
		}
	})
	t.Run("failed bump check retries in five minutes", func(t *testing.T) {
		resolver := &fakeResolver{err: errors.New("timeout")}
		dep := servingDeployment()
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = bumpedEngine

		out := reconcile(t, newHandler(resolver), dep)

		if out.Phase != UpgradeCheckFailed || out.WakeAfter != RetryInterval {
			t.Errorf("phase %s, wake %s; want CheckFailed retrying in %s", out.Phase, out.WakeAfter, RetryInterval)
		}
		assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, now)
	})
}

func TestReconcileLateFirstAttemptGetsItsOwnRetryWindow(t *testing.T) {
	resolver := &fakeResolver{err: errors.New("timeout")}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-3 * time.Hour))

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeCheckFailed || out.WakeAfter != RetryInterval {
		t.Errorf("phase %s, wake %s; want CheckFailed retrying in %s", out.Phase, out.WakeAfter, RetryInterval)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, now)
}

func TestReconcileFrozenEngineBumpChecksOnce(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Spec.Upgrade = nil
	dep.Status.Upgrade.NextCheckTime = nil
	dep.Generation = 2
	dep.Spec.Dataset.BackendVersion = bumpedEngine

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 1 || out.Phase != UpgradeFrozen || out.Upgrade.SourceDate != newerDate {
		t.Errorf("%d calls, phase %s, sourceDate %q; want one call, Frozen, %q", resolver.calls, out.Phase, out.Upgrade.SourceDate, newerDate)
	}
	if out.Upgrade.NextCheckTime != nil || out.WakeAfter != 0 {
		t.Errorf("frozen bump armed %v with wake %s; want nothing armed", out.Upgrade.NextCheckTime, out.WakeAfter)
	}
}

func TestReconcileFrozenClearsALeftoverAnchor(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := servingDeployment()
	dep.Spec.Upgrade = nil

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 0 || out.Phase != UpgradeFrozen || out.Upgrade.NextCheckTime != nil {
		t.Errorf("%d calls, phase %s, anchor %v; want no call, Frozen, anchor cleared", resolver.calls, out.Phase, out.Upgrade.NextCheckTime)
	}
}

func TestReconcileRetriesStopAnHourAfterTheSlot(t *testing.T) {
	resolver := &fakeResolver{err: errors.New("timeout")}
	dep := servingDeployment()
	dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-2 * time.Hour))
	dep.Status.Upgrade.LastCheckTime = metaTime(now.Add(-6 * time.Minute))

	out := reconcile(t, newHandler(resolver), dep)

	if out.Phase != UpgradeCheckFailed || resolver.calls != 1 {
		t.Errorf("phase %s after %d calls; want CheckFailed after one call", out.Phase, resolver.calls)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, nextSlot)
	assertWakeAt(t, out, nextSlot)
}

func TestReconcileFrozenEngineBumpSurvivesDeferral(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := withUpToDateReason(servingDeployment(), osrmv1alpha1.DeployReasonBuildingDataset)
	dep.Spec.Upgrade = nil
	dep.Status.Upgrade.NextCheckTime = nil
	dep.Generation = 2
	dep.Spec.Dataset.BackendVersion = bumpedEngine

	out := reconcile(t, newHandler(resolver), dep)
	if resolver.calls != 0 || out.Phase != UpgradeFrozen {
		t.Fatalf("deferred frozen bump: %d calls, phase %s; want no call, Frozen", resolver.calls, out.Phase)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, now)

	dep.Status.Upgrade = out.Upgrade
	dep.Status.ObservedGeneration = 2
	dep.Status.Conditions = nil
	out = reconcile(t, newHandler(resolver), dep)
	if resolver.calls != 1 || out.Upgrade.SourceDate != newerDate || out.Upgrade.NextCheckTime != nil {
		t.Errorf("next free pass: %d calls, sourceDate %q, anchor %v; want one call adopting %q and no anchor",
			resolver.calls, out.Upgrade.SourceDate, out.Upgrade.NextCheckTime, newerDate)
	}
}

func TestReconcileRemovingTheScheduleDropsADeferredSlot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int32
		upToDate osrmv1alpha1.OSRMDeploymentConditionReason
	}{
		{"deferred by the rollout", 1, osrmv1alpha1.DeployReasonRollingOut},
		{"deferred at zero", 0, osrmv1alpha1.DeployReasonUpToDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := withTrackingCondition(withUpToDateReason(servingDeployment(), tc.upToDate))
			dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))
			dep.Spec.Serving.Replicas = ptr.To(tc.replicas)
			dep.Spec.Upgrade = nil
			dep.Generation = 2 // the removal bumps the generation too; the signal is the condition

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != 0 || out.Phase != UpgradeFrozen || out.Upgrade.NextCheckTime != nil {
				t.Errorf("%d calls, phase %s, anchor %v; want no call, Frozen, anchor dropped",
					resolver.calls, out.Phase, out.Upgrade.NextCheckTime)
			}
		})
	}
}

// The case the fix exists for: an edit that is not the schedule — a replicas edit
// by hand today, a scale write once the subresource lands — coalesces into a pass
// whose check is owed but deferred by a build, and the anchor has to survive it.
func TestReconcileDeferredAnchorSurvivesANonScheduleEdit(t *testing.T) {
	resolver := &fakeResolver{date: newerDate}
	dep := withUpToDateReason(servingDeployment(), osrmv1alpha1.DeployReasonBuildingDataset)
	dep.Spec.Upgrade = nil
	dep.Generation = 2 // spec.serving.replicas was edited, the schedule was not
	due := now.Add(-time.Minute)
	dep.Status.Upgrade.NextCheckTime = metaTime(due)

	out := reconcile(t, newHandler(resolver), dep)

	if resolver.calls != 0 || out.Phase != UpgradeFrozen {
		t.Errorf("%d calls, phase %s; want no call, Frozen", resolver.calls, out.Phase)
	}
	assertTime(t, "nextCheckTime", out.Upgrade.NextCheckTime, due)
}

// Any spec write bumps the generation without touching the schedule, so the
// generation alone cannot tell a removed schedule from an unrelated edit.
func TestReconcileFrozenAnchorSurvivesAGenerationBumpThatIsNotAScheduleRemoval(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation int64
		tracked    bool
		specEngine string
		wantCalls  int
	}{
		{"replicas edit while a check is owed", 2, false, servedEngine, 1},
		{"removed schedule drops the check", 2, true, servedEngine, 0},
		{"engine bump keeps the check", 2, true, bumpedEngine, 1},
		{"no edit at all", 1, false, servedEngine, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{date: newerDate}
			dep := servingDeployment()
			dep.Spec.Upgrade = nil
			dep.Spec.Dataset.BackendVersion = tc.specEngine
			dep.Generation = tc.generation
			dep.Status.Upgrade.NextCheckTime = metaTime(now.Add(-time.Minute))
			if tc.tracked {
				withTrackingCondition(dep)
			}

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != tc.wantCalls || out.Phase != UpgradeFrozen {
				t.Errorf("%d calls, phase %s; want %d calls, Frozen", resolver.calls, out.Phase, tc.wantCalls)
			}
			if out.Upgrade.NextCheckTime != nil {
				t.Errorf("anchor = %v, want it consumed", out.Upgrade.NextCheckTime)
			}
		})
	}
}

func TestReconcileGivenUpBootstrapWaits(t *testing.T) {
	failed := osrmv1alpha1.UpgradeStatus{LastCheckTime: metaTime(now.Add(-RetryInterval))}
	for _, tc := range []struct {
		name      string
		schedule  *osrmv1alpha1.UpgradeSpec
		anchor    *metav1.Time
		gen       int64
		wantCalls int
		wantWake  time.Duration
	}{
		{"no schedule waits for a spec edit", nil, nil, 1, 0, 0},
		{"no schedule, spec edited, resolves again", nil, nil, 2, 1, 0},
		{"schedule waits for the next slot", &osrmv1alpha1.UpgradeSpec{Schedule: dailyAtThree}, metaTime(nextSlot), 1, 0, nextSlot.Sub(now) + wakeSlack},
		{"schedule, slot reached, resolves again", &osrmv1alpha1.UpgradeSpec{Schedule: dailyAtThree}, metaTime(now.Add(-time.Minute)), 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{err: ErrNoExtractFound}
			dep := trackingDeployment()
			dep.Spec.Upgrade = tc.schedule
			dep.Generation = tc.gen
			dep.Status.Upgrade = failed
			dep.Status.Upgrade.NextCheckTime = tc.anchor

			out := reconcile(t, newHandler(resolver), dep)

			if resolver.calls != tc.wantCalls || out.Phase != UpgradeUnresolved {
				t.Errorf("%d calls, phase %s; want %d calls, Unresolved", resolver.calls, out.Phase, tc.wantCalls)
			}
			if tc.wantCalls == 0 && out.WakeAfter != tc.wantWake {
				t.Errorf("WakeAfter = %s, want %s", out.WakeAfter, tc.wantWake)
			}
		})
	}
}
