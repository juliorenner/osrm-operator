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

import "k8s.io/apimachinery/pkg/api/resource"

// StorageSpec defines the storage used to build a dataset and, on an
// OSRMDeployment, to restore it for each serving pod.
type StorageSpec struct {

	// storageClassName is the name of the StorageClass to use for provisioning
	// the PersistentVolumeClaim.
	// +required
	StorageClassName string `json:"storageClassName"`

	// Size is the requested size of each volume.
	// +required
	Size resource.Quantity `json:"size"`

	// VolumeSnapshotClass used for snapshotting the compiled dataset.
	// If unset, the cluster's default VolumeSnapshotClass is used.
	// +optional
	SnapshotClassName *string `json:"snapshotClassName,omitempty"`
}
