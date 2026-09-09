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

// Condition names are declared next to the API, one type per kind, the way batchv1
// declares Job condition types: each list below is the complete set of conditions
// that kind reports, a typed constant is the only way to name one, and every reader
// of a resource's status — its own controller and the packages that consume it —
// shares one definition.

// OSRMDatasetConditionName names a condition an OSRMDataset reports.
type OSRMDatasetConditionName string

const (
	// ConditionReady is True once the dataset is built and its VolumeSnapshot is
	// durable.
	ConditionReady OSRMDatasetConditionName = "Ready"

	// ConditionFinished is True once the dataset reaches a resting terminal state —
	// either success or a failure the controller will not retry on its own. Combined
	// with Ready it disambiguates the outcome: Finished+Ready = success,
	// Finished+!Ready = terminal failure, !Finished = still in progress.
	ConditionFinished OSRMDatasetConditionName = "Finished"
)

// OSRMDeploymentConditionName names a condition an OSRMDeployment reports. There is
// no Finished condition: the OSRMDeployment is long-lived and keeps reconciling for
// as long as it exists.
type OSRMDeploymentConditionName string

const (
	// DeployConditionReady is True while the deployment is serving traffic. Serving
	// an older dataset while a newer one is being prepared still counts as Ready;
	// dataset currency lives on DeployConditionDatasetUpToDate.
	DeployConditionReady OSRMDeploymentConditionName = "Ready"

	// DeployConditionDatasetUpToDate is True when the served dataset matches the
	// spec's computed target, False while a swap is pending, in progress, or blocked.
	// It exists so target-side state never leaks into Ready while something is
	// served — Ready means "serving traffic".
	DeployConditionDatasetUpToDate OSRMDeploymentConditionName = "DatasetUpToDate"
)
