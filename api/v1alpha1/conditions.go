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

// OSRMDataset condition types. They live next to the API, the way batchv1 declares
// Job condition types, so every reader of a dataset's status — the dataset's own
// controller and the packages that consume a built dataset — shares one definition.
const (
	// ConditionReady is True once the dataset is built and its VolumeSnapshot is
	// durable.
	ConditionReady = "Ready"

	// ConditionFinished is True once the dataset reaches a resting terminal state —
	// either success or a failure the controller will not retry on its own. Combined
	// with Ready it disambiguates the outcome: Finished+Ready = success,
	// Finished+!Ready = terminal failure, !Finished = still in progress.
	ConditionFinished = "Finished"
)
