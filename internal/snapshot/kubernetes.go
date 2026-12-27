package snapshot

import (
	"context"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/storage"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type k8sHandler struct {
	client client.Client
	// uncached reads straight from the API server (the manager's APIReader). It guards
	// the one terminal decision: a stale cached copy must not fail a snapshot that is
	// already ready.
	uncached client.Reader
	scheme   *runtime.Scheme
}

func newK8sHandler(c client.Client, uncached client.Reader, s *runtime.Scheme) *k8sHandler {
	return &k8sHandler{c, uncached, s}
}

func (k *k8sHandler) getSnapshot(ctx context.Context, key client.ObjectKey) (*snapshotv1.VolumeSnapshot, bool, error) {
	return readSnapshot(ctx, k.client, key)
}

func (k *k8sHandler) getSnapshotUncached(ctx context.Context,
	key client.ObjectKey) (*snapshotv1.VolumeSnapshot, bool, error) {
	return readSnapshot(ctx, k.uncached, key)
}

func readSnapshot(ctx context.Context, r client.Reader,
	key client.ObjectKey) (*snapshotv1.VolumeSnapshot, bool, error) {
	snap := &snapshotv1.VolumeSnapshot{}
	err := r.Get(ctx, key, snap)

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

// requireSnapshotClass resolves the named cluster-scoped VolumeSnapshotClass, mapping
// its absence to ErrSnapshotClassNotFound and a cluster without the snapshot API to
// ErrSnapshotAPIMissing. One owner of that mapping, so every step that asks "does this
// class resolve?" reports the same sentinel for the same cluster.
func (k *k8sHandler) requireSnapshotClass(ctx context.Context, name string) error {
	vsc := &snapshotv1.VolumeSnapshotClass{}
	err := k.client.Get(ctx, client.ObjectKey{Name: name}, vsc)

	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return ErrSnapshotClassNotFound
	case meta.IsNoMatchError(err):
		return ErrSnapshotAPIMissing
	default:
		return fmt.Errorf("retrieving volume snapshot class %q: %w", name, err)
	}
}

// requireDefaultSnapshotClass resolves the cluster's default VolumeSnapshotClass — the
// one annotated with DefaultSnapshotClassAnnotation — used when the dataset names none.
// It maps the same two cluster states to the same two sentinels as requireSnapshotClass.
func (k *k8sHandler) requireDefaultSnapshotClass(ctx context.Context) error {
	classes := &snapshotv1.VolumeSnapshotClassList{}
	if err := k.client.List(ctx, classes); err != nil {
		if meta.IsNoMatchError(err) {
			return ErrSnapshotAPIMissing
		}
		return fmt.Errorf("listing volume snapshot classes: %w", err)
	}

	for i := range classes.Items {
		if classes.Items[i].Annotations[DefaultSnapshotClassAnnotation] == "true" {
			return nil
		}
	}

	return ErrSnapshotClassNotFound
}
