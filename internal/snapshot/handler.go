package snapshot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrSnapshotClassNotFound means the dataset names a VolumeSnapshotClass that does not
// exist. Not terminal: the controller reports it and polls until the class exists.
var ErrSnapshotClassNotFound = errors.New("volume snapshot class not found")

// ErrSnapshotConflict means a VolumeSnapshot with the dataset's name already exists but is
// not owned by this OSRMDataset — the operator won't adopt a resource it doesn't control.
var ErrSnapshotConflict = errors.New("snapshot exists but is not owned by OSRMDataset")

// SnapshotPhase is the state of the build-PVC snapshot, derived from its status.
type SnapshotPhase string

const (
	SnapshotPending SnapshotPhase = "Pending"
	// SnapshotRetrying means the snapshot reports an error but can still become ready:
	// the snapshot controller retries it and clears the error when it succeeds.
	SnapshotRetrying SnapshotPhase = "Retrying"
	SnapshotReady    SnapshotPhase = "Ready"
	SnapshotFailed   SnapshotPhase = "Failed"
)

// SnapshotReadyDeadline is how long after its creation a snapshot that reports an error
// may still become ready: status.error can be transient. Sizing: ADR-0004, 2026-12-27 amendment.
const SnapshotReadyDeadline = 2 * time.Hour

// SnapshotOutcome pairs the snapshot's phase with what the caller needs for the
// condition message and the next wake.
type SnapshotOutcome struct {
	Phase SnapshotPhase
	// FailureDetail is the VolumeSnapshot's status.error.message, when it reports one.
	FailureDetail string
	// WakeAfter is the time left to the deadline; the controller does not read the VolumeSnapshot.
	WakeAfter time.Duration
}

type SnapshotHandler struct {
	k8s *k8sHandler
	// clock times how long a snapshot that reports an error is still waited for.
	clock clock.PassiveClock
}

func New(c client.Client, uncached client.Reader, s *runtime.Scheme, clk clock.PassiveClock) *SnapshotHandler {
	return &SnapshotHandler{k8s: newK8sHandler(c, uncached, s), clock: clk}
}

// Reconcile ensures the VolumeSnapshot exists and returns its outcome; while the snapshot
// is retried, the caller requeues after WakeAfter. When the dataset names a
// VolumeSnapshotClass the cluster does not have it returns one of requireSnapshotClass's
// sentinels; a missing snapshot is created and SnapshotPending is returned.
func (s *SnapshotHandler) Reconcile(ctx context.Context, ds *v1alpha1.OSRMDataset) (SnapshotOutcome, error) {
	if name := ds.Spec.Storage.SnapshotClassName; name != nil {
		if err := s.k8s.requireSnapshotClass(ctx, *name); err != nil {
			return SnapshotOutcome{}, err
		}
	}

	key := client.ObjectKey{Name: GetSnapshotName(ds.Name), Namespace: ds.Namespace}
	snap, exists, err := s.k8s.getSnapshot(ctx, key)
	if err != nil {
		return SnapshotOutcome{}, fmt.Errorf("retrieving snapshot: %w", err)
	}

	if exists {
		if !metav1.IsControlledBy(snap, ds) {
			return SnapshotOutcome{}, ErrSnapshotConflict
		}
		return s.confirmedOutcome(ctx, ds, key, snap)
	}

	if _, err := s.k8s.createSnapshot(ctx, ds); err != nil {
		return SnapshotOutcome{}, fmt.Errorf("creating snapshot: %w", err)
	}

	return SnapshotOutcome{Phase: SnapshotPending}, nil
}

// confirmedOutcome classifies the cached snapshot, and re-reads it past the cache before
// a failure: the failure is final, and the cache can still show an error the snapshot
// controller has already cleared (ADR-0001's one-uncached-read rule). The fresh copy
// decides the outcome, so its ownership is checked again (ADR-0008).
func (s *SnapshotHandler) confirmedOutcome(ctx context.Context, ds *v1alpha1.OSRMDataset,
	key client.ObjectKey, cached *snapshotv1.VolumeSnapshot) (SnapshotOutcome, error) {
	now := s.clock.Now()
	outcome := snapshotOutcome(cached, now)
	if outcome.Phase != SnapshotFailed {
		return outcome, nil
	}

	fresh, exists, err := s.k8s.getSnapshotUncached(ctx, key)
	if err != nil {
		return SnapshotOutcome{}, fmt.Errorf("re-reading snapshot before failing it: %w", err)
	}
	if !exists {
		return SnapshotOutcome{Phase: SnapshotPending}, nil
	}
	if !metav1.IsControlledBy(fresh, ds) {
		return SnapshotOutcome{}, ErrSnapshotConflict
	}
	return snapshotOutcome(fresh, now), nil
}

// snapshotOutcome maps a VolumeSnapshot's status to an outcome at time now. readyToUse
// wins over an error, which the snapshot controller may not have cleared yet. An error
// is waited out until SnapshotReadyDeadline after the snapshot's creation: the deadline
// is read from the object, so a manager restart does not reset it.
func snapshotOutcome(snap *snapshotv1.VolumeSnapshot, now time.Time) SnapshotOutcome {
	status := snap.Status
	switch {
	case status == nil:
		return SnapshotOutcome{Phase: SnapshotPending}
	case status.ReadyToUse != nil && *status.ReadyToUse:
		return SnapshotOutcome{Phase: SnapshotReady}
	case status.Error == nil:
		return SnapshotOutcome{Phase: SnapshotPending}
	}

	message := ptr.Deref(status.Error.Message, "")
	left := snap.CreationTimestamp.Add(SnapshotReadyDeadline).Sub(now)
	if left <= 0 {
		return SnapshotOutcome{Phase: SnapshotFailed, FailureDetail: message}
	}
	return SnapshotOutcome{Phase: SnapshotRetrying, FailureDetail: message, WakeAfter: left}
}
