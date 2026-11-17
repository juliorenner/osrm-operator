package serving

import (
	"context"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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

// servingDep is the fixture a pass-level autoscaler test serves from: a deployment
// already serving its target dataset, so the pass reaches the autoscaler step.
func servingDep(t *testing.T) (*osrmv1alpha1.OSRMDeployment, *osrmv1alpha1.OSRMDataset, *appsv1.Deployment) {
	t.Helper()
	dep := newDeployment()
	ds := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = ds.Name
	return dep, ds, liveDeployment(t, dep, ds, completeRollout)
}

// P1: the default shape declares no autoscaling, so the pass creates no autoscaler.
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

// P3: with autoscaling set the pass creates the autoscaler, and it drives the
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

// P5: enabling autoscaling does not move the pod count. The Deployment keeps the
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

// P8: removing the block deletes the autoscaler, and the pod count stays where the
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

// P9: an edit to the block patches the autoscaler that is already there rather than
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

// Q9: the behavior is the operator's, not the user's. A hand edit on the owned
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

// P10: an autoscaler of the generated name the OSRMDeployment does not own is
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

// P10b: with autoscaling unset the operator wants no autoscaler at all, so whose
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
			return apierrors.NewNotFound(
				schema.GroupResource{Group: "autoscaling", Resource: "horizontalpodautoscalers"},
				GetAutoscalerName(dep))
		},
	}
	h := setupWithInterceptor(t, vanished, dep, ds, live, existing)

	if _, err := h.Reconcile(context.Background(), dep, ds); err != nil {
		t.Errorf("deleting an autoscaler that is already gone must not fail the pass: %v", err)
	}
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
