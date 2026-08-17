package snapshot

import (
	"context"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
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

func (k *k8sHandler) getSnapshot(ctx context.Context, key client.ObjectKey) (*snapshotv1.VolumeSnapshot, bool, error) {
	snap := &snapshotv1.VolumeSnapshot{}
	err := k.client.Get(ctx, key, snap)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return snap, true, nil
}

// createSnapshot creates a VolumeSnapshot of the dataset's build PVC.
func (k *k8sHandler) createSnapshot(ctx context.Context, ds *v1alpha1.OSRMDataset) (*snapshotv1.VolumeSnapshot, error) {
	snap, err := BuildSnapshot(ds, k.scheme)
	if err != nil {
		return nil, err
	}
	if err := k.client.Create(ctx, snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// BuildSnapshot constructs (without creating) the dataset's VolumeSnapshot of the build
// PVC (named after the dataset, controller-owned). Exported so the manifest renderer
// (hack/render) can emit the generated VolumeSnapshot for static scanning.
func BuildSnapshot(ds *v1alpha1.OSRMDataset, scheme *runtime.Scheme) (*snapshotv1.VolumeSnapshot, error) {
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      GetSnapshotName(ds.Name),
			Namespace: ds.Namespace,
			Labels:    v1alpha1.DatasetLabels(ds.Name),
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: ptr.To(storage.GetBuildStorageName(ds.Name)),
			},
			// nil = use the cluster's default VolumeSnapshotClass.
			VolumeSnapshotClassName: ds.Spec.Storage.SnapshotClassName,
		},
	}

	if err := controllerutil.SetControllerReference(ds, snap, scheme); err != nil {
		return nil, err
	}

	return snap, nil
}

// snapshotClassExists reports whether the named cluster-scoped VolumeSnapshotClass exists.
func (k *k8sHandler) snapshotClassExists(ctx context.Context, name string) (bool, error) {
	vsc := &snapshotv1.VolumeSnapshotClass{}
	err := k.client.Get(ctx, client.ObjectKey{Name: name}, vsc)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}
