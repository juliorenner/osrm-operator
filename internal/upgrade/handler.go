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
	"k8s.io/utils/ptr"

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
	RetryInterval = 5 * time.Minute

	// retryWindow bounds the retries after a slot; then the check waits for the
	// next slot, or for a spec edit when there is no schedule.
	retryWindow = time.Hour

	// wakeSlack keeps a requeue from waking a hair before the slot it targets.
	wakeSlack = 100 * time.Millisecond

	// checkBudget bounds one whole check: every probe of the window fits, so a
	// slow but reachable upstream still reaches an older date that exists. The
	// slack covers the dialling and bookkeeping between probes. The resolver's
	// retries of a transient failure spend from this budget and stop when it ends.
	checkBudget = DefaultProbeDays*ProbeTimeout + 20*time.Second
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
	resolver Resolver
	clock    clock.Clock
}

// New returns a handler that resolves dates with resolver and reads time from c.
func New(resolver Resolver, c clock.Clock) *UpgradeHandler {
	return &UpgradeHandler{resolver: resolver, clock: c}
}

// Reconcile decides the effective date for this pass and runs a check when one
// is due. It never writes dep.
func (h *UpgradeHandler) Reconcile(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (UpgradeOutcome, error) {
	if dep.Spec.Dataset.SourceDate != "" {
		return UpgradeOutcome{Phase: UpgradePinned}, nil
	}
	now := h.clock.Now()
	upgrade := dep.Status.Upgrade
	upgrade.SourceDate = max(upgrade.SourceDate, dep.Status.Served.SourceDate)

	// After a failed check every path waits for the retry interval, or the
	// controller's own status patch would wake the next pass into another probe.
	if retryAt, waiting := retryPending(upgrade, now); waiting {
		return UpgradeOutcome{Phase: phaseWhileFailed(upgrade), Upgrade: upgrade, WakeAfter: retryAt.Sub(now)}, nil
	}
	if upgrade.SourceDate == "" {
		if wake, waiting := bootstrapWaiting(dep, upgrade, now); waiting {
			return UpgradeOutcome{Phase: UpgradeUnresolved, Upgrade: upgrade, WakeAfter: wake}, nil
		}
		if err := h.bootstrap(ctx, dep, &upgrade, now); err != nil {
			return h.unresolved(dep, upgrade, now, err), nil
		}
	}
	// An engine bump is a due slot of its own. Persisting it keeps the check
	// alive through a deferral or a failed attempt.
	if engineBumped(dep) {
		upgrade.NextCheckTime = ptr.To(metav1.NewTime(now))
	}
	if dep.Spec.Upgrade == nil {
		return h.frozen(ctx, dep, upgrade, now), nil
	}
	return h.scheduled(ctx, dep, upgrade, now), nil
}

// scheduled is the pass with a live schedule: arm the slot the schedule names,
// wait for it, or run the check it is now due for. The slot only ever moves
// EARLIER here — a due anchor an engine bump or an earlier pass left behind is
// kept, so its check still runs.
func (h *UpgradeHandler) scheduled(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade osrmv1alpha1.UpgradeStatus, now time.Time) UpgradeOutcome {
	schedule, err := ParseSchedule(*dep.Spec.Upgrade)
	if err != nil {
		return invalidSchedule(upgrade, err)
	}
	next := schedule.Next(now)
	if next.IsZero() {
		return invalidSchedule(upgrade, errNoSlot)
	}
	if upgrade.NextCheckTime == nil || next.Before(upgrade.NextCheckTime.Time) {
		upgrade.NextCheckTime = ptr.To(metav1.NewTime(next))
	}
	if now.Before(upgrade.NextCheckTime.Time) {
		return UpgradeOutcome{Phase: phaseWhileWaiting(upgrade), Upgrade: upgrade,
			WakeAfter: wakeAfter(now, upgrade.NextCheckTime.Time)}
	}
	if dueCheckDeferred(dep) {
		return UpgradeOutcome{Phase: phaseWhileWaiting(upgrade), Upgrade: upgrade}
	}
	return h.check(ctx, dep, upgrade, now, next, UpgradeTracking)
}

// frozen is the no-schedule pass. A due anchor here is an engine bump still owed
// a check (ADR-0001, amendment 2026-09-11), kept until the check runs so a
// deferral or a failed attempt does not lose it. A removed schedule can leave an
// anchor too, and the pass that sees the removal (scheduleRemoved) drops it, so
// no pass down this path turns a disabled schedule into an upgrade. One removal
// escapes it: inside a failed check's retry window retryPending returns before
// this pass runs, and by the retry the condition is already gone.
func (h *UpgradeHandler) frozen(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade osrmv1alpha1.UpgradeStatus, now time.Time) UpgradeOutcome {
	if upgrade.NextCheckTime == nil || now.Before(upgrade.NextCheckTime.Time) || scheduleRemoved(dep) {
		upgrade.NextCheckTime = nil
		return UpgradeOutcome{Phase: UpgradeFrozen, Upgrade: upgrade}
	}
	if dueCheckDeferred(dep) {
		return UpgradeOutcome{Phase: UpgradeFrozen, Upgrade: upgrade}
	}
	return h.check(ctx, dep, upgrade, now, time.Time{}, UpgradeFrozen)
}

// bootstrap resolves the first date for a deployment that has nothing served
// and nothing known. It runs regardless of the schedule.
func (h *UpgradeHandler) bootstrap(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade *osrmv1alpha1.UpgradeStatus, now time.Time) error {
	upgrade.LastCheckTime = ptr.To(metav1.NewTime(now))
	date, err := h.resolve(ctx, dep)
	if err != nil {
		return err
	}
	upgrade.SourceDate = date
	upgrade.LastSuccessfulCheckTime = ptr.To(metav1.NewTime(now))
	upgrade.NextCheckTime = nil
	return nil
}

// bootstrapWaiting is true after a failed bootstrap gave up on its retry window:
// the next attempt waits for the next slot, or for a spec edit when there is no
// schedule. A missing extract is a wrong region until someone edits the spec.
func bootstrapWaiting(dep *osrmv1alpha1.OSRMDeployment, upgrade osrmv1alpha1.UpgradeStatus,
	now time.Time) (time.Duration, bool) {
	if !lastCheckFailed(upgrade) {
		return 0, false
	}
	if upgrade.NextCheckTime == nil {
		return 0, dep.Generation == dep.Status.ObservedGeneration
	}
	if now.Before(upgrade.NextCheckTime.Time) {
		return wakeAfter(now, upgrade.NextCheckTime.Time), true
	}
	return 0, false
}

// unresolved reports a failed bootstrap. The first attempt is the slot the retry
// window counts from.
func (h *UpgradeHandler) unresolved(dep *osrmv1alpha1.OSRMDeployment, upgrade osrmv1alpha1.UpgradeStatus,
	now time.Time, err error) UpgradeOutcome {
	if upgrade.NextCheckTime == nil {
		upgrade.NextCheckTime = ptr.To(metav1.NewTime(now))
	}
	out := UpgradeOutcome{Phase: UpgradeUnresolved, FailureDetail: err.Error()}
	out.WakeAfter = armAfterFailure(&upgrade, err, now, scheduledSlot(dep, now))
	out.Upgrade = upgrade
	return out
}

// check runs a due check. A newer date becomes the known date; an equal or older
// one changes nothing. A failure keeps the slot for the retry window. next is the
// zero time when there is no schedule to move on to, and succeeded is the phase a
// successful check reports — the caller's, because a check with no schedule behind
// it leaves the deployment frozen rather than tracking.
func (h *UpgradeHandler) check(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	upgrade osrmv1alpha1.UpgradeStatus, now, next time.Time, succeeded UpgradePhase) UpgradeOutcome {
	// A first attempt long after its slot, after a deferral or downtime, gets
	// its own retry window instead of an already closed one.
	if !lastCheckFailed(upgrade) && now.After(upgrade.NextCheckTime.Add(retryWindow)) {
		upgrade.NextCheckTime = ptr.To(metav1.NewTime(now))
	}
	upgrade.LastCheckTime = ptr.To(metav1.NewTime(now))
	date, err := h.resolve(ctx, dep)
	if err != nil {
		out := UpgradeOutcome{Phase: UpgradeCheckFailed, FailureDetail: err.Error()}
		out.WakeAfter = armAfterFailure(&upgrade, err, now, next)
		out.Upgrade = upgrade
		return out
	}
	upgrade.SourceDate = max(upgrade.SourceDate, date)
	upgrade.LastSuccessfulCheckTime = ptr.To(metav1.NewTime(now))
	out := UpgradeOutcome{Phase: succeeded}
	out.WakeAfter = armSlot(&upgrade, now, next)
	out.Upgrade = upgrade
	return out
}

// armSlot records the next slot, or clears the anchor when there is no schedule.
func armSlot(upgrade *osrmv1alpha1.UpgradeStatus, now, next time.Time) time.Duration {
	if next.IsZero() {
		upgrade.NextCheckTime = nil
		return 0
	}
	upgrade.NextCheckTime = ptr.To(metav1.NewTime(next))
	return wakeAfter(now, next)
}

// armAfterFailure keeps the slot for a retry inside its window, else moves on.
func armAfterFailure(upgrade *osrmv1alpha1.UpgradeStatus, err error, now, next time.Time) time.Duration {
	if retryable(err, upgrade.NextCheckTime.Time, now) {
		return RetryInterval
	}
	return armSlot(upgrade, now, next)
}

func (h *UpgradeHandler) resolve(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkBudget)
	defer cancel()
	return h.resolver.LatestSourceDate(ctx, dep.Spec.Dataset.Region)
}

// phaseWhileWaiting is the phase of a pass that runs no check: the last verdict
// stands until a check succeeds.
func phaseWhileWaiting(upgrade osrmv1alpha1.UpgradeStatus) UpgradePhase {
	if lastCheckFailed(upgrade) {
		return UpgradeCheckFailed
	}
	return UpgradeTracking
}

// phaseWhileFailed is the phase between a failed check and its retry.
func phaseWhileFailed(upgrade osrmv1alpha1.UpgradeStatus) UpgradePhase {
	if upgrade.SourceDate == "" {
		return UpgradeUnresolved
	}
	return UpgradeCheckFailed
}

// lastCheckFailed is true when the last check is later than the last success.
func lastCheckFailed(upgrade osrmv1alpha1.UpgradeStatus) bool {
	last, success := upgrade.LastCheckTime, upgrade.LastSuccessfulCheckTime
	return last != nil && (success == nil || last.After(success.Time))
}

// retryPending is true between a failed check and its retry, so a pass woken by
// a watch event does not probe upstream again early.
func retryPending(upgrade osrmv1alpha1.UpgradeStatus, now time.Time) (time.Time, bool) {
	if !lastCheckFailed(upgrade) {
		return time.Time{}, false
	}
	retryAt := upgrade.LastCheckTime.Add(RetryInterval)
	return retryAt, now.Before(retryAt)
}

// retryable is true for a transport or status failure still inside the retry
// window of its slot. A missing file is never retried before the next slot.
func retryable(err error, slot, now time.Time) bool {
	return !errors.Is(err, ErrNoExtractFound) && now.Before(slot.Add(retryWindow))
}

// scheduledSlot is the next slot for a pass that has no parsed schedule at hand,
// or the zero time when there is no schedule, it cannot be parsed, or it names no
// slot — all three leave the next attempt waiting for a spec edit.
func scheduledSlot(dep *osrmv1alpha1.OSRMDeployment, now time.Time) time.Time {
	if dep.Spec.Upgrade == nil {
		return time.Time{}
	}
	schedule, err := ParseSchedule(*dep.Spec.Upgrade)
	if err != nil {
		return time.Time{}
	}
	return schedule.Next(now)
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

// scheduleRemoved is true on the pass after the schedule was taken out of the
// spec. UpstreamTracking exists only while spec.upgrade is set — the contract on
// DeployConditionUpstreamTracking — so a condition the previous pass left behind
// means the removal is the current edit. The generation cannot say this: any spec
// write bumps it, a replicas edit by hand or, once the scale subresource lands,
// by an autoscaler, so it cannot single out the schedule edit.
func scheduleRemoved(dep *osrmv1alpha1.OSRMDeployment) bool {
	return dep.Spec.Upgrade == nil && PersistedTracking(dep) != nil && !engineBumped(dep)
}

// dueCheckDeferred is true while a due check must wait, its slot kept armed: a build
// or a rollout toward the target is in flight, or spec.serving.replicas is 0. At
// zero no pod would serve a newer date, so the first pass above zero runs the check
// instead.
func dueCheckDeferred(dep *osrmv1alpha1.OSRMDeployment) bool {
	return UpgradeInFlight(dep) || dep.Spec.Serving.WantsZeroReplicas()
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
