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

package controller

import (
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// terminallyFailedDataset is an ownedDataset that Finished without becoming
// Ready, with the given failure reason and message on both conditions.
func terminallyFailedDataset(dep *osrmv1alpha1.OSRMDeployment,
	reason osrmv1alpha1.OSRMDatasetConditionReason, message string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(reason), Message: message,
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(reason), Message: message,
	})
	return ds
}

// The relayed OOM failure must name both field paths: the dataset's own
// spec.job.resources.limits.memory (relayed verbatim) and the deployment-side
// spec.dataset.job.resources.limits.memory — deployment users edit the latter.
func TestClassifyTargetDatasetOOMRelaysBothFieldPaths(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonCompileOOMKilled,
		"Compile job failed: the compile container was OOMKilled by its memory limit; "+
			"raise spec.job.resources.limits.memory")

	blocker := classifyTargetDataset(target)
	if blocker == nil {
		t.Fatal("expected a blocker for a terminally failed dataset")
	}
	if blocker.upToDateReason != osrmv1alpha1.DeployReasonTargetDatasetFailed {
		t.Errorf("upToDateReason = %q, want %q", blocker.upToDateReason, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	}
	if !strings.Contains(blocker.message, "spec.job.resources.limits.memory") ||
		!strings.Contains(blocker.message, "spec.dataset.job.resources.limits.memory") {
		t.Errorf("message %q should carry both the dataset-side and deployment-side field paths",
			blocker.message)
	}
}

// Non-OOM terminal failures keep the plain relay: the deployment-side resources
// path would be misleading advice for e.g. a missing source extract.
func TestClassifyTargetDatasetNonOOMOmitsResourcesPath(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonSourceNotFound, "No source extract found")

	blocker := classifyTargetDataset(target)
	if blocker == nil {
		t.Fatal("expected a blocker for a terminally failed dataset")
	}
	if strings.Contains(blocker.message, "spec.dataset.job.resources.limits.memory") {
		t.Errorf("message %q should not append the resources field path for a non-OOM failure",
			blocker.message)
	}
}
