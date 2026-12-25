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

// The condition vocabulary — condition names and the reasons they carry — is part of
// each kind's API contract: users read it from status.conditions and the printer
// columns key on it. It is declared here, next to the types and one typed set per
// kind, the way batchv1 declares Job condition types: each list is the complete set
// for that kind, a typed constant is the only way to name one, and every reader of a
// resource's status — its own controller and the packages that consume it — shares
// one definition.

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

// OSRMDatasetConditionReason is the reason an OSRMDataset condition carries.
type OSRMDatasetConditionReason string

const (
	ReasonStorageClassNotFound     OSRMDatasetConditionReason = "StorageClassNotFound"
	ReasonSnapshotAPIMissing       OSRMDatasetConditionReason = "SnapshotAPIMissing"
	ReasonBuildVolumeSyncFailed    OSRMDatasetConditionReason = "BuildVolumeSyncFailed"
	ReasonBuildVolumeConflict      OSRMDatasetConditionReason = "BuildVolumeConflict"
	ReasonBuildVolumeInvalid       OSRMDatasetConditionReason = "BuildVolumeInvalid"
	ReasonCompiling                OSRMDatasetConditionReason = "Compiling"
	ReasonCompileJobSyncFailed     OSRMDatasetConditionReason = "CompileJobSyncFailed"
	ReasonCompileJobConflict       OSRMDatasetConditionReason = "CompileJobConflict"
	ReasonCompileJobFailed         OSRMDatasetConditionReason = "CompileJobFailed"
	ReasonCompileOOMKilled         OSRMDatasetConditionReason = "CompileOOMKilled"
	ReasonCreatingSnapshot         OSRMDatasetConditionReason = "CreatingSnapshot"
	ReasonSnapshotClassNotFound    OSRMDatasetConditionReason = "SnapshotClassNotFound"
	ReasonSnapshotConflict         OSRMDatasetConditionReason = "SnapshotConflict"
	ReasonSnapshotSyncFailed       OSRMDatasetConditionReason = "SnapshotSyncFailed"
	ReasonSnapshotFailed           OSRMDatasetConditionReason = "SnapshotFailed"
	ReasonBuildVolumeCleanupFailed OSRMDatasetConditionReason = "BuildVolumeCleanupFailed"
	ReasonSourceNotFound           OSRMDatasetConditionReason = "SourceNotFound"
	ReasonSucceeded                OSRMDatasetConditionReason = "Succeeded"
)

// TerminalFailureReasons returns the OSRMDataset failure reasons the controller does
// not retry. A dataset that reports one is Finished; recovering means deleting and
// recreating it. Each call returns a new slice, so a caller cannot change the list.
func TerminalFailureReasons() []OSRMDatasetConditionReason {
	return []OSRMDatasetConditionReason{
		ReasonSourceNotFound,
		ReasonCompileJobFailed,
		ReasonCompileOOMKilled,
		ReasonSnapshotFailed,
	}
}

// OSRMDeploymentConditionName names a condition an OSRMDeployment reports. There is
// no Finished condition: the OSRMDeployment is long-lived and keeps reconciling for
// as long as it exists.
type OSRMDeploymentConditionName string

const (
	// DeployConditionReady is True while the serving state matches the spec: pods
	// serve traffic, or spec.serving.replicas is 0 and no pod serves by request
	// (reason ScaledToZero). Serving an older dataset while a newer one is being
	// prepared still counts as Ready; dataset currency lives on
	// DeployConditionDatasetUpToDate. An ownership
	// conflict over a generated resource is the one thing that forces it False
	// while pods are still serving: the deployment is not configured as asked, and
	// nothing but a person resolving the clash can change that, so it leads the
	// verdict over the rollout's own state.
	DeployConditionReady OSRMDeploymentConditionName = "Ready"

	// DeployConditionDatasetUpToDate is True when the served dataset matches the
	// spec's computed target, False while a swap is pending, in progress, or blocked.
	// It exists so target-side state never leaks into Ready while something is
	// served.
	DeployConditionDatasetUpToDate OSRMDeploymentConditionName = "DatasetUpToDate"

	// DeployConditionUpstreamTracking reports the health of the scheduled upstream
	// check. It exists only while spec.upgrade is set: True while tracking, False
	// while pinned, after a failed check, or with a schedule that has no next slot.
	DeployConditionUpstreamTracking OSRMDeploymentConditionName = "UpstreamTracking"
)

// OSRMDeploymentConditionReason is the reason an OSRMDeployment condition carries.
type OSRMDeploymentConditionReason string

const (
	DeployReasonDatasetNotReady           OSRMDeploymentConditionReason = "DatasetNotReady"
	DeployReasonDatasetFailed             OSRMDeploymentConditionReason = "DatasetFailed"
	DeployReasonDatasetConflict           OSRMDeploymentConditionReason = "DatasetConflict"
	DeployReasonStorageClassNotFound      OSRMDeploymentConditionReason = "StorageClassNotFound"
	DeployReasonStorageClassMisconfigured OSRMDeploymentConditionReason = "StorageClassMisconfigured"
	DeployReasonDeploymentConflict        OSRMDeploymentConditionReason = "DeploymentConflict"
	DeployReasonServiceConflict           OSRMDeploymentConditionReason = "ServiceConflict"
	DeployReasonAutoscalerConflict        OSRMDeploymentConditionReason = "AutoscalerConflict"
	DeployReasonDisruptionBudgetConflict  OSRMDeploymentConditionReason = "DisruptionBudgetConflict"
	DeployReasonDeploying                 OSRMDeploymentConditionReason = "Deploying"
	DeployReasonReady                     OSRMDeploymentConditionReason = "Ready"

	// DeployReasonUnavailable marks the mid-life not-Ready serving state: a
	// previously-serving Deployment with zero available replicas. It is the only
	// availability-driven Ready=False once something has been served — partial
	// shortfalls are relayed in the Ready=True message instead.
	DeployReasonUnavailable OSRMDeploymentConditionReason = "Unavailable"

	// DatasetUpToDate reasons naming the swap phase (BuildingDataset, RollingOut,
	// UpToDate) or the swap-blocking failure (TargetDatasetFailed; the shared
	// DatasetConflict and StorageClass* reasons above cover the rest).
	DeployReasonUpToDate            OSRMDeploymentConditionReason = "UpToDate"
	DeployReasonBuildingDataset     OSRMDeploymentConditionReason = "BuildingDataset"
	DeployReasonRollingOut          OSRMDeploymentConditionReason = "RollingOut"
	DeployReasonTargetDatasetFailed OSRMDeploymentConditionReason = "TargetDatasetFailed"

	// DeployReasonSwapFailed marks a swap rollout the Deployment controller gave up
	// on, with no retry left (spec.swapRetry): the serving pods were pointed back at
	// the dataset they were already serving. The failed swap it reports outlives the
	// condition: while status.datasetSwap.failedDataset names the current target, the
	// swap is not attempted again. Alert on this reason.
	DeployReasonSwapFailed OSRMDeploymentConditionReason = "SwapFailed"

	// DeployReasonSwapRetryPending is SwapFailed with a retry still planned:
	// status.datasetSwap.nextRetryTime says when.
	DeployReasonSwapRetryPending OSRMDeploymentConditionReason = "SwapRetryPending"

	// DeployReasonScaledToZero is the Ready reason once spec.serving.replicas is 0
	// and the serving Deployment is applied at 0: True, since no pod serves, as
	// asked. Pods may still be stopping.
	DeployReasonScaledToZero OSRMDeploymentConditionReason = "ScaledToZero"

	// UpstreamTracking reasons. UpstreamCheckFailed is also the Ready reason of a
	// deployment that has nothing served and could not resolve a date to build.
	DeployReasonTracking            OSRMDeploymentConditionReason = "Tracking"
	DeployReasonPinned              OSRMDeploymentConditionReason = "Pinned"
	DeployReasonUpstreamCheckFailed OSRMDeploymentConditionReason = "UpstreamCheckFailed"
	DeployReasonInvalidSchedule     OSRMDeploymentConditionReason = "InvalidSchedule"
)
