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
)

// BuildJobSpec groups the settings applied to the pod of the compile Job that
// builds a dataset: where it schedules and how much compute it gets. Every
// field is optional; an unset field leaves that aspect unconstrained.
type BuildJobSpec struct {
	// Bounded so the CEL rules on the containing spec stay within the API
	// server's cost budget.

	// NodeSelector constrains which nodes the compile Job's pod can schedule
	// onto, with standard pod nodeSelector semantics. At most 16 entries.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Bounded so the CEL rules on the containing spec stay within the API
	// server's cost budget. Operator and effect are checked against the core
	// enum values here because the imported Toleration type carries no enum
	// markers of its own.

	// Tolerations lets the compile Job's pod schedule onto matching tainted
	// nodes, with standard pod toleration semantics. At most 16 entries. Both
	// operator and effect may be omitted; when an entry sets operator it must
	// be Exists or Equal, and when it sets effect it must be NoSchedule,
	// PreferNoSchedule or NoExecute.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.operator) || t.operator in ['Exists', 'Equal'])",message="toleration operator must be Exists or Equal"
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.effect) || t.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute'])",message="toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Resources sets CPU and memory requests and limits for the compile
	// Job's build container. When unset, the build container runs without
	// requests or limits.
	// +optional
	Resources *ComputeResources `json:"resources,omitempty"`
}
