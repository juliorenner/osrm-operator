package serving

import (
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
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
	// earlier one. The served dataset was applied, and the swap is not retried
	// until the spec changes.
	SwapFailed SwapPhase = "Failed"
	// SwapProceeding means the target was applied. Its rollout is under way or
	// complete.
	SwapProceeding SwapPhase = "Proceeding"
)

// ServingOutcome is what one Deployment-side pass reports, shaped like
// compiler.JobOutcome: a phase, the one detail the controller needs for a
// diagnosable message, and the two objects Ready is derived from.
type ServingOutcome struct {
	Phase SwapPhase
	// FailureDetail relays the stalled rollout's Progressing condition as
	// "Reason: Message" on the pass that gives the swap up. It is empty on later
	// passes, where the persisted condition already carries the cause, and empty
	// for every other phase.
	FailureDetail string
	// Served is the dataset the pods run now; nil when nothing is served yet.
	Served *v1alpha1.OSRMDataset
	// Applied is the dataset the Deployment was applied for this pass; nil when
	// nothing was applied.
	Applied *v1alpha1.OSRMDataset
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
}

// decideSwap picks the dataset the serving apply is fed and the swap phase that
// implies. The rule order is the contract:
//
//  0. No servable target: keep serving what runs (nothing, if nothing runs).
//  1. Nothing served: apply the target. There is nothing to revert to, so a stalled
//     first rollout is not reverted, and a persisted failure from an earlier life of
//     the deployment does not block the first deploy.
//  2. A persisted SwapFailed for this target and generation: keep serving, silently.
//     Retrying would restart a rollout that was already given up on.
//  3. The live template already restores from the target and the Deployment
//     controller gave up on that rollout: go back to the served dataset, once, and
//     relay why.
//  4. Otherwise apply the target.
func decideSwap(dep *v1alpha1.OSRMDeployment, served, target *v1alpha1.OSRMDataset,
	live *appsv1.Deployment) (payload *v1alpha1.OSRMDataset, phase SwapPhase, detail string) {
	if target == nil {
		return served, SwapBlocked, ""
	}
	if served == nil {
		return target, SwapProceeding, ""
	}
	if PersistedSwapFailure(dep) != nil {
		return served, SwapFailed, ""
	}
	if templateRestoresFrom(live, target) && RolloutStalled(live) {
		return served, SwapFailed, revertDetail(live)
	}
	return target, SwapProceeding, ""
}

// PersistedSwapFailure returns the DatasetUpToDate condition when it records a swap
// to the current target that a previous pass gave up on, and nil otherwise. Two
// clauses: the reason carries the verdict, and the condition's observedGeneration
// still matches the spec, so any spec edit re-arms the swap. The generation clause
// also scopes the verdict to the dataset it was about: a spec edit is the only way
// the target moves, except a scheduled upgrade, which the controller handles by
// forgetting the verdict itself (releaseSwapVerdict) on the pass a tick moves the
// tracked date. It is what makes a stall the user can fix recoverable —
// unschedulable pods, a selector that matches no node — without paying a full
// recompile.
//
// Every write that changes the spec moves the generation, and a replica count
// written through the scale subresource is one, so an autoscaler re-arms an
// abandoned swap with no human behind it. That is an accepted cost of putting the
// autoscaler on the CR rather than on the Deployment, not a defect: the retried swap
// stalls and reverts once per progress deadline, which bounds the waste however
// often the autoscaler writes, and traffic stays up throughout. A retry after a
// scale write is working as designed.
//
// Single owner of that encoding: the controller writes the condition and reads this
// for the message it keeps.
func PersistedSwapFailure(dep *v1alpha1.OSRMDeployment) *metav1.Condition {
	cond := meta.FindStatusCondition(dep.Status.Conditions, string(v1alpha1.DeployConditionDatasetUpToDate))
	if cond != nil &&
		cond.Reason == string(v1alpha1.DeployReasonSwapFailed) &&
		cond.ObservedGeneration == dep.Generation {
		return cond
	}
	return nil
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
func templateRestoresFrom(deploy *appsv1.Deployment, ds *v1alpha1.OSRMDataset) bool {
	if deploy == nil {
		return false
	}
	name, ok := ServedSnapshotName(deploy)
	return ok && name == snapshot.GetSnapshotName(ds.Name)
}
