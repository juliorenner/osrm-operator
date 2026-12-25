package serving

import (
	"context"
	"errors"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrDeploymentConflict means a Deployment with the serving name already exists but is
// not owned by this OSRMDeployment — the operator won't adopt a resource it doesn't
// control.
var ErrDeploymentConflict = errors.New("deployment exists but is not owned by OSRMDeployment")

// ErrServiceConflict means a Service with the service name already exists but is not
// owned by this OSRMDeployment.
var ErrServiceConflict = errors.New("service exists but is not owned by OSRMDeployment")

type ServingHandler struct {
	k8s *k8sHandler
}

// New builds a ServingHandler over the manager's cached client.
func New(c client.Client) *ServingHandler {
	return &ServingHandler{newK8sHandler(c)}
}

// Reconcile runs the Deployment-side pass for an OSRMDeployment: read the live
// serving Deployment, resolve what it serves, decide the swap toward target, and
// apply the chosen dataset when there is one. target is the dataset the deployment
// may swap to this pass, or nil when there is none; why is the controller's concern,
// and it is the one input serving cannot derive from the CR (the storage
// prerequisite is not a property of the dataset). The Deployment and Service are
// server-side applied toward the built spec on every pass that has a dataset to apply,
// and the autoscaler and disruption budget are applied or deleted to match their spec
// fields (ADR-0011); with nothing to apply, no serving object is written or deleted.
// Same-named resources not owned by the
// OSRMDeployment are never adopted: the Deployment and the Service abort the pass
// (ErrDeploymentConflict / ErrServiceConflict), the autoscaler and the budget are
// reported on the outcome instead.
func (h *ServingHandler) Reconcile(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	target *osrmv1alpha1.OSRMDataset) (ServingOutcome, error) {
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live, _, err := h.k8s.getDeployment(ctx, key)
	if err != nil {
		return ServingOutcome{}, fmt.Errorf("retrieving serving deployment: %w", err)
	}
	served, err := h.resolveServed(ctx, dep, live)
	if err != nil {
		return ServingOutcome{}, fmt.Errorf("resolving served dataset: %w", err)
	}

	payload, phase, detail := decideSwap(dep, served, target, live)
	outcome := ServingOutcome{Phase: phase, FailureDetail: detail, Served: served, Applied: payload}
	if outcome.FailedSwapDataset, err = h.resolveFailedSwapDataset(ctx, dep, phase); err != nil {
		return ServingOutcome{}, fmt.Errorf("resolving the failed swap's dataset: %w", err)
	}
	if payload == nil {
		return outcome, nil
	}
	if outcome.Deploy, err = h.apply(ctx, dep, payload, live); err != nil {
		return ServingOutcome{}, err
	}
	// Last, and after the serving path is reconciled, so a contended autoscaler or
	// disruption budget cannot hold up a dataset swap or a pod-template fix.
	if outcome.AutoscalerConflict, err = h.reconcileAutoscaler(ctx, dep); err != nil {
		return ServingOutcome{}, err
	}
	if outcome.DisruptionBudgetConflict, err = h.reconcileDisruptionBudget(ctx, dep); err != nil {
		return ServingOutcome{}, err
	}
	return outcome, nil
}

// resolveServed returns the dataset the pods run now, or at zero the one they last
// ran; nil when nothing is served.
// The live pod template's snapshot reference is the primary source; the recorded
// status.served.dataset is the fallback (e.g. after the Deployment was deleted).
// Either way the dataset must be ours and built (see getBuiltDataset), so a dataset
// that is gone, foreign, or recreated by hand and not built yet is never served.
func (h *ServingHandler) resolveServed(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	live *appsv1.Deployment) (*osrmv1alpha1.OSRMDataset, error) {
	ds, err := h.datasetServedByDeployment(ctx, dep, live)
	if err != nil {
		return nil, err
	}
	if ds != nil {
		return ds, nil
	}
	return h.getBuiltDataset(ctx, dep, dep.Status.Served.Dataset)
}

// resolveFailedSwapDataset returns the dataset a failed swap is about once this pass is done.
// A swap given up on, this pass or before, is about the target. While no target is
// servable, a recorded failure is kept as long as its dataset is still the target and
// still built: a missing prerequisite does not end it, but deleting the dataset does,
// since its rebuild is the retry. A swap under way ends it.
func (h *ServingHandler) resolveFailedSwapDataset(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	phase SwapPhase) (string, error) {
	targetName := dataset.GetTargetDatasetName(dep)
	switch phase {
	case SwapFailed:
		return targetName, nil
	case SwapBlocked:
		if recordedFailedSwapDataset(dep) != targetName {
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

// datasetServedByDeployment maps the live serving Deployment's pod-template snapshot
// reference to the dataset it restores from, or nil when the Deployment is absent,
// foreign, or references no servable dataset of ours. A VolumeSnapshot is named after
// its dataset, so the reference names the dataset; checking the name back through
// snapshot.GetSnapshotName keeps this reader and the snapshot writer agreeing.
func (h *ServingHandler) datasetServedByDeployment(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, live *appsv1.Deployment) (*osrmv1alpha1.OSRMDataset, error) {
	if live == nil || !metav1.IsControlledBy(live, dep) {
		return nil, nil
	}
	snapshotName, ok := ServedSnapshotName(live)
	if !ok {
		return nil, nil
	}
	ds, err := h.getBuiltDataset(ctx, dep, snapshotName)
	if err != nil {
		return nil, err
	}
	if ds == nil || snapshot.GetSnapshotName(ds.Name) != snapshotName {
		return nil, nil
	}
	if rollingTowardTarget(dep, ds, live) {
		return nil, nil
	}
	return ds, nil
}

// getBuiltDataset returns the dataset called name if it exists, is ours, and its
// build succeeded (so its VolumeSnapshot exists); nil otherwise.
func (h *ServingHandler) getBuiltDataset(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	name string) (*osrmv1alpha1.OSRMDataset, error) {
	ds, err := h.k8s.getOwnedDataset(ctx, dep, name)
	if err != nil {
		return nil, err
	}
	if ds == nil {
		return nil, nil
	}
	if dataset.BuildPhaseOf(ds) != dataset.BuildSucceeded {
		return nil, nil
	}
	return ds, nil
}

// apply reconciles the serving Deployment and Service toward the spec built from ds
// and returns the applied Deployment — the server's merged view, carrying the live
// rollout counters, so the caller needs no second, possibly stale, read. live is the
// serving Deployment as read at the start of the pass, so the ownership guard judges
// the same object every other step saw.
func (h *ServingHandler) apply(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset, live *appsv1.Deployment) (*appsv1.Deployment, error) {
	// Force ownership only over an object verified as ours: with no object an
	// unforced apply still creates it, and a foreign same-named object that raced in
	// between the read and the apply fails with an apply conflict instead of being
	// silently adopted (ADR-0011).
	deployOwned := live != nil && metav1.IsControlledBy(live, dep)
	if live != nil && !deployOwned {
		return nil, ErrDeploymentConflict
	}
	deploy, err := h.k8s.applyDeployment(ctx, dep, ds, deployOwned)
	if err != nil {
		return nil, fmt.Errorf("applying deployment: %w", err)
	}

	svcKey := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	svc, exists, err := h.k8s.getService(ctx, svcKey)
	if err != nil {
		return nil, fmt.Errorf("retrieving service: %w", err)
	}
	svcOwned := exists && metav1.IsControlledBy(svc, dep)
	if exists && !svcOwned {
		return nil, ErrServiceConflict
	}
	if err := h.k8s.applyService(ctx, dep, svcOwned); err != nil {
		return nil, fmt.Errorf("applying service: %w", err)
	}

	return deploy, nil
}
