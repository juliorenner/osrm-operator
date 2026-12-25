package serving

import (
	"fmt"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SwapPhase is the state of the swap toward the target dataset, derived by
// decideSwap the way compiler.JobPhase is derived from a Job.
type SwapPhase string

const (
	// SwapBlocked means there is no servable target this pass. The served dataset,
	// if any, was applied; with nothing served, nothing was applied.
	SwapBlocked SwapPhase = "Blocked"
	// SwapFailed means a rollout toward the target was given up on, this pass or an
	// earlier one, and no retry is left. The served dataset was applied, and the
	// swap is not retried while that dataset stays the target.
	SwapFailed SwapPhase = "Failed"
	// SwapProceeding means the target was applied. Its rollout is under way or
	// complete.
	SwapProceeding SwapPhase = "Proceeding"
	// SwapRetryPending means a rollout toward the target failed, this pass or an
	// earlier one, and a retry is planned. The served dataset was applied.
	SwapRetryPending SwapPhase = "RetryPending"
	// SwapRetrying means the target was applied again after a failed swap. Its
	// rollout is under way.
	SwapRetrying SwapPhase = "Retrying"
)

// ServingOutcome is what one Deployment-side pass reports, shaped like
// compiler.JobOutcome.
type ServingOutcome struct {
	Phase SwapPhase
	// FailureDetail relays the stalled rollout's Progressing condition as
	// "Reason: Message" on the pass that gives the swap up. It is empty on later
	// passes, where the persisted condition already carries the cause, and empty
	// for every other phase.
	FailureDetail string
	// Served is the dataset the pods run now, or at zero the one they last ran; nil
	// when nothing is served yet.
	Served *osrmv1alpha1.OSRMDataset
	// Applied is the dataset the Deployment was applied for this pass; nil when
	// nothing was applied.
	Applied *osrmv1alpha1.OSRMDataset
	// Deploy is the server's view of the applied serving Deployment, carrying the
	// live rollout counters; nil when nothing was applied.
	Deploy *appsv1.Deployment
	// AutoscalerConflict means an autoscaler of the generated name exists that this
	// OSRMDeployment does not control, so this pass wrote none. It is a field and
	// not a sentinel error because the rest of the pass is unaffected: the serving
	// resources are already reconciled, and only the contended object goes
	// untouched.
	AutoscalerConflict bool
	// DisruptionBudgetConflict is the same fact for the PodDisruptionBudget: a
	// budget of the generated name exists that this OSRMDeployment does not
	// control, so this pass wrote none.
	DisruptionBudgetConflict bool
	// FailedAttempt is true when an attempt of the target failed this pass, or was
	// found failed with its record lost; status.datasetSwap counts it.
	FailedAttempt bool
	// DatasetSwap is status.datasetSwap once this pass is done; empty when there is
	// no failed swap.
	DatasetSwap osrmv1alpha1.DatasetSwapStatus
	// RetryAfter is how long until a failed swap's next retry is due; zero when no
	// retry is pending or it is due already.
	RetryAfter time.Duration
}

// decideSwap picks the dataset the serving apply is fed and the swap phase that
// implies. The rule order is the contract:
//
//  0. No servable target: keep serving what runs (nothing, if nothing runs).
//  1. Nothing served: apply the target. There is nothing to revert to, so a stalled
//     first rollout is not reverted, and a persisted failure from an earlier life of
//     the deployment does not block the first deploy.
//  2. A failed swap recorded for the target (see recordedFailedSwapDataset): retry it
//     or keep serving, as decideFailedSwap says.
//  3. The live template already restores from the target and the Deployment
//     controller gave up on that rollout: the first failed attempt. Go back to the
//     served dataset, once, and relay why. A scale-up from zero onto a template already on the target is no
//     template change, so the Deployment reports no deadline and this never fires.
//  4. Otherwise apply the target.
func decideSwap(dep *osrmv1alpha1.OSRMDeployment, served, target *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment, now time.Time) swapDecision {
	if target == nil {
		return swapDecision{payload: served, phase: SwapBlocked}
	}
	if served == nil {
		return swapDecision{payload: target, phase: SwapProceeding}
	}
	if recordedFailedSwapDataset(dep) == target.Name {
		return decideFailedSwap(dep, served, target, live, now)
	}
	if templateRestoresFrom(live, target) && RolloutStalled(live) {
		return failedAttempt(dep, served, 1, revertDetail(live))
	}
	return swapDecision{payload: target, phase: SwapProceeding}
}

// swapDecision is what decideSwap picked for this pass.
type swapDecision struct {
	// payload is the dataset the serving apply is fed; nil applies nothing.
	payload *osrmv1alpha1.OSRMDataset
	phase   SwapPhase
	// attempts is the target's count of failed attempts after this pass, for a
	// failed swap; status.datasetSwap.attempts takes it as is.
	attempts int32
	// failedAttempt is true when this pass counts a failed attempt.
	failedAttempt bool
	// detail is why that attempt failed, when the live Deployment still says.
	detail string
}

// failedAttempt is the decision for a failed attempt, the attempts-th: go back to
// the served dataset, and retry if a retry is left.
func failedAttempt(dep *osrmv1alpha1.OSRMDeployment, served *osrmv1alpha1.OSRMDataset,
	attempts int32, detail string) swapDecision {
	return swapDecision{payload: served, phase: failurePhase(dep, attempts), attempts: attempts,
		failedAttempt: true, detail: detail}
}

// heldOnServed is the decision that keeps a failed swap on the served dataset with
// its count unchanged: waiting for a retry, given up on, or a retry cut short.
func heldOnServed(dep *osrmv1alpha1.OSRMDeployment, served *osrmv1alpha1.OSRMDataset) swapDecision {
	attempts := dep.Status.DatasetSwap.Attempts
	return swapDecision{payload: served, phase: failurePhase(dep, attempts), attempts: attempts}
}

// recordedFailedSwapDataset is the dataset a recorded failed swap is about, or "" when
// none is recorded. A SwapFailed written by an operator from before
// status.datasetSwap.failedDataset existed names no dataset; it is about the current
// target, since that operator ended the failed swap whenever the target moved. A target
// that was served or is kept in the history never failed a swap: the spec was set back
// to it while no operator ran, and that rollback goes ahead.
func recordedFailedSwapDataset(dep *osrmv1alpha1.OSRMDeployment) string {
	if dep.Status.DatasetSwap.FailedDataset != "" {
		return dep.Status.DatasetSwap.FailedDataset
	}
	target := dataset.GetTargetDatasetName(dep)
	if PersistedSwapFailure(dep) == nil || target == dep.Status.Served.Dataset ||
		dataset.InHistory(dep.Status.History, target) {
		return ""
	}
	return target
}

// PersistedSwapFailure returns the DatasetUpToDate condition while it reads
// SwapFailed, and nil otherwise. The controller reads it to keep the message the
// pass that gave the swap up wrote.
func PersistedSwapFailure(dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	cond := meta.FindStatusCondition(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
	if cond == nil || cond.Reason != string(osrmv1alpha1.DeployReasonSwapFailed) {
		return nil
	}
	return cond
}

// rolloutTimedOutDetail is the revert detail when the Deployment carries no
// Progressing condition to relay.
const rolloutTimedOutDetail = "the rollout timed out"

// revertDetail relays why the Deployment controller gave up on the rollout, taken
// from the live object read before the revert apply: after it, Progressing describes
// the successful rollout back and no longer explains the failure.
func revertDetail(live *appsv1.Deployment) string {
	reason, message := RolloutProgress(live)
	if reason == "" {
		return rolloutTimedOutDetail
	}
	return fmt.Sprintf("%s: %s", reason, message)
}

// templateRestoresFrom reports whether deploy's pod template restores from ds's
// VolumeSnapshot, i.e. a rollout toward ds is what is under way. Nil-safe: no
// Deployment means no rollout toward anything.
func templateRestoresFrom(deploy *appsv1.Deployment, ds *osrmv1alpha1.OSRMDataset) bool {
	if deploy == nil {
		return false
	}
	name, ok := ServedSnapshotName(deploy)
	return ok && name == snapshot.GetSnapshotName(ds.Name)
}

// rollingTowardTarget reports whether ds, the dataset live's pod template restores
// from, is the target of a rollout still under way — the resolver's side of the
// question templateRestoresFrom asks for the swap decision, and swap policy either
// way, so it lives here rather than in the resolver.
//
// The pod template repoints to the target at apply time, before any target pod
// runs; with maxUnavailable 0 the old ReplicaSet keeps serving the previous
// dataset until the rollout completes. Only a completed rollout makes the
// template's dataset the served one — until then the recorded one is.
func rollingTowardTarget(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) bool {
	return ds.Name == dataset.GetTargetDatasetName(dep) && !RolloutComplete(live)
}
