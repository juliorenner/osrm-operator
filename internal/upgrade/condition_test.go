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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

func TestCondition(t *testing.T) {
	for _, tc := range []struct {
		name       string
		out        UpgradeOutcome
		wantStatus metav1.ConditionStatus
		wantReason osrmv1alpha1.OSRMDeploymentConditionReason
		wantIn     string
	}{
		{"pinned", UpgradeOutcome{Phase: UpgradePinned}, metav1.ConditionFalse, osrmv1alpha1.DeployReasonPinned, "inert"},
		{"invalid schedule", UpgradeOutcome{Phase: UpgradeInvalidSchedule, FailureDetail: "no slot"}, metav1.ConditionFalse, osrmv1alpha1.DeployReasonInvalidSchedule, "no slot"},
		{"check failed", UpgradeOutcome{Phase: UpgradeCheckFailed, FailureDetail: "timeout"}, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed, "timeout"},
		{"unresolved", UpgradeOutcome{Phase: UpgradeUnresolved, FailureDetail: "refused"}, metav1.ConditionFalse, osrmv1alpha1.DeployReasonUpstreamCheckFailed, "refused"},
		{"tracking", UpgradeOutcome{Phase: UpgradeTracking, Upgrade: osrmv1alpha1.UpgradeStatus{SourceDate: newerDate, NextCheckTime: metaTime(nextSlot)}}, metav1.ConditionTrue, osrmv1alpha1.DeployReasonTracking, "next check at 2026-09-13T03:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, message := Condition(trackingDeployment(), tc.out)
			if status != tc.wantStatus || reason != tc.wantReason || !strings.Contains(message, tc.wantIn) {
				t.Errorf("Condition = %s/%s %q, want %s/%s containing %q", status, reason, message, tc.wantStatus, tc.wantReason, tc.wantIn)
			}
		})
	}
}

func TestFailureMessageKeepsThePersistedOne(t *testing.T) {
	dep := withUpToDateReason(trackingDeployment(), osrmv1alpha1.DeployReasonUpToDate)
	dep.Status.Conditions = append(dep.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.DeployConditionUpstreamTracking), Status: metav1.ConditionFalse,
		Reason: string(osrmv1alpha1.DeployReasonUpstreamCheckFailed), Message: "Upstream check failed: first error",
	})
	if got := FailureMessage(dep, UpgradeOutcome{Phase: UpgradeCheckFailed}); got != "Upstream check failed: first error" {
		t.Errorf("FailureMessage on a waiting pass = %q, want the persisted message", got)
	}
}
