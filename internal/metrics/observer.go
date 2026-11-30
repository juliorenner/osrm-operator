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

// Package metrics exposes the operator's domain metrics. Every value is derived from the
// status a reconcile pass started with and the status it wrote, never from the code path
// the pass took, so a pass that changes nothing counts nothing.
package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
)

const (
	labelNamespace = "namespace"
	labelName      = "name"
	labelRegion    = "region"
	labelProfile   = "profile"
	labelResult    = "result"
	labelType      = "type"
	labelStatus    = "status"
	labelReason    = "reason"
)

// buildDurationBuckets, in seconds, run from one minute to the compile Job's 24-hour
// deadline; a build that also spent time on its snapshot can pass it and land in +Inf.
var buildDurationBuckets = []float64{60, 300, 900, 1800, 3600, 7200, 14400, 28800, 43200, 64800, 86400}

// Observer records the metrics of the operator's custom resources.
type Observer struct {
	deploymentCondition             *prometheus.GaugeVec
	deploymentSwaps                 *prometheus.CounterVec
	deploymentUpstreamChecks        *prometheus.CounterVec
	deploymentServedSourceTimestamp *prometheus.GaugeVec
	datasetBuilds                   *prometheus.CounterVec
	datasetBuildDuration            *prometheus.HistogramVec

	// lastConditionSeriesMutex guards lastConditionSeries: the deployment controller
	// runs several workers, and each observes from its own goroutine.
	lastConditionSeriesMutex sync.Mutex
	lastConditionSeries      map[types.NamespacedName][]conditionSeries
}

// New registers the collectors on reg and panics on a duplicate registration.
func New(reg prometheus.Registerer) *Observer {
	o := &Observer{
		lastConditionSeries: map[types.NamespacedName][]conditionSeries{},
		deploymentCondition: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "osrm_deployment_condition",
			Help: "1 for the current status and reason of each OSRMDeployment condition.",
		}, []string{labelNamespace, labelName, labelType, labelStatus, labelReason}),
		deploymentSwaps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "osrm_deployment_swaps_total",
			Help: "Dataset swaps that ended, by result.",
		}, []string{labelNamespace, labelName, labelResult}),
		deploymentUpstreamChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "osrm_deployment_upstream_checks_total",
			Help: "Upstream checks that ran, by result.",
		}, []string{labelNamespace, labelName, labelResult}),
		deploymentServedSourceTimestamp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "osrm_deployment_served_source_timestamp_seconds",
			Help: "Source date of the served dataset, as a Unix time at 00:00 UTC.",
		}, []string{labelNamespace, labelName}),
		datasetBuilds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "osrm_dataset_builds_total",
			Help: "Dataset builds that finished, by final Ready reason.",
		}, []string{labelNamespace, labelRegion, labelProfile, labelReason}),
		datasetBuildDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "osrm_dataset_build_duration_seconds",
			Help:    "Time from dataset creation to the end of its build, by result.",
			Buckets: buildDurationBuckets,
		}, []string{labelNamespace, labelRegion, labelProfile, labelResult}),
	}
	reg.MustRegister(
		o.deploymentCondition,
		o.deploymentSwaps,
		o.deploymentUpstreamChecks,
		o.deploymentServedSourceTimestamp,
		o.datasetBuilds,
		o.datasetBuildDuration,
	)
	return o
}
