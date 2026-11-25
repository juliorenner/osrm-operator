package serving

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ---------------------------------------------------------------------------
// The PodDisruptionBudget the pass owns: created while
// spec.serving.disruptionBudget is set, deleted when it goes away, and never
// written over a foreign object.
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
	if err := h.k8s.applyDisruptionBudget(ctx, dep, false); err != nil {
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

// The default shape declares no budget, so the pass creates none.
func TestReconcileWithoutDisruptionBudgetCreatesNone(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	h := setup(t, dep, ds, live)

	outcome := reconcileOutcome(t, h, dep, ds)

	if outcome.DisruptionBudgetConflict {
		t.Error("DisruptionBudgetConflict should be false when no budget is wanted")
	}
	if pdb := liveDisruptionBudget(ctx, t, h, dep); pdb != nil {
		t.Errorf("disruption budget %q was created without spec.serving.disruptionBudget", pdb.Name)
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

// Removing the block deletes the owned budget. Run against the interceptor that
// enforces the UID precondition, because the fake client ignores preconditions on its
// own: a delete preconditioned on the wrong UID — the deployment's, or an empty one —
// would be refused by a real API server with Conflict, which this step swallows as
// success, so the budget would survive every pass while the operator reported it gone.
func TestReconcileRemovingDisruptionBudgetDeletesIt(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	existing := ownedDisruptionBudget(t, dep)
	dep.Spec.Serving.DisruptionBudget = nil

	h := setupWithInterceptor(t, enforceDisruptionBudgetUIDPrecondition(t), dep, ds, live, existing)

	reconcileOutcome(t, h, dep, ds)

	if pdb := liveDisruptionBudget(ctx, t, h, dep); pdb != nil {
		t.Error("the owned disruption budget must be deleted once the block is removed")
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

// A foreign budget created between the guard's cached not-found read and the apply must
// fail the apply rather than be force-adopted: the guard's verdict controls
// ForceOwnership, and the not-found branch applies unforced, so the raced-in object's
// field ownership rejects the operator's assertions (ADR-0011). Without this the
// operator would overwrite a user's object and stamp its own owner reference on it,
// which garbage collection would later act on.
func TestReconcileRacedForeignDisruptionBudgetNotAdopted(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)

	// The budget read reports not-found — the stale cached view — while the tracker
	// already holds a foreign object of that name.
	stale := true
	staleGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*policyv1.PodDisruptionBudget); ok && stale {
				stale = false
				return apierrors.NewNotFound(disruptionBudgetResource(), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	h := setupWithInterceptor(t, staleGet, dep, ds, live)

	foreign := foreignDisruptionBudget(dep)
	if err := h.k8s.client.Create(ctx, foreign, client.FieldOwner("intruder")); err != nil {
		t.Fatalf("seeding foreign disruption budget: %v", err)
	}

	if _, err := h.Reconcile(ctx, dep, ds); err == nil {
		t.Fatal("reconcile must fail when a foreign budget raced in; an unforced apply should conflict, not adopt")
	}
	if got := requireDisruptionBudget(ctx, t, h, dep); metav1.GetControllerOf(got) != nil {
		t.Error("the raced-in disruption budget must not be adopted")
	}
}

// A budget of the generated name the OSRMDeployment does not own is reported as
// a conflict and never written. The conflict is an outcome field, not an error, so the
// pass still reconciles the Deployment and the Service.
func TestReconcileForeignDisruptionBudgetConflicts(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	foreign := foreignDisruptionBudget(dep)

	h := setup(t, dep, ds, live, foreign)

	outcome := reconcileOutcome(t, h, dep, ds)

	if !outcome.DisruptionBudgetConflict {
		t.Error("a foreign disruption budget holding the generated name must set DisruptionBudgetConflict")
	}
	if outcome.Phase != SwapProceeding {
		t.Errorf("phase = %q, want %q — a conflict must not stop the serving pass", outcome.Phase, SwapProceeding)
	}
	if outcome.Deploy == nil {
		t.Error("the serving Deployment must still be applied through a disruption budget conflict")
	}

	got := requireDisruptionBudget(ctx, t, h, dep)
	if budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
	if metav1.GetControllerOf(got) != nil {
		t.Error("foreign disruption budget must not be adopted")
	}
}

// With the block unset the operator wants no budget at all, so whose object
// holds the name is not its concern — no conflict, and no delete either.
func TestReconcileForeignDisruptionBudgetIgnoredWhenUnset(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	foreign := foreignDisruptionBudget(dep)

	h := setup(t, dep, ds, live, foreign)

	outcome := reconcileOutcome(t, h, dep, ds)

	if outcome.DisruptionBudgetConflict {
		t.Error("an unwanted budget's ownership is not this deployment's concern")
	}
	got := requireDisruptionBudget(ctx, t, h, dep)
	if budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// Nothing served and no servable target: the pass returns before any write, so a
// first deploy creates no budget and the delete branch never runs either.
func TestReconcileNothingServedWritesNoDisruptionBudget(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	enableDisruptionBudget(dep)
	// The target exists but is still compiling, so there is nothing to serve.
	target := ownedDatasetNamed(dep, dataset.GetTargetDatasetName(dep))

	h := setup(t, dep, target)

	outcome := reconcileOutcome(t, h, dep, nil)

	if outcome.Phase != SwapBlocked {
		t.Fatalf("phase = %q, want %q", outcome.Phase, SwapBlocked)
	}
	if outcome.Deploy != nil {
		t.Error("nothing should have been applied")
	}
	if pdb := liveDisruptionBudget(ctx, t, h, dep); pdb != nil {
		t.Errorf("disruption budget %q was created before anything is served", pdb.Name)
	}
}

// The delete races the garbage collector and anyone else deleting the same object, so
// a NotFound is the outcome it wanted: no error, and nothing for the controller to
// requeue on.
func TestReconcileDisruptionBudgetDeleteIgnoresNotFound(t *testing.T) {
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	existing := ownedDisruptionBudget(t, dep)
	dep.Spec.Serving.DisruptionBudget = nil

	vanished := interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return apierrors.NewNotFound(disruptionBudgetResource(), GetDisruptionBudgetName(dep))
		},
	}
	h := setupWithInterceptor(t, vanished, dep, ds, live, existing)

	if _, err := h.Reconcile(context.Background(), dep, ds); err != nil {
		t.Errorf("deleting a budget that is already gone must not fail the pass: %v", err)
	}
}

// The verify-then-delete race: the owned budget the step read was deleted and a
// foreign one took its name before the delete landed. The UID precondition must make
// the API server refuse that delete, the step must treat the refusal as success — the
// object it verified is gone, which is what it wanted — and the foreign object must
// survive untouched.
func TestReconcileDisruptionBudgetDeleteSparesAForeignObjectThatTookTheName(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableDisruptionBudget(dep)
	// What the step reads and verifies as its own.
	verified := ownedDisruptionBudget(t, dep)
	// What actually holds the name by the time the delete lands.
	recreated := foreignDisruptionBudget(dep)
	recreated.UID = "foreign-pdb-uid"
	dep.Spec.Serving.DisruptionBudget = nil

	h := setupWithInterceptor(t, enforceDisruptionBudgetUIDPrecondition(t), dep, ds, live, recreated)
	stored := h.k8s.client
	// The step must read the object it believes is its own, so its view is diverged
	// from the stored object the way a stale cache would be. Only the step reads
	// through it; the assertion below reads what is actually stored.
	h.k8s.client = staleDisruptionBudgetReader{Client: stored, cached: verified}

	if _, err := h.Reconcile(ctx, dep, ds); err != nil {
		t.Errorf("a UID-mismatched delete must count as success, got: %v", err)
	}

	got := &policyv1.PodDisruptionBudget{}
	key := client.ObjectKey{Name: GetDisruptionBudgetName(dep), Namespace: dep.Namespace}
	if err := stored.Get(ctx, key, got); err != nil {
		t.Fatalf("the foreign disruption budget must survive the stale delete, get err = %v", err)
	}
	if got.UID != recreated.UID {
		t.Errorf("live disruption budget UID = %q, want the foreign object %q left standing",
			got.UID, recreated.UID)
	}
}

// enforceDisruptionBudgetUIDPrecondition emulates the API server's UID precondition,
// which the fake client does not implement: a delete whose precondition names a UID
// other than the stored object's is refused with Conflict. Without this the race test
// would pass under a delete that carries no precondition at all.
func enforceDisruptionBudgetUIDPrecondition(t *testing.T) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			opts ...client.DeleteOption) error {
			if _, ok := obj.(*policyv1.PodDisruptionBudget); !ok {
				return cl.Delete(ctx, obj, opts...)
			}
			delOpts := &client.DeleteOptions{}
			delOpts.ApplyOptions(opts)
			if delOpts.Preconditions == nil || delOpts.Preconditions.UID == nil {
				t.Error("Delete must carry a UID precondition")
				return cl.Delete(ctx, obj, opts...)
			}
			stored := &policyv1.PodDisruptionBudget{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
				return err
			}
			if *delOpts.Preconditions.UID != stored.UID {
				return apierrors.NewConflict(disruptionBudgetResource(), obj.GetName(),
					errors.New("the UID in the precondition does not match"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}
}

// staleDisruptionBudgetReader answers a PodDisruptionBudget Get from a fixed object,
// the way the manager's cache would while it still holds a replaced object. Every
// other call goes to the real client, so the delete lands against what is stored.
type staleDisruptionBudgetReader struct {
	client.Client
	cached *policyv1.PodDisruptionBudget
}

func (r staleDisruptionBudgetReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption) error {
	if pdb, ok := obj.(*policyv1.PodDisruptionBudget); ok {
		r.cached.DeepCopyInto(pdb)
		return nil
	}
	return r.Client.Get(ctx, key, obj, opts...)
}

// Each failed call on the budget must reach the controller as an error, so the pass
// backs off and retries instead of reporting a state it never achieved. The Get is the
// one that matters most: swallowing it reads as "no budget exists", which would
// silently leave an owned budget standing after the block was removed.
func TestReconcileDisruptionBudgetErrors(t *testing.T) {
	ctx := context.Background()
	boom := apierrors.NewInternalError(errors.New("boom"))

	failOnGet := interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*policyv1.PodDisruptionBudget); ok {
				return boom
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
	failOnApply := interceptor.Funcs{
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption) error {
			if _, ok := obj.(*policyv1ac.PodDisruptionBudgetApplyConfiguration); ok {
				return boom
			}
			return cl.Apply(ctx, obj, opts...)
		},
	}
	failOnDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			opts ...client.DeleteOption) error {
			if _, ok := obj.(*policyv1.PodDisruptionBudget); ok {
				return boom
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}

	for _, tt := range []struct {
		name   string
		fns    interceptor.Funcs
		budget bool
	}{
		{"wraps Get failure", failOnGet, true},
		{"wraps Apply failure", failOnApply, true},
		// A delete that fails for any reason other than the two "already gone"
		// signals is a real failure:
		// only NotFound, or the Conflict a UID precondition raises when a different
		// object now holds the name, mean the object the step wanted gone is already gone.
		{"wraps Delete failure", failOnDelete, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dep, ds, live := servingDep(t)
			enableDisruptionBudget(dep)
			existing := ownedDisruptionBudget(t, dep)
			if !tt.budget {
				dep.Spec.Serving.DisruptionBudget = nil
			}

			h := setupWithInterceptor(t, tt.fns, dep, ds, live, existing)

			_, err := h.Reconcile(ctx, dep, ds)
			if err == nil || !apierrors.IsInternalError(err) {
				t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Gaps a mutation pass found: the guard's strength, the step's place in the pass,
// and its independence from the autoscaler. The autoscaler has the same three
// tables; these are their budget twins.
// ---------------------------------------------------------------------------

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

// Ownership is the controller reference and nothing weaker. Each shape below holds
// the generated name without being the operator's, so with the block set the pass
// must refuse to write it, and with the block unset it must refuse to remove it. The
// middle shape matters most: it carries a controller reference of this very kind and
// name, so a guard that stopped at "has a controller" would adopt it, and would
// delete someone else's object when the block went away.
func TestReconcileDisruptionBudgetOwnershipIsTheControllerReference(t *testing.T) {
	for _, shape := range []struct {
		name string
		pdb  func(*osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget
	}{
		{"no owner at all", foreignDisruptionBudget},
		{"controller reference of another incarnation", func(
			dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
			return foreignDisruptionBudgetControlledBy(dep, "a-previous-incarnation")
		}},
		{"our UID, but not as controller", foreignDisruptionBudgetMerelyOwned},
	} {
		for _, blockSet := range []bool{true, false} {
			name := shape.name + "/block unset"
			if blockSet {
				name = shape.name + "/block set"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				dep, ds, live := servingDep(t)
				if blockSet {
					enableDisruptionBudget(dep)
				}
				foreign := shape.pdb(dep)

				h := setup(t, dep, ds, live, foreign)

				outcome := reconcileOutcome(t, h, dep, ds)

				// A conflict is reported only while the operator actually wants a
				// budget; with the block unset, whose object holds the name is not
				// this deployment's concern.
				if outcome.DisruptionBudgetConflict != blockSet {
					t.Errorf("DisruptionBudgetConflict = %v, want %v",
						outcome.DisruptionBudgetConflict, blockSet)
				}

				// Present and as seeded: neither written over nor deleted, never adopted.
				got := requireDisruptionBudget(ctx, t, h, dep)
				if budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
					t.Errorf("foreign budget was written to: %+v", got.Spec)
				}
				if metav1.IsControlledBy(got, dep) {
					t.Error("foreign budget must not be adopted")
				}
			})
		}
	}
}

// A swap rollout is the window the budget exists for, so the step runs on every pass
// that writes anything, whatever the swap is doing.
func TestReconcileDisruptionBudgetRunsThroughEverySwapState(t *testing.T) {
	for _, swapState := range []struct {
		name  string
		build func(*testing.T, *osrmv1alpha1.OSRMDeployment) (
			objs []client.Object, target *osrmv1alpha1.OSRMDataset)
	}{
		{"rolling out a new target over a served one", func(t *testing.T,
			dep *osrmv1alpha1.OSRMDeployment) ([]client.Object, *osrmv1alpha1.OSRMDataset) {
			served := builtDatasetNamed(dep, "served-before-the-swap")
			target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
			dep.Status.Served.Dataset = served.Name
			return []client.Object{served, target,
				liveDeployment(t, dep, served, incompleteRollout)}, target
		}},
		{"reverting after a given-up swap", func(t *testing.T,
			dep *osrmv1alpha1.OSRMDeployment) ([]client.Object, *osrmv1alpha1.OSRMDataset) {
			served := builtDatasetNamed(dep, "served-before-the-swap")
			target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
			withSwapFailed(dep)
			dep.Status.Served.Dataset = served.Name
			return []client.Object{served, target,
				liveDeployment(t, dep, served, stalledRollout)}, target
		}},
		{"no target, holding the served dataset", func(t *testing.T,
			dep *osrmv1alpha1.OSRMDeployment) ([]client.Object, *osrmv1alpha1.OSRMDataset) {
			served := builtDatasetNamed(dep, "served-before-the-swap")
			dep.Status.Served.Dataset = served.Name
			return []client.Object{served,
				liveDeployment(t, dep, served, completeRollout)}, nil
		}},
	} {
		t.Run(swapState.name+"/block set creates it", func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			enableDisruptionBudget(dep)
			objs, target := swapState.build(t, dep)

			h := setup(t, append(objs, dep)...)
			reconcileOutcome(t, h, dep, target)

			pdb := requireDisruptionBudget(ctx, t, h, dep)
			if !metav1.IsControlledBy(pdb, dep) {
				t.Errorf("budget = %+v, want the operator's own", pdb.Spec)
			}
		})

		t.Run(swapState.name+"/block unset removes it", func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			enableDisruptionBudget(dep)
			objs, target := swapState.build(t, dep)
			// Seeded as the previous pass left it, then the block is taken away.
			existing := ownedDisruptionBudget(t, dep)
			dep.Spec.Serving.DisruptionBudget = nil

			h := setup(t, append(objs, dep, existing)...)
			reconcileOutcome(t, h, dep, target)

			if pdb := liveDisruptionBudget(ctx, t, h, dep); pdb != nil {
				t.Error("the operator's own budget must be removed once the block is gone")
			}
		})
	}
}

// The budget step runs last for a reason: its failure must not cost the pass its
// serving write. With the budget read broken the pass still fails, but the Deployment
// it had already applied stays applied — which only holds while the step order does.
func TestReconcileAppliesTheServingPathBeforeTheDisruptionBudgetStep(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	enableDisruptionBudget(dep)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))

	// Nothing is live yet, so the serving apply is observable: if it never ran,
	// there is no Deployment to find.
	h := setupWithInterceptor(t, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*policyv1.PodDisruptionBudget); ok {
				return errors.New("budget read is broken")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}, dep, target)

	if _, err := h.Reconcile(ctx, dep, target); err == nil {
		t.Fatal("a broken budget read must fail the pass")
	}

	if live := appliedDeployment(ctx, t, h, dep); DesiredReplicas(live) != fixtureMinAvailable+1 {
		t.Errorf("deployment replicas = %d, want %d — the serving apply must have run first",
			DesiredReplicas(live), fixtureMinAvailable+1)
	}
}

// The two conflicts are independent: a contended autoscaler must not stop the budget
// being reconciled, and both can stand at once.
func TestReconcileDisruptionBudgetIsIndependentOfTheAutoscalerConflict(t *testing.T) {
	t.Run("a foreign autoscaler does not skip the budget", func(t *testing.T) {
		ctx := context.Background()
		dep, ds, live := servingDep(t)
		enableAutoscaling(dep, 2, 10)
		enableDisruptionBudget(dep)

		h := setup(t, dep, ds, live, foreignAutoscaler(dep))

		outcome := reconcileOutcome(t, h, dep, ds)

		if !outcome.AutoscalerConflict {
			t.Error("the foreign autoscaler must be reported")
		}
		if outcome.DisruptionBudgetConflict {
			t.Error("the budget is the operator's own, so it must not be reported as contended")
		}
		pdb := requireDisruptionBudget(ctx, t, h, dep)
		if !metav1.IsControlledBy(pdb, dep) {
			t.Error("the owned budget must still be created through an autoscaler conflict")
		}
	})

	t.Run("both contended are both reported", func(t *testing.T) {
		dep, ds, live := servingDep(t)
		enableAutoscaling(dep, 2, 10)
		enableDisruptionBudget(dep)

		h := setup(t, dep, ds, live, foreignAutoscaler(dep), foreignDisruptionBudget(dep))

		outcome := reconcileOutcome(t, h, dep, ds)

		if !outcome.AutoscalerConflict || !outcome.DisruptionBudgetConflict {
			t.Errorf("flags = autoscaler %v, budget %v — both must be reported",
				outcome.AutoscalerConflict, outcome.DisruptionBudgetConflict)
		}
	})
}
