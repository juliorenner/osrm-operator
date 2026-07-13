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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// OSRMDatasetSpec defines the desired state of OSRMDataset
type OSRMDatasetSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file
	// The following markers will use OpenAPI v3 schema to validate the value
	// More info: https://book.kubebuilder.io/reference/markers/crd-validation.html

	// Region defines the data region to be made available by the OSRMDataset.
	// +kubebuilder:validation:Pattern=^[a-z-]+(/[a-z-]+)*$
	// +required
	Region string `json:"region"`

	// Profile defines the routing profile to use for the OSRMDataset. Defaults to "car".
	// +kubebuilder:validation:Enum=car;bicycle;foot
	// +kubebuilder:default=car
	// +required
	Profile string `json:"profile,omitempty"`

	// Storage defines the storage configuration for the OSRMDataset.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storage is immutable"
	// +required
	Storage StorageSpec `json:"storage,omitempty"`
}

// OSRMDatasetStatus defines the observed state of OSRMDataset.
type OSRMDatasetStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// For Kubernetes API conventions, see:
	// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

	// conditions represent the current state of the OSRMDataset resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the resource.
	//
	// Standard condition types include:
	// - "Available": the resource is fully functional
	// - "Progressing": the resource is being created or updated
	// - "Degraded": the resource failed to reach or maintain its desired state
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// OSRMDataset is the Schema for the osrmdatasets API
type OSRMDataset struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of OSRMDataset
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
