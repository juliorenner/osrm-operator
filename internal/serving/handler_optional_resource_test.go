package serving

import (
	"context"
	"errors"
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	autoscalingv2ac "k8s.io/client-go/applyconfigurations/autoscaling/v2"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ---------------------------------------------------------------------------
// The mechanics both optional serving objects share, asserted once over both: the
// ownership guard, the conflict report, the guarded delete, the step's place in the
// pass. What is specific to one object — the autoscaler's scale target and behavior,
// the budget's bound and selector — stays in its own file.
// ---------------------------------------------------------------------------

// optionalResourceKind is one optional serving object as the shared tables need to see
// it: how to ask for it, how to read it back, and how to recognise it in an interceptor.
type optionalResourceKind struct {
	name string

	// enable sets the spec block that asks for this object, plus whatever admission
	// requires beside it.
	enable func(*osrmv1alpha1.OSRMDeployment)
	// disable takes the block away again.
	disable func(*osrmv1alpha1.OSRMDeployment)

	// owned is the live, operator-owned object a delete or patch test starts from:
	// what the builder renders, carrying an identity the assertion can follow.
	owned func(*testing.T, *osrmv1alpha1.OSRMDeployment) client.Object
	// foreignShapes each hold the generated name without being the operator's.
	foreignShapes []foreignShape

	// live returns the object in the cluster, or nil when there is none.
	live func(context.Context, *testing.T, *ServingHandler, *osrmv1alpha1.OSRMDeployment) client.Object
	// conflict reads this object's conflict flag off the outcome.
	conflict func(ServingOutcome) bool

	// empty is a typed object to read into; matches recognises this kind's typed
	// object and its apply configuration, so one interceptor can target it; copyInto
	// writes a cached object over one the client was asked to fill.
	matches  func(any) bool
	empty    func() client.Object
	copyInto func(t *testing.T, cached, into client.Object)
	resource func() schema.GroupResource

	// assertUntouched fails when got's whole Spec is not want's as it was seeded.
	// The whole Spec, because a partial comparison lets a write the operator should
	// never have made — the autoscaler's bounds or behavior, the budget's selector —
	// pass as untouched.
	assertUntouched func(t *testing.T, got, want client.Object)
}

// foreignShape is one way an object can hold the generated name without being the
// operator's to write or remove.
type foreignShape struct {
	name string
	obj  func(*osrmv1alpha1.OSRMDeployment) client.Object
}

// optionalResourceKinds is the table every shared test runs over.
func optionalResourceKinds() []optionalResourceKind {
	return []optionalResourceKind{autoscalerKind(), disruptionBudgetKind()}
}

func autoscalerKind() optionalResourceKind {
	return optionalResourceKind{
		name:    "autoscaler",
		enable:  func(dep *osrmv1alpha1.OSRMDeployment) { enableAutoscaling(dep, 2, 10) },
		disable: func(dep *osrmv1alpha1.OSRMDeployment) { dep.Spec.Serving.Autoscaling = nil },
		owned: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) client.Object {
			return ownedAutoscaler(t, dep)
		},
		foreignShapes: []foreignShape{
			{"no owner at all", func(dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignAutoscaler(dep)
			}},
			{"controller reference of another incarnation", func(
				dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignAutoscalerControlledBy(dep, "a-previous-incarnation")
			}},
			{"our UID, but not as controller", func(dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignAutoscalerMerelyOwned(dep)
			}},
		},
		live: func(ctx context.Context, t *testing.T, h *ServingHandler,
			dep *osrmv1alpha1.OSRMDeployment) client.Object {
			if hpa := liveAutoscaler(ctx, t, h, dep); hpa != nil {
				return hpa
			}
			return nil
		},
		conflict: func(o ServingOutcome) bool { return o.AutoscalerConflict },
		matches: func(obj any) bool {
			switch obj.(type) {
			case *autoscalingv2.HorizontalPodAutoscaler,
				*autoscalingv2ac.HorizontalPodAutoscalerApplyConfiguration:
				return true
			}
			return false
		},
		empty: func() client.Object { return &autoscalingv2.HorizontalPodAutoscaler{} },
		copyInto: func(t *testing.T, cached, into client.Object) {
			t.Helper()
			from, ok := cached.(*autoscalingv2.HorizontalPodAutoscaler)
			to, alsoOk := into.(*autoscalingv2.HorizontalPodAutoscaler)
			if !ok || !alsoOk {
				t.Fatalf("copyInto wants autoscalers, got %T and %T", cached, into)
			}
			from.DeepCopyInto(to)
		},
		resource: autoscalerResource,
		assertUntouched: func(t *testing.T, got, want client.Object) {
			t.Helper()
			g, ok := got.(*autoscalingv2.HorizontalPodAutoscaler)
			w, alsoOk := want.(*autoscalingv2.HorizontalPodAutoscaler)
			if !ok || !alsoOk {
				t.Fatalf("assertUntouched wants autoscalers, got %T and %T", got, want)
			}
			if !reflect.DeepEqual(g.Spec, w.Spec) {
				t.Errorf("foreign autoscaler was written to:\n got %+v\nwant %+v", g.Spec, w.Spec)
			}
		},
	}
}

func disruptionBudgetKind() optionalResourceKind {
	return optionalResourceKind{
		name:    "disruption budget",
		enable:  enableDisruptionBudget,
		disable: func(dep *osrmv1alpha1.OSRMDeployment) { dep.Spec.Serving.DisruptionBudget = nil },
		owned: func(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) client.Object {
			return ownedDisruptionBudget(t, dep)
		},
		foreignShapes: []foreignShape{
			{"no owner at all", func(dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignDisruptionBudget(dep)
			}},
			{"controller reference of another incarnation", func(
				dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignDisruptionBudgetControlledBy(dep, "a-previous-incarnation")
			}},
			{"our UID, but not as controller", func(dep *osrmv1alpha1.OSRMDeployment) client.Object {
				return foreignDisruptionBudgetMerelyOwned(dep)
			}},
		},
		live: func(ctx context.Context, t *testing.T, h *ServingHandler,
			dep *osrmv1alpha1.OSRMDeployment) client.Object {
			if pdb := liveDisruptionBudget(ctx, t, h, dep); pdb != nil {
				return pdb
			}
			return nil
		},
		conflict: func(o ServingOutcome) bool { return o.DisruptionBudgetConflict },
		matches: func(obj any) bool {
			switch obj.(type) {
			case *policyv1.PodDisruptionBudget, *policyv1ac.PodDisruptionBudgetApplyConfiguration:
				return true
			}
			return false
		},
		empty: func() client.Object { return &policyv1.PodDisruptionBudget{} },
		copyInto: func(t *testing.T, cached, into client.Object) {
			t.Helper()
			from, ok := cached.(*policyv1.PodDisruptionBudget)
			to, alsoOk := into.(*policyv1.PodDisruptionBudget)
			if !ok || !alsoOk {
				t.Fatalf("copyInto wants disruption budgets, got %T and %T", cached, into)
			}
			from.DeepCopyInto(to)
		},
		resource: disruptionBudgetResource,
		assertUntouched: func(t *testing.T, got, want client.Object) {
			t.Helper()
			g, ok := got.(*policyv1.PodDisruptionBudget)
			w, alsoOk := want.(*policyv1.PodDisruptionBudget)
			if !ok || !alsoOk {
				t.Fatalf("assertUntouched wants disruption budgets, got %T and %T", got, want)
			}
			if !reflect.DeepEqual(g.Spec, w.Spec) {
				t.Errorf("foreign disruption budget was written to:\n got %+v\nwant %+v", g.Spec, w.Spec)
			}
		},
	}
}

// requireLive is live where the object's absence is a failure.
func (res optionalResourceKind) requireLive(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) client.Object {
	t.Helper()
	obj := res.live(ctx, t, h, dep)
	if obj == nil {
		t.Fatalf("no %s was found", res.name)
	}
	return obj
}

// staleRead answers the first Get of this kind from cached, the way the manager's cache
// would while it still holds an object that has since been replaced. One-shot on
// purpose: the pass reads the object once, and the assertions afterwards must see what
// is actually stored.
func (res optionalResourceKind) staleRead(t *testing.T, cached client.Object) interceptor.Funcs {
	t.Helper()
	stale := true
	return interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if res.matches(obj) && stale {
				stale = false
				res.copyInto(t, cached, obj)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
}

// staleNotFound is staleRead's other half: the first Get of this kind reports the
// object missing while the tracker already holds one.
func (res optionalResourceKind) staleNotFound() interceptor.Funcs {
	stale := true
	return interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if res.matches(obj) && stale {
				stale = false
				return apierrors.NewNotFound(res.resource(), key.Name)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
}

// enforceUIDPrecondition emulates the API server's UID precondition, which the fake
// client does not implement: a delete whose precondition names a UID other than the
// stored object's is refused with Conflict. Without it the delete tables would pass
// under a delete that carries no precondition at all.
func (res optionalResourceKind) enforceUIDPrecondition(t *testing.T) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			opts ...client.DeleteOption) error {
			if !res.matches(obj) {
				return cl.Delete(ctx, obj, opts...)
			}
			delOpts := &client.DeleteOptions{}
			delOpts.ApplyOptions(opts)
			if delOpts.Preconditions == nil || delOpts.Preconditions.UID == nil {
				t.Errorf("Delete of the %s must carry a UID precondition", res.name)
				return cl.Delete(ctx, obj, opts...)
			}
			stored := res.empty()
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
				return err
			}
			if *delOpts.Preconditions.UID != stored.GetUID() {
				return apierrors.NewConflict(res.resource(), obj.GetName(),
					errors.New("the UID in the precondition does not match"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}
}

// servingDepWith is the fixture a shared table starts from: a deployment already
// serving its target dataset, so the pass reaches the optional-resource steps, with
// this kind's spec block set.
func servingDepWith(t *testing.T, res optionalResourceKind) (*osrmv1alpha1.OSRMDeployment,
	*osrmv1alpha1.OSRMDataset, *appsv1.Deployment) {
	t.Helper()
	dep, ds, live := servingDep(t)
	res.enable(dep)
	return dep, ds, live
}

// With no spec block the operator wants no object, so the pass creates none and
// reports no conflict.
func TestOptionalResourceNotWantedIsNotCreated(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep, ds, live := servingDep(t)
			h := setup(t, dep, ds, live)

			outcome := reconcileOutcome(t, h, dep, ds)

			if res.conflict(outcome) {
				t.Errorf("the %s conflict flag must be false when none is wanted", res.name)
			}
			if obj := res.live(ctx, t, h, dep); obj != nil {
				t.Errorf("%s %q was created without its spec block", res.name, obj.GetName())
			}
		})
	}
}

// Removing the block deletes the object the operator owns. Run against the interceptor
// that enforces the UID precondition, because the fake client ignores preconditions on
// its own: a delete preconditioned on the wrong UID — the deployment's, or an empty one
// — would be refused by a real API server with Conflict, which this step swallows as
// success, so the object would survive every pass while the operator reported it gone.
func TestOptionalResourceRemovingTheBlockDeletesTheOwnedObject(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep, ds, live := servingDepWith(t, res)
			existing := res.owned(t, dep)
			res.disable(dep)

			h := setupWithInterceptor(t, res.enforceUIDPrecondition(t), dep, ds, live, existing)

			reconcileOutcome(t, h, dep, ds)

			if obj := res.live(ctx, t, h, dep); obj != nil {
				t.Errorf("the owned %s must be deleted once its block is removed", res.name)
			}
		})
	}
}

// An object of the generated name the OSRMDeployment does not own is reported as a
// conflict and never written. The conflict is an outcome field, not an error, so the
// pass still reconciles the Deployment and the Service.
func TestOptionalResourceForeignObjectConflicts(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep, ds, live := servingDepWith(t, res)
			foreign := res.foreignShapes[0].obj(dep)

			h := setup(t, dep, ds, live, foreign)

			outcome := reconcileOutcome(t, h, dep, ds)

			if !res.conflict(outcome) {
				t.Errorf("a foreign %s holding the generated name must be reported", res.name)
			}
			if outcome.Phase != SwapProceeding {
				t.Errorf("phase = %q, want %q — a conflict must not stop the serving pass",
					outcome.Phase, SwapProceeding)
			}
			if outcome.Deploy == nil {
				t.Errorf("the serving Deployment must still be applied through a %s conflict", res.name)
			}

			got := res.requireLive(ctx, t, h, dep)
			res.assertUntouched(t, got, foreign)
			if metav1.GetControllerOf(got) != nil {
				t.Errorf("foreign %s must not be adopted", res.name)
			}
		})
	}
}

// Ownership is the controller reference and nothing weaker. Each shape below holds the
// generated name without being the operator's, so with the block set the pass must
// refuse to write it, and with the block unset it must refuse to remove it. The middle
// shape matters most: it carries a controller reference of this very kind and name, so
// a guard that stopped at "does this have a controller" would adopt it, and would
// delete someone else's object when the block went away.
func TestOptionalResourceOwnershipIsTheControllerReference(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		for _, shape := range res.foreignShapes {
			for _, wanted := range []bool{true, false} {
				blockState := "/block unset"
				if wanted {
					blockState = "/block set"
				}
				t.Run(res.name+"/"+shape.name+blockState, func(t *testing.T) {
					ctx := context.Background()
					dep, ds, live := servingDep(t)
					if wanted {
						res.enable(dep)
					}
					foreign := shape.obj(dep)

					h := setup(t, dep, ds, live, foreign)

					outcome := reconcileOutcome(t, h, dep, ds)

					// A conflict is reported only while the operator actually wants
					// the object; with the block unset, whose object holds the name
					// is not this deployment's concern.
					if res.conflict(outcome) != wanted {
						t.Errorf("%s conflict = %v, want %v", res.name, res.conflict(outcome), wanted)
					}

					// Present and as seeded: neither written over nor deleted, and
					// never adopted.
					got := res.requireLive(ctx, t, h, dep)
					res.assertUntouched(t, got, foreign)
					if metav1.IsControlledBy(got, dep) {
						t.Errorf("foreign %s must not be adopted", res.name)
					}
				})
			}
		}
	}
}

// The delete races the garbage collector and anyone else deleting the same object, so a
// NotFound is the outcome it wanted: no error, and nothing for the controller to
// requeue on.
func TestOptionalResourceDeleteIgnoresNotFound(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			dep, ds, live := servingDepWith(t, res)
			existing := res.owned(t, dep)
			res.disable(dep)

			vanished := interceptor.Funcs{
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
					opts ...client.DeleteOption) error {
					if res.matches(obj) {
						return apierrors.NewNotFound(res.resource(), obj.GetName())
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}
			h := setupWithInterceptor(t, vanished, dep, ds, live, existing)

			if _, err := h.Reconcile(context.Background(), dep, ds); err != nil {
				t.Errorf("deleting a %s that is already gone must not fail the pass: %v", res.name, err)
			}
		})
	}
}

// The verify-then-delete race: the owned object the step read was deleted and a foreign
// one took its name before the delete landed. The UID precondition must make the API
// server refuse that delete, the step must treat the refusal as success — the object it
// verified is gone, which is what it wanted — and the foreign object must survive
// untouched.
func TestOptionalResourceDeleteSparesAForeignObjectThatTookTheName(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep, ds, live := servingDepWith(t, res)
			// What the step reads and verifies as its own.
			verified := res.owned(t, dep)
			// What actually holds the name by the time the delete lands.
			recreated := res.foreignShapes[0].obj(dep)
			recreated.SetUID(types.UID("foreign-uid"))
			res.disable(dep)

			// The step's read is diverged from the stored object the way a stale cache
			// would be, while the delete lands against what is stored.
			fns := res.enforceUIDPrecondition(t)
			fns.Get = res.staleRead(t, verified).Get
			h := setupWithInterceptor(t, fns, dep, ds, live, recreated)

			if _, err := h.Reconcile(ctx, dep, ds); err != nil {
				t.Errorf("a UID-mismatched delete must count as success, got: %v", err)
			}

			got := res.requireLive(ctx, t, h, dep)
			if got.GetUID() != recreated.GetUID() {
				t.Errorf("live %s UID = %q, want the foreign object %q left standing",
					res.name, got.GetUID(), recreated.GetUID())
			}
		})
	}
}

// A foreign object created between the guard's cached not-found read and the apply must
// fail the apply rather than be force-adopted: the guard's verdict controls
// ForceOwnership, and the not-found branch applies unforced, so the raced-in object's
// field ownership rejects the operator's assertions (ADR-0011). Without this the
// operator would overwrite a user's object and stamp its own owner reference on it,
// which garbage collection would later act on.
func TestOptionalResourceRacedForeignObjectNotAdopted(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep, ds, live := servingDepWith(t, res)

			h := setupWithInterceptor(t, res.staleNotFound(), dep, ds, live)

			foreign := res.foreignShapes[0].obj(dep)
			if err := h.k8s.client.Create(ctx, foreign, client.FieldOwner("intruder")); err != nil {
				t.Fatalf("seeding the foreign %s: %v", res.name, err)
			}

			if _, err := h.Reconcile(ctx, dep, ds); err == nil {
				t.Fatalf("reconcile must fail when a foreign %s raced in; "+
					"an unforced apply should conflict, not adopt", res.name)
			}
			if got := res.requireLive(ctx, t, h, dep); metav1.GetControllerOf(got) != nil {
				t.Errorf("the raced-in %s must not be adopted", res.name)
			}
		})
	}
}

// Each failed call on the object must reach the controller as an error, so the pass
// backs off and retries instead of reporting a state it never achieved. The Get is the
// one that matters most: swallowing it reads as "no object exists", which would
// silently leave an owned object standing after its block was removed.
func TestOptionalResourceErrors(t *testing.T) {
	ctx := context.Background()
	boom := apierrors.NewInternalError(errors.New("boom"))

	for _, res := range optionalResourceKinds() {
		failOnGet := interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if res.matches(obj) {
					return boom
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}
		failOnApply := interceptor.Funcs{
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration,
				opts ...client.ApplyOption) error {
				if res.matches(obj) {
					return boom
				}
				return cl.Apply(ctx, obj, opts...)
			},
		}
		failOnDelete := interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				if res.matches(obj) {
					return boom
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}

		for _, tt := range []struct {
			name   string
			fns    interceptor.Funcs
			wanted bool
		}{
			{"wraps Get failure", failOnGet, true},
			{"wraps Apply failure", failOnApply, true},
			// A delete that fails for any reason other than the two "already gone"
			// signals is a real failure: only NotFound, or the Conflict a UID
			// precondition raises when a different object now holds the name, mean the
			// object the step wanted gone is already gone.
			{"wraps Delete failure", failOnDelete, false},
		} {
			t.Run(res.name+"/"+tt.name, func(t *testing.T) {
				dep, ds, live := servingDepWith(t, res)
				existing := res.owned(t, dep)
				if !tt.wanted {
					res.disable(dep)
				}

				h := setupWithInterceptor(t, tt.fns, dep, ds, live, existing)

				_, err := h.Reconcile(ctx, dep, ds)
				if err == nil || !apierrors.IsInternalError(err) {
					t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
				}
			})
		}
	}
}

// swapState is one state the dataset swap can be in when a pass runs, with the objects
// to seed and the target dataset for that pass.
type swapState struct {
	name  string
	build func(*testing.T, *osrmv1alpha1.OSRMDeployment) (
		objs []client.Object, target *osrmv1alpha1.OSRMDataset)
}

func swapStates() []swapState {
	return []swapState{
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
	}
}

// A swap rollout is the long window — minutes of disk restore — and it is exactly when
// an edit or a removal is most likely to land. These steps run on every pass that
// writes anything, whatever the swap is doing, so each state below must still create
// the object when its block is set and remove the operator's own when it is not.
func TestOptionalResourceRunsThroughEverySwapState(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		for _, state := range swapStates() {
			t.Run(res.name+"/"+state.name+"/block set creates it", func(t *testing.T) {
				ctx := context.Background()
				dep := newDeployment()
				res.enable(dep)
				objs, target := state.build(t, dep)

				h := setup(t, append(objs, dep)...)
				reconcileOutcome(t, h, dep, target)

				got := res.requireLive(ctx, t, h, dep)
				if !metav1.IsControlledBy(got, dep) {
					t.Errorf("%s %q is not the operator's own", res.name, got.GetName())
				}
			})

			t.Run(res.name+"/"+state.name+"/block unset removes it", func(t *testing.T) {
				ctx := context.Background()
				dep := newDeployment()
				res.enable(dep)
				objs, target := state.build(t, dep)
				// Seeded as the previous pass left it, then the block is taken away.
				existing := res.owned(t, dep)
				res.disable(dep)

				h := setup(t, append(objs, dep, existing)...)
				reconcileOutcome(t, h, dep, target)

				if obj := res.live(ctx, t, h, dep); obj != nil {
					t.Errorf("the operator's own %s must be removed once the block is gone", res.name)
				}
			})
		}
	}
}

// These steps run last for a reason: theirs is the one failure that must not cost the
// pass its serving write. With the object's read broken the pass still fails, but the
// Deployment it had already applied stays applied — which only holds while the step
// order does.
func TestOptionalResourceStepRunsAfterTheServingApply(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			res.enable(dep)
			target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
			wantReplicas := ptr.Deref(dep.Spec.Serving.Replicas, defaultReplicas)

			// Nothing is live yet, so the serving apply is observable: if it never
			// ran, there is no Deployment to find.
			h := setupWithInterceptor(t, interceptor.Funcs{
				Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if res.matches(obj) {
						return errors.New("the read is broken")
					}
					return cl.Get(ctx, key, obj, opts...)
				},
			}, dep, target)

			if _, err := h.Reconcile(ctx, dep, target); err == nil {
				t.Fatalf("a broken %s read must fail the pass", res.name)
			}

			if got := DesiredReplicas(appliedDeployment(ctx, t, h, dep)); got != wantReplicas {
				t.Errorf("deployment replicas = %d, want %d — the serving apply must have run first",
					got, wantReplicas)
			}
		})
	}
}

// Nothing served and no servable target: the pass returns before any write, so a first
// deploy creates nothing and the delete branch never runs either.
func TestOptionalResourceNothingServedWritesNothing(t *testing.T) {
	for _, res := range optionalResourceKinds() {
		t.Run(res.name, func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			res.enable(dep)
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
			if obj := res.live(ctx, t, h, dep); obj != nil {
				t.Errorf("%s %q was created before anything is served", res.name, obj.GetName())
			}
		})
	}
}

// The two conflicts are independent: a contended autoscaler must not stop the budget
// being reconciled, and both can stand at once.
func TestOptionalResourceConflictsAreIndependent(t *testing.T) {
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
