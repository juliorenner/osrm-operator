package serving

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
)

// reconcileDisruptionBudget brings the owned PodDisruptionBudget in line with
// spec.serving.disruptionBudget. The mechanics are reconcileOptionalResource's, which
// the autoscaler step shares.
//
// One hand edit the apply does not correct: replacing the budget's form outright, so
// that the live object carries the bound the spec does not. The apply re-asserts its
// own bound but cannot drop a field another manager owns, and the API server rejects a
// budget holding both, so the pass keeps failing until a person removes the stray
// field.
func (h *ServingHandler) reconcileDisruptionBudget(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment) (conflict bool, err error) {
	return h.reconcileOptionalResource(ctx, dep, optionalResource{
		kind:   "disruption budget",
		name:   GetDisruptionBudgetName(dep),
		live:   &policyv1.PodDisruptionBudget{},
		wanted: dep.Spec.Serving.DisruptionBudget != nil,
		build:  func() runtime.ApplyConfiguration { return BuildServingDisruptionBudget(dep) },
	})
}

// BuildServingDisruptionBudget constructs the apply configuration for the
// OSRMDeployment's PodDisruptionBudget, controller-owned by it. Callers build it only
// when spec.serving.disruptionBudget is set.
//
// The selector is the operator's own serving pod labels, so the budget guards exactly
// the pods of this deployment and no OSRM pods of another region.
//
// AlwaysAllow, because a serving pod is deliberately unready for as long as the
// startup probe allows while it restores its snapshot: under the API default,
// IfHealthyBudget, a drain would block for that whole window, per pod, for pods
// carrying no traffic — but only while the budget is already unmet, so a first
// deploy, a multi-pod scale-up, or any moment a pod is already down. A routine
// rollout is not one of those. Pods that ARE serving stay protected under either
// policy.
//
// Exactly one of minAvailable and maxUnavailable is emitted, whichever the spec
// carries: the API rejects a budget that sets both, and admission already enforces
// that exactly one is present.
//
// Exported for the manifest renderer (hack/render), which the static scans read the
// generated serving resources from.
func BuildServingDisruptionBudget(
	dep *osrmv1alpha1.OSRMDeployment) *policyv1ac.PodDisruptionBudgetApplyConfiguration {
	budget := dep.Spec.Serving.DisruptionBudget
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)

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
