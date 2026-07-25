package snapshot

import (
	"context"
	"errors"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

func setup(t *testing.T, objs ...client.Object) *SnapshotHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return New(c, s)
}

func setupWithInterceptor(t *testing.T, fns interceptor.Funcs, objs ...client.Object) *SnapshotHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(fns).Build()
	return New(c, s)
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

func existingSnapshot(ds *osrmv1alpha1.OSRMDataset, status *snapshotv1.VolumeSnapshotStatus) *snapshotv1.VolumeSnapshot {
	return &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: ds.Name, Namespace: ds.Namespace},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: new(storage.GetBuildStorageName(ds.Name)),
			},
		},
		Status: status,
	}
}

func TestSyncSnapshotCreates(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()

	h := setup(t, ds)

	phase, err := h.SyncSnapshot(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase != SnapshotPending {
		t.Errorf("phase = %q, want %q", phase, SnapshotPending)
	}

	snap := &snapshotv1.VolumeSnapshot{}
	key := client.ObjectKey{Name: ds.Name, Namespace: ds.Namespace}
	if err := h.k8sHandler.client.Get(ctx, key, snap); err != nil {
		t.Fatalf("snapshot not found: %v", err)
	}
	if !metav1.IsControlledBy(snap, ds) {
		t.Errorf("snapshot should be controller-owned by the dataset")
	}
	if snap.Spec.Source.PersistentVolumeClaimName == nil ||
		*snap.Spec.Source.PersistentVolumeClaimName != storage.GetBuildStorageName(ds.Name) {
		t.Errorf("source PVC = %v, want %q", snap.Spec.Source.PersistentVolumeClaimName,
			storage.GetBuildStorageName(ds.Name))
	}
}

func TestSyncSnapshotPhase(t *testing.T) {
	ctx := context.Background()
	ready, notReady := true, false

	tests := []struct {
		name   string
		status *snapshotv1.VolumeSnapshotStatus
		want   SnapshotPhase
	}{
		{"ready", &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &ready}, SnapshotReady},
		{"failed", &snapshotv1.VolumeSnapshotStatus{Error: &snapshotv1.VolumeSnapshotError{}}, SnapshotFailed},
		{"pending - not ready", &snapshotv1.VolumeSnapshotStatus{ReadyToUse: &notReady}, SnapshotPending},
		{"pending - nil status", nil, SnapshotPending},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds := newDataset()
			h := setup(t, ds, existingSnapshot(ds, tt.status))

			phase, err := h.SyncSnapshot(ctx, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if phase != tt.want {
				t.Errorf("phase = %q, want %q", phase, tt.want)
			}
		})
	}
}

func TestSyncSnapshotClassNotFound(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	className := "missing-class"
	ds.Spec.Storage.SnapshotClassName = &className

	h := setup(t, ds) // class not seeded

	_, err := h.SyncSnapshot(ctx, ds)
	if !errors.Is(err, ErrSnapshotClassNotFound) {
		t.Errorf("error = %v, want ErrSnapshotClassNotFound", err)
	}
}

func TestSyncSnapshotClassPresent(t *testing.T) {
	ctx := context.Background()
	ds := newDataset()
	className := "present-class"
	ds.Spec.Storage.SnapshotClassName = &className
	class := &snapshotv1.VolumeSnapshotClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		Driver:     "hostpath.csi.k8s.io",
	}

	h := setup(t, ds, class)

	phase, err := h.SyncSnapshot(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if phase != SnapshotPending {
		t.Errorf("phase = %q, want %q (proceeds to create once the class exists)", phase, SnapshotPending)
	}
}

func TestSyncSnapshotErrors(t *testing.T) {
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

		_, err := h.SyncSnapshot(ctx, ds)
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

		_, err := h.SyncSnapshot(ctx, ds)
		if err == nil || !apierrors.IsInternalError(err) {
			t.Errorf("expected a wrapped InternalError, got %T: %v", err, err)
		}
	})
}
