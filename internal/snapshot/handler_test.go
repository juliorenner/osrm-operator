package snapshot

import (
	"context"
	"errors"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, snapshotv1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

// testNow is the handler's clock in every test; snapshots are created relative to it.
var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func setup(t *testing.T, objs ...client.Object) *SnapshotHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return New(c, c, s, clocktesting.NewFakePassiveClock(testNow))
}

func setupWithInterceptor(t *testing.T, fns interceptor.Funcs, objs ...client.Object) *SnapshotHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(fns).Build()
	return New(c, c, s, clocktesting.NewFakePassiveClock(testNow))
}

func newDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "test-ds", Namespace: "default", UID: "test-uid"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         "europe/monaco",
			Profile:        "car",
			SourceDate:     "260724",
			BackendVersion: "latest",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "csi-hostpath-sc",
				Size:             resource.MustParse("2Gi"),
			},
		},
	}
}

func existingSnapshot(ds *osrmv1alpha1.OSRMDataset, created time.Time,
	status *snapshotv1.VolumeSnapshotStatus) *snapshotv1.VolumeSnapshot {
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:              GetSnapshotName(ds.Name),
			Namespace:         ds.Namespace,
			OwnerReferences:   []metav1.OwnerReference{datasetOwnerRef(ds)},
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new(storage.GetBuildStorageName(ds.Name)),
			},
		},
		Status: status,
	}
}

// datasetOwnerRef is a controller owner reference to the dataset, so IsControlledBy(obj, ds)
// is true.
func datasetOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDataset",
		Name:       ds.Name,
		UID:        ds.UID,
		Controller: new(true),
	}
}

func TestReconcileSnapshotConflict(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	// A same-named VolumeSnapshot the dataset does NOT own must not be adopted.
	foreign := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: GetSnapshotName(ds.Name), Namespace: ds.Namespace},
	}

	h := setup(t, ds, foreign)

	if _, err := h.Reconcile(ctx, ds); !errors.Is(err, ErrSnapshotConflict) {
		t.Fatalf("err = %v, want ErrSnapshotConflict", err)
	}
}

func TestReconcileCreates(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()

	h := setup(t, ds)

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase := outcome.Phase; phase != SnapshotPending {
		t.Errorf("phase = %q, want %q", phase, SnapshotPending)
	}

	snap := &snapshotv1.VolumeSnapshot{}
	key := client.ObjectKey{Name: GetSnapshotName(ds.Name), Namespace: ds.Namespace}
	if err := h.k8s.client.Get(ctx, key, snap); err != nil {
		t.Fatalf("snapshot not found: %v", err)
	}
	if !metav1.IsControlledBy(snap, ds) {
		t.Errorf("snapshot should be controller-owned by the dataset")
	}
	if snap.Labels[osrmv1alpha1.DatasetLabel] != ds.Name {
		t.Errorf("labels = %v, want %s=%s", snap.Labels, osrmv1alpha1.DatasetLabel, ds.Name)
	}
	if snap.Spec.Source.PersistentVolumeClaimName == nil ||
		*snap.Spec.Source.PersistentVolumeClaimName != storage.GetBuildStorageName(ds.Name) {
		t.Errorf("source PVC = %v, want %q", snap.Spec.Source.PersistentVolumeClaimName,
			storage.GetBuildStorageName(ds.Name))
	}
}

// The lookup and the builder must agree on the snapshot's name. The snapshot seeded
// here is the one BuildSnapshot renders, so a lookup that derived the name itself would
// miss it, report Pending, and call Create on every pass until the API server refused
// it with AlreadyExists for good.
func TestReconcileFindsTheSnapshotTheBuilderNamed(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	scheme := testScheme(t)
	built, err := BuildSnapshot(ds, scheme)
	if err != nil {
		t.Fatalf("building the snapshot: %v", err)
	}
	built.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ds, built).Build()
	h := New(c, c, scheme, clocktesting.NewFakePassiveClock(testNow))

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase := outcome.Phase; phase != SnapshotReady {
		t.Errorf("phase = %q, want %q — the lookup must find the snapshot BuildSnapshot named %q",
			phase, SnapshotReady, built.Name)
	}
}

// The snapshot controller retries a snapshot that reports an error and clears the error
// when it succeeds, so an error only fails the build once the snapshot is still not
// ready SnapshotReadyDeadline after it was created.
func TestReconcileOutcome(t *testing.T) {
	ctx := context.Background()
	ready, notReady := true, false
	driverError := func() *snapshotv1.VolumeSnapshotError {
		return &snapshotv1.VolumeSnapshotError{Message: new("rpc error: code = Aborted desc = operation already exists")}
	}

	tests := []struct {
		name   string
		age    time.Duration
		status *snapshotv1.VolumeSnapshotStatus
		want   SnapshotOutcome
	}{
		{"ready", time.Minute,
			&snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready},
			SnapshotOutcome{Phase: SnapshotReady}},
		{"ready wins over a stale error", time.Minute,
			&snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready, Error: driverError()},
			SnapshotOutcome{Phase: SnapshotReady}},
		{"error inside the deadline is retried", 10 * time.Minute,
			&snapshotv1.VolumeSnapshotStatus{ReadyToUse: &notReady, Error: driverError()},
			SnapshotOutcome{Phase: SnapshotRetrying, FailureDetail: *driverError().Message,
				WakeAfter: SnapshotReadyDeadline - 10*time.Minute}},
		{"error with readyToUse unset inside the deadline is retried", 10 * time.Minute,
			&snapshotv1.VolumeSnapshotStatus{Error: driverError()},
			SnapshotOutcome{Phase: SnapshotRetrying, FailureDetail: *driverError().Message,
				WakeAfter: SnapshotReadyDeadline - 10*time.Minute}},
		{"error at the deadline fails", SnapshotReadyDeadline,
			&snapshotv1.VolumeSnapshotStatus{ReadyToUse: &notReady, Error: driverError()},
			SnapshotOutcome{Phase: SnapshotFailed, FailureDetail: *driverError().Message}},
		{"error past the deadline without a message fails", SnapshotReadyDeadline + time.Minute,
			&snapshotv1.VolumeSnapshotStatus{Error: &snapshotv1.VolumeSnapshotError{}},
			SnapshotOutcome{Phase: SnapshotFailed}},
		{"not ready past the deadline without an error keeps waiting", SnapshotReadyDeadline + time.Minute,
			&snapshotv1.VolumeSnapshotStatus{ReadyToUse: &notReady},
			SnapshotOutcome{Phase: SnapshotPending}},
		{"nil status", time.Minute, nil, SnapshotOutcome{Phase: SnapshotPending}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newDataset()
			h := setup(t, ds, existingSnapshot(ds, testNow.Add(-tt.age), tt.status))

			outcome, err := h.Reconcile(ctx, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if outcome != tt.want {
				t.Errorf("outcome = %+v, want %+v", outcome, tt.want)
			}
		})
	}
}

// A failure is final, so it is decided on the API server's copy: a cache that still
// shows the error past the deadline must not fail a snapshot that is already ready.
func TestReconcileFailsOnlyWhenTheUncachedReadAgrees(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	created := testNow.Add(-SnapshotReadyDeadline - time.Minute)
	stale := existingSnapshot(ds, created, &snapshotv1.VolumeSnapshotStatus{
		ReadyToUse: new(false),
		Error:      &snapshotv1.VolumeSnapshotError{Message: new("rpc error: code = Aborted")},
	})
	fresh := existingSnapshot(ds, created, &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)})

	s := testScheme(t)
	cached := fake.NewClientBuilder().WithScheme(s).WithObjects(ds, stale).Build()
	uncached := fake.NewClientBuilder().WithScheme(s).WithObjects(ds, fresh).Build()
	h := New(cached, uncached, s, clocktesting.NewFakePassiveClock(testNow))

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome != (SnapshotOutcome{Phase: SnapshotReady}) {
		t.Errorf("outcome = %+v, want Ready from the uncached read", outcome)
	}
}

// The uncached copy decides the outcome, so it is checked for ownership too: a ready
// snapshot this dataset does not own must not let the build succeed on foreign data.
func TestReconcileUncachedReadOfAForeignSnapshotIsAConflict(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	created := testNow.Add(-SnapshotReadyDeadline - time.Minute)
	stale := existingSnapshot(ds, created, &snapshotv1.VolumeSnapshotStatus{
		ReadyToUse: new(false),
		Error:      &snapshotv1.VolumeSnapshotError{Message: new("rpc error: code = Aborted")},
	})
	foreign := existingSnapshot(ds, created, &snapshotv1.VolumeSnapshotStatus{ReadyToUse: new(true)})
	foreign.OwnerReferences = nil

	s := testScheme(t)
	cached := fake.NewClientBuilder().WithScheme(s).WithObjects(ds, stale).Build()
	uncached := fake.NewClientBuilder().WithScheme(s).WithObjects(ds, foreign).Build()
	h := New(cached, uncached, s, clocktesting.NewFakePassiveClock(testNow))

	if _, err := h.Reconcile(ctx, ds); !errors.Is(err, ErrSnapshotConflict) {
		t.Errorf("err = %v, want ErrSnapshotConflict", err)
	}
}

func TestReconcileClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	className := "missing-class"
	ds.Spec.Storage.SnapshotClassName = &className

	h := setup(t, ds) // class not seeded

	_, err := h.Reconcile(ctx, ds)
	if !errors.Is(err, ErrSnapshotClassNotFound) {
		t.Errorf("error = %v, want ErrSnapshotClassNotFound", err)
	}
}

func TestReconcileClassPresent(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	className := "present-class"
	ds.Spec.Storage.SnapshotClassName = &className
	class := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		Driver:     "hostpath.csi.k8s.io",
	}

	h := setup(t, ds, class)

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase := outcome.Phase; phase != SnapshotPending {
		t.Errorf("phase = %q, want %q (proceeds to create once the class exists)", phase, SnapshotPending)
	}
}

func TestReconcileErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("wraps Get failure", func(t *testing.T) {
		ds := newDataset()
		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*snapshotv1.VolumeSnapshot); ok {
					return apierrors.NewInternalError(errors.New("boom"))
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}, ds)

		_, err := h.Reconcile(ctx, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})

	t.Run("wraps Create failure", func(t *testing.T) {
		ds := newDataset()
		h := setupWithInterceptor(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(errors.New("boom"))
			},
		}, ds)

		_, err := h.Reconcile(ctx, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}
