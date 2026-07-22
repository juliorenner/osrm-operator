package v1alpha1

import "k8s.io/apimachinery/pkg/api/resource"

// StorageStrategy selects how the compiled dataset is shared with serving pods.
//
// "block": the dataset is written to a single block disk, then attached
// read-only to many nodes via an operator-managed RWO→ReadOnlyMany swap.
// Requires block storage whose CSI driver supports ReadOnlyMany attach
// (e.g. GCP Persistent Disk). Best performance, and the best strategy
// for the "mmap" load mode.
//
// "file": the dataset lives on a single ReadWriteMany volume backed by a
// shared filesystem (NFS, EFS, Filestore, Azure Files, CephFS), mounted
// read-only by serving pods — no swap. Portable and simpler; adequate for
// the RAM-served "heap" and "sharedMemory" load modes.
// +kubebuilder:validation:Enum=block;file
type StorageStrategy string

const (
	StorageStrategyBlock StorageStrategy = "block"
	StorageStrategyFile  StorageStrategy = "file"
)

// StorageSpec defines the storage configuration for the OSRMDataset.
type StorageSpec struct {

	// storageClassName is the name of the StorageClass to use for provisioning
	// the PersistentVolumeClaim.
	// +required
	StorageClassName string `json:"storageClassName"`

	// Size is the requested storage size for the build PVC.
	// +required
	Size resource.Quantity `json:"size"`

	// VolumeSnapshotClass used for snapshotting the compiled dataset.
	// If unset, the cluster's default VolumeSnapshotClass is used.
	// +optional
	SnapshotClassName *string `json:"snapshotClassName,omitempty"`
}
