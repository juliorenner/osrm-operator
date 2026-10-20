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
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
)

// Rows of the scheduled-upgrade contract that change what the deployment tracks:
// an engine bump, pinning and unpinning, a persisted swap verdict, the requeue,
// and resources from before scheduled upgrades. The tick rows themselves live in
// osrmdeployment_controller_upgrade_test.go.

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

		if resolver.calls != 1 {
			t.Fatalf("upstream called %d times, want the due check to run", resolver.calls)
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
