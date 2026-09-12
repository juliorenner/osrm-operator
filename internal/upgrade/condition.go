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

package upgrade

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// Condition maps the outcome to the UpstreamTracking condition. The controller
// writes it; this package decides what it says, because the condition is only
// about this package's concern. A pass that ran no check carries no new detail,
// so the failure message it keeps is the persisted one.
func Condition(dep *osrmv1alpha1.OSRMDeployment, out UpgradeOutcome) (metav1.ConditionStatus,
	osrmv1alpha1.OSRMDeploymentConditionReason, string) {
	switch out.Phase {
	case UpgradePinned:
		return metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned,
			"spec.dataset.sourceDate is set; the schedule is inert until it is removed"
	case UpgradeInvalidSchedule:
		return metav1.ConditionFalse, osrmv1alpha1.DeployReasonInvalidSchedule, out.FailureDetail
	case UpgradeCheckFailed, UpgradeUnresolved:
		return metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed, FailureMessage(dep, out)
	}
	return metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking, trackingMessage(out.Upgrade)
}

// FailureMessage names the failed check: this pass's detail, or the message a
// previous pass persisted on UpstreamTracking or on Ready.
func FailureMessage(dep *osrmv1alpha1.OSRMDeployment, out UpgradeOutcome) string {
	if out.FailureDetail != "" {
		return fmt.Sprintf("Upstream check failed: %s", out.FailureDetail)
	}
	for _, name := range []osrmv1alpha1.OSRMDeploymentConditionName{
		osrmv1alpha1.DeployConditionUpstreamTracking, osrmv1alpha1.DeployConditionReady} {
		cond := meta.FindStatusCondition(dep.Status.Conditions, string(name))
		if cond != nil && cond.Reason == string(osrmv1alpha1.DeployReasonUpstreamCheckFailed) {
			return cond.Message
		}
	}
	return "Upstream check failed"
}

// PersistedTracking is the UpstreamTracking condition the previous pass wrote, or nil.
func PersistedTracking(dep *osrmv1alpha1.OSRMDeployment) *metav1.Condition {
	return meta.FindStatusCondition(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionUpstreamTracking))
}

func trackingMessage(tracked osrmv1alpha1.UpgradeStatus) string {
	if tracked.NextCheckTime == nil {
		return fmt.Sprintf("Tracking upstream; latest known date %s", tracked.SourceDate)
	}
	return fmt.Sprintf("Tracking upstream; latest known date %s; next check at %s",
		tracked.SourceDate, tracked.NextCheckTime.UTC().Format(time.RFC3339))
}
