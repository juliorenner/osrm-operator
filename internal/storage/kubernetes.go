package storage

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type K8SHandler struct {
	client client.Client
	scheme *runtime.Scheme
}

func newKubernetesHandler(c client.Client, s *runtime.Scheme) *K8SHandler {
	return &K8SHandler{c, s}
}

func (k *K8SHandler) GetPVC(ctx context.Context, key client.ObjectKey) (*corev1.PersistentVolumeClaim, bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := k.client.Get(ctx, types.NamespacedName{Name: key.Name, Namespace: key.Namespace}, pvc)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return pvc, true, err
}

func (k *K8SHandler) GetPV(ctx context.Context, key client.ObjectKey) (*corev1.PersistentVolume, bool, error) {
	pv := &corev1.PersistentVolume{}
	err := k.client.Get(ctx, client.ObjectKey{Name: key.Name}, pv)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return pv, true, err
}

func (k *K8SHandler) CreateBuildPVC(ctx context.Context, ds *osrmv1alpha1.OSRMDataset) (*corev1.PersistentVolumeClaim, error) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetBuildStorageName(ds.Name),
			Namespace: ds.Namespace,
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

	if err := controllerutil.SetControllerReference(ds, pvc, k.scheme); err != nil {
		return nil, err
	}

	if err := k.client.Create(ctx, pvc); err != nil {
		return nil, err
	}
	return pvc, nil
}
