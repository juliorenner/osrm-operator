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
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	autoscalingv2ac "k8s.io/client-go/applyconfigurations/autoscaling/v2"
	policyv1ac "k8s.io/client-go/applyconfigurations/policy/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func setup(t *testing.T, objs ...client.Object) *ServingHandler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(objs...).Build()
	return New(c, c, clocktesting.NewFakeClock(testNow))
}

func setupWithInterceptor(t *testing.T, fns interceptor.Funcs, objs ...client.Object) *ServingHandler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(fns).Build()
	return New(c, c, clocktesting.NewFakeClock(testNow))
}

// reconcileServing runs the apply step the way Reconcile does: read the live serving
// Deployment once, then hand it to apply.
func reconcileServing(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset) (*appsv1.Deployment, error) {
	t.Helper()
	live, _, err := h.k8s.getDeployment(ctx, client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace})
	if err != nil {
		t.Fatalf("retrieving serving deployment: %v", err)
	}
	return h.apply(ctx, dep, ds, live)
}

// appliedDeployment fetches the serving Deployment the apply pass wrote.
func appliedDeployment(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *appsv1.Deployment {
	t.Helper()
	live := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	return live
}

// seededDeploymentUID is the UID the roll-in-place fixtures stamp on the serving
// Deployment they seed. It has to come from the fixture: the fake client assigns no
// UID of its own, so an object the pass deleted and recreated comes back with an
// empty one — which is what makes the identity check real instead of a comparison of
// two empty strings.
const seededDeploymentUID types.UID = "serving-deploy-uid"

// seededServingDeployment is the live, owned serving Deployment a roll-in-place test
// starts from: what the builder renders for the pre-edit spec, plus an identity the
// assertion can follow across the pass.
func seededServingDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) *appsv1.Deployment {
	t.Helper()
	live := ownedDeployment(t, dep, ds, appsv1.DeploymentStatus{})
	live.UID = seededDeploymentUID
	return live
}

// assertRolledInPlace proves the pass rolled the pod template of the Deployment the
// fixture seeded rather than replacing the object: exactly one Deployment, still
// carrying the seeded UID. An empty UID fails loudly, because it means either the
// fixture seeded none — making the check vacuous — or the pass recreated the object.
func assertRolledInPlace(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) {
	t.Helper()
	list := &appsv1.DeploymentList{}
	if err := h.k8s.client.List(ctx, list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("listing deployments: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("deployments = %d, want 1 rolled in place", len(list.Items))
	}
	switch got := list.Items[0].UID; got {
	case "":
		t.Fatal("deployment UID is empty: either the fixture seeded none, or the pass recreated the object")
	case seededDeploymentUID:
	default:
		t.Errorf("deployment UID = %q, want %q — the object was replaced, not rolled",
			got, seededDeploymentUID)
	}
}

// ownedDeployment is a typed fixture for seeding the fake client: the desired
// Deployment (as the builder renders it) with a caller-chosen status.
func ownedDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset, status appsv1.DeploymentStatus) *appsv1.Deployment {
	t.Helper()
	obj := buildDeployment(t, dep, ds)
	obj.Status = status
	return obj
}

func TestReconcileCreatesDeploymentAndService(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	h := setup(t, dep, ds)

	applied, err := reconcileServing(ctx, t, h, dep, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if RolloutComplete(applied) {
		t.Error("a freshly created Deployment must not report its rollout complete")
	}

	deploy := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, deploy); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if !metav1.IsControlledBy(deploy, dep) {
		t.Error("deployment should be controller-owned by the OSRMDeployment")
	}
	// The applied owner reference is what GC (ADR-0009), the Owns() watches, and the
	// conflict guard all key on — pin its full shape.
	ref := metav1.GetControllerOf(deploy)
	if ref.APIVersion != "osrm.juliorenner/v1alpha1" || ref.Kind != "OSRMDeployment" {
		t.Errorf("controller ref = %s/%s, want osrm.juliorenner/v1alpha1/OSRMDeployment",
			ref.APIVersion, ref.Kind)
	}
	if ref.Name != dep.Name || ref.UID != dep.UID {
		t.Errorf("controller ref name/uid = %s/%s, want %s/%s", ref.Name, ref.UID, dep.Name, dep.UID)
	}
	if ref.BlockOwnerDeletion == nil || !*ref.BlockOwnerDeletion {
		t.Error("controller ref must set blockOwnerDeletion=true")
	}

	svc := &corev1.Service{}
	svcKey := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, svcKey, svc); err != nil {
		t.Fatalf("service not found: %v", err)
	}
	if !metav1.IsControlledBy(svc, dep) {
		t.Error("service should be controller-owned by the OSRMDeployment")
	}
}

func TestReconcileDeploymentConflict(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	// A same-named Deployment the OSRMDeployment does NOT own must not be adopted.
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: GetServingName(dep), Namespace: dep.Namespace},
	}

	h := setup(t, dep, ds, foreign)

	if _, err := reconcileServing(ctx, t, h, dep, ds); !errors.Is(err, ErrDeploymentConflict) {
		t.Fatalf("err = %v, want ErrDeploymentConflict", err)
	}

	// The conflict must short-circuit before the write: the foreign Deployment
	// keeps its (empty) spec instead of being forced to the desired state.
	live := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if len(live.Spec.Template.Spec.Containers) != 0 {
		t.Error("foreign deployment must not be written to")
	}
}

func TestReconcileServiceConflict(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: GetServiceName(dep), Namespace: dep.Namespace},
	}

	h := setup(t, dep, ds, foreign)

	if _, err := reconcileServing(ctx, t, h, dep, ds); !errors.Is(err, ErrServiceConflict) {
		t.Fatalf("err = %v, want ErrServiceConflict", err)
	}

	live := &corev1.Service{}
	key := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("service not found: %v", err)
	}
	if len(live.Spec.Ports) != 0 {
		t.Error("foreign service must not be written to")
	}
}

func TestReconcileUpdatesOwnedDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// Existing owned Deployment built from an older desired state (2 replicas).
	dep.Spec.Serving.Replicas = ptr.To(int32(2))
	existing := ownedDeployment(t, dep, ds, appsv1.DeploymentStatus{})
	// The user then scales the OSRMDeployment to 3.
	dep.Spec.Serving.Replicas = ptr.To(int32(3))

	h := setup(t, dep, ds, existing)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	live := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if live.Spec.Replicas == nil || *live.Spec.Replicas != 3 {
		t.Errorf("replicas = %v, want 3 (serving resources reconcile in place)", live.Spec.Replicas)
	}
}

// The Service is applied on every reconcile, so drift on an operator-asserted field
// is reverted rather than surviving indefinitely (it was create-only before ADR-0011).
func TestReconcileCorrectsServiceDrift(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	drifted := buildService(t, dep)
	drifted.Spec.Ports[0].TargetPort = intstr.FromInt32(8080)

	h := setup(t, dep, ds, drifted)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	live := &corev1.Service{}
	key := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("service not found: %v", err)
	}
	if got := live.Spec.Ports[0].TargetPort; got != intstr.FromInt32(5000) {
		t.Errorf("targetPort = %v, want 5000 (drift must be corrected)", got)
	}
}

// A reconcile of unchanged desired state must be a no-op write: SSA asserts only the
// operator-set fields, so the stored spec stays put instead of churning the Owns()
// watch. Stability is asserted two ways: the spec must deep-equal across reconciles
// (catches value churn), and the operator's server-side-apply managedFields entry
// must be identical across steady-state reconciles (catches field-ownership churn —
// the apply asserting a different field set each pass — and, via the entry's Time,
// any rewrite of the stored object, since the field manager only bumps Time when the
// apply changes something). metadata.generation is deliberately NOT asserted: the
// fake client never maintains it, so a generation comparison could never fail.
//
// The managedFields comparison starts at the second reconcile: the fake client
// normalizes the create-path apply (raw patch) and the update-path apply (typed
// round-trip, which materializes empty structs like container resources) differently,
// so the entry written by the creating pass differs from steady state in the fake
// only — a real API server extracts the same field set on every pass.
func TestReconcileNoOpKeepsDeploymentStable(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	// Include the scheduling pair so its emit path is proven no-op-stable too:
	// a re-apply that re-encoded either field differently would fail the
	// deep-equal below.
	dep.Spec.Serving.NodeSelector, dep.Spec.Serving.Tolerations = servingSchedulingPair()

	// Test-local client: the fake client strips managedFields from returned
	// objects unless WithReturnManagedFields is set.
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(dep, ds).
		WithReturnManagedFields().Build()
	h := New(c, c, clocktesting.NewFakeClock(testNow))

	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	get := func() *appsv1.Deployment {
		live := &appsv1.Deployment{}
		if err := h.k8s.client.Get(ctx, key, live); err != nil {
			t.Fatalf("deployment not found: %v", err)
		}
		return live
	}

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	first := get()

	// Pin the rollout-mechanics fields on the STORED object so the no-op
	// comparisons below demonstrably cover them: a later reconcile dropping or
	// changing either would fail the deep-equal, not slip by as an empty-vs-empty
	// match.
	if first.Spec.RevisionHistoryLimit == nil || *first.Spec.RevisionHistoryLimit != 0 {
		t.Errorf("stored revisionHistoryLimit = %v, want 0", first.Spec.RevisionHistoryLimit)
	}
	if want := servingProgressDeadlineSeconds(dep.Spec.Serving.Probes); first.Spec.ProgressDeadlineSeconds == nil ||
		*first.Spec.ProgressDeadlineSeconds != want {
		t.Errorf("stored progressDeadlineSeconds = %v, want %d", first.Spec.ProgressDeadlineSeconds, want)
	}

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	second := get()

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	third := get()

	if !reflect.DeepEqual(first.Spec, second.Spec) {
		t.Errorf("spec changed across a no-op reconcile:\nfirst:  %+v\nsecond: %+v", first.Spec, second.Spec)
	}
	if !reflect.DeepEqual(second.Spec, third.Spec) {
		t.Errorf("spec changed across a no-op reconcile:\nsecond: %+v\nthird:  %+v", second.Spec, third.Spec)
	}

	managedEntry := func(d *appsv1.Deployment) *metav1.ManagedFieldsEntry {
		for i := range d.ManagedFields {
			e := d.ManagedFields[i]
			if e.Manager == fieldManager && e.Operation == metav1.ManagedFieldsOperationApply {
				return &d.ManagedFields[i]
			}
		}
		return nil
	}
	secondEntry, thirdEntry := managedEntry(second), managedEntry(third)
	if secondEntry == nil || thirdEntry == nil {
		t.Fatalf("missing %q apply managedFields entry: second=%v third=%v",
			fieldManager, secondEntry, thirdEntry)
	}
	// Compare everything but Time: the apply timestamp legitimately advances between
	// the two applies, so including it made this a second-boundary flake. What must
	// not churn is the set of fields the manager owns.
	withoutTime := func(e *metav1.ManagedFieldsEntry) metav1.ManagedFieldsEntry {
		copied := *e
		copied.Time = nil
		return copied
	}
	if !reflect.DeepEqual(withoutTime(secondEntry), withoutTime(thirdEntry)) {
		t.Errorf("managedFields entry churned across a no-op reconcile:\nsecond: %+v\nthird:  %+v",
			secondEntry, thirdEntry)
	}
}

func TestReconcileReportsRolloutCompletion(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		status       func(gen int64) appsv1.DeploymentStatus
		wantComplete bool
	}{
		{
			"ready when rollout complete and generation observed",
			func(gen int64) appsv1.DeploymentStatus {
				return appsv1.DeploymentStatus{
					ObservedGeneration: gen,
					Replicas:           1,
					UpdatedReplicas:    1,
					AvailableReplicas:  1,
				}
			},
			true,
		},
		{
			"pending while unavailable",
			func(gen int64) appsv1.DeploymentStatus {
				return appsv1.DeploymentStatus{
					ObservedGeneration: gen,
					Replicas:           1,
					UpdatedReplicas:    1,
					AvailableReplicas:  0,
				}
			},
			false,
		},
		{
			"pending while generation lags",
			func(gen int64) appsv1.DeploymentStatus {
				return appsv1.DeploymentStatus{
					ObservedGeneration: gen - 1,
					Replicas:           1,
					UpdatedReplicas:    1,
					AvailableReplicas:  1,
				}
			},
			false,
		},
		{
			// maxUnavailable 0 keeps old-RS pods available through the whole
			// rollout: availability alone must not report Ready.
			"pending mid-rollout: available via old RS but not yet updated",
			func(gen int64) appsv1.DeploymentStatus {
				return appsv1.DeploymentStatus{
					ObservedGeneration: gen,
					Replicas:           2, // old pod + surge pod
					UpdatedReplicas:    0,
					AvailableReplicas:  1,
				}
			},
			false,
		},
		{
			"pending while a surge pod lingers: total replicas exceed desired",
			func(gen int64) appsv1.DeploymentStatus {
				return appsv1.DeploymentStatus{
					ObservedGeneration: gen,
					Replicas:           2,
					UpdatedReplicas:    1,
					AvailableReplicas:  1,
				}
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep, ds := newDeployment(), newBuiltDataset()
			existing := ownedDeployment(t, dep, ds, appsv1.DeploymentStatus{})
			svc := buildService(t, dep)

			h := setup(t, dep, ds, existing, svc)

			// Reconcile once so the fake client assigns the post-apply generation,
			// then stamp the status the Deployment controller would have written.
			if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			live := &appsv1.Deployment{}
			key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
			if err := h.k8s.client.Get(ctx, key, live); err != nil {
				t.Fatalf("deployment not found: %v", err)
			}
			live.Status = tt.status(live.Generation)
			if err := h.k8s.client.Status().Update(ctx, live); err != nil {
				t.Fatalf("stamping status: %v", err)
			}

			applied, err := reconcileServing(ctx, t, h, dep, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := RolloutComplete(applied); got != tt.wantComplete {
				t.Errorf("RolloutComplete(applied) = %t, want %t", got, tt.wantComplete)
			}
		})
	}
}

func TestReconcileErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("wraps Get failure", func(t *testing.T) {
		dep, ds := newDeployment(), newBuiltDataset()
		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Service); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, dep, ds)

		_, err := reconcileServing(ctx, t, h, dep, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})

	t.Run("wraps Apply failure", func(t *testing.T) {
		dep, ds := newDeployment(), newBuiltDataset()
		h := setupWithInterceptor(t, interceptor.Funcs{
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration,
				opts ...client.ApplyOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, dep, ds)

		_, err := reconcileServing(ctx, t, h, dep, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}

// A foreign same-named Deployment created between the guard's cached not-found read
// and the apply must fail the apply instead of being silently force-adopted: the
// guard's verdict controls ForceOwnership, and the not-found branch applies unforced,
// so the raced-in object's field ownership rejects the operator's assertions
// (ADR-0011).
func TestReconcileRacedForeignDeploymentNotAdopted(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// The first Deployment read reports not-found — the stale cached view — while
	// the tracker actually holds a foreign same-named object; later reads pass
	// through so the test can inspect the outcome.
	stale := true
	staleGet := interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && stale {
				stale = false
				return apierrors.NewNotFound(appsv1.Resource("deployments"), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(dep, ds).
		WithInterceptorFuncs(staleGet).Build()

	intruderLabels := map[string]string{"app": "intruder"}
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: GetServingName(dep), Namespace: dep.Namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: intruderLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: intruderLabels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "intruder", Image: "intruder:latest"},
				}},
			},
		},
	}
	if err := c.Create(ctx, foreign, client.FieldOwner("intruder")); err != nil {
		t.Fatalf("seeding foreign deployment: %v", err)
	}

	h := New(c, c, clocktesting.NewFakeClock(testNow))
	if _, err := reconcileServing(ctx, t, h, dep, ds); err == nil {
		t.Fatal("reconcile must fail when a foreign object raced in; unforced apply should conflict, not adopt")
	}

	got := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatalf("reading raced object: %v", err)
	}
	if metav1.IsControlledBy(got, dep) {
		t.Error("foreign deployment was adopted by the OSRMDeployment despite the race")
	}
	if got.Spec.Template.Spec.Containers[0].Image != "intruder:latest" {
		t.Errorf("foreign deployment was mutated: image = %q", got.Spec.Template.Spec.Containers[0].Image)
	}
}

// ---------------------------------------------------------------------------
// The mechanics both optional serving objects share, asserted once over both: the
// ownership guard, the conflict report, the guarded delete, the step's place in the
// pass. What is specific to one object — the autoscaler's scale target and behavior,
// the budget's bound and selector — has its own section below.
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

// ---------------------------------------------------------------------------
// What is the autoscaler's alone: the object it scales, the behavior the operator
// imposes, and the replica count it must not disturb. The guard, the conflict report
// and the guarded delete are in the shared section above, asserted over this
// object and the disruption budget together.
// ---------------------------------------------------------------------------

// seededAutoscalerUID is the UID a patch test stamps on the autoscaler it seeds. The
// fake client assigns none of its own, so an object the pass deleted and recreated
// comes back with an empty one — which is what makes the identity check real.
const seededAutoscalerUID types.UID = "serving-hpa-uid"

// autoscalerResource is the group-resource the fake client's NotFound and Conflict
// errors are built from, so the places that need one cannot drift apart.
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

// servingDep is the fixture a pass-level test serves from: a deployment already
// serving its target dataset, so the pass reaches the optional-resource steps.
func servingDep(t *testing.T) (*osrmv1alpha1.OSRMDeployment, *osrmv1alpha1.OSRMDataset, *appsv1.Deployment) {
	t.Helper()
	dep := newDeployment()
	ds := builtDatasetNamed(dep, dataset.GetTargetDatasetName(dep))
	dep.Status.Served.Dataset = ds.Name
	return dep, ds, liveDeployment(t, dep, ds, completeRollout)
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

// Removing the block leaves the pod count where the autoscaler last put it. The
// delete itself is in the shared table.
func TestReconcileRemovingAutoscalingKeepsTheReplicaCount(t *testing.T) {
	ctx := context.Background()
	dep, ds, live := servingDep(t)
	// What the autoscaler left behind: ten pods, and the HPA that drove them there.
	enableAutoscaling(dep, 2, 10)
	dep.Spec.Serving.Replicas = ptr.To(int32(10))
	existing := ownedAutoscaler(t, dep)
	dep.Spec.Serving.Autoscaling = nil

	h := setup(t, dep, ds, live, existing)

	reconcileOutcome(t, h, dep, ds)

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

// ---------------------------------------------------------------------------
// What is the budget's alone: the bound it carries, the pods it selects, and the
// eviction policy the operator imposes. The guard, the conflict report and the guarded
// delete are in the shared section above, asserted over this object and the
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

// P17: an affinity edit is serving config — it rolls the same serving Deployment's
// pod template in place through the apply, never replacing the object.
func TestReconcileAffinityEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// The deployment already serves, with the operator's default affinity.
	h := setup(t, dep, ds, seededServingDeployment(t, dep, ds))

	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertRolledInPlace(ctx, t, h, dep)
	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the edited one %+v", got, want)
	}
}

// Q4 through the apply: switching from the default to a required-only anti-affinity
// must leave nothing of the preferred list behind on the live object. The edit
// replaces a list the operator owns with an empty one, which a payload-level test
// cannot prove — only a real server-side apply can.
func TestReconcileRequiredAffinityReplacesTheDefaultTerm(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	live := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	if live == nil || live.PodAntiAffinity == nil ||
		len(live.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("first apply must carry the default preferred term, got %+v", live)
	}

	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()}
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the required rule alone %+v", got, want)
	}
}

// Q6: clearing spec.serving.affinity must restore the operator's default — the user
// going back to "unset" is the same input as never having set it.
func TestReconcileClearedAffinityRestoresDefault(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity; !reflect.DeepEqual(
		got, &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}) {
		t.Fatalf("first apply must carry the user's affinity, got %+v", got)
	}

	dep.Spec.Serving.Affinity = nil
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(dep.Name)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the default restored %+v", got, want)
	}
}

// Clearing the serving scheduling pair must actually unpin the pods: the builder
// omits the fields rather than asserting empty collections, so the SSA apply
// releases the operator's ownership and the live pod template drops both fields.
func TestReconcileClearedSchedulingUnpinsDeployment(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.NodeSelector, dep.Spec.Serving.Tolerations = servingSchedulingPair()

	h := setup(t, dep, ds)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live := &appsv1.Deployment{}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if len(live.Spec.Template.Spec.NodeSelector) == 0 || len(live.Spec.Template.Spec.Tolerations) == 0 {
		t.Fatal("first apply must pin the pod template with the scheduling pair")
	}

	// The user clears the pair; the next apply must remove both fields.
	dep.Spec.Serving.NodeSelector = nil
	dep.Spec.Serving.Tolerations = nil

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if got := live.Spec.Template.Spec.NodeSelector; len(got) != 0 {
		t.Errorf("nodeSelector = %v, want removed after the pair is cleared", got)
	}
	if got := live.Spec.Template.Spec.Tolerations; len(got) != 0 {
		t.Errorf("tolerations = %v, want removed after the pair is cleared", got)
	}
}

// testPriorityClass is the PriorityClass name the priority tests set and clear.
const testPriorityClass = "routing-critical"

// P18: a priorityClassName edit is serving config — it rolls the same serving
// Deployment's pod template in place through the apply, never creating a second one.
func TestReconcilePriorityClassNameEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// The deployment already serves, at the cluster's default pod priority.
	h := setup(t, dep, ds, seededServingDeployment(t, dep, ds))

	dep.Spec.Serving.PriorityClassName = testPriorityClass
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertRolledInPlace(ctx, t, h, dep)
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got != testPriorityClass {
		t.Errorf("priorityClassName = %q, want %q", got, testPriorityClass)
	}
}

// Clearing priorityClassName must remove the key from the pod template rather than
// pin an empty string there: the builder omits the field, so the apply releases the
// operator's ownership of it.
func TestReconcileClearedPriorityClassNameLeavesPodTemplate(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.PriorityClassName = testPriorityClass

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got == "" {
		t.Fatal("first apply must set the pod template's priorityClassName")
	}

	dep.Spec.Serving.PriorityClassName = ""
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got != "" {
		t.Errorf("priorityClassName = %q, want removed after it is cleared", got)
	}
}

// Clearing spec.serving.resources must actually unbound the pods: the builder omits
// the field rather than asserting an empty requirements struct, so the SSA apply
// releases the operator's ownership and the live container drops both requests and
// limits.
func TestReconcileClearedResourcesUnpinsDeployment(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.Resources = servingResourcesBlock()

	h := setup(t, dep, ds)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live := &appsv1.Deployment{}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	container := live.Spec.Template.Spec.Containers[0]
	if len(container.Resources.Requests) == 0 || len(container.Resources.Limits) == 0 {
		t.Fatal("first apply must set the serving container's resources")
	}

	// The user clears the block; the next apply must remove both maps.
	dep.Spec.Serving.Resources = nil

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	container = live.Spec.Template.Spec.Containers[0]
	if got := container.Resources.Requests; len(got) != 0 {
		t.Errorf("requests = %v, want removed after the block is cleared", got)
	}
	if got := container.Resources.Limits; len(got) != 0 {
		t.Errorf("limits = %v, want removed after the block is cleared", got)
	}
}
