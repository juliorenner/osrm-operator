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
	"k8s.io/apimachinery/pkg/api/resource"
)

// ComputeResources sets CPU and memory requests and limits for a container,
// with standard pod resource semantics. Only cpu and memory are supported.
// Every field is optional and there are no defaults: an unset field leaves
// that dimension unconstrained.
//
// The request-not-above-limit rules mirror the check core Kubernetes runs
// when a pod is admitted; enforcing them here surfaces the mistake when this
// resource is applied instead of later, when the generated pod is rejected.
//
// The rules guard each has() behind its parent's presence because CEL errors
// on has() against a child of an absent parent; they coerce through string()
// because the quantity schema is int-or-string, so a bare-integer quantity
// would otherwise fail quantity()'s overload resolution; and they compare via
// isLessThan() because CEL quantity values carry no ordering operators.
// +kubebuilder:validation:XValidation:rule="!has(self.requests) || !has(self.limits) || !has(self.requests.cpu) || !has(self.limits.cpu) || !quantity(string(self.limits.cpu)).isLessThan(quantity(string(self.requests.cpu)))",message="cpu request must not exceed cpu limit"
// +kubebuilder:validation:XValidation:rule="!has(self.requests) || !has(self.limits) || !has(self.requests.memory) || !has(self.limits.memory) || !quantity(string(self.limits.memory)).isLessThan(quantity(string(self.requests.memory)))",message="memory request must not exceed memory limit"
type ComputeResources struct {
	// Requests is the amount of compute reserved for the container; the
	// scheduler only places the pod on a node with that much available.
	// +optional
	Requests *ComputeQuantities `json:"requests,omitempty"`

	// Limits is the maximum compute the container may use: cpu beyond the
	// limit is throttled, and memory beyond the limit gets the container
	// killed (OOMKilled).
	// +optional
	Limits *ComputeQuantities `json:"limits,omitempty"`
}

// ComputeQuantities holds the cpu and memory amounts for one side
// (requests or limits) of a ComputeResources block.
//
// The non-negativity rules below reuse the has()-guard / string() coercion /
// isLessThan() machinery explained on ComputeResources. Zero stays allowed
// because core Kubernetes permits zero requests.
// +kubebuilder:validation:XValidation:rule="!has(self.cpu) || !quantity(string(self.cpu)).isLessThan(quantity(\"0\"))",message="cpu must not be negative"
// +kubebuilder:validation:XValidation:rule="!has(self.memory) || !quantity(string(self.memory)).isLessThan(quantity(\"0\"))",message="memory must not be negative"
type ComputeQuantities struct {
	// CPU amount, in Kubernetes quantity form (e.g. "500m", "2").
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory amount, in Kubernetes quantity form (e.g. "512Mi", "8Gi").
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// ResourceList maps one side (requests or limits) of a ComputeResources block to
// a ResourceList carrying only the set leaves; a side asserting nothing maps to
// nil so callers can omit the field entirely.
func (q *ComputeQuantities) ResourceList() corev1.ResourceList {
	if q == nil {
		return nil
	}
	list := corev1.ResourceList{}
	if q.CPU != nil {
		list[corev1.ResourceCPU] = *q.CPU
	}
	if q.Memory != nil {
		list[corev1.ResourceMemory] = *q.Memory
	}
	if len(list) == 0 {
		return nil
	}
	return list
}
