package serving

import (
	"context"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ---------------------------------------------------------------------------
// What is the budget's alone: the bound it carries, the pods it selects, and the
// eviction policy the operator imposes. The guard, the conflict report and the guarded
// delete are in handler_optional_resource_test.go, asserted over this object and the
// autoscaler together.
// ---------------------------------------------------------------------------

// seededDisruptionBudgetUID is the UID a patch test stamps on the budget it seeds. The
// fake client assigns none of its own, so an object the pass deleted and recreated
// comes back with an empty one — which is what makes the identity check real.
const seededDisruptionBudgetUID types.UID = "serving-pdb-uid"

// disruptionBudgetResource is the group-resource the fake client's NotFound and
// Conflict errors are built from, so the places that need one cannot drift apart.
func disruptionBudgetResource() schema.GroupResource {
	return schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}
}

// budgetBound renders a PodDisruptionBudget bound for comparison, "<unset>" when the
// field is absent — so an assertion on one bound cannot pass against a zero value the
// builder never wrote.
func budgetBound(bound *intstr.IntOrString) string {
	if bound == nil {
		return "<unset>"
	}
	return bound.String()
}

// liveDisruptionBudget fetches the budget in the cluster, or nil when there is none.
func liveDisruptionBudget(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	pdb := &policyv1.PodDisruptionBudget{}
	key := client.ObjectKey{Name: GetDisruptionBudgetName(dep), Namespace: dep.Namespace}
	switch err := h.k8s.client.Get(ctx, key, pdb); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		t.Fatalf("getting disruption budget: %v", err)
	}
	return pdb
}

// requireDisruptionBudget is liveDisruptionBudget where its absence is a failure.
func requireDisruptionBudget(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	pdb := liveDisruptionBudget(ctx, t, h, dep)
	if pdb == nil {
		t.Fatal("no disruption budget was created")
	}
	return pdb
}

// ownedDisruptionBudget is the live, owned budget a patch test starts from: what the
// builder renders for the pre-edit spec, plus an identity the assertion can follow
// across the pass.
func ownedDisruptionBudget(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	pdb := buildDisruptionBudget(t, dep)
	pdb.UID = seededDisruptionBudgetUID
	return pdb
}

// seedAppliedDisruptionBudget is the live, owned budget an edit test starts from, laid
// down through the operator's OWN apply rather than seeded as a typed object: only
// then does the field manager own the fields it wrote, which is what makes a bound the
// next apply stops asserting actually leave the live object. The UID is stamped
// afterwards because the fake client assigns none, so an object the pass deleted and
// recreated comes back with an empty one — which is what makes the identity check
// real.
func seedAppliedDisruptionBudget(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	if err := h.k8s.applyOwned(ctx, "disruption budget", BuildServingDisruptionBudget(dep), false); err != nil {
		t.Fatalf("seeding the applied disruption budget: %v", err)
	}
	seeded := requireDisruptionBudget(ctx, t, h, dep)
	seeded.UID = seededDisruptionBudgetUID
	if err := h.k8s.client.Update(ctx, seeded); err != nil {
		t.Fatalf("stamping the seeded disruption budget's UID: %v", err)
	}
}

// foreignDisruptionBudget holds the generated name with no owner reference to the
// OSRMDeployment, so the ownership guard must refuse to write it.
func foreignDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: GetDisruptionBudgetName(dep), Namespace: dep.Namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromString(foreignBudgetBound)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{foreignSelectorKey: "something-else"},
			},
		},
	}
}

// foreignDisruptionBudgetControlledBy holds the generated name under a controller
// reference carrying uid: the same kind and name as this deployment, a different
// identity. It is what an OSRMDeployment deleted with an orphan cascade and then
// recreated leaves behind, and the shape a guard that asked only "does this have a
// controller" would wrongly read as the operator's own.
func foreignDisruptionBudgetControlledBy(dep *osrmv1alpha1.OSRMDeployment,
	uid types.UID) *policyv1.PodDisruptionBudget {
	pdb := foreignDisruptionBudget(dep)
	pdb.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: osrmv1alpha1.GroupVersion.String(),
		Kind:       ownerKind,
		Name:       dep.Name,
		UID:        uid,
		Controller: ptr.To(true),
	}}
	return pdb
}

// foreignDisruptionBudgetMerelyOwned carries this deployment's own UID, but on a
// plain owner reference rather than a controller one. Ownership means the controller
// reference, so this object is still not the operator's to write or remove.
func foreignDisruptionBudgetMerelyOwned(dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	pdb := foreignDisruptionBudgetControlledBy(dep, dep.UID)
	pdb.OwnerReferences[0].Controller = ptr.To(false)
	return pdb
}

// With the block set the pass creates the budget, owned and selecting this
// deployment's serving pods.
func TestReconcileDisruptionBudgetCreatesIt(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	h := setup(t, dep, ds, live)

	outcome := reconcileOutcome(t, h, dep, ds)

	if outcome.DisruptionBudgetConflict {
		t.Error("DisruptionBudgetConflict should be false when the operator owns what it writes")
	}
	pdb := requireDisruptionBudget(ctx, t, h, dep)
	if got := ptr.Deref(pdb.Spec.MinAvailable, intstr.FromInt32(0)); got.IntValue() != 1 {
		t.Errorf("minAvailable = %v, want 1", got)
	}
	if !metav1.IsControlledBy(pdb, dep) {
		t.Error("the created disruption budget must be controller-owned by the OSRMDeployment")
	}
	if pdb.Spec.Selector == nil ||
		pdb.Spec.Selector.MatchLabels[osrmv1alpha1.DeploymentLabel] != dep.Name {
		t.Errorf("selector = %v, want the serving pods of %q", pdb.Spec.Selector, dep.Name)
	}
}

// An edit to the block patches the budget that is already there rather than
// replacing the object, and the bound it drops actually leaves the live object —
// switching from minAvailable to maxUnavailable would otherwise produce a budget
// carrying both, which the API rejects outright.
func TestReconcileDisruptionBudgetEditPatchesTheExistingObject(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)

	h := setup(t, dep, ds, live)
	seedAppliedDisruptionBudget(ctx, t, h, dep)

	// The user then switches to the other bound, as a percentage.
	dep.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
		MaxUnavailable: ptr.To(intstr.FromString("25%")),
	}

	reconcileOutcome(t, h, dep, ds)

	pdb := requireDisruptionBudget(ctx, t, h, dep)
	switch pdb.UID {
	case "":
		t.Error("disruption budget UID is empty: either the fixture seeded none, or the pass recreated the object")
	case seededDisruptionBudgetUID:
	default:
		t.Errorf("disruption budget UID = %q, want %q — the object was replaced, not patched",
			pdb.UID, seededDisruptionBudgetUID)
	}
	if got := budgetBound(pdb.Spec.MaxUnavailable); got != "25%" {
		t.Errorf("maxUnavailable = %v, want 25%%", got)
	}
	if pdb.Spec.MinAvailable != nil {
		t.Errorf("minAvailable = %v, want it dropped — the API rejects a budget carrying both bounds",
			*pdb.Spec.MinAvailable)
	}
}

// The budget the operator owns is reconciled toward the spec on every pass, so a hand
// edit to a field the operator asserts does not survive (ADR-0011). That only works
// because the apply over a verified-owned object forces ownership: the tampered fields
// belong to whoever wrote them, and an unforced apply would fail with a field conflict
// instead — which fails the whole serving pass, dataset swap included, until someone
// undoes the edit by hand.
func TestReconcileReassertsHandEditedDisruptionBudget(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	tampered := ownedDisruptionBudget(t, dep)
	tampered.Spec.UnhealthyPodEvictionPolicy = ptr.To(policyv1.IfHealthyBudget)
	tampered.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{foreignSelectorKey: "anything"}}

	h := setup(t, dep, ds, live, tampered)

	reconcileOutcome(t, h, dep, ds)

	pdb := requireDisruptionBudget(ctx, t, h, dep)
	if got := pdb.Spec.UnhealthyPodEvictionPolicy; got == nil || *got != policyv1.AlwaysAllow {
		t.Errorf("unhealthyPodEvictionPolicy = %v, want the operator's %q", got, policyv1.AlwaysAllow)
	}
	if pdb.Spec.Selector == nil ||
		pdb.Spec.Selector.MatchLabels[osrmv1alpha1.DeploymentLabel] != dep.Name {
		t.Errorf("selector = %v, want the serving pods of %q", pdb.Spec.Selector, dep.Name)
	}
}
