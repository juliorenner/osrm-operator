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

package metrics

import (
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	swapCompleted          = "completed"
	swapReverted           = "reverted"
	upstreamCheckSucceeded = "succeeded"
	upstreamCheckFailed    = "failed"
)

// conditionSeries is the label values one condition sets on the condition gauge.
type conditionSeries struct{ conditionType, status, reason string }

// ObserveDeployment records one reconcile pass of an OSRMDeployment. before is the object
// as read at the top of the pass; after is the object once its status patch succeeded.
func (o *Observer) ObserveDeployment(before, after *osrmv1alpha1.OSRMDeployment) {
	key := types.NamespacedName{Namespace: after.Namespace, Name: after.Name}

	o.initDeploymentCounters(key)
	o.initDatasetCounters(targetBuildKey(after))
	o.setDeploymentConditions(key, after.Status.Conditions)
	o.setServedSourceTimestamp(key, after.Status.Served.SourceDate)
	o.countSwaps(key, before, after)
	o.countUpstreamCheck(key, before.Status.Upgrade, after.Status.Upgrade)
}

// targetBuildKey is the build series of the deployment's datasets, which copy its region and
// profile. Deployments are reconciled at manager start, so these exist at 0 before a fast failure.
func targetBuildKey(dep *osrmv1alpha1.OSRMDeployment) buildKey {
	return buildKey{namespace: dep.Namespace, region: dep.Spec.Dataset.Region, profile: dep.Spec.Dataset.Profile}
}

// ForgetDeployment removes every series of a deleted OSRMDeployment. The build counters
// stay: they count the builds of a region and profile, which other objects may share.
func (o *Observer) ForgetDeployment(key types.NamespacedName) {
	o.lastConditionSeriesMutex.Lock()
	defer o.lastConditionSeriesMutex.Unlock()
	delete(o.lastConditionSeries, key)

	labels := deploymentLabels(key)
	o.deploymentCondition.DeletePartialMatch(labels)
	o.deploymentSwaps.DeletePartialMatch(labels)
	o.deploymentUpstreamChecks.DeletePartialMatch(labels)
	o.deploymentServedSourceTimestamp.DeletePartialMatch(labels)
}

// initDeploymentCounters makes every counter series exist at 0: a series that first
// appears at 1 is invisible to increase(), so the first revert after a restart would
// never alert.
func (o *Observer) initDeploymentCounters(key types.NamespacedName) {
	for _, result := range []string{swapCompleted, swapReverted} {
		o.deploymentSwaps.WithLabelValues(key.Namespace, key.Name, result).Add(0)
	}
	for _, result := range []string{upstreamCheckSucceeded, upstreamCheckFailed} {
		o.deploymentUpstreamChecks.WithLabelValues(key.Namespace, key.Name, result).Add(0)
	}
}

// setDeploymentConditions sets the current condition series before it deletes the stale
// ones, so a scrape in between never misses a condition that did not change.
func (o *Observer) setDeploymentConditions(key types.NamespacedName, conditions []metav1.Condition) {
	o.lastConditionSeriesMutex.Lock()
	defer o.lastConditionSeriesMutex.Unlock()

	current := conditionSeriesOf(conditions)
	for _, series := range current {
		o.deploymentCondition.WithLabelValues(key.Namespace, key.Name, series.conditionType, series.status, series.reason).Set(1)
	}
	for _, series := range o.lastConditionSeries[key] {
		if !slices.Contains(current, series) {
			o.deploymentCondition.DeleteLabelValues(key.Namespace, key.Name, series.conditionType, series.status, series.reason)
		}
	}
	o.lastConditionSeries[key] = current
}

func conditionSeriesOf(conditions []metav1.Condition) []conditionSeries {
	series := make([]conditionSeries, 0, len(conditions))
	for _, condition := range conditions {
		series = append(series, conditionSeries{condition.Type, string(condition.Status), condition.Reason})
	}
	return series
}

func (o *Observer) setServedSourceTimestamp(key types.NamespacedName, sourceDate string) {
	served, err := time.Parse(osrmv1alpha1.SourceDateLayout, sourceDate)
	if err != nil {
		o.deploymentServedSourceTimestamp.DeleteLabelValues(key.Namespace, key.Name)
		return
	}
	o.deploymentServedSourceTimestamp.WithLabelValues(key.Namespace, key.Name).Set(float64(served.Unix()))
}

func (o *Observer) countSwaps(key types.NamespacedName, before, after *osrmv1alpha1.OSRMDeployment) {
	if servedDatasetReplaced(before, after) {
		o.deploymentSwaps.WithLabelValues(key.Namespace, key.Name, swapCompleted).Inc()
	}
	if swapFailedThisPass(before, after) {
		o.deploymentSwaps.WithLabelValues(key.Namespace, key.Name, swapReverted).Inc()
	}
}

func (o *Observer) countUpstreamCheck(key types.NamespacedName, before, after osrmv1alpha1.UpgradeStatus) {
	if !timeMovedForward(before.LastCheckTime, after.LastCheckTime) {
		return
	}
	result := upstreamCheckFailed
	if timeMovedForward(before.LastSuccessfulCheckTime, after.LastSuccessfulCheckTime) {
		result = upstreamCheckSucceeded
	}
	o.deploymentUpstreamChecks.WithLabelValues(key.Namespace, key.Name, result).Inc()
}

// servedDatasetReplaced is true when one served dataset gave way to another. The first
// dataset a deployment serves replaces nothing, so it is not a swap.
func servedDatasetReplaced(before, after *osrmv1alpha1.OSRMDeployment) bool {
	previous, current := before.Status.Served.Dataset, after.Status.Served.Dataset
	return previous != "" && current != "" && previous != current
}

// swapFailedThisPass is true when this pass gave a swap up: status names a failed dataset
// it did not name before. A failed swap that outlives a missing prerequisite keeps its name,
// and an upgraded operator naming the dataset of a SwapFailed it found already recorded
// reverted nothing, so neither counts.
func swapFailedThisPass(before, after *osrmv1alpha1.OSRMDeployment) bool {
	failed := after.Status.DatasetSwap.FailedDataset
	return failed != "" && failed != before.Status.DatasetSwap.FailedDataset &&
		datasetUpToDateReason(before) != osrmv1alpha1.DeployReasonSwapFailed
}

func datasetUpToDateReason(dep *osrmv1alpha1.OSRMDeployment) osrmv1alpha1.OSRMDeploymentConditionReason {
	condition := meta.FindStatusCondition(dep.Status.Conditions, string(osrmv1alpha1.DeployConditionDatasetUpToDate))
	if condition == nil {
		return ""
	}
	return osrmv1alpha1.OSRMDeploymentConditionReason(condition.Reason)
}

// timeMovedForward is true when after is set and later than before, or before was unset.
// A cleared time, as pinning a tracked deployment writes, is not a check.
func timeMovedForward(before, after *metav1.Time) bool {
	if after == nil {
		return false
	}
	return before == nil || after.After(before.Time)
}

func deploymentLabels(key types.NamespacedName) prometheus.Labels {
	return prometheus.Labels{labelNamespace: key.Namespace, labelName: key.Name}
}
