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

// The values of spec.dataset.algorithm (OSRMDeployment), spec.algorithm
// (OSRMDataset) and status.served.algorithm. They are the exact strings
// osrm-routed's --algorithm flag accepts, so the serving command passes them
// through verbatim.
const (
	AlgorithmCH  = "ch"
	AlgorithmMLD = "mld"
)

// The values of spec.serving.loadMode.
const (
	LoadModeHeap = "heap"
	LoadModeMmap = "mmap"
)

// The values of spec.serving.dataCheck.mode.
const (
	DataCheckModeAuto   = "auto"
	DataCheckModeCustom = "custom"
	DataCheckModeOff    = "off"
)

// AlgorithmOrDefault is the algorithm the dataset was compiled for, reading an
// empty field as "ch": an OSRMDataset created before the field existed was
// contracted for CH, and a reader that skips API-server defaulting (a stale
// cache, a fake client) must never produce a flagless serving command.
func (s *OSRMDatasetSpec) AlgorithmOrDefault() string {
	if s.Algorithm == "" {
		return AlgorithmCH
	}
	return s.Algorithm
}
