package serving

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func setup(t *testing.T, objs ...client.Object) *ServingHandler {
	t.Helper()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return New(c, s)
}

func setupWithInterceptor(t *testing.T, fns interceptor.Funcs, objs ...client.Object) *ServingHandler {
	t.Helper()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(fns).Build()
	return New(c, s)
}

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

	phase, err := h.Reconcile(ctx, dep, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase != ServingPending {
		t.Errorf("phase = %q, want %q", phase, ServingPending)
	}

	deploy := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, deploy); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if !metav1.IsControlledBy(deploy, dep) {
		t.Error("deployment should be controller-owned by the OSRMDeployment")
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

	if _, err := h.Reconcile(ctx, dep, ds); !errors.Is(err, ErrDeploymentConflict) {
		t.Fatalf("err = %v, want ErrDeploymentConflict", err)
	}
}

func TestReconcileServiceConflict(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: GetServiceName(dep), Namespace: dep.Namespace},
	}

	h := setup(t, dep, ds, foreign)

	if _, err := h.Reconcile(ctx, dep, ds); !errors.Is(err, ErrServiceConflict) {
		t.Fatalf("err = %v, want ErrServiceConflict", err)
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

	if _, err := h.Reconcile(ctx, dep, ds); err != nil {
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

func TestReconcilePhase(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name   string
		status func(gen int64) appsv1.DeploymentStatus
		want   ServePhase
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
			ServingReady,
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
			ServingPending,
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
			ServingPending,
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
			ServingPending,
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
			ServingPending,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep, ds := newDeployment(), newBuiltDataset()
			existing := ownedDeployment(t, dep, ds, appsv1.DeploymentStatus{})
			svc, err := BuildServingService(dep, buildScheme(t))
			if err != nil {
				t.Fatalf("BuildServingService: %v", err)
			}

			h := setup(t, dep, ds, existing, svc)

			// Reconcile once so the fake client assigns the post-update generation,
			// then stamp the status the Deployment controller would have written.
			if _, err := h.Reconcile(ctx, dep, ds); err != nil {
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

			phase, err := h.Reconcile(ctx, dep, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if phase != tt.want {
				t.Errorf("phase = %q, want %q", phase, tt.want)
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
				if _, ok := obj.(*appsv1.Deployment); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, dep, ds)

		_, err := h.Reconcile(ctx, dep, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})

	t.Run("wraps Create failure", func(t *testing.T) {
		dep, ds := newDeployment(), newBuiltDataset()
		h := setupWithInterceptor(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, dep, ds)

		_, err := h.Reconcile(ctx, dep, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}
