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
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// UpgradePhase is what the tracking step decided on this pass.
type UpgradePhase string

const (
	// UpgradePinned means spec.dataset.sourceDate is set; the schedule is inert.
	UpgradePinned UpgradePhase = "Pinned"
	// UpgradeFrozen means no pin and no schedule: the known date stays.
	UpgradeFrozen UpgradePhase = "Frozen"
	// UpgradeTracking means the schedule is live; a check ran or is armed.
	UpgradeTracking UpgradePhase = "Tracking"
	// UpgradeCheckFailed means a due check failed while a known date keeps serving.
	UpgradeCheckFailed UpgradePhase = "CheckFailed"
	// UpgradeInvalidSchedule means the schedule cannot produce a next slot.
	UpgradeInvalidSchedule UpgradePhase = "InvalidSchedule"
	// UpgradeUnresolved means nothing is served, no date is known, and the
	// resolution failed: there is nothing to build this pass.
	UpgradeUnresolved UpgradePhase = "Unresolved"
)

const (
	// RetryInterval is how often a failed check is retried inside its retry window.
	// It equals the controller's terminal poll so both cadences read the same.
	RetryInterval = 5 * time.Minute

	// retryWindow bounds the retries after a slot; then the check waits for the
	// next slot, or for a spec edit when there is no schedule.
	retryWindow = time.Hour

	// wakeSlack keeps a requeue from waking a hair before the slot it targets.
	wakeSlack = 100 * time.Millisecond

	// checkBudget bounds one whole check, all probes included, so a slow upstream
	// holds a reconcile worker for at most a minute.
	checkBudget = time.Minute
)

var errNoSlot = errors.New("schedule has no slot within the next five years")

// UpgradeOutcome is the tracking step's result. Upgrade is the status block to
// record as is. FailureDetail is set only on the pass whose check failed, so a
// warning is emitted once. WakeAfter is the duration to the next check, zero
// when nothing is armed or the check is deferred.
type UpgradeOutcome struct {
	Phase         UpgradePhase
	Upgrade       osrmv1alpha1.UpgradeStatus
	FailureDetail string
	WakeAfter     time.Duration
}

// UpgradeHandler owns the tracking step: which date to build and when to ask
// upstream again.
type UpgradeHandler struct {
	Resolver Resolver
	Clock    clock.Clock
}

// New returns a handler that resolves dates with resolver and reads time from c.
func New(resolver Resolver, c clock.Clock) *UpgradeHandler {
	return &UpgradeHandler{Resolver: resolver, Clock: c}
}

// Reconcile decides the effective date for this pass and runs a check when one
// is due. It never writes dep.
func (h *UpgradeHandler) Reconcile(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (UpgradeOutcome, error) {
	if dep.Spec.Dataset.SourceDate != "" {
		return UpgradeOutcome{Phase: UpgradePinned}, nil
	}
	now := h.Clock.Now()
	upgrade := dep.Status.Upgrade
	upgrade.SourceDate = max(upgrade.SourceDate, dep.Status.Served.SourceDate)

	if upgrade.SourceDate == "" {
		if err := h.bootstrap(ctx, dep, &upgrade, now); err != nil {
			return h.unresolved(dep, upgrade, now, err), nil
		}
	}
	if dep.Spec.Upgrade == nil {
		return UpgradeOutcome{Phase: UpgradeFrozen, Upgrade: upgrade}, nil
	}

	schedule, err := ParseSchedule(*dep.Spec.Upgrade)
	if err != nil {
		return invalidSchedule(upgrade, err), nil
	}
	next := schedule.Next(now)
	if next.IsZero() {
		return invalidSchedule(upgrade, errNoSlot), nil
	}
	if upgrade.NextCheckTime == nil || next.Before(upgrade.NextCheckTime.Time) {
		upgrade.NextCheckTime = &metav1.Time{Time: next}
	}

	due := !now.Before(upgrade.NextCheckTime.Time) || engineBumped(dep)
	if !due {
		return UpgradeOutcome{Phase: UpgradeTracking, Upgrade: upgrade, WakeAfter: wakeAfter(now, upgrade.NextCheckTime.Time)}, nil
	}
	if retryAt, waiting := retryPending(upgrade, now); waiting {
		return UpgradeOutcome{Phase: UpgradeCheckFailed, Upgrade: upgrade, WakeAfter: retryAt.Sub(now)}, nil
	}
	if UpgradeInFlight(dep) {
		return UpgradeOutcome{Phase: UpgradeTracking, Upgrade: upgrade}, nil
	}
	return h.check(ctx, dep, upgrade, now, next), nil
}

// retryPending is true between a failed check and its retry, so a pass woken by
// a watch event does not probe upstream again early. The last check failed when
// it is later than the last successful one.
func retryPending(upgrade osrmv1alpha1.UpgradeStatus, now time.Time) (time.Time, bool) {
	last, success := upgrade.LastCheckTime, upgrade.LastSuccessfulCheckTime
	if last == nil || (success != nil && !last.After(success.Time)) {
		return time.Time{}, false
	}
	retryAt := last.Add(RetryInterval)
	return retryAt, now.Before(retryAt)
}

// bootstrap resolves the first date for a deployment that has nothing served
// and nothing known. It runs regardless of the schedule.
func (h *UpgradeHandler) bootstrap(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade *osrmv1alpha1.UpgradeStatus, now time.Time) error {
	upgrade.LastCheckTime = &metav1.Time{Time: now}
	date, err := h.resolve(ctx, dep)
	if err != nil {
		return err
	}
	upgrade.SourceDate = date
	upgrade.LastSuccessfulCheckTime = &metav1.Time{Time: now}
	upgrade.NextCheckTime = nil
	return nil
}

// unresolved reports a failed bootstrap. The first attempt is the slot the retry
// window counts from.
func (h *UpgradeHandler) unresolved(dep *osrmv1alpha1.OSRMDeployment, upgrade osrmv1alpha1.UpgradeStatus,
	now time.Time, err error) UpgradeOutcome {
	if upgrade.NextCheckTime == nil {
		upgrade.NextCheckTime = &metav1.Time{Time: now}
	}
	out := UpgradeOutcome{Phase: UpgradeUnresolved, FailureDetail: err.Error()}
	if retryable(err, upgrade.NextCheckTime.Time, now) {
		out.WakeAfter = RetryInterval
	} else if next, ok := scheduledSlot(dep, now); ok {
		upgrade.NextCheckTime = &metav1.Time{Time: next}
		out.WakeAfter = wakeAfter(now, next)
	} else {
		upgrade.NextCheckTime = nil
	}
	out.Upgrade = upgrade
	return out
}

// check runs a due check. A newer date becomes the known date; an equal or older
// one changes nothing. A failure keeps the slot for the retry window.
func (h *UpgradeHandler) check(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade osrmv1alpha1.UpgradeStatus, now, next time.Time) UpgradeOutcome {
	upgrade.LastCheckTime = &metav1.Time{Time: now}
	date, err := h.resolve(ctx, dep)
	if err != nil {
		out := UpgradeOutcome{Phase: UpgradeCheckFailed, FailureDetail: err.Error()}
		if retryable(err, upgrade.NextCheckTime.Time, now) {
			out.WakeAfter = RetryInterval
		} else {
			upgrade.NextCheckTime = &metav1.Time{Time: next}
			out.WakeAfter = wakeAfter(now, next)
		}
		out.Upgrade = upgrade
		return out
	}
	upgrade.SourceDate = max(upgrade.SourceDate, date)
	upgrade.LastSuccessfulCheckTime = &metav1.Time{Time: now}
	upgrade.NextCheckTime = &metav1.Time{Time: next}
	return UpgradeOutcome{Phase: UpgradeTracking, Upgrade: upgrade, WakeAfter: wakeAfter(now, next)}
}

func (h *UpgradeHandler) resolve(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	return h.Resolver.LatestSourceDate(ctx, dep.Spec.Dataset.Region)
}

// retryable is true for a transport or status failure still inside the retry
// window of its slot. A missing file is never retried before the next slot.
func retryable(err error, slot, now time.Time) bool {
	return !errors.Is(err, ErrNoSnapshotFound) && now.Before(slot.Add(retryWindow))
}

func scheduledSlot(dep *osrmv1alpha1.OSRMDeployment, now time.Time) (time.Time, bool) {
	if dep.Spec.Upgrade == nil {
		return time.Time{}, false
	}
	schedule, err := ParseSchedule(*dep.Spec.Upgrade)
	if err != nil {
		return time.Time{}, false
	}
	next := schedule.Next(now)
	return next, !next.IsZero()
}

func invalidSchedule(upgrade osrmv1alpha1.UpgradeStatus, err error) UpgradeOutcome {
	upgrade.NextCheckTime = nil
	return UpgradeOutcome{Phase: UpgradeInvalidSchedule, Upgrade: upgrade, FailureDetail: err.Error()}
}

// engineBumped is true on the pass after a backendVersion edit on a deployment
// that serves another engine. The controller records observedGeneration after
// this step, so the previous value is still visible here.
func engineBumped(dep *osrmv1alpha1.OSRMDeployment) bool {
	served := dep.Status.Served.BackendVersion
	return dep.Generation != dep.Status.ObservedGeneration &&
		served != "" && served != dep.Spec.Dataset.BackendVersion
}

// UpgradeInFlight is true while a build or a rollout toward the target is in
// progress, read from the DatasetUpToDate reason the previous pass wrote. A due
// check waits for it so a tick does not cancel a build about to finish.
func UpgradeInFlight(dep *osrmv1alpha1.OSRMDeployment) bool {
	cond := meta.FindStatusCondition(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
	if cond == nil {
		return false
	}
	reason := osrmv1alpha1.OSRMDeploymentConditionReason(cond.Reason)
	return reason == osrmv1alpha1.DeployReasonBuildingDataset || reason == osrmv1alpha1.DeployReasonRollingOut
}

func wakeAfter(now, at time.Time) time.Duration {
	return at.Sub(now) + wakeSlack
}
