package storage

import (
	"context"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type k8sHandler struct {
	client client.Client
	scheme *runtime.Scheme
}

func newK8sHandler(c client.Client, s *runtime.Scheme) *k8sHandler {
	return &k8sHandler{c, s}
}

func (k *k8sHandler) deletePVC(ctx context.Context, key client.ObjectKey) error {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
	}
	return client.IgnoreNotFound(k.client.Delete(ctx, pvc))
}

func (k *k8sHandler) getPVC(ctx context.Context, key client.ObjectKey) (*corev1.PersistentVolumeClaim, bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := k.client.Get(ctx, key, pvc)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return pvc, true, err
}

// getStorageClass reads the named cluster-scoped StorageClass, mapping a NotFound to
// the ErrStorageClassNotFound sentinel the prereq checks report.
func (k *k8sHandler) getStorageClass(ctx context.Context, name string) (*storagev1.StorageClass, error) {
	sc := &storagev1.StorageClass{}
	if err := k.client.Get(ctx, client.ObjectKey{Name: name}, sc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, ErrStorageClassNotFound
		}
		return nil, fmt.Errorf("retrieving storage class: %w", err)
	}
	return sc, nil
}

func (k *k8sHandler) createBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) (*corev1.PersistentVolumeClaim, error) {
	pvc, err := BuildBuildPVC(ds, k.scheme)
	if err != nil {
		return nil, err
	}
	if err := k.client.Create(ctx, pvc); err != nil {
		return nil, err
	}
	return pvc, nil
}

// BuildBuildPVC constructs (without creating) the dataset's build PVC (RWO, requested
// size), owned by the OSRMDataset. Exported so the manifest renderer (hack/render) can
// emit the generated PVC for static scanning.
func BuildBuildPVC(ds *osrmv1alpha1.OSRMDataset, scheme *runtime.Scheme) (*corev1.PersistentVolumeClaim, error) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetBuildStorageName(ds.Name),
			Namespace: ds.Namespace,
			Labels:    osrmv1alpha1.DatasetLabels(ds.Name),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &ds.Spec.Storage.StorageClassName,
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: ds.Spec.Storage.Size,
				},
			},
		},
	}

	if err := controllerutil.SetControllerReference(ds, pvc, scheme); err != nil {
		return nil, err
	}

	return pvc, nil
}
