package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type StorageHandler struct {
	k8sHandler *K8SHandler
}

type StorageStrategy string

var K8SError = errors.New("Error communicating with K8S API")

func NewStorageHandler(k *K8SHandler) *StorageHandler {
	return &StorageHandler{k8sHandler: k}
}

// Step 1 — Create PVC (RWO, requested size).

// Details:
// - Access mode: ReadWriteOnce (compile Job is one pod on one node).
// - StorageClass: from OSRMDataset.spec.storage.storageClassName
// (WaitForFirstConsumer).
// - Size: from OSRMDataset.spec.storage.size.
// - Owner reference: OSRMDataset owns the PVC.
// - Name: derived from dataset name — e.g. <datasetName>-build.
// - Condition during this step: Ready=False, Reason=CreatingBuildVolume.

func (s *StorageHandler) SyncBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) error {
	key := client.ObjectKey{Name: ds.Name, Namespace: ds.Namespace}

	pvc, exists, err := s.k8sHandler.GetPVC(ctx, key)

	if err != nil {
		return errors.New("Error checking if PVC exists")
	}

	if exists {
		if !metav1.IsControlledBy(pvc, ds) {
			return fmt.Errorf("PVC exists but not owned by dataset")
		}
		if err := validateBuildPVC(pvc, ds); err != nil {
			return fmt.Errorf("Error synching PVC spec: %s", err)
		}
		return nil
	}

	if _, err := s.k8sHandler.CreateBuildPVC(ctx, ds); err != nil {
		return fmt.Errorf("Error creationg PVC for downloading and compiling OSRM Map Data: %s", err)
	}

	return nil
}

func validateBuildPVC(pvc *corev1.PersistentVolumeClaim, ds *v1alpha1.OSRMDataset) error {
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
	for _, mode := range pvc.Spec.AccessModes {
		if mode == corev1.ReadWriteOnce {
			return nil
		}
	}
	return fmt.Errorf("missing ReadWriteOnce access mode; got %v", pvc.Spec.AccessModes)
}

// block storage handler -- start with
// file storage handler
