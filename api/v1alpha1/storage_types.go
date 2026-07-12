package v1alpha1

// StorageSpec defines the storage configuration for the OSRMDataset.
type StorageSpec struct {

	// storageClassName is the name of the StorageClass to use for provisioning
	// the PersistentVolumeClaim. If not set, the operator configured default will be used.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`

	// Strategy selects how the compiled dataset is shared with serving pods.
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
	//
	// If empty, the operator's configured default strategy is used.
	// +kubebuilder:validation:Enum=block;file
	// +optional
	Strategy *string `json:"strategy,omitempty"`
}
