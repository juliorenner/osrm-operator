package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type StorageHandler struct {
	k8s *k8sHandler
}

func New(c client.Client, s *runtime.Scheme) *StorageHandler {
	return &StorageHandler{k8s: newK8sHandler(c, s)}
}

var (
	ErrBuildVolumeConflict = errors.New("build PVC exists but is not owned by OSRMDataset")
	ErrBuildVolumeInvalid  = errors.New("build PVC spec does not match the OSRMDataset requirements")
)

// Reconcile ensures the dataset's build PVC exists and matches the spec. A missing PVC is
// created (RWO, owned by the dataset, named <datasetName>-build); an existing one is validated
// against the requested storage class and size.
func (s *StorageHandler) Reconcile(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	pvc, exists, err := s.getBuildPVC(ctx, ds)
	if err != nil {
		return fmt.Errorf("checking if PVC exists: %w", err)
	}

	if exists {
		if !metav1.IsControlledBy(pvc, ds) {
			return ErrBuildVolumeConflict
		}
		if err := validateBuildPVC(pvc, ds); err != nil {
			return fmt.Errorf("%w: %w", ErrBuildVolumeInvalid, err)
		}
		return nil
	}

	if _, err := s.k8s.createBuildPVC(ctx, ds); err != nil {
		return fmt.Errorf("creating build PVC: %w", err)
	}

	return nil
}

// HasBuildPVC reports whether the dataset's build PVC already exists. The dataset
// controller uses it to scope the build-prereq gate to the pre-provisioning window —
// the StorageClass is only consumed at provisioning time, so a class deleted mid-build
// must not stall a build that is already running.
func (s *StorageHandler) HasBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) (bool, error) {
	_, exists, err := s.getBuildPVC(ctx, ds)
	if err != nil {
		return false, fmt.Errorf("checking if PVC exists: %w", err)
	}
	return exists, nil
}

// getBuildPVC reads the dataset's build PVC under its deterministic name.
func (s *StorageHandler) getBuildPVC(ctx context.Context,
	ds *osrmv1alpha1.OSRMDataset) (*corev1.PersistentVolumeClaim, bool, error) {
	key := client.ObjectKey{Name: GetBuildStorageName(ds.Name), Namespace: ds.Namespace}
	return s.k8s.getPVC(ctx, key)
}

// DeleteBuildPVC removes the dataset's build PVC. It is idempotent: an already-deleted
// PVC is treated as success, so it is safe to call repeatedly (e.g. on reconcile retries).
func (s *StorageHandler) DeleteBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	key := client.ObjectKey{Name: GetBuildStorageName(ds.Name), Namespace: ds.Namespace}

	if err := s.k8s.deletePVC(ctx, key); err != nil {
		return fmt.Errorf("deleting build PVC: %w", err)
	}

	return nil
}

func validateBuildPVC(pvc *corev1.PersistentVolumeClaim, ds *osrmv1alpha1.OSRMDataset) error {
	// 1. StorageClassName — PVC field is *string, spec field is string
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName != ds.Spec.Storage.StorageClassName {
		got := "<nil>"
		if pvc.Spec.StorageClassName != nil {
			got = *pvc.Spec.StorageClassName
		}
		return fmt.Errorf("storageClassName mismatch: got %q, want %q", got,
			ds.Spec.Storage.StorageClassName)
	}

	// 2. Size — Requests is a map[ResourceName]Quantity; compare with Cmp
	got := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	want := ds.Spec.Storage.Size
	if got.Cmp(want) < 0 {
		return fmt.Errorf("storage size too small: got %s, want at least %s",
			got.String(), want.String())
	}

	// 3. AccessModes must contain ReadWriteOnce
	if slices.Contains(pvc.Spec.AccessModes, corev1.ReadWriteOnce) {
		return nil
	}
	return fmt.Errorf("missing ReadWriteOnce access mode; got %v", pvc.Spec.AccessModes)
}

// block storage handler -- start with
// file storage handler
