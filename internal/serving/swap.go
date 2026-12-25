package serving

import (
	"context"
	"fmt"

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
	// earlier one. The served dataset was applied, and the swap is not retried
	// while that dataset stays the target.
	SwapFailed SwapPhase = "Failed"
	// SwapProceeding means the target was applied. Its rollout is under way or
	// complete.
	SwapProceeding SwapPhase = "Proceeding"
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
	// FailedSwapDataset is the dataset a failed swap is about after this pass, for
	// status.datasetSwap.failedDataset; empty when no failed swap holds.
	FailedSwapDataset string
}

// decideSwap picks the dataset the serving apply is fed and the swap phase that
// implies. The rule order is the contract:
//
//  0. No servable target: keep serving what runs (nothing, if nothing runs).
//  1. Nothing served: apply the target. There is nothing to revert to, so a stalled
//     first rollout is not reverted, and a persisted failure from an earlier life of
//     the deployment does not block the first deploy.
//  2. A failed swap recorded for the target (see failedSwapDataset): keep serving,
//     silently. Retrying would restart a rollout that was already given up on.
//  3. The live template already restores from the target and the Deployment
//     controller gave up on that rollout: go back to the served dataset, once, and
//     relay why. A scale-up from zero onto a template already on the target is no
//     template change, so the Deployment reports no deadline and this never fires.
//  4. Otherwise apply the target.
func decideSwap(dep *osrmv1alpha1.OSRMDeployment, served, target *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) (payload *osrmv1alpha1.OSRMDataset, phase SwapPhase, detail string) {
	if target == nil {
		return served, SwapBlocked, ""
	}
	if served == nil {
		return target, SwapProceeding, ""
	}
	if failedSwapDataset(dep) == target.Name {
		return served, SwapFailed, ""
	}
	if templateRestoresFrom(live, target) && RolloutStalled(live) {
		return served, SwapFailed, revertDetail(live)
	}
	return target, SwapProceeding, ""
}

// failedSwapDataset is the dataset a recorded failed swap is about, or "" when none
// is recorded. A SwapFailed written by an operator older than
// status.datasetSwap.failedDataset names no dataset; it is about the current target, since
// that operator released the verdict whenever the target moved. A target that was
// served or is kept in the history never failed a swap: the spec was set back to it
// while no operator ran, and that rollback goes ahead.
func failedSwapDataset(dep *osrmv1alpha1.OSRMDeployment) string {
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

// swapFailedDatasetAfter is the dataset a failed swap is about once this pass is done.
// A swap given up on, this pass or before, is about the target. While no target is
// servable, a recorded failure is kept as long as its dataset is still the target and
// still built: a missing prerequisite does not end it, but deleting the dataset does,
// since its rebuild is the retry. A swap under way ends it.
func (h *ServingHandler) swapFailedDatasetAfter(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	phase SwapPhase) (string, error) {
	targetName := dataset.GetTargetDatasetName(dep)
	switch phase {
	case SwapFailed:
		return targetName, nil
	case SwapBlocked:
		if failedSwapDataset(dep) != targetName {
			return "", nil
		}
		built, err := h.getBuiltDataset(ctx, dep, targetName)
		if err != nil || built == nil {
			return "", err
		}
		return targetName, nil
	}
	return "", nil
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
