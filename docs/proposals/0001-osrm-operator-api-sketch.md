# API sketch (provisional — to be deleted)

> **This file is scaffolding, not the source of truth.** These Go type sketches only illustrate the
> field shape referenced by [proposal 0001](./0001-osrm-operator.md). Once the project is scaffolded
> with kubebuilder, the real types live in `api/v1alpha1/*_types.go`, and the field-level reference
> is **generated** from their godoc comments (e.g. with `crd-ref-docs`) into `docs/api.md`. At that
> point this file should be deleted and the proposal should link to the generated reference instead.
>
> Helper types referenced below (`AutoscalingSpec`, `MaintenanceWindow`, `ResourceOverrides`,
> `PlacementSpec`, `StorageSpec`) are placeholders to be fleshed out during implementation.

## OSRMDeployment

```go
type OSRMDeploymentSpec struct {
    // Geofabrik region path, any depth, e.g. "europe", "europe/croatia",
    // "north-america/us/california". Pattern-validated; existence checked at reconcile.
    // +kubebuilder:validation:Pattern=`^[a-z-]+(/[a-z-]+)*$`
    Region string `json:"region"`

    // OSRM Lua profile: "car" or "bicycle" (v1). Selects the .lua used by osrm-extract.
    Profile string `json:"profile"`

    // OSRM backend image tag, e.g. "v5.27.1". Editing this triggers an immediate upgrade.
    BackendVersion string `json:"backendVersion"`

    // Routing algorithm. v1: "ch" only. Reserved for "mld".
    // +kubebuilder:default=ch
    Algorithm string `json:"algorithm,omitempty"`

    // How osrm-routed holds the dataset: "heap" (default), "mmap", or "sharedMemory".
    // Planned; v1 implements "heap" only.
    // +kubebuilder:validation:Enum=heap;mmap;sharedMemory
    // +kubebuilder:default=heap
    LoadMode string `json:"loadMode,omitempty"`

    // Serving replica bounds / autoscaling.
    MinReplicas int32            `json:"minReplicas"`
    MaxReplicas int32            `json:"maxReplicas,omitempty"`
    Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

    // How often to check upstream for new map data and rebuild. e.g. "360h" (15 days).
    UpdateInterval metav1.Duration    `json:"updateInterval"`
    UpdateWindow   *MaintenanceWindow `json:"updateWindow,omitempty"`

    // Optional serve-side resource overrides; otherwise the sizing policy applies.
    Resources *ResourceOverrides `json:"resources,omitempty"`

    // Number of previous datasets to retain for rollback. Default 5.
    // +kubebuilder:default=5
    HistoryLimit int32 `json:"historyLimit,omitempty"`

    // Pin to a specific retained OSRMDataset (by name) — doubles as user-initiated rollback and
    // version freeze. Empty (default) means "track the latest upstream data". Discover valid
    // values via `kubectl get osrmdatasets`. Setting this also disables scheduled data upgrades.
    // +optional
    PinnedDataset string `json:"pinnedDataset,omitempty"`

    // Storage class + strategy. BOTH optional — unset falls back to operator-level defaults.
    Storage *StorageSpec `json:"storage,omitempty"`

    // Scheduling: node selection / tolerations for serving pods and for compile jobs.
    Placement *PlacementSpec `json:"placement,omitempty"`
}

// StorageSpec selects how the dataset volume is provisioned and shared for serving.
type StorageSpec struct {
    // Name of the StorageClass to use. If empty, the operator default (config) is used,
    // then the cluster default StorageClass.
    // +optional
    StorageClassName string `json:"storageClassName,omitempty"`

    // How serving replicas share the data. If empty, the operator default is used.
    // +kubebuilder:validation:Enum=block;file
    // +optional
    Strategy string `json:"strategy,omitempty"`
}

type OSRMDeploymentStatus struct {
    // Conditions are the source of truth. Primary type "Ready"; while False the Reason
    // conveys the step (Building, Deploying, Validating, RegionNotFound, RolledBack, ...).
    // +optional
    // +listType=map
    // +listMapKey=type
    Conditions []metav1.Condition `json:"conditions,omitempty"`

    ActiveDatasetRef   string       `json:"activeDatasetRef,omitempty"`
    ActiveDataMD5      string       `json:"activeDataMD5,omitempty"`
    ActiveBackend      string       `json:"activeBackend,omitempty"`
    PendingDatasetRef  string       `json:"pendingDatasetRef,omitempty"`
    LastUpgradeTime    *metav1.Time `json:"lastUpgradeTime,omitempty"`
    NextUpgradeTime    *metav1.Time `json:"nextUpgradeTime,omitempty"`
    ServiceName        string       `json:"serviceName,omitempty"`
    ObservedGeneration int64        `json:"observedGeneration,omitempty"`
}
```

## OSRMDataset

```go
type OSRMDatasetSpec struct {
    // Content-addressed identity.
    Region         string `json:"region"`
    Profile        string `json:"profile"`
    Algorithm      string `json:"algorithm"`
    BackendVersion string `json:"backendVersion"`
    DataMD5        string `json:"dataMD5"`

    // Resolved storage (class + strategy) inherited from the parent deployment / operator defaults.
    Storage     StorageSpec       `json:"storage"`
    StorageSize resource.Quantity `json:"storageSize"`

    // Scheduling / resources for the compile job (typically a dedicated, tainted node pool).
    Placement        *PlacementSpec              `json:"placement,omitempty"`
    CompileResources corev1.ResourceRequirements `json:"compileResources,omitempty"`
}

type OSRMDatasetStatus struct {
    // Single primary condition "Ready". Ready=False while building, Reason cycling
    // DownloadingData -> Compiling -> SwitchingStorage; Ready=True once ServingVolume is available.
    // +optional
    // +listType=map
    // +listMapKey=type
    Conditions []metav1.Condition `json:"conditions,omitempty"`

    ServingVolume      string       `json:"servingVolume,omitempty"` // PVC to mount, set when Ready=True
    JobRef             string       `json:"jobRef,omitempty"`
    StartTime          *metav1.Time `json:"startTime,omitempty"`
    CompletionTime     *metav1.Time `json:"completionTime,omitempty"`
    ObservedGeneration int64        `json:"observedGeneration,omitempty"`
}
```
