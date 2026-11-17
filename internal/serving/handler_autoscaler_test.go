package serving

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	autoscalingv2ac "k8s.io/client-go/applyconfigurations/autoscaling/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ---------------------------------------------------------------------------
// The autoscaler the pass owns: created while spec.serving.autoscaling is set,
// deleted when it goes away, and never written over a foreign object.
// ---------------------------------------------------------------------------

// seededAutoscalerUID is the UID a patch test stamps on the autoscaler it seeds. The
// fake client assigns none of its own, so an object the pass deleted and recreated
// comes back with an empty one — which is what makes the identity check real.
const seededAutoscalerUID types.UID = "serving-hpa-uid"

// autoscalerResource is the group-resource the fake client's NotFound and Conflict
// errors are built from, so the three places that need one cannot drift apart.
func autoscalerResource() schema.GroupResource {
	return schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"}
}

// liveAutoscaler fetches the autoscaler in the cluster, or nil when there is none.
func liveAutoscaler(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	key := client.ObjectKey{Name: GetAutoscalerName(dep), Namespace: dep.Namespace}
	switch err := h.k8s.client.Get(ctx, key, hpa); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		t.Fatalf("getting autoscaler: %v", err)
	}
	return hpa
}

// requireAutoscaler is liveAutoscaler where its absence is a failure.
func requireAutoscaler(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	hpa := liveAutoscaler(ctx, t, h, dep)
	if hpa == nil {
		t.Fatal("no autoscaler was created")
	}
	return hpa
}

// ownedAutoscaler is the live, owned autoscaler a patch test starts from: what the
// builder renders for the pre-edit spec, plus an identity the assertion can follow
// across the pass.
func ownedAutoscaler(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	hpa := buildAutoscaler(t, dep)
	hpa.UID = seededAutoscalerUID
	return hpa
}

// foreignAutoscaler holds the generated name with no owner reference to the
// OSRMDeployment, so the ownership guard must refuse to write it.
func foreignAutoscaler(dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: GetAutoscalerName(dep), Namespace: dep.Namespace},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "something-else",
			},
			MaxReplicas: 99,
		},
	}
}

// foreignAutoscalerControlledBy holds the generated name under a controller
// reference carrying uid: the same kind and name as this deployment, a different
// identity. It is what an OSRMDeployment deleted with an orphan cascade and then
// recreated leaves behind, and the shape a guard that asked only "does this have a
// controller" would wrongly read as the operator's own.
func foreignAutoscalerControlledBy(dep *osrmv1alpha1.OSRMDeployment,
	uid types.UID) *autoscalingv2.HorizontalPodAutoscaler {
	hpa := foreignAutoscaler(dep)
	hpa.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: osrmv1alpha1.GroupVersion.String(),
		Kind:       ownerKind,
		Name:       dep.Name,
		UID:        uid,
		Controller: ptr.To(true),
	}}
	return hpa
}

// foreignAutoscalerMerelyOwned carries this deployment's own UID, but on a plain
// owner reference rather than a controller one. Ownership means the controller
// reference, so this object is still not the operator's to write or remove.
func foreignAutoscalerMerelyOwned(dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	hpa := foreignAutoscalerControlledBy(dep, dep.UID)
	hpa.OwnerReferences[0].Controller = ptr.To(false)
	return hpa
}

// servingDep is the fixture a pass-level autoscaler test serves from: a deployment
// already serving its target dataset, so the pass reaches the autoscaler step.
func servingDep(t *testing.T) (*osrmv1alpha1.OSRMDeployment, *osrmv1alpha1.OSRMDataset, *appsv1.Deployment) {
	t.Helper()
	dep := newDeployment()
	ds := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = ds.Name
	return dep, ds, liveDeployment(t, dep, ds, completeRollout)
}

// The default shape declares no autoscaling, so the pass creates no autoscaler.
func TestReconcileWithoutAutoscalingCreatesNoAutoscaler(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	h := setup(t, dep, ds, live)

	outcome := reconcileOutcome(t, h, dep, ds)

	if outcome.AutoscalerConflict {
		t.Error("AutoscalerConflict should be false when no autoscaler is wanted")
	}
	if hpa := liveAutoscaler(ctx, t, h, dep); hpa != nil {
		t.Errorf("autoscaler %q was created without spec.serving.autoscaling", hpa.Name)
	}
}

// With autoscaling set the pass creates the autoscaler, and it drives the
// OSRMDeployment rather than the serving Deployment of the same name.
func TestReconcileAutoscalingCreatesAutoscalerTargetingTheCR(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	h := setup(t, dep, ds, live)

	reconcileOutcome(t, h, dep, ds)

	hpa := requireAutoscaler(ctx, t, h, dep)
	ref := hpa.Spec.ScaleTargetRef
	if ref.Kind != ownerKind || ref.APIVersion != osrmv1alpha1.GroupVersion.String() {
		t.Errorf("scaleTargetRef = %s/%s, want %s/%s",
			ref.APIVersion, ref.Kind, osrmv1alpha1.GroupVersion.String(), ownerKind)
	}
	if ref.Name != dep.Name {
		t.Errorf("scaleTargetRef.name = %q, want %q", ref.Name, dep.Name)
	}
	if !metav1.IsControlledBy(hpa, dep) {
		t.Error("the created autoscaler must be controller-owned by the OSRMDeployment")
	}
}

// Enabling autoscaling does not move the pod count. The Deployment keeps the
// count spec.serving.replicas holds, not the autoscaler's floor — a drop to
// minReplicas on the pass that enables autoscaling is the anti-goal of this design.
func TestReconcileEnablingAutoscalingKeepsTheReplicaCount(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	dep.Spec.Serving.Replicas = ptr.To(int32(6))
	enableAutoscaling(dep, 2, 10)
	h := setup(t, dep, ds, live)

	reconcileOutcome(t, h, dep, ds)

	if got := DesiredReplicas(appliedDeployment(ctx, t, h, dep)); got != 6 {
		t.Errorf("deployment replicas = %d, want 6 — enabling autoscaling must not scale anything", got)
	}
	if got := ptr.Deref(requireAutoscaler(ctx, t, h, dep).Spec.MinReplicas, 0); got != 2 {
		t.Errorf("autoscaler minReplicas = %d, want 2", got)
	}
}

// A count below the autoscaler's floor is applied exactly as given: correcting it is
// the autoscaler's job, through the scale subresource, and the operator clamping it
// would make two writers of one field.
func TestReconcileReplicasBelowMinReplicasIsAppliedAsGiven(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	dep.Spec.Serving.Replicas = ptr.To(int32(1))
	enableAutoscaling(dep, 4, 8)
	h := setup(t, dep, ds, live)

	reconcileOutcome(t, h, dep, ds)

	if got := DesiredReplicas(appliedDeployment(ctx, t, h, dep)); got != 1 {
		t.Errorf("deployment replicas = %d, want 1 — the operator does not clamp to minReplicas", got)
	}
}

// Removing the block deletes the autoscaler, and the pod count stays where the
// autoscaler last left it.
func TestReconcileRemovingAutoscalingDeletesTheAutoscaler(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	// What the autoscaler left behind: ten pods, and the HPA that drove them there.
	enableAutoscaling(dep, 2, 10)
	dep.Spec.Serving.Replicas = ptr.To(int32(10))
	existing := ownedAutoscaler(t, dep)
	dep.Spec.Serving.Autoscaling = nil

	h := setup(t, dep, ds, live, existing)

	reconcileOutcome(t, h, dep, ds)

	if hpa := liveAutoscaler(ctx, t, h, dep); hpa != nil {
		t.Error("the owned autoscaler must be deleted once autoscaling is removed")
	}
	if got := DesiredReplicas(appliedDeployment(ctx, t, h, dep)); got != 10 {
		t.Errorf("deployment replicas = %d, want 10 — removing autoscaling must not scale anything", got)
	}
}

// An edit to the block patches the autoscaler that is already there rather than
// replacing the object, the way the serving Deployment rolls in place.
func TestReconcileAutoscalingEditPatchesTheAutoscaler(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	existing := ownedAutoscaler(t, dep)
	// The user then widens the bounds and lowers the CPU target.
	dep.Spec.Serving.Autoscaling.MinReplicas = 3
	dep.Spec.Serving.Autoscaling.MaxReplicas = 20
	dep.Spec.Serving.Autoscaling.TargetCPUUtilizationPercentage = ptr.To(int32(45))

	h := setup(t, dep, ds, live, existing)

	reconcileOutcome(t, h, dep, ds)

	hpa := requireAutoscaler(ctx, t, h, dep)
	switch hpa.UID {
	case "":
		t.Error("autoscaler UID is empty: either the fixture seeded none, or the pass recreated the object")
	case seededAutoscalerUID:
	default:
		t.Errorf("autoscaler UID = %q, want %q — the object was replaced, not patched",
			hpa.UID, seededAutoscalerUID)
	}
	if got := ptr.Deref(hpa.Spec.MinReplicas, 0); got != 3 {
		t.Errorf("minReplicas = %d, want 3", got)
	}
	if hpa.Spec.MaxReplicas != 20 {
		t.Errorf("maxReplicas = %d, want 20", hpa.Spec.MaxReplicas)
	}
	if got := ptr.Deref(cpuMetric(t, hpa).Resource.Target.AverageUtilization, 0); got != 45 {
		t.Errorf("averageUtilization = %d, want 45", got)
	}
}

// The behavior is the operator's, not the user's. A hand edit on the owned
// autoscaler is reverted by the next pass, because every apply asserts it again.
func TestReconcileReassertsHandEditedBehavior(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	tampered := ownedAutoscaler(t, dep)
	tampered.Spec.Behavior.ScaleDown.StabilizationWindowSeconds = ptr.To(int32(0))
	tampered.Spec.Behavior.ScaleUp.Policies = []autoscalingv2.HPAScalingPolicy{{
		Type: autoscalingv2.PercentScalingPolicy, Value: 100, PeriodSeconds: 15,
	}}

	h := setup(t, dep, ds, live, tampered)

	reconcileOutcome(t, h, dep, ds)

	behavior := requireAutoscaler(ctx, t, h, dep).Spec.Behavior
	if got := ptr.Deref(behavior.ScaleDown.StabilizationWindowSeconds, -1); got != 1800 {
		t.Errorf("scaleDown.stabilizationWindowSeconds = %d, want the operator's 1800", got)
	}
	if len(behavior.ScaleUp.Policies) != 1 ||
		behavior.ScaleUp.Policies[0].Type != autoscalingv2.PodsScalingPolicy ||
		behavior.ScaleUp.Policies[0].Value != 1 {
		t.Errorf("scaleUp.policies = %+v, want the operator's single one-pod policy", behavior.ScaleUp.Policies)
	}
}

// An autoscaler of the generated name the OSRMDeployment does not own is
// reported as a conflict and never written. The conflict is an outcome field, not an
// error, so the pass still reconciles the Deployment and the Service.
func TestReconcileForeignAutoscalerConflicts(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	foreign := foreignAutoscaler(dep)

	h := setup(t, dep, ds, live, foreign)

	outcome := reconcileOutcome(t, h, dep, ds)

	if !outcome.AutoscalerConflict {
		t.Error("a foreign autoscaler holding the generated name must set AutoscalerConflict")
	}
	if outcome.Phase != SwapProceeding {
		t.Errorf("phase = %q, want %q — a conflict must not stop the serving pass", outcome.Phase, SwapProceeding)
	}
	if outcome.Deploy == nil {
		t.Error("the serving Deployment must still be applied through an autoscaler conflict")
	}

	got := requireAutoscaler(ctx, t, h, dep)
	if got.Spec.MaxReplicas != foreign.Spec.MaxReplicas || got.Spec.ScaleTargetRef.Kind != "Deployment" {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
	if metav1.GetControllerOf(got) != nil {
		t.Error("foreign autoscaler must not be adopted")
	}
}

// The autoscaler step runs last for a reason: it is the one step whose failure is
// not allowed to cost the pass its serving write. With the autoscaler read broken
// the pass still fails, but the Deployment and Service it had already applied stay
// applied — which only holds while the step order does.
func TestReconcileAppliesTheServingPathBeforeTheAutoscalerStep(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)
	target := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))

	// Nothing is live yet, so the serving apply is observable: if it never ran,
	// there is no Deployment to find.
	h := setupWithInterceptor(t, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok {
				return errors.New("autoscaler read is broken")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}, dep, target)

	if _, err := h.Reconcile(ctx, dep, target); err == nil {
		t.Fatal("a broken autoscaler read must fail the pass")
	}

	live := appliedDeployment(ctx, t, h, dep)
	if got := DesiredReplicas(live); got != 1 {
		t.Errorf("deployment replicas = %d, want 1 — the serving apply must have run first", got)
	}
}

// A swap rollout is the long window — minutes of disk restore — and it is exactly
// when an autoscaling edit or removal is most likely to land. The autoscaler step
// runs on every pass that writes anything, whatever the swap is doing, so each state
// below must still create the autoscaler when the block is set and remove the
// operator's own when it is not.
func TestReconcileAutoscalerRunsThroughEverySwapState(t *testing.T) {
	// Each case returns the pass's inputs: the deployment, the objects to seed
	// beside it, and the target dataset for this pass.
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
		t.Run(swapState.name+"/autoscaling set creates it", func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			enableAutoscaling(dep, 2, 10)
			objs, target := swapState.build(t, dep)

			h := setup(t, append(objs, dep)...)
			reconcileOutcome(t, h, dep, target)

			hpa := requireAutoscaler(ctx, t, h, dep)
			if hpa.Spec.MaxReplicas != 10 || !metav1.IsControlledBy(hpa, dep) {
				t.Errorf("autoscaler = %+v, want the operator's own with maxReplicas 10", hpa.Spec)
			}
		})

		t.Run(swapState.name+"/autoscaling unset removes it", func(t *testing.T) {
			ctx := context.Background()
			dep := newDeployment()
			enableAutoscaling(dep, 2, 10)
			objs, target := swapState.build(t, dep)
			// Seeded as the previous pass left it, then the block is taken away.
			existing := ownedAutoscaler(t, dep)
			dep.Spec.Serving.Autoscaling = nil

			h := setup(t, append(objs, dep, existing)...)
			reconcileOutcome(t, h, dep, target)

			if hpa := liveAutoscaler(ctx, t, h, dep); hpa != nil {
				t.Error("the operator's own autoscaler must be removed once the block is gone")
			}
		})
	}
}

// Ownership is the controller reference and nothing weaker. Each shape below holds
// the generated name without being the operator's, so with autoscaling set the pass
// must refuse to write it, and with autoscaling unset it must refuse to remove it.
// The middle shape is the one that matters most: it carries a controller reference
// of this very kind and name, so a guard that stopped at "has a controller" would
// adopt it, and would delete someone else's object when the block went away.
func TestReconcileAutoscalerOwnershipIsTheControllerReference(t *testing.T) {
	for _, shape := range []struct {
		name string
		hpa  func(*osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler
	}{
		{"no owner at all", foreignAutoscaler},
		{"controller reference of another incarnation", func(
			dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
			return foreignAutoscalerControlledBy(dep, "a-previous-incarnation")
		}},
		{"our UID, but not as controller", foreignAutoscalerMerelyOwned},
	} {
		for _, autoscaling := range []bool{true, false} {
			name := shape.name + "/autoscaling unset"
			if autoscaling {
				name = shape.name + "/autoscaling set"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				dep, ds, live := servingDep(t)
				if autoscaling {
					enableAutoscaling(dep, 2, 10)
				}
				foreign := shape.hpa(dep)

				h := setup(t, dep, ds, live, foreign)

				outcome := reconcileOutcome(t, h, dep, ds)

				// A conflict is reported only while the operator actually wants an
				// autoscaler; with the block unset, whose object holds the name is
				// not this deployment's concern.
				if outcome.AutoscalerConflict != autoscaling {
					t.Errorf("AutoscalerConflict = %v, want %v", outcome.AutoscalerConflict, autoscaling)
				}

				// Present and byte-for-byte as seeded: neither written over nor
				// deleted, and never adopted.
				got := requireAutoscaler(ctx, t, h, dep)
				if got.Spec.MaxReplicas != foreign.Spec.MaxReplicas ||
					got.Spec.ScaleTargetRef != foreign.Spec.ScaleTargetRef {
					t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
				}
				if metav1.IsControlledBy(got, dep) {
					t.Error("foreign autoscaler must not be adopted")
				}
			})
		}
	}
}

// With autoscaling unset the operator wants no autoscaler at all, so whose
// object holds the name is not its concern — no conflict, and no delete either.
func TestReconcileForeignAutoscalerIgnoredWithoutAutoscaling(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	foreign := foreignAutoscaler(dep)

	h := setup(t, dep, ds, live, foreign)

	outcome := reconcileOutcome(t, h, dep, ds)

	if outcome.AutoscalerConflict {
		t.Error("an unwanted autoscaler's ownership is not this deployment's concern")
	}
	if got := requireAutoscaler(ctx, t, h, dep); got.Spec.MaxReplicas != foreign.Spec.MaxReplicas {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// The delete races the garbage collector and anyone else deleting the same object, so
// a NotFound is the outcome it wanted: no error, and nothing for the controller to
// requeue on.
func TestReconcileAutoscalerDeleteIgnoresNotFound(t *testing.T) {
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	existing := ownedAutoscaler(t, dep)
	dep.Spec.Serving.Autoscaling = nil

	vanished := interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return apierrors.NewNotFound(autoscalerResource(), GetAutoscalerName(dep))
		},
	}
	h := setupWithInterceptor(t, vanished, dep, ds, live, existing)

	if _, err := h.Reconcile(context.Background(), dep, ds); err != nil {
		t.Errorf("deleting an autoscaler that is already gone must not fail the pass: %v", err)
	}
}

// The verify-then-delete race: the owned autoscaler the step read was deleted and a
// foreign one took its name before the delete landed. The UID precondition must make
// the API server refuse that delete, the step must treat the refusal as success — the
// object it verified is gone, which is what it wanted — and the foreign object must
// survive untouched.
func TestReconcileAutoscalerDeleteSparesAForeignObjectThatTookTheName(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)
	// What the step reads and verifies as its own.
	verified := ownedAutoscaler(t, dep)
	// What actually holds the name by the time the delete lands.
	recreated := foreignAutoscaler(dep)
	recreated.UID = "foreign-hpa-uid"
	dep.Spec.Serving.Autoscaling = nil

	h := setupWithInterceptor(t, enforceAutoscalerUIDPrecondition(t), dep, ds, live, recreated)
	stored := h.k8s.client
	// The step must read the object it believes is its own, so its view is diverged
	// from the stored object the way a stale cache would be. Only the step reads
	// through it; the assertion below reads what is actually stored.
	h.k8s = &k8sHandler{client: staleAutoscalerReader{Client: stored, cached: verified}}

	if _, err := h.Reconcile(ctx, dep, ds); err != nil {
		t.Errorf("a UID-mismatched delete must count as success, got: %v", err)
	}

	got := &autoscalingv2.HorizontalPodAutoscaler{}
	key := client.ObjectKey{Name: GetAutoscalerName(dep), Namespace: dep.Namespace}
	if err := stored.Get(ctx, key, got); err != nil {
		t.Fatalf("the foreign autoscaler must survive the stale delete, get err = %v", err)
	}
	if got.UID != recreated.UID {
		t.Errorf("live autoscaler UID = %q, want the foreign object %q left standing",
			got.UID, recreated.UID)
	}
}

// enforceAutoscalerUIDPrecondition emulates the API server's UID precondition, which
// the fake client does not implement: a delete whose precondition names a UID other
// than the stored object's is refused with Conflict. Without this the race test would
// pass under a delete that carries no precondition at all.
func enforceAutoscalerUIDPrecondition(t *testing.T) interceptor.Funcs {
	t.Helper()
	return interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			opts ...client.DeleteOption) error {
			delOpts := &client.DeleteOptions{}
			delOpts.ApplyOptions(opts)
			if delOpts.Preconditions == nil || delOpts.Preconditions.UID == nil {
				t.Error("Delete must carry a UID precondition")
				return cl.Delete(ctx, obj, opts...)
			}
			stored := &autoscalingv2.HorizontalPodAutoscaler{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
				return err
			}
			if *delOpts.Preconditions.UID != stored.UID {
				return apierrors.NewConflict(autoscalerResource(), obj.GetName(),
					errors.New("the UID in the precondition does not match"))
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}
}

// staleAutoscalerReader answers a HorizontalPodAutoscaler Get from a fixed object,
// the way the manager's cache would while it still holds a replaced object. Every
// other call goes to the real client, so the delete lands against what is stored.
type staleAutoscalerReader struct {
	client.Client
	cached *autoscalingv2.HorizontalPodAutoscaler
}

func (r staleAutoscalerReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption) error {
	if hpa, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok {
		r.cached.DeepCopyInto(hpa)
		return nil
	}
	return r.Client.Get(ctx, key, obj, opts...)
}

// Nothing served and no servable target: the pass returns before any write, so a
// first deploy creates no autoscaler and the delete branch never runs either.
func TestReconcileNothingServedWritesNoAutoscaler(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	enableAutoscaling(dep, 2, 10)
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
	if hpa := liveAutoscaler(ctx, t, h, dep); hpa != nil {
		t.Errorf("autoscaler %q was created before anything is served", hpa.Name)
	}
}

// Each failed call on the autoscaler must reach the controller as an error, so the
// pass backs off and retries instead of reporting a state it never achieved. The Get
// is the one that matters most: swallowing it reads as "no autoscaler exists", which
// would silently leave an owned autoscaler standing after the block was removed.
func TestReconcileAutoscalerErrors(t *testing.T) {
	ctx := context.Background()
	boom := apierrors.NewInternalError(errors.New("boom"))

	failOnAutoscalerGet := interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok {
				return boom
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}
	failOnAutoscalerApply := interceptor.Funcs{
		Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption) error {
			if _, ok := obj.(*autoscalingv2ac.HorizontalPodAutoscalerApplyConfiguration); ok {
				return boom
			}
			return cl.Apply(ctx, obj, opts...)
		},
	}
	failOnAutoscalerDelete := interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			opts ...client.DeleteOption) error {
			if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok {
				return boom
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}

	for _, tt := range []struct {
		name        string
		fns         interceptor.Funcs
		autoscaling bool
	}{
		{"wraps Get failure", failOnAutoscalerGet, true},
		{"wraps Apply failure", failOnAutoscalerApply, true},
		// A delete that fails for any reason other than the two "already gone"
		// signals is a real failure:
		// only NotFound, or the Conflict a UID precondition raises when a different
		// object now holds the name, mean the object the step wanted gone is already gone.
		{"wraps Delete failure", failOnAutoscalerDelete, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dep, ds, live := servingDep(t)
			enableAutoscaling(dep, 2, 10)
			existing := ownedAutoscaler(t, dep)
			if !tt.autoscaling {
				dep.Spec.Serving.Autoscaling = nil
			}

			h := setupWithInterceptor(t, tt.fns, dep, ds, live, existing)

			_, err := h.Reconcile(ctx, dep, ds)
			if err == nil || !apierrors.IsInternalError(err) {
				t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
			}
		})
	}
}

// A foreign autoscaler created between the guard's cached not-found read and the apply
// must fail the apply rather than be force-adopted: the guard's verdict controls
// ForceOwnership, and the not-found branch applies unforced, so the raced-in object's
// field ownership rejects the operator's assertions (ADR-0011). Same shape as the
// Deployment's raced-adoption check.
func TestReconcileRacedForeignAutoscalerNotAdopted(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	enableAutoscaling(dep, 2, 10)

	// The autoscaler read reports not-found — the stale cached view — while the
	// tracker already holds a foreign object of that name.
	stale := true
	staleGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*autoscalingv2.HorizontalPodAutoscaler); ok && stale {
				stale = false
				return apierrors.NewNotFound(autoscalerResource(), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	h := setupWithInterceptor(t, staleGet, dep, ds, live)

	foreign := foreignAutoscaler(dep)
	if err := h.k8s.client.Create(ctx, foreign, client.FieldOwner("intruder")); err != nil {
		t.Fatalf("seeding foreign autoscaler: %v", err)
	}

	if _, err := h.Reconcile(ctx, dep, ds); err == nil {
		t.Fatal("reconcile must fail when a foreign autoscaler raced in; an unforced apply should conflict, not adopt")
	}
	if got := requireAutoscaler(ctx, t, h, dep); metav1.GetControllerOf(got) != nil {
		t.Error("the raced-in autoscaler must not be adopted")
	}
}
