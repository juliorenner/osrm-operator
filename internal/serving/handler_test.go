package serving

import (
	"context"
	"errors"
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func setup(t *testing.T, objs ...client.Object) *ServingHandler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(objs...).Build()
	return New(c)
}

func setupWithInterceptor(t *testing.T, fns interceptor.Funcs, objs ...client.Object) *ServingHandler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(buildScheme(t)).WithObjects(objs...).
		WithInterceptorFuncs(fns).Build()
	return New(c)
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
	h := New(c)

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
	if first.Spec.ProgressDeadlineSeconds == nil ||
		*first.Spec.ProgressDeadlineSeconds != servingProgressDeadlineSeconds {
		t.Errorf("stored progressDeadlineSeconds = %v, want %d",
			first.Spec.ProgressDeadlineSeconds, servingProgressDeadlineSeconds)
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

// RolloutComplete is the single predicate both the serving phase and the snapshot-GC
// release decision key on: all four conditions at desired means the swap finished;
// anything less — including a freshly applied template with no new-RS pods yet — must
// read as incomplete, or GC could release the snapshot the pods still serve.
func TestRolloutComplete(t *testing.T) {
	deploymentWithStatus := func(status appsv1.DeploymentStatus) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
			Status:     status,
		}
	}

	tests := []struct {
		name   string
		status appsv1.DeploymentStatus
		want   bool
	}{
		{
			"complete: all four conditions at desired",
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2,
			},
			true,
		},
		{
			"incomplete mid-rollout: updated replicas below desired",
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 1, AvailableReplicas: 2,
			},
			false,
		},
		{
			"incomplete: template applied but no new-RS pods yet",
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 0, AvailableReplicas: 2,
			},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RolloutComplete(deploymentWithStatus(tt.status)); got != tt.want {
				t.Errorf("RolloutComplete = %t, want %t (status %+v)", got, tt.want, tt.status)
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

	h := New(c)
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

// RolloutStalled must be scoped to the rollout under way, not merely to the
// presence of a timed-out condition: the Deployment controller latches
// ProgressDeadlineExceeded until replica counters move upward, and a template
// repoint momentarily moves them down.
func TestRolloutStalled(t *testing.T) {
	deployment := func(observedGeneration int64, updatedReplicas int32,
		cond *appsv1.DeploymentCondition) *appsv1.Deployment {
		deploy := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: observedGeneration,
				UpdatedReplicas:    updatedReplicas,
			},
		}
		if cond != nil {
			deploy.Status.Conditions = []appsv1.DeploymentCondition{*cond}
		}
		return deploy
	}
	progressing := func(status corev1.ConditionStatus, reason string) *appsv1.DeploymentCondition {
		return &appsv1.DeploymentCondition{
			Type:   appsv1.DeploymentProgressing,
			Status: status,
			Reason: reason,
		}
	}

	tests := []struct {
		name   string
		deploy *appsv1.Deployment
		want   bool
	}{
		{
			"stalled: timed out, template observed, a pod object exists",
			deployment(2, 1, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			true,
		},
		{
			"not stalled: zero updated replicas, so a latched timeout may predate this rollout",
			deployment(2, 0, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			false,
		},
		{
			"not stalled: the Deployment has not observed the current template yet",
			deployment(1, 1, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			false,
		},
		{
			"not stalled: still progressing",
			deployment(2, 1, progressing(corev1.ConditionTrue, "ReplicaSetUpdated")),
			false,
		},
		{
			"not stalled: not progressing for an unrelated reason",
			deployment(2, 1, progressing(corev1.ConditionFalse, "ReplicaSetCreateError")),
			false,
		},
		{
			"not stalled: no Progressing condition",
			deployment(2, 1, nil),
			false,
		},
		{
			"not stalled: no serving Deployment at all",
			nil,
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RolloutStalled(tt.deploy); got != tt.want {
				t.Errorf("RolloutStalled = %t, want %t", got, tt.want)
			}
		})
	}
}
