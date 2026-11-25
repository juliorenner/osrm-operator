package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testUID          = "test-uid"
	defaultNamespace = "default"
	testStorageClass = "standard"

	// storageClassErrMatch is the substring every storage-class drift error carries.
	storageClassErrMatch = "storageClassName"
)

func testScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	if err := osrmv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add osrm scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add core v1 scheme: %v", err)
	}
	if err := storagev1.AddToScheme(s); err != nil {
		t.Fatalf("failed to add storage v1 scheme: %v", err)
	}

	return s
}

func setup(t *testing.T, initialObjs ...client.Object) *StorageHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(initialObjs...).Build()
	return New(c, s)
}

func setupWithInterceptor(t *testing.T, interceptorFns interceptor.Funcs, initialObjs ...client.Object) *StorageHandler {
	s := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(initialObjs...).
		WithInterceptorFuncs(interceptorFns).
		Build()
	return New(c, s)
}

func TestReconcile(t *testing.T) {
	ctx := context.Background()

	t.Run("creates PVC when missing", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID

		h := setup(t)

		if err := h.Reconcile(ctx, ds); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Verify the PVC was created with the right shape
		pvc := &corev1.PersistentVolumeClaim{}
		key := client.ObjectKey{
			Name:      GetBuildStorageName(ds.Name),
			Namespace: ds.Namespace,
		}

		if err := h.k8s.client.Get(ctx, key, pvc); err != nil {
			t.Fatalf("PVC not found: %v", err)
		}

		if pvc.Labels[osrmv1alpha1.DatasetLabel] != ds.Name {
			t.Errorf("labels = %v, want %s=%s", pvc.Labels, osrmv1alpha1.DatasetLabel, ds.Name)
		}
		if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != "standard" {
			t.Errorf("storageClassName = %v, want standard", pvc.Spec.StorageClassName)
		}
		if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] !=
			corev1.ReadWriteOnce {
			t.Errorf("accessModes = %v, want [ReadWriteOnce]", pvc.Spec.AccessModes)
		}
		if len(pvc.OwnerReferences) != 1 || pvc.OwnerReferences[0].UID != ds.UID {
			t.Errorf("owner refs = %v, want controller-owned by dataset UID %q",
				pvc.OwnerReferences, ds.UID)
		}
	})

	t.Run("no-op when valid PVC already exists", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		existing := ownedPVC(ds, "10Gi", corev1.ReadWriteOnce)

		h := setup(t, existing)

		if err := h.Reconcile(ctx, ds); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// PVC should still exist and be unchanged
		pvc := &corev1.PersistentVolumeClaim{}
		key := client.ObjectKey{
			Name:      GetBuildStorageName(ds.Name),
			Namespace: ds.Namespace,
		}
		if err := h.k8s.client.Get(ctx, key, pvc); err != nil {
			t.Fatalf("PVC not found: %v", err)
		}
		if *pvc.Spec.StorageClassName != "standard" {
			t.Errorf("PVC storageClassName changed: got %v", pvc.Spec.StorageClassName)
		}
	})

	t.Run("errors when PVC has drifted spec", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		// PVC exists with a smaller size than the spec requires
		existing := ownedPVC(ds, "5Gi", corev1.ReadWriteOnce)

		h := setup(t, existing)

		err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "storage size too small") {
			t.Errorf("error %q should mention size drift", err.Error())
		}
	})

	t.Run("errors when PVC is owned by a different resource", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID

		// A PVC with the expected name but owned by a different resource
		conflicting := newTestPVC("standard", "10Gi", corev1.ReadWriteOnce)
		conflicting.Name = GetBuildStorageName(ds.Name)
		conflicting.Namespace = ds.Namespace
		conflicting.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "osrm.juliorenner/v1alpha1",
			Kind:       "OSRMDataset",
			Name:       "some-other-dataset",
			UID:        "different-uid",
			Controller: new(true),
		}}

		h := setup(t, conflicting)

		err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, ErrBuildVolumeConflict) {
			t.Errorf("error %q should be ErrBuildVolumeConflict", err.Error())
		}
	})

	t.Run("errors when PVC has no owner references", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID

		orphan := newTestPVC("standard", "10Gi", corev1.ReadWriteOnce)
		orphan.Name = GetBuildStorageName(ds.Name)
		orphan.Namespace = ds.Namespace
		// no OwnerReferences set

		h := setup(t, orphan)

		err := h.Reconcile(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, ErrBuildVolumeConflict) {
			t.Errorf("error %q should be ErrBuildVolumeConflict", err.Error())
		}
	})

	t.Run("errors checking if PVC exists - K8S API error", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		h := setupWithInterceptor(t, interceptor.Funcs{
			Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				return apierrors.NewInternalError(errors.New("test"))
			},
		})

		err := h.Reconcile(t.Context(), ds)

		if err == nil {
			t.Fatal("expected error, got nil")
		}

		if !apierrors.IsInternalError(err) {
			t.Errorf("expected an InternalError, got %v", err)
		}
	})

	t.Run("errors creating build PVC", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		h := setupWithInterceptor(t, interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				return apierrors.NewInternalError(fmt.Errorf("test"))
			},
		}, ds)

		err := h.Reconcile(t.Context(), ds)

		if err == nil {
			t.Fatal("expected error, got nil")
		}

		if !apierrors.IsInternalError(err) {
			t.Errorf("expected an InternalError, got %v", err)
		}
	})
}

func TestDeleteBuildPVC(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes an existing build PVC", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		existing := ownedPVC(ds, "10Gi", corev1.ReadWriteOnce)

		h := setup(t, existing)

		if err := h.DeleteBuildPVC(ctx, ds); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		pvc := &corev1.PersistentVolumeClaim{}
		key := client.ObjectKey{Name: GetBuildStorageName(ds.Name), Namespace: ds.Namespace}
		if err := h.k8s.client.Get(ctx, key, pvc); !apierrors.IsNotFound(err) {
			t.Errorf("build PVC should be deleted, get err = %v", err)
		}
	})

	t.Run("no-op when the PVC is already gone", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID

		h := setup(t) // nothing seeded

		if err := h.DeleteBuildPVC(ctx, ds); err != nil {
			t.Errorf("deleting an absent PVC should be a no-op, got %v", err)
		}
	})

	t.Run("surfaces a non-NotFound delete error", func(t *testing.T) {
		ds := newOSRMDataset()
		ds.UID = testUID
		existing := ownedPVC(ds, "10Gi", corev1.ReadWriteOnce)

		h := setupWithInterceptor(t, interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.DeleteOption) error {
				return apierrors.NewInternalError(errors.New("test"))
			},
		}, existing)

		err := h.DeleteBuildPVC(ctx, ds)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !apierrors.IsInternalError(err) {
			t.Errorf("expected an InternalError, got %v", err)
		}
	})
}

func TestValidateBuildPVC(t *testing.T) {
	// func validateBuildPVC(pvc *corev1.PersistentVolumeClaim, ds *osrmv1alpha1.OSRMDataset) error
	tests := []struct {
		name     string
		pvc      *corev1.PersistentVolumeClaim
		ds       *osrmv1alpha1.OSRMDataset
		wantErr  bool
		errMatch string // if set, error must contain this substring
	}{
		{
			name:    "all fields match - success",
			pvc:     newTestPVC("standard", "10Gi", corev1.ReadWriteOnce),
			ds:      newOSRMDataset(),
			wantErr: false,
		},
		{
			name:    "size over-provisioned - success",
			pvc:     newTestPVC("standard", "20Gi", corev1.ReadWriteOnce),
			ds:      newOSRMDataset(),
			wantErr: false,
		},
		{
			name:    "RWO plus other modes - success",
			pvc:     newTestPVC("standard", "10Gi", corev1.ReadWriteOnce, corev1.ReadOnlyMany),
			ds:      newOSRMDataset(),
			wantErr: false,
		},
		{
			name:     "storageClassName nil on PVC",
			pvc:      newTestPVCNoStorageClass("10Gi", corev1.ReadWriteOnce),
			ds:       newOSRMDataset(),
			wantErr:  true,
			errMatch: storageClassErrMatch,
		},
		{
			name:     "storageClassName nil on PVC, dataset requests the empty class",
			pvc:      newTestPVCNoStorageClass("10Gi", corev1.ReadWriteOnce),
			ds:       datasetRequestingStorageClass(""),
			wantErr:  true,
			errMatch: storageClassErrMatch,
		},
		{
			name:     "storageClassName mismatch",
			pvc:      newTestPVC("premium", "10Gi", corev1.ReadWriteOnce),
			ds:       newOSRMDataset(),
			wantErr:  true,
			errMatch: storageClassErrMatch,
		},
		{
			name:    "storageClassName set to the empty class on both sides - success",
			pvc:     newTestPVC("", "10Gi", corev1.ReadWriteOnce),
			ds:      datasetRequestingStorageClass(""),
			wantErr: false,
		},
		{
			name:     "size too small",
			pvc:      newTestPVC("standard", "5Gi", corev1.ReadWriteOnce),
			ds:       newOSRMDataset(),
			wantErr:  true,
			errMatch: "storage size too small",
		},
		{
			name:    "size equal - success",
			pvc:     newTestPVC("standard", "10Gi", corev1.ReadWriteOnce),
			ds:      newOSRMDataset(),
			wantErr: false,
		},
		{
			name:     "missing ReadWriteOnce",
			pvc:      newTestPVC("standard", "10Gi", corev1.ReadOnlyMany),
			ds:       newOSRMDataset(),
			wantErr:  true,
			errMatch: "ReadWriteOnce",
		},
		{
			name:     "empty access modes",
			pvc:      newTestPVC("standard", "10Gi"),
			ds:       newOSRMDataset(),
			wantErr:  true,
			errMatch: "ReadWriteOnce",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBuildPVC(tt.pvc, tt.ds)

			if (err != nil) != tt.wantErr {
				t.Fatalf("validateBuildPVC() error = %v, wantErr = %v", err, tt.wantErr)
			}

			if tt.errMatch != "" && err != nil && !strings.Contains(err.Error(), tt.errMatch) {
				t.Errorf("error %q should contain %q", err.Error(), tt.errMatch)
			}
		})
	}
}

func newTestPVC(storageClassName string, size string, accessModes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	sc := storageClassName
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: defaultNamespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      accessModes,
			StorageClassName: &sc,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(size),
				},
			},
		},
	}
}

// newTestPVCNoStorageClass builds a PVC with StorageClassName explicitly nil,
// used to test the nil-guard in validateBuildPVC.
func newTestPVCNoStorageClass(size string, accessModes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: defaultNamespace,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      accessModes,
			StorageClassName: nil,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse(size),
				},
			},
		},
	}
}

// ownedPVC builds a PVC named after the dataset and stamped with a proper
// controller owner reference so IsControlledBy(pvc, ds) returns true.
func ownedPVC(ds *osrmv1alpha1.OSRMDataset, size string, accessModes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	pvc := newTestPVC(testStorageClass, size, accessModes...)
	pvc.Name = GetBuildStorageName(ds.Name)
	pvc.Namespace = ds.Namespace
	pvc.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "osrm.juliorenner/v1alpha1",
		Kind:       "OSRMDataset",
		Name:       ds.Name,
		UID:        ds.UID,
		Controller: new(true),
	}}
	return pvc
}

// datasetRequestingStorageClass builds a dataset asking for the named storage class.
// The empty string is a legal request — storageClassName is required but carries no
// minLength — and it means "no class at all", which no nil-class PVC satisfies.
func datasetRequestingStorageClass(storageClassName string) *osrmv1alpha1.OSRMDataset {
	ds := newOSRMDataset()
	ds.Spec.Storage.StorageClassName = storageClassName
	return ds
}

func newOSRMDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ds",
			Namespace: defaultNamespace,
		},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: testStorageClass,
				Size:             resource.MustParse("10Gi"),
			},
		},
	}
}
