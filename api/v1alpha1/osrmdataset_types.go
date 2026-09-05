/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// OSRMDatasetSpec defines the desired state of OSRMDataset
type OSRMDatasetSpec struct {
	// Region defines the data region to be made available by the OSRMDataset.
	// +kubebuilder:validation:Pattern=^[a-z-]+(/[a-z-]+)*$
	// +required
	Region string `json:"region"`

	// Profile defines the routing profile to use for the OSRMDataset. Defaults to "car".
	// +kubebuilder:validation:Enum=car;bicycle;foot
	// +kubebuilder:default=car
	// +optional
	Profile string `json:"profile,omitempty"`

	// SourceDate is the Geofabrik snapshot date the dataset is built from, in
	// YYMMDD format (e.g. "260711"). The download URL is derived as
	// {region}-<SourceDate>.osm.pbf — an immutable dated snapshot retained by
	// Geofabrik for ~90 days. Populated by the OSRMDeployment reconciler at
	// Create time.
	// +kubebuilder:validation:Pattern=`^[0-9]{6}$`
	// +required
	SourceDate string `json:"sourceDate"`

	// BackendVersion is the OSRM backend image tag used to compile and serve the
	// dataset. Defaults to "latest".
	// +kubebuilder:default=latest
	// +optional
	BackendVersion string `json:"backendVersion,omitempty"`

	// Storage defines the storage configuration for the OSRMDataset.
	// +required
	Storage StorageSpec `json:"storage"`

	// NodeSelector constrains which nodes the compile Job's pod can schedule
	// onto, with standard pod nodeSelector semantics. Immutable like the rest
	// of the spec: to change it, create a new OSRMDataset.
	// Bounded so the whole-spec immutability rule on OSRMDataset.spec stays
	// within the API server's CEL cost budget.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations lets the compile Job's pod schedule onto matching tainted
	// nodes, with standard pod toleration semantics. Immutable like the rest
	// of the spec. Bounded so the whole-spec immutability rule on
	// OSRMDataset.spec stays within the API server's CEL cost budget.
	// Operator and effect are validated against the core enum values here
	// because the imported Toleration type carries no enum markers of its own.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.operator) || t.operator in ['Exists', 'Equal'])",message="toleration operator must be Exists or Equal"
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.effect) || t.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute'])",message="toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Resources sets CPU and memory requests and limits for the compile
	// Job's build container. Immutable like the rest of the spec: to change
	// it, create a new OSRMDataset. When unset, the build container runs
	// without requests or limits.
	// +optional
	Resources *ComputeResources `json:"resources,omitempty"`
}

// OSRMDatasetStatus defines the observed state of OSRMDataset.
type OSRMDatasetStatus struct {
	// For Kubernetes API conventions, see:
	// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

	// conditions represent the current state of the OSRMDataset resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Condition types:
	// - "Ready": True once the dataset is built and its VolumeSnapshot is durable.
	// - "Finished": True once the dataset reaches a terminal state — either success or a
	//   non-retried failure; the reconcile short-circuits on it.
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the .metadata.generation the controller last reconciled.
	// It lets clients tell whether the current status reflects the latest spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Finished",type=string,JSONPath=`.status.conditions[?(@.type=="Finished")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Region",type=string,JSONPath=`.spec.region`
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.profile`
// +kubebuilder:printcolumn:name="SourceDate",type=string,JSONPath=`.spec.sourceDate`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// OSRMDataset is the Schema for the osrmdatasets API
type OSRMDataset struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of OSRMDataset
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; create a new OSRMDataset instead"
	// +required
	Spec OSRMDatasetSpec `json:"spec"`

	// status defines the observed state of OSRMDataset
	// +optional
	Status OSRMDatasetStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// OSRMDatasetList contains a list of OSRMDataset
type OSRMDatasetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []OSRMDataset `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &OSRMDataset{}, &OSRMDatasetList{})
		return nil
	})
}
