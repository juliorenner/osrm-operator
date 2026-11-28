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
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	buildSucceeded = "succeeded"
	buildFailed    = "failed"
)

// buildKey is the series a dataset's build is counted under. The dataset name is left out:
// every build has a new one, so it would add series without bound.
type buildKey struct{ namespace, region, profile string }

// ObserveDataset records one reconcile pass of an OSRMDataset. before is the object as read
// at the top of the pass; after is the object once its status patch succeeded.
func (o *Observer) ObserveDataset(before, after *osrmv1alpha1.OSRMDataset) {
	key := buildKey{namespace: after.Namespace, region: after.Spec.Region, profile: after.Spec.Profile}

	o.initDatasetCounters(key)
	if !buildFinishedThisPass(before, after) {
		return
	}
	o.countBuild(key, after)
}

// initDatasetCounters makes every counter series exist at 0: a series that first appears at 1
// is invisible to increase(), so the first failed build after a restart would never alert.
func (o *Observer) initDatasetCounters(key buildKey) {
	o.datasetBuilds.WithLabelValues(key.namespace, key.region, key.profile, string(osrmv1alpha1.ReasonSucceeded)).Add(0)
	for _, reason := range osrmv1alpha1.TerminalFailureReasons() {
		o.datasetBuilds.WithLabelValues(key.namespace, key.region, key.profile, string(reason)).Add(0)
	}
}

// countBuild reads the Finished condition, whose reason the dataset controller always
// writes equal to the Ready reason.
func (o *Observer) countBuild(key buildKey, ds *osrmv1alpha1.OSRMDataset) {
	finished := meta.FindStatusCondition(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished))
	result := buildFailed
	if finished.Reason == string(osrmv1alpha1.ReasonSucceeded) {
		result = buildSucceeded
	}
	o.datasetBuilds.WithLabelValues(key.namespace, key.region, key.profile, finished.Reason).Inc()
	o.datasetBuildDuration.WithLabelValues(key.namespace, key.region, key.profile, result).
		Observe(buildSeconds(ds.CreationTimestamp, finished.LastTransitionTime))
}

func buildFinishedThisPass(before, after *osrmv1alpha1.OSRMDataset) bool {
	return !isFinished(before) && isFinished(after)
}

func isFinished(ds *osrmv1alpha1.OSRMDataset) bool {
	return meta.IsStatusConditionTrue(ds.Status.Conditions, string(osrmv1alpha1.ConditionFinished))
}

// buildSeconds is the time from creation to the Finished transition, so it includes the
// wait for a node and the snapshot, not only the compile Job. The two times come from
// different clocks, the API server's and the manager's, so a skew is clamped at 0.
func buildSeconds(created, finished metav1.Time) float64 {
	return max(finished.Sub(created.Time), time.Duration(0)).Seconds()
}
