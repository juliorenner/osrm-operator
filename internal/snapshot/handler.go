package snapshot

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrSnapshotClassNotFound means the dataset names a VolumeSnapshotClass that does not
// exist. It is terminal and human-fixable — the controller surfaces it as a condition
// and requeues to recover once the class is created.
var ErrSnapshotClassNotFound = errors.New("volume snapshot class not found")

// ErrSnapshotConflict means a VolumeSnapshot with the dataset's name already exists but is
// not owned by this OSRMDataset — the operator won't adopt a resource it doesn't control.
var ErrSnapshotConflict = errors.New("snapshot exists but is not owned by OSRMDataset")

// SnapshotPhase is the state of the build-PVC snapshot, derived from its status.
type SnapshotPhase string

const (
	SnapshotPending SnapshotPhase = "Pending"
	SnapshotReady   SnapshotPhase = "Ready"
	SnapshotFailed  SnapshotPhase = "Failed"
)

type SnapshotHandler struct {
	k8s *k8sHandler
}

func New(c client.Client, s *runtime.Scheme) *SnapshotHandler {
	return &SnapshotHandler{newK8sHandler(c, s)}
}

// Reconcile ensures the VolumeSnapshot exists and reports its phase. When the dataset
// names a VolumeSnapshotClass that is absent it returns ErrSnapshotClassNotFound; a missing
// snapshot is created and SnapshotPending is returned.
func (s *SnapshotHandler) Reconcile(ctx context.Context, ds *v1alpha1.OSRMDataset) (SnapshotPhase, error) {
	if name := ds.Spec.Storage.SnapshotClassName; name != nil {
		exists, err := s.k8s.snapshotClassExists(ctx, *name)
		if err != nil {
			return "", fmt.Errorf("checking snapshot class: %w", err)
		}
		if !exists {
			return "", ErrSnapshotClassNotFound
		}
	}

	key := client.ObjectKey{Name: ds.Name, Namespace: ds.Namespace}
	snap, exists, err := s.k8s.getSnapshot(ctx, key)
	if err != nil {
		return "", fmt.Errorf("retrieving snapshot: %w", err)
	}

	if exists {
		if !metav1.IsControlledBy(snap, ds) {
			return "", ErrSnapshotConflict
		}
		return snapshotPhase(snap), nil
	}

	if _, err := s.k8s.createSnapshot(ctx, ds); err != nil {
		return "", fmt.Errorf("creating snapshot: %w", err)
	}

	return SnapshotPending, nil
}

// snapshotPhase maps a VolumeSnapshot's status to a SnapshotPhase. A snapshot is terminal
// only when it carries an error or readyToUse=true; otherwise it is still being taken.
func snapshotPhase(snap *snapshotv1.VolumeSnapshot) SnapshotPhase {
	if snap.Status == nil {
		return SnapshotPending
	}
	if snap.Status.Error != nil {
		return SnapshotFailed
	}
	if snap.Status.ReadyToUse != nil && *snap.Status.ReadyToUse {
		return SnapshotReady
	}
	return SnapshotPending
}
