package dataset

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func buildScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := osrmv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("failed to build scheme: %v", err)
	}
	return s
}

func newDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "dep", Namespace: "default", UID: "dep-uid"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         "europe/croatia",
				Profile:        "car",
				BackendVersion: "v6.0.0",
				SourceDate:     "260713",
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "standard",
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}

func setup(t *testing.T, objs ...client.Object) *Handler {
	t.Helper()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return New(c, s)
}

func TestReconcileCreatesOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	h := setup(t, dep)

	ds, err := h.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ds.Name != GetTargetDatasetName(dep) {
		t.Errorf("name = %q, want the deterministic name %q", ds.Name, GetTargetDatasetName(dep))
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: GetTargetDatasetName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("dataset not created: %v", err)
	}
	if !metav1.IsControlledBy(live, dep) {
		t.Error("dataset should be controller-owned by the OSRMDeployment")
	}
	if live.Spec.Region != dep.Spec.Dataset.Region ||
		live.Spec.Profile != dep.Spec.Dataset.Profile ||
		live.Spec.SourceDate != dep.Spec.Dataset.SourceDate ||
		live.Spec.BackendVersion != dep.Spec.Dataset.BackendVersion {
		t.Errorf("dataset spec %+v does not mirror the deployment's dataset spec %+v",
			live.Spec, dep.Spec.Dataset)
	}
	if live.Spec.Storage.StorageClassName != dep.Spec.Storage.StorageClassName ||
		!live.Spec.Storage.Size.Equal(dep.Spec.Storage.Size) {
		t.Errorf("dataset storage %+v should copy the deployment's storage %+v",
			live.Spec.Storage, dep.Spec.Storage)
	}
	if live.Labels[osrmv1alpha1.DeploymentLabel] != dep.Name {
		t.Errorf("labels = %v, want the deployment label set", live.Labels)
	}
}

func TestReconcileReturnsExistingOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	existing, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	// A create call would fail (AlreadyExists is swallowed, others are not), so prove
	// the existing dataset is returned without a create by intercepting Create.
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				t.Error("Reconcile must not create when an owned dataset already exists")
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()
	h := New(c, s)

	ds, err := h.Reconcile(ctx, dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ds.Name != existing.Name {
		t.Errorf("returned %q, want the existing dataset %q", ds.Name, existing.Name)
	}
}

func TestReconcileDatasetConflict(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// A same-named dataset the deployment does NOT own → conflict, never adoption.
	foreign := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: GetTargetDatasetName(dep), Namespace: dep.Namespace},
	}
	h := setup(t, dep, foreign)

	if _, err := h.Reconcile(ctx, dep); !errors.Is(err, ErrDatasetConflict) {
		t.Fatalf("err = %v, want ErrDatasetConflict", err)
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: foreign.Name, Namespace: foreign.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	if len(live.OwnerReferences) != 0 {
		t.Errorf("foreign dataset owner refs = %+v, want none (never adopt)", live.OwnerReferences)
	}
}

func TestReconcileSwallowsAlreadyExistsRace(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep).
		WithInterceptorFuncs(interceptor.Funcs{
			// The deterministic-name race: another reconcile created the dataset
			// between our Get and Create.
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewAlreadyExists(
					osrmv1alpha1.GroupVersion.WithResource("osrmdatasets").GroupResource(), obj.GetName())
			},
		}).Build()
	h := New(c, s)

	if _, err := h.Reconcile(ctx, dep); err != nil {
		t.Fatalf("AlreadyExists must collapse into a no-op, got: %v", err)
	}
}

func TestDeleteRemovesOwnedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	h := setup(t, dep, ds)

	if err := h.Delete(ctx, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: ds.Name, Namespace: ds.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); !apierrors.IsNotFound(err) {
		t.Errorf("dataset should be deleted, get err = %v", err)
	}
}

func TestDeleteToleratesAlreadyDeletedDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// Owned but never seeded: the delete hits NotFound, which must collapse into
	// success so reconcile retries stay idempotent.
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), buildScheme(t))
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	h := setup(t, dep)

	if err := h.Delete(ctx, dep, ds); err != nil {
		t.Errorf("an already-deleted dataset must be success, got: %v", err)
	}
}

func TestDeleteRefusesUncontrolledDataset(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	// Labeled for the deployment but with no controller reference: a label alone
	// must never make a dataset deletable.
	foreign := &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foreign-dataset",
			Namespace: dep.Namespace,
			Labels:    osrmv1alpha1.DeploymentLabels(dep.Name),
		},
	}
	h := setup(t, dep, foreign)

	if err := h.Delete(ctx, dep, foreign); err == nil {
		t.Fatal("expected an error refusing to delete an uncontrolled dataset")
	}

	live := &osrmv1alpha1.OSRMDataset{}
	key := client.ObjectKey{Name: foreign.Name, Namespace: foreign.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Errorf("uncontrolled dataset must survive, get err = %v", err)
	}
}

func TestDeleteWrapsDeleteFailure(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	ds, err := BuildTargetDataset(dep, GetTargetDatasetName(dep), s)
	if err != nil {
		t.Fatalf("BuildTargetDataset: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep, ds).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}).Build()
	h := New(c, s)

	err = h.Delete(ctx, dep, ds)
	if err == nil || !apierrors.IsInternalError(err) {
		t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
	}
}

func TestReconcileWrapsCreateFailure(t *testing.T) {
	ctx := context.Background()
	dep := newDeployment()
	s := buildScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(dep).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}).Build()
	h := New(c, s)

	_, err := h.Reconcile(ctx, dep)
	if err == nil || !apierrors.IsInternalError(err) {
		t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
	}
}
