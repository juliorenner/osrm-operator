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
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/upgrade"
)

// Rows of the scheduled-upgrade contract (proposal 0005, T1–T17), black-box
// through Reconcile. The served date is unitOSRMDeployment's "260713".

const (
	dailySchedule     = "0 3 * * *"
	newerUpstreamDate = "260910"
	newestDate        = "260911"
	olderTrackedDate  = "260701"
)

// trackingNow is a Saturday noon in UTC; the next daily slot is the following 03:00.
var (
	trackingNow      = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	trackingNextSlot = time.Date(2026, 9, 13, 3, 0, 0, 0, time.UTC)
	errUpstreamDown  = errors.New("dial tcp: connection refused")
)

type stubResolver struct {
	date  string
	err   error
	calls int
}

func (s *stubResolver) LatestSourceDate(_ context.Context, _ string) (string, error) {
	s.calls++
	return s.date, s.err
}

// trackingReconciler is newDeployReconciler with an upstream stub and a clock
// frozen at trackingNow.
func trackingReconciler(c client.Client, s *runtime.Scheme, rec events.EventRecorder,
	resolver *stubResolver) *OSRMDeploymentReconciler {
	r := newDeployReconciler(c, s, rec)
	r.UpgradeHandler = upgrade.New(resolver, clocktesting.NewFakeClock(trackingNow))
	return r
}

func metaTime(t time.Time) *metav1.Time {
	return &metav1.Time{Time: t}
}

// builtDatasetForDate is a built owned dataset for a date other than the spec's,
// named as the deployment would name it when tracking that date.
func builtDatasetForDate(dep *osrmv1alpha1.OSRMDeployment, date string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDatasetWithSourceDate(dep, date)
	for _, condType := range []osrmv1alpha1.OSRMDatasetConditionName{osrmv1alpha1.ConditionReady, osrmv1alpha1.ConditionFinished} {
		meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
			Type: string(condType), Status: metav1.ConditionTrue,
			Reason: string(osrmv1alpha1.ReasonSucceeded), Message: "Dataset built",
		})
	}
	return ds
}

// trackingFixture is a deployment serving its first dataset, unpinned, on a daily
// schedule, with the tracked date equal to the served one and a check due now.
func trackingFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	live = liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	dep.Generation, dep.Status.ObservedGeneration = 1, 1
	dep.Spec.Dataset.SourceDate = ""
	dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
	dep.Status.Upgrade = osrmv1alpha1.UpgradeStatus{
		SourceDate:              servedDS.Spec.SourceDate,
		LastCheckTime:           metaTime(trackingNow.Add(-24 * time.Hour)),
		LastSuccessfulCheckTime: metaTime(trackingNow.Add(-24 * time.Hour)),
		NextCheckTime:           metaTime(trackingNow.Add(-time.Minute)),
	}
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionTrue,
		Reason: string(osrmv1alpha1.DeployReasonUpToDate), ObservedGeneration: 1,
	})
	return dep, servedDS, live
}

func ownedDatasetDates(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) map[string]*osrmv1alpha1.OSRMDataset {
	t.Helper()
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	byDate := make(map[string]*osrmv1alpha1.OSRMDataset, len(list.Items))
	for i := range list.Items {
		if metav1.IsControlledBy(&list.Items[i], dep) {
			byDate[list.Items[i].Spec.SourceDate] = &list.Items[i]
		}
	}
	return byDate
}

func assertUpstreamTracking(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	status metav1.ConditionStatus, reason osrmv1alpha1.OSRMDeploymentConditionReason) *metav1.Condition {
	t.Helper()
	cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions, string(osrmv1alpha1.DeployConditionUpstreamTracking))
	if cond == nil {
		t.Fatalf("UpstreamTracking condition missing, want %s/%s", status, reason)
	}
	if cond.Status != status || cond.Reason != string(reason) {
		t.Errorf("UpstreamTracking = %s/%s, want %s/%s", cond.Status, cond.Reason, status, reason)
	}
	return cond
}

func assertNoUpstreamTracking(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	if cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions,
		string(osrmv1alpha1.DeployConditionUpstreamTracking)); cond != nil {
		t.Errorf("UpstreamTracking = %s/%s, want the condition absent", cond.Status, cond.Reason)
	}
}

func assertWakesAt(t *testing.T, res ctrl.Result, at time.Time) {
	t.Helper()
	if got := trackingNow.Add(res.RequeueAfter); !got.Equal(at.Add(100 * time.Millisecond)) {
		t.Errorf("RequeueAfter wakes at %s, want %s plus the slack", got, at)
	}
}

// T1: a new unpinned deployment resolves its first date and builds it.
func TestDeployBootstrapResolvesTheFirstDate(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Dataset.SourceDate = ""
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok := ownedDatasetDates(t, c, dep)[newerUpstreamDate]; !ok || resolver.calls != 1 {
		t.Errorf("dataset for %s created = %v after %d calls; want created after one call", newerUpstreamDate, ok, resolver.calls)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertNoUpstreamTracking(t, c, dep)
	if got := getDeploy(t, c, dep).Status.Upgrade.SourceDate; got != newerUpstreamDate {
		t.Errorf("status.upgrade.sourceDate = %q, want %q", got, newerUpstreamDate)
	}
}

// T2: a failed bootstrap is a Ready blocker with nothing built and no
// DatasetUpToDate; a transport error polls, a missing file waits for a spec edit.
func TestDeployBootstrapFailureBlocksReady(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantWake time.Duration
	}{
		{"transport error retries", errUpstreamDown, upgrade.RetryInterval},
		{"no dated file waits for a spec edit", upgrade.ErrNoSnapshotFound, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := unitOSRMDeployment()
			dep.Spec.Dataset.SourceDate = ""
			resolver := &stubResolver{err: tc.err}

			s := deployUnitScheme(t)
			rec := events.NewFakeRecorder(10)
			c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()

			res, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(ownedDatasetDates(t, c, dep)) != 0 {
				t.Error("a failed bootstrap created a dataset")
			}
			assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
			if cond := meta.FindStatusCondition(getDeploy(t, c, dep).Status.Conditions,
				string(osrmv1alpha1.DeployConditionDatasetUpToDate)); cond != nil {
				t.Errorf("DatasetUpToDate = %s/%s, want not written", cond.Status, cond.Reason)
			}
			assertNoServingDeployment(t, c, dep)
			if e := drainEvent(rec); !strings.Contains(e, string(EventUpstreamCheckFailed)) {
				t.Errorf("event = %q, want %s", e, EventUpstreamCheckFailed)
			}
			if res.RequeueAfter != tc.wantWake {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, tc.wantWake)
			}
		})
	}
}

// T3: a tick that finds a newer date builds it while the old one keeps serving.
func TestDeployTickBuildsANewerDate(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, rec, resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	datasets := ownedDatasetDates(t, c, dep)
	if _, ok := datasets[newerUpstreamDate]; !ok || resolver.calls != 1 {
		t.Errorf("dataset for %s created = %v after %d calls; want created after one call", newerUpstreamDate, ok, resolver.calls)
	}
	assertDatasetExists(t, c, servedDS)
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
	tracked := getDeploy(t, c, dep).Status.Upgrade
	if tracked.SourceDate != newerUpstreamDate || !tracked.LastCheckTime.Time.Equal(trackingNow) ||
		!tracked.LastSuccessfulCheckTime.Time.Equal(trackingNow) || !tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
		t.Errorf("status.upgrade = %+v, want %s known, both checks now, next at %s", tracked, newerUpstreamDate, trackingNextSlot)
	}
	assertWakesAt(t, res, trackingNextSlot)
	if e := drainEvent(rec); e != "" {
		t.Errorf("unexpected event %q", e)
	}
}

// T4: a tick that finds the served date changes nothing but the timestamps.
func TestDeployTickWithTheSameDateChangesNothing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{date: servedDS.Spec.SourceDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	tracked := getDeploy(t, c, dep).Status.Upgrade
	if tracked.SourceDate != servedDS.Spec.SourceDate || !tracked.LastSuccessfulCheckTime.Time.Equal(trackingNow) ||
		!tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
		t.Errorf("status.upgrade = %+v, want the served date kept and the timestamps advanced", tracked)
	}
}

// T5: a due check waits while a rollout is in flight; the anchor is untouched.
func TestDeployDueCheckWaitsForARollout(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	meta.SetStatusCondition(&dep.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.DeployReasonRollingOut), ObservedGeneration: 1,
	})
	due := dep.Status.Upgrade.NextCheckTime.Time
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 {
		t.Errorf("upstream called %d times during a rollout, want none", resolver.calls)
	}
	if got := getDeploy(t, c, dep).Status.Upgrade.NextCheckTime; !got.Time.Equal(due) {
		t.Errorf("nextCheckTime = %s, want the due slot %s kept", got, due)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
}

// T6: a failed tick leaves serving untouched, reports once, and retries; a pass
// before the retry interval neither checks nor reports again.
func TestDeployTickFailureKeepsServing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, rec, resolver)

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	cond := assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
	if !strings.Contains(cond.Message, errUpstreamDown.Error()) {
		t.Errorf("message %q should carry the upstream error", cond.Message)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventUpstreamCheckFailed)) {
		t.Errorf("event = %q, want %s", e, EventUpstreamCheckFailed)
	}
	if res.RequeueAfter != upgrade.RetryInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, upgrade.RetryInterval)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolver.calls != 1 {
		t.Errorf("upstream called %d times, want the retry to wait for the interval", resolver.calls)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("the pass before the retry emitted %q, want nothing", e)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed)
}

// T7: without a schedule the served date never moves and nothing is reported.
func TestDeployFrozenNeverChecks(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Spec.Upgrade = nil
	dep.Status.Upgrade.NextCheckTime = nil
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("frozen pass called upstream %d times and returned %+v; want no call, no requeue", resolver.calls, res)
	}
	assertNoUpstreamTracking(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// T8: a serving edit while tracking rolls in place and never checks upstream.
func TestDeployServingEditWhileTrackingDoesNotCheck(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	dep.Generation = 2
	dep.Spec.Serving.Replicas = new(int32)
	*dep.Spec.Serving.Replicas = 2
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 {
		t.Errorf("a serving edit called upstream %d times, want none", resolver.calls)
	}
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 2 {
		t.Errorf("serving replicas = %d, want the edit applied in place", got)
	}
	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
}

// T9: an engine bump on an unpinned deployment resolves first and builds the
// newest date on the new engine; a pinned one rebuilds its pin with no check.
func TestDeployEngineBumpResolvesFirstWhenUnpinned(t *testing.T) {
	t.Run("unpinned", func(t *testing.T) {
		dep, servedDS, live := trackingFixture()
		dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = editedBackendVersion
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		ds, ok := ownedDatasetDates(t, c, dep)[newerUpstreamDate]
		if !ok || ds.Spec.BackendVersion != editedBackendVersion || resolver.calls != 1 {
			t.Errorf("dataset for %s on %s created = %v after %d calls; want created after one call",
				newerUpstreamDate, editedBackendVersion, ok, resolver.calls)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	})
	t.Run("pinned with a schedule", func(t *testing.T) {
		dep := unitOSRMDeployment()
		servedDS := builtDataset(dep)
		live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
		markServed(dep, servedDS)
		dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
		dep.Generation = 2
		dep.Spec.Dataset.BackendVersion = editedBackendVersion
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if resolver.calls != 0 {
			t.Errorf("pinned engine bump called upstream %d times, want none", resolver.calls)
		}
		rebuilt := ownedDataset(dep)
		if rebuilt.Name == servedDS.Name {
			t.Fatal("the engine bump did not change the target dataset name")
		}
		assertDatasetExists(t, c, rebuilt)
		assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
	})
}

// T10: pinning clears the tracking state and builds the pin; unpinning seeds the
// served date with no network call and arms the next slot.
func TestDeployPinAndUnpin(t *testing.T) {
	t.Run("pin", func(t *testing.T) {
		dep, servedDS, live := trackingFixture()
		dep.Generation = 2
		dep.Spec.Dataset.SourceDate = editedSourceDate
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got := getDeploy(t, c, dep).Status.Upgrade; got != (osrmv1alpha1.UpgradeStatus{}) || resolver.calls != 0 {
			t.Errorf("status.upgrade = %+v after %d calls, want cleared with no call", got, resolver.calls)
		}
		assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
		if _, ok := ownedDatasetDates(t, c, dep)[editedSourceDate]; !ok {
			t.Errorf("dataset for the pin %s was not created", editedSourceDate)
		}
	})
	t.Run("unpin", func(t *testing.T) {
		dep := unitOSRMDeployment()
		servedDS := builtDataset(dep)
		live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
		markServed(dep, servedDS)
		dep.Generation = 2
		dep.Spec.Dataset.SourceDate = ""
		dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

		res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		tracked := getDeploy(t, c, dep).Status.Upgrade
		if tracked.SourceDate != servedDS.Spec.SourceDate || resolver.calls != 0 {
			t.Errorf("status.upgrade.sourceDate = %q after %d calls, want the served date with no call", tracked.SourceDate, resolver.calls)
		}
		if tracked.NextCheckTime == nil || !tracked.NextCheckTime.Time.Equal(trackingNextSlot) {
			t.Errorf("nextCheckTime = %v, want %s", tracked.NextCheckTime, trackingNextSlot)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
		assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
		assertWakesAt(t, res, trackingNextSlot)
	})
}

// suppressedTrackingFixture is trackingFixture after a swap to a built target B
// (the tracked date) was given up on: SwapFailed persisted at the current generation.
func suppressedTrackingFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS, targetDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep, servedDS, live = trackingFixture()
	dep.Status.Upgrade.SourceDate = newerUpstreamDate
	targetDS = builtDatasetForDate(dep, newerUpstreamDate)
	markSwapFailed(dep)
	dep.Status.ObservedGeneration = dep.Generation
	return dep, servedDS, targetDS, live
}

// T11: a tick that resolves the failed date stays suppressed; a newer date releases
// the verdict through the ordinary BuildingDataset write.
func TestDeployTickAndAPersistedSwapVerdict(t *testing.T) {
	t.Run("same date stays suppressed", func(t *testing.T) {
		dep, servedDS, targetDS, live := suppressedTrackingFixture()
		resolver := &stubResolver{date: newerUpstreamDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonSwapFailed)
		if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(servedDS.Name) {
			t.Errorf("serving template restores %q, want the served dataset kept", got)
		}
	})
	t.Run("newer date builds and releases", func(t *testing.T) {
		dep, servedDS, targetDS, live := suppressedTrackingFixture()
		resolver := &stubResolver{date: newestDate}

		s := deployUnitScheme(t)
		c := deployFakeClientBuilder(s).
			WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

		if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if _, ok := ownedDatasetDates(t, c, dep)[newestDate]; !ok {
			t.Errorf("dataset for %s was not created", newestDate)
		}
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	})
}

// T17: a tick that lands on an already built dataset is not judged by the old
// verdict: the controller forgets it and rolls out.
func TestDeployTickToABuiltDatasetReleasesTheVerdict(t *testing.T) {
	dep, servedDS, failedTargetDS, live := suppressedTrackingFixture()
	// The repoint is about to happen: no replica runs the new template yet.
	live.Status.UpdatedReplicas = 0
	newest := builtDatasetForDate(dep, newestDate)
	resolver := &stubResolver{date: newestDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failedTargetDS, newest, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(newest.Name) {
		t.Errorf("serving template restores %q, want the newest dataset %q", got, newest.Name)
	}
}

// T12: a pinned deployment with a schedule reports Pinned and never checks.
func TestDeployPinnedWithAScheduleIsInert(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	dep.Spec.Upgrade = &osrmv1alpha1.UpgradeSpec{Schedule: dailySchedule}
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("pinned pass called upstream %d times and returned %+v; want no call, no requeue", resolver.calls, res)
	}
	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// T13: a schedule with no slot reports InvalidSchedule once and arms nothing.
func TestDeployInvalidScheduleArmsNothing(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Spec.Upgrade.Schedule = "0 0 31 2 *"
	dep.Status.Upgrade.NextCheckTime = nil
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, rec, resolver)

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertUpstreamTracking(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonInvalidSchedule)
	if e := drainEvent(rec); !strings.Contains(e, string(EventInvalidUpgradeSchedule)) {
		t.Errorf("event = %q, want %s", e, EventInvalidUpgradeSchedule)
	}
	if got := getDeploy(t, c, dep).Status.Upgrade.NextCheckTime; got != nil || resolver.calls != 0 || res != (ctrl.Result{}) {
		t.Errorf("armed %v, %d calls, result %+v; want nothing armed, no call, no requeue", got, resolver.calls, res)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("a second pass with the same invalid schedule emitted %q, want nothing", e)
	}
}

// T14: the requeue is the earliest of the blocker poll and the schedule wake.
func TestDeployRequeueTakesTheEarliestWake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     time.Time
		wantWake time.Duration
	}{
		{"schedule sooner than the poll", trackingNow.Add(2 * time.Minute), 2*time.Minute + 100*time.Millisecond},
		{"poll sooner than the schedule", trackingNow.Add(24 * time.Hour), terminalRequeueAfter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, servedDS, targetDS, live := suppressedTrackingFixture()
			dep.Status.Upgrade.NextCheckTime = metaTime(tc.next)
			resolver := &stubResolver{date: newerUpstreamDate}

			s := deployUnitScheme(t)
			c := deployFakeClientBuilder(s).
				WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).Build()

			res, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.RequeueAfter != tc.wantWake {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, tc.wantWake)
			}
		})
	}
}

// T15: a pinned resource from before scheduled upgrades is untouched: a second
// pass writes the same status, sends nothing upstream, and records no tracking.
func TestDeployPinnedResourceIsUntouchedByTracking(t *testing.T) {
	dep := unitOSRMDeployment()
	servedDS := builtDataset(dep)
	live := liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()
	r := trackingReconciler(c, s, events.NewFakeRecorder(10), resolver)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	before := getDeploy(t, c, dep).Status
	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	after := getDeploy(t, c, dep).Status

	if !reflect.DeepEqual(before, after) {
		t.Errorf("status changed between passes:\nbefore %+v\nafter  %+v", before, after)
	}
	if after.Upgrade != (osrmv1alpha1.UpgradeStatus{}) || resolver.calls != 0 {
		t.Errorf("status.upgrade = %+v after %d calls, want absent with no call", after.Upgrade, resolver.calls)
	}
	assertNoUpstreamTracking(t, c, dep)
}

// T16: a tracked date below the served date is rewritten to the served date and
// builds nothing.
func TestDeployTrackedDateBelowServedIsRewritten(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	dep.Status.Upgrade.SourceDate = olderTrackedDate
	dep.Status.Upgrade.NextCheckTime = metaTime(trackingNextSlot)
	resolver := &stubResolver{date: newerUpstreamDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Status.Upgrade.SourceDate; got != servedDS.Spec.SourceDate || resolver.calls != 0 {
		t.Errorf("status.upgrade.sourceDate = %q after %d calls, want the served date with no call", got, resolver.calls)
	}
	if got := len(ownedDatasetDates(t, c, dep)); got != 1 {
		t.Errorf("%d owned datasets, want only the served one", got)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// T18: a tick that moves the target also sweeps a terminally failed non-target dataset.
func TestDeployTickCollectsAFailedNonTargetDataset(t *testing.T) {
	dep, servedDS, live := trackingFixture()
	failed := ownedDatasetWithSourceDate(dep, "260901")
	for _, c := range []struct {
		typ    osrmv1alpha1.OSRMDatasetConditionName
		status metav1.ConditionStatus
	}{{osrmv1alpha1.ConditionReady, metav1.ConditionFalse}, {osrmv1alpha1.ConditionFinished, metav1.ConditionTrue}} {
		meta.SetStatusCondition(&failed.Status.Conditions, metav1.Condition{
			Type: string(c.typ), Status: c.status,
			Reason: string(osrmv1alpha1.ReasonSourceNotFound), Message: "upstream 404",
		})
	}
	resolver := &stubResolver{date: newestDate}

	s := deployUnitScheme(t)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live).Build()

	if _, err := reconcileDeploy(t, trackingReconciler(c, s, events.NewFakeRecorder(10), resolver), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDatasetGone(t, c, failed)
	assertDatasetExists(t, c, servedDS)
	if _, ok := ownedDatasetDates(t, c, dep)[newestDate]; !ok {
		t.Errorf("dataset for %s was not created", newestDate)
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	assertUpstreamTracking(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking)
}

// A pass inside the bootstrap retry window neither probes again nor repeats the
// event; the persisted Ready message is kept.
func TestDeployBootstrapRetryWaitsForTheInterval(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Dataset.SourceDate = ""
	resolver := &stubResolver{err: errUpstreamDown}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).WithObjects(dep, wffcStorageClass(), defaultSnapshotClass()).Build()
	r := trackingReconciler(c, s, rec, resolver)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	drainEvent(rec)
	first := deployReadyCondition(t, c, dep).Message

	res, err := reconcileDeploy(t, r, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolver.calls != 1 {
		t.Errorf("upstream called %d times, want the retry to wait for the interval", resolver.calls)
	}
	if e := drainEvent(rec); e != "" {
		t.Errorf("the waiting pass emitted %q, want nothing", e)
	}
	if got := deployReadyCondition(t, c, dep); got.Reason != string(osrmv1alpha1.DeployReasonUpstreamCheckFailed) || got.Message != first {
		t.Errorf("Ready = %s: %q, want UpstreamCheckFailed with the first message %q kept", got.Reason, got.Message, first)
	}
	if res.RequeueAfter != upgrade.RetryInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, upgrade.RetryInterval)
	}
}
