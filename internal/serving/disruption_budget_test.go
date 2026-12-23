package serving

import (
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

// enableDisruptionBudget sets the budget fixture: one pod held available, plus the two
// replicas admission requires above it — the budget has to stay below the pod count
// floor, or no pod could ever be evicted.
func enableDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
		MinAvailable: ptr.To(intstr.FromInt32(fixtureMinAvailable)),
	}
	dep.Spec.Serving.Replicas = ptr.To(fixtureMinAvailable + 1)
}

const (
	// fixtureMinAvailable is the budget every fixture sets, in pods.
	fixtureMinAvailable int32 = 1

	// foreignBudgetBound is what a foreign budget asserts: a floor holding every
	// pod, which is both something the operator never writes and plain to read in a
	// failure message.
	foreignBudgetBound = "100%"

	// foreignSelectorKey labels a selector that is not the operator's, so an
	// assertion on the operator's own label cannot pass against it.
	foreignSelectorKey = "app"
)

// buildDisruptionBudget renders the PodDisruptionBudget apply configuration as a typed
// object so assertions navigate plain fields, mirroring buildAutoscaler.
func buildDisruptionBudget(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	obj, err := fromApply[policyv1.PodDisruptionBudget](BuildServingDisruptionBudget(dep))
	if err != nil {
		t.Fatalf("converting disruption budget apply configuration: %v", err)
	}
	return obj
}

// The budget protects the serving pods and nothing else, so its selector has to be
// exactly the labels the pod template carries. Compared against the Deployment
// builder's own output rather than against a literal: a selector that matches no pod
// yields a budget that allows every eviction, and a wider one would guard pods of
// another deployment.
func TestBuildServingDisruptionBudgetSelectsExactlyTheServingPods(t *testing.T) {
	dep := newDeployment()
	enableDisruptionBudget(dep)

	selector := buildDisruptionBudget(t, dep).Spec.Selector
	podLabels := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Labels

	if selector == nil {
		t.Fatal("disruption budget carries no selector: a null selector matches no pods")
	}
	if !reflect.DeepEqual(selector.MatchLabels, podLabels) {
		t.Errorf("selector matchLabels = %v, want the serving pods' labels %v", selector.MatchLabels, podLabels)
	}
	if len(selector.MatchExpressions) != 0 {
		t.Errorf("selector carries %d match expressions, want none", len(selector.MatchExpressions))
	}
}

// Unhealthy serving pods must stay evictable. The API default,
// IfHealthyBudget, counts a pod that is not ready yet against the budget, and a
// serving pod is deliberately unready for as long as the startup probe allows while it
// restores its snapshot and loads the graph — so a node drain overlapping any rollout
// would block for that whole window per pod that carries no traffic anyway.
func TestBuildServingDisruptionBudgetAlwaysAllowsUnhealthyEviction(t *testing.T) {
	dep := newDeployment()
	enableDisruptionBudget(dep)

	policy := buildDisruptionBudget(t, dep).Spec.UnhealthyPodEvictionPolicy

	if policy == nil {
		t.Fatal("unhealthyPodEvictionPolicy is unset, so the API default IfHealthyBudget applies")
	}
	if *policy != policyv1.AlwaysAllow {
		t.Errorf("unhealthyPodEvictionPolicy = %q, want %q", *policy, policyv1.AlwaysAllow)
	}
}

// Exactly one bound reaches the payload, in either form, and the other is left out
// entirely: the API rejects a PodDisruptionBudget carrying both, so a builder that
// emitted a zero value for the unset field would produce an object no cluster accepts.
func TestBuildServingDisruptionBudgetPassesThroughExactlyOneBound(t *testing.T) {
	for _, tc := range []struct {
		name               string
		budget             *osrmv1alpha1.DisruptionBudgetSpec
		wantMinAvailable   *intstr.IntOrString
		wantMaxUnavailable *intstr.IntOrString
	}{
		{
			name:             "minAvailable as a pod count",
			budget:           &osrmv1alpha1.DisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))},
			wantMinAvailable: ptr.To(intstr.FromInt32(2)),
		},
		{
			name:             "minAvailable as a percentage",
			budget:           &osrmv1alpha1.DisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromString("50%"))},
			wantMinAvailable: ptr.To(intstr.FromString("50%")),
		},
		{
			name:               "maxUnavailable as a pod count",
			budget:             &osrmv1alpha1.DisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))},
			wantMaxUnavailable: ptr.To(intstr.FromInt32(1)),
		},
		{
			name:               "maxUnavailable as a percentage",
			budget:             &osrmv1alpha1.DisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromString("25%"))},
			wantMaxUnavailable: ptr.To(intstr.FromString("25%")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Serving.DisruptionBudget = tc.budget

			spec := buildDisruptionBudget(t, dep).Spec

			if !reflect.DeepEqual(spec.MinAvailable, tc.wantMinAvailable) {
				t.Errorf("minAvailable = %v, want %v", spec.MinAvailable, tc.wantMinAvailable)
			}
			if !reflect.DeepEqual(spec.MaxUnavailable, tc.wantMaxUnavailable) {
				t.Errorf("maxUnavailable = %v, want %v", spec.MaxUnavailable, tc.wantMaxUnavailable)
			}
		})
	}
}

// The budget is owned like every other serving resource: the OSRMDeployment's own
// name, its labels, and the controller owner reference that garbage collection, the
// Owns watch and the ownership guard all key on.
func TestBuildServingDisruptionBudgetIdentity(t *testing.T) {
	dep := newDeployment()
	enableDisruptionBudget(dep)

	pdb := buildDisruptionBudget(t, dep)

	if pdb.Name != dep.Name || pdb.Namespace != dep.Namespace {
		t.Errorf("disruption budget = %s/%s, want %s/%s", pdb.Namespace, pdb.Name, dep.Namespace, dep.Name)
	}
	if GetDisruptionBudgetName(dep) != pdb.Name {
		t.Errorf("GetDisruptionBudgetName = %q, but the builder named it %q",
			GetDisruptionBudgetName(dep), pdb.Name)
	}
	if !metav1.IsControlledBy(pdb, dep) {
		t.Error("disruption budget should be controller-owned by the OSRMDeployment")
	}
	for key, want := range osrmv1alpha1.DeploymentLabels(dep.Name) {
		if got := pdb.Labels[key]; got != want {
			t.Errorf("label %q = %q, want %q", key, got, want)
		}
	}
}
