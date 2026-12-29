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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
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

// AutoscalingSpec bounds the pod count and lets it move with CPU load. Setting
// it does not replace replicas: the autoscaler writes that same field, so
// replicas stays the live count and this block is the policy that moves it.
// Removing the block leaves the count where it last stood.
// +kubebuilder:validation:XValidation:rule="self.maxReplicas >= self.minReplicas",message="maxReplicas must not be below minReplicas"
type AutoscalingSpec struct {
	// MinReplicas is the lowest pod count the autoscaler may settle on. It is
	// also the floor a disruption budget must leave room below.
	// +kubebuilder:validation:Minimum=1
	// +required
	MinReplicas int32 `json:"minReplicas"`

	// MaxReplicas is the highest pod count the autoscaler may settle on, and
	// must not be below minReplicas.
	// +kubebuilder:validation:Minimum=1
	// +required
	MaxReplicas int32 `json:"maxReplicas"`

	// TargetCPUUtilizationPercentage is the CPU usage the autoscaler aims to
	// hold, as a percentage of the serving container's CPU request. Defaults to
	// 60, which is below the usual 70-80 because a new pod needs minutes to
	// restore its data before it carries traffic, so the headroom buys time
	// rather than efficiency.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=60
	// +optional
	TargetCPUUtilizationPercentage *int32 `json:"targetCPUUtilizationPercentage,omitempty"`
}

// DisruptionBudgetSpec limits how many serving pods voluntary disruptions — a
// node drain, a cluster autoscaler retiring a node — may take at once. Set
// exactly one of the two fields; both forms accept a whole number of pods or a
// percentage string such as "25%", and a percentage is rounded up to whole pods.
// A whole number has to stay between 0 and 2147483647, because a number past that
// limit decodes into nothing a client can read, so it is rejected here rather than
// stored and broken. The bound is a rule because the code generator refuses a
// numeric-bound marker on a field that holds either a number or a string.
// 2147483647 is the decoding limit and not a sensible pod count; the rules that
// keep the budget inside the pod count reject the rest.
// +kubebuilder:validation:XValidation:rule="has(self.minAvailable) != has(self.maxUnavailable)",message="disruptionBudget must set exactly one of minAvailable or maxUnavailable"
// +kubebuilder:validation:XValidation:rule="!has(self.minAvailable) || type(self.minAvailable) != int || (self.minAvailable >= 0 && self.minAvailable <= 2147483647)",message="disruptionBudget.minAvailable must be a whole number between 0 and 2147483647, or a percentage"
// +kubebuilder:validation:XValidation:rule="!has(self.maxUnavailable) || type(self.maxUnavailable) != int || (self.maxUnavailable >= 0 && self.maxUnavailable <= 2147483647)",message="disruptionBudget.maxUnavailable must be a whole number between 0 and 2147483647, or a percentage"
type DisruptionBudgetSpec struct {
	// MinAvailable is how many serving pods must stay available. It has to be
	// below the pod count floor — autoscaling.minReplicas when autoscaling is
	// set, otherwise replicas — because a budget that demands every pod blocks
	// node drains for good. At replicas 0 with no autoscaling there are no pods
	// to protect, so any value is accepted until the count rises.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:Pattern=`^([0-9]{1,2}|100)%$`
	// +kubebuilder:validation:MaxLength=4
	// +optional
	MinAvailable *intstr.IntOrString `json:"minAvailable,omitempty"`

	// MaxUnavailable is how many serving pods may be unavailable at once. It
	// must not work out to zero pods, which would block node drains for good.
	// +kubebuilder:validation:XIntOrString
	// +kubebuilder:validation:Pattern=`^([0-9]{1,2}|100)%$`
	// +kubebuilder:validation:MaxLength=4
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

// ServingSpec defines how the dataset is served. Editing it reconciles the
// serving resources in place and never triggers a rebuild or dataset swap.
//
// The rules below write out the pod count floor — "autoscaling.minReplicas when
// autoscaling is set, otherwise replicas" — at each use, because the rule
// language cannot name it once. replicas needs no presence guard in any of
// them: it always has a value, since its default is applied before the rules
// run. The ceiling rule bounds replicas from above only — raising
// autoscaling.minReplicas past the live count is a legitimate edit that the
// autoscaler resolves by scaling up, so a floor on replicas would reject it. The
// percentage rules check the shape before converting, so a malformed percentage
// reports only that rather than a conversion failure as well. The two
// minAvailable rules skip a floor of 0 (replicas 0, no autoscaling): with no pods
// there is nothing to evict, and the rules apply again once the count rises. An
// empty string in a rule is written with double quotes because gofmt turns a pair of single
// quotes in a comment into a typographic one, which the rule compiler rejects.
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || (has(self.resources) && has(self.resources.requests) && has(self.resources.requests.cpu) && quantity('0').isLessThan(quantity(string(self.resources.requests.cpu))))",message="spec.serving.autoscaling needs spec.serving.resources.requests.cpu above zero: the CPU target is a percentage of that request"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || self.replicas <= self.autoscaling.maxReplicas",message="spec.serving.replicas must not be above the pod count ceiling (autoscaling.maxReplicas when autoscaling is set), because the autoscaler scales back down to that ceiling and the pods above it only restore a dataset volume each to have it deleted again"
// +kubebuilder:validation:XValidation:rule="!has(self.disruptionBudget) || !has(self.disruptionBudget.minAvailable) || type(self.disruptionBudget.minAvailable) != int || (!has(self.autoscaling) && self.replicas == 0) || self.disruptionBudget.minAvailable < (has(self.autoscaling) ? self.autoscaling.minReplicas : self.replicas)",message="spec.serving.disruptionBudget.minAvailable must be below the pod count floor (autoscaling.minReplicas when autoscaling is set, otherwise replicas), so a pod can still be evicted"
// +kubebuilder:validation:XValidation:rule="!has(self.disruptionBudget) || !has(self.disruptionBudget.minAvailable) || type(self.disruptionBudget.minAvailable) != string || !self.disruptionBudget.minAvailable.matches('^([0-9]{1,2}|100)%$') || (!has(self.autoscaling) && self.replicas == 0) || int(self.disruptionBudget.minAvailable.replace('%',\"\")) * (has(self.autoscaling) ? self.autoscaling.minReplicas : self.replicas) <= 100 * ((has(self.autoscaling) ? self.autoscaling.minReplicas : self.replicas) - 1)",message="spec.serving.disruptionBudget.minAvailable percentage must round up to fewer pods than the pod count floor (autoscaling.minReplicas when autoscaling is set, otherwise replicas), so a pod can still be evicted"
// +kubebuilder:validation:XValidation:rule="!has(self.disruptionBudget) || !has(self.disruptionBudget.maxUnavailable) || (type(self.disruptionBudget.maxUnavailable) == int ? self.disruptionBudget.maxUnavailable > 0 : (!self.disruptionBudget.maxUnavailable.matches('^([0-9]{1,2}|100)%$') || int(self.disruptionBudget.maxUnavailable.replace('%',\"\")) > 0))",message="spec.serving.disruptionBudget.maxUnavailable must not resolve to zero pods, so a pod can still be evicted"
type ServingSpec struct {
	// Replicas is the number of OSRM server pods. Defaults to 1. When
	// autoscaling is set it has to stay at or below autoscaling.maxReplicas,
	// because the autoscaler scales any higher count straight back down to that
	// ceiling, and each pod above it restores a dataset volume only to lose it.
	//
	// 0 scales the deployment to zero: the serving pods go, and the served
	// dataset, its snapshot and status.history are kept. A count above 0 serves
	// again with no rebuild. At 0 no scheduled upstream check runs. A dataset
	// edit builds at once, and the pod template moves to the new dataset at 0,
	// so the pods of the next scale-up start on it; the served dataset is kept
	// until that rollout completes. A resource created at 0 builds its first
	// dataset and serves it once the count rises. An autoscaler stops at 0 and
	// resumes once the count is raised by hand.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Autoscaling bounds the pod count and moves it with CPU load. Unset means
	// the count only changes when someone edits replicas. Setting it requires a
	// CPU request on the serving containers, because the target is a percentage
	// of that request.
	//
	// Do not point an autoscaler of your own at the serving Deployment while
	// this is set. That Deployment runs the very pods this autoscaler scales
	// (and happens to share this resource's name, which is why it is easy to
	// aim at by mistake), so two autoscalers would select one set of pods: both
	// stop with ScalingActive=False and AmbiguousSelector, and neither recovers
	// until one of them is removed. Scale through this field, or through your
	// own autoscaler aimed at this resource, never both.
	// +optional
	Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

	// DisruptionBudget limits how many serving pods voluntary disruptions may
	// take at once. Unset means Kubernetes applies no such limit, and a node
	// drain may take every pod of this deployment together.
	// +optional
	DisruptionBudget *DisruptionBudgetSpec `json:"disruptionBudget,omitempty"`

	// Bounded to match the build-side pair on BuildJobSpec.

	// NodeSelector constrains which nodes the serving pods can schedule onto,
	// with standard pod nodeSelector semantics. Serving config: an edit rolls
	// the serving Deployment in place — never a rebuild or dataset swap. At
	// most 16 entries.
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Bounded to match the build-side pair on BuildJobSpec. Operator and
	// effect are checked against the core enum values here because the
	// imported Toleration type carries no enum markers of its own.

	// Tolerations lets the serving pods schedule onto matching tainted nodes,
	// with standard pod toleration semantics. Serving config, like
	// nodeSelector: an edit rolls in place, never a rebuild or dataset swap.
	// At most 16 entries. Both operator and effect may be omitted; when an
	// entry sets operator it must be Exists or Equal, and when it sets effect
	// it must be NoSchedule, PreferNoSchedule or NoExecute.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.operator) || t.operator in ['Exists', 'Equal'])",message="toleration operator must be Exists or Equal"
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.effect) || t.effect in ['NoSchedule', 'PreferNoSchedule', 'NoExecute'])",message="toleration effect must be NoSchedule, PreferNoSchedule or NoExecute"
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Affinity constrains which nodes the serving pods prefer or require, with
	// standard pod affinity semantics. Serving config, like nodeSelector: an
	// edit rolls the serving Deployment in place. Leaving podAntiAffinity unset
	// keeps the soft rule that spreads this deployment's pods across hosts;
	// declaring one replaces that rule with exactly what it says.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// PriorityClassName is the PriorityClass the serving pods run under, with
	// standard pod priority semantics. The class itself is the cluster's to
	// define: a name no PriorityClass matches is rejected when the pod is
	// created, which leaves the deployment stuck without a pod.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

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

	// Args holds what the operator passes to osrm-routed as arguments: the
	// thread count (threads), the table size (maxTableSize), and any flag
	// this API does not model (extra). Serving config,
	// like loadMode: an edit rolls the serving Deployment in place, never a
	// rebuild or dataset swap.
	// +optional
	Args ServingArgsSpec `json:"args,omitempty"`

	// Probes tunes the health checks of the serving pods. Every field is
	// optional, and an unset field keeps its default.
	// +optional
	Probes ServingProbesSpec `json:"probes,omitempty"`
}

// ServingProbesSpec tunes the three health checks of the serving pods. They
// keep their endpoint, a small routing query that answers only once the
// dataset is loaded; only their timing can be set. An edit that changes a
// resulting value rolls every serving pod, and each new pod loads the dataset
// again; it never rebuilds or swaps the dataset.
type ServingProbesSpec struct {
	// The rule repeats the startup defaults: a CEL rule cannot read the operator's.
	// +kubebuilder:validation:XValidation:rule="[has(self.periodSeconds) ? self.periodSeconds : 2, has(self.timeoutSeconds) ? self.timeoutSeconds : 1].max() * (has(self.failureThreshold) ? self.failureThreshold : 450) <= 86400",message="the longer of periodSeconds and timeoutSeconds, times failureThreshold, must be at most 86400 (24 hours)"

	// Startup gives a new pod time to load the dataset. In heap load mode the
	// port stays closed while it loads, so each check fails at once and the
	// pod is restarted after periodSeconds times failureThreshold: the
	// startup window. A check that hangs, as it can in mmap mode, lasts up
	// to timeoutSeconds. A restart begins the load again, so a window shorter
	// than the load never succeeds: the old pods keep serving while the new
	// pod restarts, until the rollout gives up. The longest window is the
	// longer of periodSeconds and timeoutSeconds, times failureThreshold; it
	// must be at most 24 hours. The rollout gives up after the longest window
	// plus 5 minutes without progress. Each pod that becomes available starts
	// that time again; a pod restart does not. The 5 minutes also cover the
	// wait for a node and for the disk before the container starts.
	// Defaults: periodSeconds 2, timeoutSeconds 1, failureThreshold 450, a
	// 15-minute window.
	// +optional
	Startup *ServingProbeSpec `json:"startup,omitempty"`

	// Readiness takes a loaded pod out of the Service while it does not
	// answer, and puts it back once it does. It never restarts the pod.
	// Defaults: periodSeconds 10, timeoutSeconds 2, failureThreshold 3.
	// +optional
	Readiness *ServingProbeSpec `json:"readiness,omitempty"`

	// Liveness restarts a loaded pod that stops answering. A short setting
	// restarts a pod that is only busy, and every restart loads the whole
	// dataset again, which can take minutes. Defaults: periodSeconds 10,
	// timeoutSeconds 5, failureThreshold 30, about 5 minutes of silence.
	// +optional
	Liveness *ServingProbeSpec `json:"liveness,omitempty"`
}

// ServingProbeSpec is the timing of one health check, with the meaning these
// fields have on a Kubernetes container probe. An unset field keeps that
// probe's default.
type ServingProbeSpec struct {
	// PeriodSeconds is how often the check runs. 1 to 300.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +optional
	PeriodSeconds *int32 `json:"periodSeconds,omitempty"`

	// TimeoutSeconds is how long one check waits for an answer. 1 to 300.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`

	// FailureThreshold is how many checks in a row must fail before the probe
	// acts. 1 to 43200.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=43200
	// +optional
	FailureThreshold *int32 `json:"failureThreshold,omitempty"`
}

// ServingArgsSpec holds the osrm-routed arguments of the serving pods.
type ServingArgsSpec struct {
	// Threads is how many threads osrm-routed runs to answer requests. When
	// unset and spec.serving.resources.limits.cpu is above zero, it is twice
	// the CPU limit, rounded up, and at least 4. When unset and there is no
	// CPU limit above zero, no thread count is passed, and osrm-routed runs
	// one thread per CPU of the node: that count ignores the pod's share of
	// the node and changes with the node type. More threads than CPUs add
	// concurrency, not throughput: a short request or a health check does not
	// wait behind a long one. Each thread costs some memory. A CPU limit that the namespace
	// adds by default, and not this spec, is not seen here, so no thread count
	// is passed: set threads yourself in that case.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Threads *int32 `json:"threads,omitempty"`

	// MaxTableSize is the most coordinates one table request may carry. When
	// unset, osrm-routed keeps its own default of 100 and answers a larger
	// request with TooBig. A larger table takes more time and memory to
	// answer.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxTableSize *int32 `json:"maxTableSize,omitempty"`

	// Extra are osrm-routed flags this API does not model, passed in order,
	// before the flags the operator sets. Each entry is one flag: its long
	// name without the leading dashes, and an optional value. For example
	// {name: max-matching-size, value: "1000"} raises the default cap of 100
	// coordinates per match request. osrm-routed reads the start of a flag
	// name as that flag, so a name osrm-routed would read as a flag the
	// operator sets or relies on is rejected too. A flag that takes several values
	// takes one entry per value; any other flag given twice stops the new pod
	// from starting. A flag osrm-routed rejects leaves the new pod
	// crash-looping while the old pods keep serving; the cause is in the new
	// pod's log.
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	// +optional
	Extra []ServingExtraArg `json:"extra,omitempty"`
}

// ServingExtraArg is one osrm-routed flag, passed as --name=value, or as
// --name when it has no value.
// +kubebuilder:validation:XValidation:rule="!'threads'.startsWith(self.name)",message="name must not be threads or the start of it: set spec.serving.args.threads instead"
// +kubebuilder:validation:XValidation:rule="!(self.name.startsWith('max-ta') && 'max-table-size'.startsWith(self.name))",message="name must not be max-table-size or a start of it from max-ta on: set spec.serving.args.maxTableSize instead"
// +kubebuilder:validation:XValidation:rule="!'algorithm'.startsWith(self.name)",message="name must not be algorithm or the start of it: the algorithm comes from the dataset, set spec.dataset.algorithm"
// +kubebuilder:validation:XValidation:rule="!['mmap', 'memory_file'].exists(f, f.startsWith(self.name))",message="name must not be mmap, or the start of mmap or of its old name memory_file: set spec.serving.loadMode"
// +kubebuilder:validation:XValidation:rule="!['shared-memory', 'dataset-name'].exists(f, f.startsWith(self.name))",message="name must not be shared-memory or dataset-name or the start of either: each serving pod loads its own copy of the dataset"
// +kubebuilder:validation:XValidation:rule="!['port', 'ip'].exists(f, f.startsWith(self.name))",message="name must not be port or ip or the start of either: the Service and the probes rely on their defaults"
// +kubebuilder:validation:XValidation:rule="!'base'.startsWith(self.name)",message="name must not be base or the start of it: the operator sets the dataset path"
// +kubebuilder:validation:XValidation:rule="!['trial', 'help', 'version'].exists(f, f.startsWith(self.name))",message="name must not be trial, help or version or the start of one: they stop osrm-routed before it serves"
type ServingExtraArg struct {
	// Name is the flag's long name without the leading dashes, for example
	// max-matching-size: lowercase letters, digits and dashes, starting with a
	// letter.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9-]*$`
	// +required
	Name string `json:"name"`

	// Value is the flag's value. Leave it unset for a flag that takes none.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Value string `json:"value,omitempty"`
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
	// Schedule is a five-field cron expression, or one of @monthly, @yearly,
	// @annually. A schedule fires at most once a month: the minute, hour and
	// day-of-month fields take a single number each, and the weekday field
	// takes only *. The month field takes the full cron syntax: *, numbers,
	// names, ranges, lists and steps. A day some months lack, such as 31,
	// fires only in the months that have it. Evaluated in TimeZone. A TZ= or
	// CRON_TZ= prefix is not accepted: the zone is a separate field.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^(?i)(@(yearly|annually|monthly)|([0-5]?[0-9]) ([01]?[0-9]|2[0-3]) (0?[1-9]|[12][0-9]|3[01]) ((\*|([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)(-([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))?)(/(0*[1-9][0-9]*))?)(,(\*|([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)(-([1-9]|1[0-2]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec))?)(/(0*[1-9][0-9]*))?)* \*)$`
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

// HistorySpec sets how many previously served datasets the deployment keeps.
// A kept dataset still has its snapshot, so going back to it is a rolling swap
// with no rebuild. Editing this group never rebuilds or swaps.
type HistorySpec struct {
	// Limit is how many previously served datasets to keep, the most recently
	// served first. Each kept dataset holds one snapshot of the compiled data,
	// so the storage cost grows with the limit. 0 deletes a dataset as soon as
	// a swap away from it completes. A dataset that never served, such as a
	// failed build or a swap that was given up on, is never kept. Defaults to
	// 1; at most 3.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3
	// +kubebuilder:default=1
	// +optional
	Limit *int32 `json:"limit,omitempty"`
}

// DefaultHistoryLimit is how many previously served datasets a deployment keeps
// when spec.history.limit is unset.
const DefaultHistoryLimit = 1

// LimitOrDefault is spec.history.limit, reading an unset field as
// DefaultHistoryLimit: a reader that skips API-server defaulting (a stale cache,
// a fake client) must keep the same datasets the defaulted field would.
func (h HistorySpec) LimitOrDefault() int {
	if h.Limit == nil {
		return DefaultHistoryLimit
	}
	return int(*h.Limit)
}

// SwapRetrySpec sets how a swap to a new dataset is tried again after it failed.
// A swap fails when the new pods do not become available in time; the pods are
// then pointed back at the dataset they already served. A retry applies the same
// built dataset again, with no rebuild. It starts only while every serving pod
// runs the old dataset and is available, never at zero replicas, so a failed
// retry costs no serving pod. Editing this group never rebuilds; raising the
// limit or shortening the interval can make a retry due at once.
type SwapRetrySpec struct {
	// Limit is how many times a failed swap is retried. 0 turns retries off:
	// the first failure is final. After the last retry fails, the swap is not
	// tried again while its dataset stays the target. Lowering it does not stop a
	// retry already rolling out; the new limit applies once that retry ends.
	// Defaults to 3; at most 10.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=3
	// +optional
	Limit *int32 `json:"limit,omitempty"`

	// Interval is the wait after each failed attempt before the next retry, such as
	// "6h" or "30m". A retry that comes due while no pod serves, or while the
	// pods are not all available, starts as soon as they are. Defaults to 6h; at
	// least 1m, at most 168h.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('168h')",message="spec.swapRetry.interval must be between 1m and 168h"
	// +kubebuilder:default="6h"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`
}

// DefaultSwapRetryLimit and DefaultSwapRetryInterval apply when spec.swapRetry's
// fields are unset.
const (
	DefaultSwapRetryLimit    = 3
	DefaultSwapRetryInterval = 6 * time.Hour
)

// LimitOrDefault is spec.swapRetry.limit, reading an unset field as its default for
// a reader that skips API-server defaulting (a stale cache, a fake client).
func (r SwapRetrySpec) LimitOrDefault() int32 {
	if r.Limit == nil {
		return DefaultSwapRetryLimit
	}
	return *r.Limit
}

// IntervalOrDefault is spec.swapRetry.interval, reading an unset field as its default.
func (r SwapRetrySpec) IntervalOrDefault() time.Duration {
	if r.Interval == nil {
		return DefaultSwapRetryInterval
	}
	return r.Interval.Duration
}

// WantsZeroReplicas reports whether spec.serving.replicas asks for no pod. An unset
// count reads as its default of 1.
func (s ServingSpec) WantsZeroReplicas() bool {
	return s.Replicas != nil && *s.Replicas == 0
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

	// Defaults to an empty object so the pod count inside it always has its
	// default value, which is what lets the scale subresource read a replica
	// count out of a resource that never mentions serving.

	// Serving defines how the dataset is served. Defaults to an empty object,
	// which serves one pod.
	// +kubebuilder:default={}
	// +optional
	Serving ServingSpec `json:"serving,omitempty"`

	// Defaults to an empty object so the limit inside it always has its default
	// value.

	// History keeps previously served datasets so a rollback needs no rebuild.
	// To roll back, set spec.dataset back to the values of an entry in
	// status.history. Defaults to keeping one.
	// +kubebuilder:default={}
	// +optional
	History HistorySpec `json:"history,omitempty"`

	// Defaults to an empty object so the fields inside it always have their
	// default values.

	// SwapRetry sets how a failed swap to a new dataset is retried. Defaults to
	// three retries, six hours apart.
	// +kubebuilder:default={}
	// +optional
	SwapRetry SwapRetrySpec `json:"swapRetry,omitempty"`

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

// PreviousDataset is a dataset the deployment served before and still keeps.
// Setting spec.dataset back to the values that built it swaps back to it with
// no rebuild.
type PreviousDataset struct {
	// Dataset is the name of the kept OSRMDataset.
	// +required
	Dataset string `json:"dataset"`

	// SourceDate is the kept dataset's sourceDate (YYMMDD).
	// +optional
	SourceDate string `json:"sourceDate,omitempty"`

	// BackendVersion is the engine version the kept dataset was compiled with.
	// +optional
	BackendVersion string `json:"backendVersion,omitempty"`

	// Algorithm is the routing algorithm the kept dataset was compiled for.
	// +optional
	Algorithm string `json:"algorithm,omitempty"`

	// ServedUntil is when a completed swap moved the serving pods off this
	// dataset.
	// +required
	ServedUntil metav1.Time `json:"servedUntil"`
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

// DatasetSwapStatus is what the controller remembers about swapping the serving
// pods from one dataset to another. It is absent while no swap has failed.
type DatasetSwapStatus struct {
	// FailedDataset names the dataset whose swap failed: its new pods did not
	// become available in time, and the pods were pointed back at the dataset
	// they already served. It is retried as spec.swapRetry says. Once the retries
	// are used up it is not tried again while it stays the target, whatever the
	// replica count. To move on, change spec.dataset so it names another dataset,
	// raise spec.swapRetry.limit, or delete that dataset so it is rebuilt.
	// +optional
	FailedDataset string `json:"failedDataset,omitempty"`

	// Attempts counts the failed attempts of FailedDataset: 1 after the first
	// failure, one more for each failed retry. 0 when a swap that failed under an
	// older operator version is recorded without a count; that swap is not retried.
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// LastFailureTime is when the last attempt of FailedDataset failed.
	// +optional
	LastFailureTime *metav1.Time `json:"lastFailureTime,omitempty"`

	// NextRetryTime is when the next retry is due: LastFailureTime plus
	// spec.swapRetry.interval. Empty when no retry is left or one is under way. A
	// retry that is due waits until every serving pod runs the old dataset and is
	// available.
	// +optional
	NextRetryTime *metav1.Time `json:"nextRetryTime,omitempty"`

	// RetryStartTime is when the retry under way started; empty when none is.
	// +optional
	RetryStartTime *metav1.Time `json:"retryStartTime,omitempty"`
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
	// - "Ready": True while the serving state matches the spec: pods serve
	//   traffic, or spec.serving.replicas is 0 and, as asked, no pod serves
	//   (reason "ScaledToZero"). Serving an older dataset while a newer one is
	//   being prepared still counts as Ready;
	//   dataset-currency lives on "DatasetUpToDate". One exception: it is False
	//   while an object the operator does not own already holds the name of one it
	//   generates, even if pods are serving, because until that is resolved the
	//   deployment is not configured the way it was asked to be.
	// - "DatasetUpToDate": True when the served dataset matches the spec's target
	//   dataset; False while the target is not yet served — during the initial
	//   build before anything is served as well as during a later dataset swap —
	//   with a reason naming the phase (e.g. "BuildingDataset", "RollingOut") or
	//   the blocking failure (e.g. "TargetDatasetFailed", "DatasetConflict").
	//   "SwapRetryPending" means a swap rollout failed, the serving pods were
	//   pointed back at the dataset they were already serving, and a retry is
	//   planned (status.datasetSwap.nextRetryTime). "SwapFailed" means the same,
	//   with no retry left: it persists, whatever the replica count, until the
	//   target moves to another dataset, spec.swapRetry.limit is raised (not for a
	//   swap recorded by an older operator version, with no attempts count), or
	//   the failed one is deleted to be rebuilt. status.datasetSwap.failedDataset names
	//   that dataset; a missing prerequisite may show its own reason meanwhile.
	//   While spec.serving.replicas is 0 it is True "UpToDate" as soon as the pod
	//   template is on the built target, whose pods start once the count rises;
	//   status.served keeps the last dataset pods ran.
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

	// DatasetSwap records a swap to a new dataset that failed, and its retries.
	// Absent when no swap has failed.
	// +optional
	DatasetSwap DatasetSwapStatus `json:"datasetSwap,omitzero"`

	// observedGeneration is the .metadata.generation the controller last reconciled.
	// It lets clients tell whether the current status reflects the latest spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Grouped for the same reason spec is: the fields are one concept, and flat
	// siblings invite them to be read or written apart.

	// Served describes the dataset actually on the wire.
	// +optional
	Served ServedStatus `json:"served,omitzero"`

	// ServiceName is the name of the Service exposing the deployment.
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// Replicas is how many serving pods exist, read from the serving
	// Deployment. With selector it forms the status half of the scale
	// subresource, which is how an autoscaler reads the current count.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// Selector is the label selector matching the serving pods, serialized as
	// a string. An autoscaler needs it to find the pods whose metrics it
	// scales on.
	// +optional
	Selector string `json:"selector,omitempty"`

	// Upgrade is the upstream tracking bookkeeping: the tracked date and the
	// check timestamps. Absent while pinned.
	// +optional
	Upgrade UpgradeStatus `json:"upgrade,omitzero"`

	// History lists the previously served datasets that are kept, the most
	// recently served first, at most spec.history.limit of them. Each one can be
	// rolled back to without a rebuild: set spec.dataset back to its values. The
	// build settings in spec.dataset.job are part of what identifies a dataset
	// too, so they must also be what they were when it was built; the kept
	// OSRMDataset named by an entry holds them in its spec.job.
	// +listType=atomic
	// +optional
	History []PreviousDataset `json:"history,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=osrmdeploy
// +kubebuilder:subresource:status
// The scale subresource is what lets an autoscaler — or `kubectl scale` — drive the
// pod count through this resource instead of reaching past it to the Deployment.
// +kubebuilder:subresource:scale:specpath=.spec.serving.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="DatasetUpToDate",type=string,JSONPath=`.status.conditions[?(@.type=="DatasetUpToDate")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// Replicas is the desired pod count, whether a person or the autoscaler last wrote
// it, so plain `kubectl get` answers "how many pods" without -o wide. The pods that
// actually exist are status.replicas, which the scale subresource reports.
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.serving.replicas`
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
// Previous is the date of the newest kept dataset, the one a rollback most often goes
// back to. Behind -o wide, beside the other bookkeeping columns.
// +kubebuilder:printcolumn:name="Previous",type=string,priority=1,JSONPath=`.status.history[0].sourceDate`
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
