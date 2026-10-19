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

// DatasetSpec identifies the dataset the OSRMDeployment builds and serves. Every
// field under it is dataset intent — editing one is a declared dataset-definition
// change (a new dataset gets built), never a serving-config change.
type DatasetSpec struct {
	// Region defines the data region to be made available by the OSRMDeployment.
	// Together with profile it is the endpoint's identity: one OSRMDeployment
	// serves one region+profile, so changing it means a new CR, not an edit.
	// +kubebuilder:validation:Pattern=^[a-z-]+(/[a-z-]+)*$
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.dataset.region is immutable: an OSRMDeployment serves one region+profile endpoint; recreate the OSRMDeployment to change it"
	// +required
	Region string `json:"region"`

	// Profile defines the routing profile to use for the dataset. Defaults to "car".
	// Together with region it is the endpoint's identity: one OSRMDeployment
	// serves one region+profile, so changing it means a new CR, not an edit.
	// +kubebuilder:validation:Enum=car;bicycle;foot
	// +kubebuilder:default=car
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.dataset.profile is immutable: an OSRMDeployment serves one region+profile endpoint; recreate the OSRMDeployment to change it"
	// +optional
	Profile string `json:"profile,omitempty"`

	// BackendVersion is the OSRM backend version the operator should compile the
	// next dataset with — desired BUILD policy, not the serving image tag. The
	// serving pod always runs the engine version of the built dataset it serves
	// (surfaced as status.served.backendVersion), because compiled OSRM data only
	// loads with the OSRM version that produced it. "latest" is rejected: a moving
	// tag lets the compile Job and a later serving pod pull different binaries
	// behind the same tag, silently breaking the data/engine coupling.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`
	// +kubebuilder:validation:XValidation:rule="self != 'latest'",message="backendVersion must be a pinned version; a moving 'latest' tag can break the data/engine coupling"
	// +required
	BackendVersion string `json:"backendVersion"`

	// Algorithm is the routing algorithm the dataset is compiled for: "ch"
	// (contraction hierarchies, the default) or "mld" (multi-level Dijkstra).
	// Dataset intent, like backendVersion: an edit builds a new dataset and
	// swaps to it, and the serving pods always run the algorithm of the built
	// dataset they serve (surfaced as status.served.algorithm). CH answers
	// large distance matrices fastest; MLD preprocesses faster and is the
	// upstream default for most other workloads.
	// +kubebuilder:validation:Enum=ch;mld
	// +kubebuilder:default=ch
	// +optional
	Algorithm string `json:"algorithm,omitempty"`

	// SourceDate is the Geofabrik dated snapshot the dataset is built from, in
	// YYMMDD format (e.g. "260801"). A set date is the pin: it freezes the
	// deployment on that snapshot. Unset means the controller tracks the newest
	// upstream date: it resolves one when nothing is served yet, and afterwards
	// moves only on a spec.upgrade schedule tick. The tracked date is reported
	// in status.upgrade.sourceDate.
	// +kubebuilder:validation:Pattern=`^[0-9]{6}$`
	// +optional
	SourceDate string `json:"sourceDate,omitempty"`

	// Job configures the pod of the dataset's compile Job: scheduling
	// (nodeSelector, tolerations) and compute resources. Part of the
	// dataset identity: editing any of it mints a new OSRMDataset — an
	// immediate rebuild with the new settings — and swaps to it once
	// ready, through the same create-and-swap path as any
	// dataset-definition edit. When unset, the build pod schedules
	// unconstrained and runs without requests or limits.
	// +optional
	Job *BuildJobSpec `json:"job,omitempty"`
}

// ServingSpec defines how the dataset is served. Editing it reconciles the
// serving resources in place and never triggers a rebuild or dataset swap.
type ServingSpec struct {
	// Replicas is the number of OSRM server pods. Defaults to 1.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// NodeSelector constrains which nodes the serving pods can schedule onto,
	// with standard pod nodeSelector semantics. Serving config: an edit rolls
	// the serving Deployment in place — never a rebuild or dataset swap.
	// Bounded to match the build-side pair on DatasetSpec.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations lets the serving pods schedule onto matching tainted nodes,
	// with standard pod toleration semantics. Serving config, like
	// nodeSelector: an edit rolls in place, never a rebuild or dataset swap.
	// Bounded to match the build-side pair on DatasetSpec. Operator and
	// effect are validated against the core enum values here because the
	// imported Toleration type carries no enum markers of its own.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.operator) || t.operator in ['Exists', 'Equal'])",message="toleration operator must be Exists or Equal"
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.effect) || t.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute'])",message="toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Resources sets CPU and memory requests and limits for the serving
	// pods. Serving config, like nodeSelector: an edit rolls the serving
	// Deployment in place, never a rebuild or dataset swap. When unset,
	// the serving containers run without requests or limits.
	// +optional
	Resources *ComputeResources `json:"resources,omitempty"`

	// LoadMode is how osrm-routed holds the dataset: "heap" (the default)
	// loads it into process memory; "mmap" maps the data files instead, so
	// committed memory drops to the page cache the kernel keeps, which is
	// reclaimable under pressure at the cost of paging. Serving config, like
	// replicas: an edit rolls the serving Deployment in place, never a rebuild
	// or dataset swap. mmap needs osrm-backend v5.23.0 or newer and keeps the
	// backing disk in the hot path for the life of the pod, so pair it with an
	// SSD-class storage class — chosen at creation, since spec.storage is
	// immutable.
	// +kubebuilder:validation:Enum=heap;mmap
	// +kubebuilder:default=heap
	// +optional
	LoadMode string `json:"loadMode,omitempty"`

	// ExtraArgs are additional osrm-routed command-line arguments, passed
	// through as given (for example ["--max-table-size", "8000"] to raise the
	// default cap of 100 coordinates per table request). They are placed
	// before the arguments the operator sets itself, and the flags the
	// operator owns are rejected: the algorithm and load mode come from the
	// dataset and loadMode, shared memory is not supported, and the port,
	// bind address and dataset path are what the Service and probes rely on.
	// Serving config, like loadMode: an edit rolls the serving Deployment in
	// place. An argument osrm-routed rejects leaves the new pod crash-looping
	// while the old pods keep serving; the cause is on the serving
	// Deployment's Progressing condition.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.all(a, !(a in ['--algorithm', '-a', '--mmap', '-m', '--memory_file', '--shared-memory', '-s', '--dataset-name', '--port', '-p', '--ip', '-i', '--trial', '-t', '--help', '-h', '--version', '-v']) && !a.startsWith('--algorithm=') && !a.startsWith('--mmap=') && !a.startsWith('--memory_file=') && !a.startsWith('--shared-memory=') && !a.startsWith('--dataset-name=') && !a.startsWith('--port=') && !a.startsWith('--ip=') && !a.startsWith('--trial=') && !a.endsWith('.osrm'))",message="extraArgs must not set an argument the operator owns (algorithm, mmap/memory_file, shared-memory, dataset-name, port, ip, trial, help, version) or a dataset path"
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`
}

// UpgradeSpec opts the deployment in to scheduled upstream checks. On each
// schedule slot the controller asks Geofabrik for the newest dated snapshot
// and, when it is newer than the served one and spec.dataset.sourceDate is
// unset, builds it and swaps to it. Editing this group never rebuilds or swaps
// by itself. With sourceDate set the schedule is accepted but inert.
//
// The time zone rule asks the API server to resolve the name against its own
// zone database, so an unknown name fails at admission. "Local" and fixed
// offsets are excluded by the field's pattern because the server would accept
// them while the operator's pods may run in a different zone.
// +kubebuilder:validation:XValidation:rule="!has(self.timeZone) || timestamp('2020-01-01T00:00:00Z').getHours(self.timeZone) >= 0",message="spec.upgrade.timeZone must be a valid IANA time zone name such as UTC or Europe/Berlin"
type UpgradeSpec struct {
	// Schedule is a five-field cron expression, or one of @daily, @weekly,
	// @monthly, @yearly. The minute and hour fields take a single number, so a
	// schedule fires at most once a day; the day, month and weekday fields take
	// the full cron syntax. Evaluated in TimeZone. A TZ= or CRON_TZ= prefix is
	// not accepted: the zone is a separate field.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(?i)(@(yearly|annually|monthly|weekly|daily|midnight)|([0-5]?[0-9]) ([01]?[0-9]|2[0-3]) ((\*|\?|([1-9]|[12][0-9]|3[01])(-([1-9]|[12][0-9]|3[01]))?)(/(0*[1-9][0-9]*))?)(,(\*|\?|([1-9]|[12][0-9]|3[01])(-([1-9]|[12][0-9]|3[01]))?)(/(0*[1-9][0-9]*))?)* ((\*|([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)(-([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))?)(/(0*[1-9][0-9]*))?)(,(\*|([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)(-([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))?)(/(0*[1-9][0-9]*))?)* ((\*|\?|([0-6]|sun|mon|tue|wed|thu|fri|sat)(-([0-6]|sun|mon|tue|wed|thu|fri|sat))?)(/(0*[1-9][0-9]*))?)(,(\*|\?|([0-6]|sun|mon|tue|wed|thu|fri|sat)(-([0-6]|sun|mon|tue|wed|thu|fri|sat))?)(/(0*[1-9][0-9]*))?)*)$`
	// +required
	Schedule string `json:"schedule"`

	// TimeZone is the IANA time zone the schedule is evaluated in, such as
	// "Europe/Berlin". Defaults to UTC.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*(/[A-Za-z0-9_+-]+)*$`
	// +kubebuilder:validation:XValidation:rule="self != 'Local'",message="spec.upgrade.timeZone must name an IANA zone, not Local"
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
}

// OSRMDeploymentSpec defines the desired state of OSRMDeployment
type OSRMDeploymentSpec struct {
	// Dataset identifies the dataset to build and serve.
	// +required
	Dataset DatasetSpec `json:"dataset"`

	// Upgrade opts in to scheduled upstream checks. Unset means the served data
	// never moves on its own.
	// +optional
	Upgrade *UpgradeSpec `json:"upgrade,omitempty"`

	// Serving defines how the dataset is served.
	// +optional
	Serving ServingSpec `json:"serving,omitempty"`

	// Storage defines the storage configuration used for both the dataset build
	// and the per-pod serving volumes.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec.storage is immutable for now; recreate the OSRMDeployment to change it"
	// +required
	Storage StorageSpec `json:"storage"`
}

// ServedStatus identifies the dataset the serving pods are actually running, which
// is not always the one spec.dataset asks for: it lags through a build and a rollout,
// and stays behind indefinitely when a swap is given up on.
type ServedStatus struct {
	// Dataset is the name of the concrete OSRMDataset currently served.
	// +optional
	Dataset string `json:"dataset,omitempty"`

	// SourceDate is the served dataset's sourceDate (YYMMDD).
	// +optional
	SourceDate string `json:"sourceDate,omitempty"`

	// BackendVersion is the engine version the served dataset was compiled with — the
	// effective serving version, which can differ from spec.dataset.backendVersion
	// (the desired build version).
	// +optional
	BackendVersion string `json:"backendVersion,omitempty"`

	// Algorithm is the routing algorithm the served dataset was compiled for —
	// the effective value, which lags spec.dataset.algorithm through a swap.
	// +optional
	Algorithm string `json:"algorithm,omitempty"`
}

// UpgradeStatus is the controller's bookkeeping for upstream tracking. It is
// absent while spec.dataset.sourceDate is set.
type UpgradeStatus struct {
	// SourceDate is the newest upstream date a check has found (YYMMDD). It is the
	// date the deployment builds while spec.dataset.sourceDate is unset, and it
	// never decreases.
	// +kubebuilder:validation:Pattern=`^[0-9]{6}$`
	// +optional
	SourceDate string `json:"sourceDate,omitempty"`

	// LastCheckTime is when the last upstream check ran, successful or not.
	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`

	// LastSuccessfulCheckTime is when the last upstream check succeeded.
	// +optional
	LastSuccessfulCheckTime *metav1.Time `json:"lastSuccessfulCheckTime,omitempty"`

	// NextCheckTime is when the next upstream check is due.
	// +optional
	NextCheckTime *metav1.Time `json:"nextCheckTime,omitempty"`
}

// OSRMDeploymentStatus defines the observed state of OSRMDeployment.
type OSRMDeploymentStatus struct {
	// For Kubernetes API conventions, see:
	// https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties

	// conditions represent the current state of the OSRMDeployment resource.
	// Each condition has a unique type and reflects the status of a specific aspect of the
	// resource; the status of each is one of True, False, or Unknown.
	//
	// Condition types:
	// - "Ready": True while the deployment is serving traffic. Serving an older
	//   dataset while a newer one is being prepared still counts as Ready;
	//   dataset-currency lives on "DatasetUpToDate".
	// - "DatasetUpToDate": True when the served dataset matches the spec's target
	//   dataset; False while the target is not yet served — during the initial
	//   build before anything is served as well as during a later dataset swap —
	//   with a reason naming the phase (e.g. "BuildingDataset", "RollingOut") or
	//   the blocking failure (e.g. "TargetDatasetFailed", "DatasetConflict").
	//   "SwapFailed" means a swap rollout was given up on and the serving pods were
	//   pointed back at the dataset they were already serving; it persists until the
	//   target dataset is rebuilt or spec.dataset names a different one.
	// - "UpstreamTracking": present only while spec.upgrade is set. True with
	//   reason "Tracking" while checks run on the schedule; False with reason
	//   "Pinned" while spec.dataset.sourceDate is set, "UpstreamCheckFailed" after
	//   a failed check (serving is untouched), or "InvalidSchedule" when the
	//   schedule has no next slot.
	//
	// There is no "Finished" condition: the OSRMDeployment is a long-lived resource
	// that keeps reconciling for as long as it exists, unlike the one-shot
	// OSRMDataset.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// observedGeneration is the .metadata.generation the controller last reconciled.
	// It lets clients tell whether the current status reflects the latest spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Served describes the dataset actually on the wire. Grouped for the same reason
	// spec is: the fields are one concept, and flat siblings invite them to be read
	// or written apart.
	// +optional
	Served ServedStatus `json:"served,omitzero"`

	// ServiceName is the name of the Service exposing the deployment.
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// Upgrade is the upstream tracking bookkeeping: the tracked date and the
	// check timestamps. Absent while pinned.
	// +optional
	Upgrade UpgradeStatus `json:"upgrade,omitzero"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="DatasetUpToDate",type=string,JSONPath=`.status.conditions[?(@.type=="DatasetUpToDate")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// SwapReason is named rather than a second "Reason" column: the column above is bound
// to Ready, and two identically headed columns would defeat the point of surfacing the
// swap state in plain `kubectl get`.
// +kubebuilder:printcolumn:name="SwapReason",type=string,JSONPath=`.status.conditions[?(@.type=="DatasetUpToDate")].reason`
// +kubebuilder:printcolumn:name="Region",type=string,JSONPath=`.spec.dataset.region`
// +kubebuilder:printcolumn:name="Profile",type=string,JSONPath=`.spec.dataset.profile`
// +kubebuilder:printcolumn:name="SourceDate",type=string,JSONPath=`.spec.dataset.sourceDate`
// Serving is the date actually on the wire, which differs from SourceDate whenever a
// swap is pending, rolling out, or was given up on. Without it the desired-vs-effective
// gap is invisible in plain `kubectl get`.
// +kubebuilder:printcolumn:name="Serving",type=string,JSONPath=`.status.served.sourceDate`
// Tracking and NextCheck sit behind -o wide: they only mean something for
// deployments with a schedule.
// +kubebuilder:printcolumn:name="Tracking",type=string,priority=1,JSONPath=`.status.conditions[?(@.type=="UpstreamTracking")].reason`
// +kubebuilder:printcolumn:name="NextCheck",type=string,priority=1,JSONPath=`.status.upgrade.nextCheckTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 53",message="metadata.name must be at most 53 characters: it feeds label values and child resource names"

// OSRMDeployment is the Schema for the osrmdeployments API
type OSRMDeployment struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of OSRMDeployment
	// +required
	Spec OSRMDeploymentSpec `json:"spec"`

	// status defines the observed state of OSRMDeployment
	// +optional
	Status OSRMDeploymentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// OSRMDeploymentList contains a list of OSRMDeployment
type OSRMDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []OSRMDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &OSRMDeployment{}, &OSRMDeploymentList{})
		return nil
	})
}
