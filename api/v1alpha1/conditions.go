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

// ConditionType names a condition an OSRM resource reports in status.conditions.
// Every condition type the operator can report is declared here, the way batchv1
// declares Job condition types: the list below is complete, a typed constant is the
// only way to name one, and every reader of a resource's status — its own controller
// and the packages that consume it — shares one definition.
type ConditionType string

const (
	// ConditionReady is the Ready condition type shared by the OSRM resources. Each
	// controller defines what ready means for its own kind: an OSRMDataset is built
	// and its VolumeSnapshot is durable; an OSRMDeployment is serving traffic.
	ConditionReady ConditionType = "Ready"

	// ConditionFinished is True once an OSRMDataset reaches a resting terminal state —
	// either success or a failure the controller will not retry on its own. Combined
	// with Ready it disambiguates the outcome: Finished+Ready = success,
	// Finished+!Ready = terminal failure, !Finished = still in progress. The
	// long-lived OSRMDeployment has no Finished condition.
	ConditionFinished ConditionType = "Finished"

	// ConditionDatasetUpToDate is the OSRMDeployment-only condition tracking dataset
	// currency: True when the served dataset matches the spec's computed target,
	// False while a swap is pending, in progress, or blocked. It exists so
	// target-side state never leaks into Ready while something is served — Ready
	// means "serving traffic".
	ConditionDatasetUpToDate ConditionType = "DatasetUpToDate"
)
