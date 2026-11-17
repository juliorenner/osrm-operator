package serving

import (
	"context"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reconcileDisruptionBudget brings the owned PodDisruptionBudget in line with
// spec.serving.disruptionBudget: applied while the block is set, deleted once it is
// gone. It reports a conflict instead of writing when a budget of the generated name
// exists that this OSRMDeployment does not control.
//
// A conflict this step SEES is reported rather than returned as an error for the same
// reason the autoscaler's is: the pass has already reconciled the Deployment and the
// Service, so a foreign object holding this name does not hold up a dataset swap, a
// pod template fix, or the status the controller writes afterwards. A foreign object
// created between the cached read and the apply is not seen, the unforced apply is
// rejected as an apply conflict, and the pass fails like any other failed write —
// the same window ADR-0011 already accepts for the Deployment and the Service.
//
// With the block unset there is nothing to contend over, so a foreign budget is left
// alone and reported as nothing: the operator wants no budget, and whose object holds
// the name is then not its business. Only the delete is guarded, so a budget the
// operator never created is never removed either.
func (h *ServingHandler) reconcileDisruptionBudget(ctx context.Context,
	dep *v1alpha1.OSRMDeployment) (conflict bool, err error) {
	key := client.ObjectKey{Name: GetDisruptionBudgetName(dep), Namespace: dep.Namespace}
	live, exists, err := h.k8s.getDisruptionBudget(ctx, key)
	if err != nil {
		return false, fmt.Errorf("retrieving disruption budget: %w", err)
	}
	owned := exists && metav1.IsControlledBy(live, dep)

	if dep.Spec.Serving.DisruptionBudget == nil {
		if !owned {
			return false, nil
		}
		if err := h.k8s.deleteDisruptionBudget(ctx, live); err != nil {
			return false, fmt.Errorf("deleting disruption budget: %w", err)
		}
		return false, nil
	}

	if exists && !owned {
		return true, nil
	}
	if err := h.k8s.applyDisruptionBudget(ctx, dep, owned); err != nil {
		return false, fmt.Errorf("applying disruption budget: %w", err)
	}
	return false, nil
}

func (k *k8sHandler) getDisruptionBudget(ctx context.Context,
	key client.ObjectKey) (*policyv1.PodDisruptionBudget, bool, error) {
	pdb := &policyv1.PodDisruptionBudget{}
	err := k.client.Get(ctx, key, pdb)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return pdb, true, nil
}

// applyDisruptionBudget reconciles the owned budget toward the desired spec via
// server-side apply under the operator's field manager, creating it if absent, so a
// hand edit to the fields the operator asserts is corrected on the next pass
// (ADR-0011). force has the same ownership-verdict semantics as applyDeployment.
func (k *k8sHandler) applyDisruptionBudget(ctx context.Context,
	dep *v1alpha1.OSRMDeployment, force bool) error {
	return k.client.Apply(ctx, BuildServingDisruptionBudget(dep), applyOpts(force)...)
}

// deleteDisruptionBudget removes the budget the operator no longer wants,
// preconditioned on the UID of the object whose ownership the caller verified. That
// closes the verify-then-delete race: the ownership check ran against the object read
// at the top of the step, and a budget created under that name afterwards carries a
// different UID, so the API server refuses the delete with Conflict instead of letting
// the operator remove an object it never owned. Conflict and NotFound both mean the
// verified object is already gone, which is the state the caller wanted, so both count
// as success and the step stays idempotent across retries (the dataset delete idiom).
func (k *k8sHandler) deleteDisruptionBudget(ctx context.Context,
	live *policyv1.PodDisruptionBudget) error {
	err := k.client.Delete(ctx, live, client.Preconditions{UID: &live.UID})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	return err
}

// BuildServingDisruptionBudget constructs the apply configuration for the
// OSRMDeployment's PodDisruptionBudget, controller-owned by it. Callers build it only
// when spec.serving.disruptionBudget is set.
//
// The selector is the operator's own serving pod labels, so the budget guards exactly
// the pods of this deployment and no OSRM pods of another region.
//
// Unhealthy serving pods stay evictable. The API default, IfHealthyBudget, counts a
// pod that is not ready yet against the budget and refuses to evict it, and a serving
// pod is deliberately unready for as long as the startup probe allows while it
// restores its snapshot and loads the graph — so a node drain overlapping any rollout
// or scale-up would block for that whole window, per pod, for pods that carry no
// traffic anyway. AlwaysAllow still protects the pods that ARE serving.
//
// Exactly one of minAvailable and maxUnavailable is emitted, whichever the spec
// carries: the API rejects a budget that sets both, and admission already enforces
// that exactly one is present, so this reflects the spec rather than re-validating it.
//
// Exported for the manifest renderer (hack/render), which the static scans read the
// generated serving resources from; it does not emit this one yet.
func BuildServingDisruptionBudget(
	dep *v1alpha1.OSRMDeployment) *policyv1ac.PodDisruptionBudgetApplyConfiguration {
	budget := dep.Spec.Serving.DisruptionBudget
	labels := v1alpha1.DeploymentLabels(dep.Name)

	spec := policyv1ac.PodDisruptionBudgetSpec().
		WithSelector(metav1ac.LabelSelector().WithMatchLabels(labels)).
		WithUnhealthyPodEvictionPolicy(policyv1.AlwaysAllow)
	if budget.MinAvailable != nil {
		spec.WithMinAvailable(*budget.MinAvailable)
	}
	if budget.MaxUnavailable != nil {
		spec.WithMaxUnavailable(*budget.MaxUnavailable)
	}

	return policyv1ac.PodDisruptionBudget(GetDisruptionBudgetName(dep), dep.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(spec)
}
