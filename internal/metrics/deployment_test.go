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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	testNamespace = "routing"
	testName      = "berlin-car"

	readySeries      = "Ready/True/Ready"
	upToDateSeries   = "DatasetUpToDate/True/UpToDate"
	swapFailedSeries = "DatasetUpToDate/False/SwapFailed"

	retryPendingSeries = "DatasetUpToDate/False/SwapRetryPending"
)

var (
	checkTime1 = metav1.NewTime(time.Date(2026, 9, 12, 3, 0, 0, 0, time.UTC))
	checkTime2 = metav1.NewTime(time.Date(2026, 9, 13, 3, 0, 0, 0, time.UTC))

	// Two failed tries of a swap, six hours apart.
	failureTime1 = metav1.NewTime(time.Date(2026, 9, 12, 4, 0, 0, 0, time.UTC))
	failureTime2 = metav1.NewTime(time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC))

	sep10Unix = float64(time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC).Unix())
	sep12Unix = float64(time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC).Unix())
)

type deploymentPass struct{ before, after *osrmv1alpha1.OSRMDeployment }

type counterValues struct{ completed, reverted, succeeded, failed float64 }

func TestObserveDeployment(t *testing.T) {
	readyServingA := deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonUpToDate))
	rollingOut := deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonRollingOut))
	swapFailed := withFailedSwap(deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonSwapFailed)), "ds-b", 1, &failureTime1)
	swapFailedAgain := withFailedSwap(deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonSwapFailed)), "ds-b", 1, &failureTime2)
	swapFailedOnC := withFailedSwap(deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonSwapFailed)), "ds-c", 1, &failureTime2)
	failedSwapBehindMissingStorageClass := withFailedSwap(deployment("ds-a", "260910", readyCondition(),
		upToDate(osrmv1alpha1.DeployReasonStorageClassNotFound)), "ds-b", 1, &failureTime1)
	retryPending := withFailedSwap(deployment("ds-a", "260910", readyCondition(),
		upToDate(osrmv1alpha1.DeployReasonSwapRetryPending)), "ds-b", 1, &failureTime1)
	retrying := withRetryStart(withFailedSwap(deployment("ds-a", "260910", readyCondition(),
		upToDate(osrmv1alpha1.DeployReasonRollingOut)), "ds-b", 1, &failureTime1), &failureTime2)
	retryFailed := withFailedSwap(deployment("ds-a", "260910", readyCondition(),
		upToDate(osrmv1alpha1.DeployReasonSwapRetryPending)), "ds-b", 2, &failureTime2)
	retryPendingAtZero := withFailedSwap(deployment("ds-a", "260910", scaledToZeroCondition(),
		upToDate(osrmv1alpha1.DeployReasonSwapRetryPending)), "ds-b", 1, &failureTime1)
	swapFailedNamedAfterAnUpgrade := withFailedSwap(deployment("ds-a", "260910", readyCondition(),
		upToDate(osrmv1alpha1.DeployReasonSwapFailed)), "ds-b", 0, nil)
	swapFailedFromAnOlderOperator := deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonSwapFailed))
	conflict := metav1.Condition{Type: string(osrmv1alpha1.DeployConditionReady), Status: metav1.ConditionFalse, Reason: string(osrmv1alpha1.DeployReasonAutoscalerConflict)}
	tracking := metav1.Condition{Type: string(osrmv1alpha1.DeployConditionUpstreamTracking), Status: metav1.ConditionTrue, Reason: string(osrmv1alpha1.DeployReasonTracking)}

	for _, tc := range []struct {
		name           string
		passes         []deploymentPass
		wantCounters   counterValues
		wantConditions []string
		wantTimestamp  *float64
	}{
		{
			name:           "first dataset served",
			passes:         []deploymentPass{{deployment("", ""), readyServingA}},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "swap completes",
			passes:         []deploymentPass{{readyServingA, deployment("ds-b", "260912", readyCondition(), upToDate(osrmv1alpha1.DeployReasonUpToDate))}},
			wantCounters:   counterValues{completed: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep12Unix,
		},
		{
			name:           "swap reverted",
			passes:         []deploymentPass{{rollingOut, swapFailed}},
			wantCounters:   counterValues{reverted: 1},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "later pass on a failed swap",
			passes:         []deploymentPass{{swapFailed, swapFailed}},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name: "swap reverted while a conflict stands",
			passes: []deploymentPass{{
				deployment("ds-a", "260910", conflict, upToDate(osrmv1alpha1.DeployReasonRollingOut)),
				withFailedSwap(deployment("ds-a", "260910", conflict, upToDate(osrmv1alpha1.DeployReasonSwapFailed)), "ds-b", 1, &failureTime1),
			}},
			wantCounters:   counterValues{reverted: 1},
			wantConditions: []string{swapFailedSeries, "Ready/False/AutoscalerConflict"},
			wantTimestamp:  &sep10Unix,
		},
		{
			name: "condition changes reason",
			passes: []deploymentPass{
				{deployment("", ""), deployment("ds-a", "260910", deployingCondition())},
				{deployment("ds-a", "260910", deployingCondition()), deployment("ds-a", "260910", readyCondition())},
			},
			wantConditions: []string{readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "schedule removed",
			passes:         []deploymentPass{{deployment("ds-a", "260910", readyCondition(), tracking), deployment("ds-a", "260910", readyCondition())}},
			wantConditions: []string{readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "upstream check succeeds",
			passes:         []deploymentPass{{withChecks(readyServingA, &checkTime1, &checkTime1), withChecks(readyServingA, &checkTime2, &checkTime2)}},
			wantCounters:   counterValues{succeeded: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "upstream check fails",
			passes:         []deploymentPass{{withChecks(readyServingA, &checkTime1, &checkTime1), withChecks(readyServingA, &checkTime2, &checkTime1)}},
			wantCounters:   counterValues{failed: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name: "no status change",
			passes: []deploymentPass{
				{withChecks(readyServingA, &checkTime1, &checkTime1), withChecks(readyServingA, &checkTime1, &checkTime1)},
				{withChecks(readyServingA, &checkTime1, &checkTime1), withChecks(readyServingA, &checkTime1, &checkTime1)},
			},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "first pass after a restart",
			passes:         []deploymentPass{{readyServingA, readyServingA}},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "tracked deployment is pinned",
			passes:         []deploymentPass{{withChecks(readyServingA, &checkTime1, &checkTime1), readyServingA}},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "first upstream check",
			passes:         []deploymentPass{{readyServingA, withChecks(readyServingA, &checkTime1, &checkTime1)}},
			wantCounters:   counterValues{succeeded: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "first upstream check fails",
			passes:         []deploymentPass{{readyServingA, withChecks(readyServingA, &checkTime1, nil)}},
			wantCounters:   counterValues{failed: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "served dataset cleared",
			passes:         []deploymentPass{{readyServingA, deployment("", "", readyCondition())}},
			wantConditions: []string{readySeries},
		},
		{
			name:           "empty source date",
			passes:         []deploymentPass{{readyServingA, readyServingA}, {readyServingA, deployment("ds-a", "", readyCondition())}},
			wantConditions: []string{readySeries},
		},
		{
			name:           "malformed source date",
			passes:         []deploymentPass{{readyServingA, readyServingA}, {readyServingA, deployment("ds-a", "2026-09-10", readyCondition())}},
			wantConditions: []string{readySeries},
		},
		{
			name:           "verdict released by a tick",
			passes:         []deploymentPass{{swapFailed, deployment("ds-a", "260910", readyCondition(), upToDate(osrmv1alpha1.DeployReasonBuildingDataset))}},
			wantConditions: []string{"DatasetUpToDate/False/BuildingDataset", readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "retried swap fails again",
			passes:         []deploymentPass{{rollingOut, swapFailed}, {swapFailed, rollingOut}, {rollingOut, swapFailedAgain}},
			wantCounters:   counterValues{reverted: 2},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "another dataset fails later",
			passes:         []deploymentPass{{rollingOut, swapFailed}, {swapFailed, rollingOut}, {rollingOut, swapFailedOnC}},
			wantCounters:   counterValues{reverted: 2},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name: "a failed swap kept through a missing StorageClass counts once",
			passes: []deploymentPass{
				{rollingOut, swapFailed},
				{swapFailed, failedSwapBehindMissingStorageClass},
				{failedSwapBehindMissingStorageClass, swapFailed},
			},
			wantCounters:   counterValues{reverted: 1},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "naming the failed dataset after an upgrade counts nothing",
			passes:         []deploymentPass{{swapFailedFromAnOlderOperator, swapFailedNamedAfterAnUpgrade}},
			wantConditions: []string{swapFailedSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name: "each failed try of a retried swap counts once",
			passes: []deploymentPass{
				{rollingOut, retryPending}, {retryPending, retryPending}, {retryPending, retrying},
				{retrying, retrying}, {retrying, retryFailed}, {retryFailed, retryFailed},
			},
			wantCounters:   counterValues{reverted: 2},
			wantConditions: []string{retryPendingSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "a scale to zero while a retry is pending counts nothing",
			passes:         []deploymentPass{{retryPending, retryPendingAtZero}, {retryPendingAtZero, retryPending}},
			wantConditions: []string{retryPendingSeries, readySeries},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "a retry cut short counts nothing",
			passes:         []deploymentPass{{retrying, retryPendingAtZero}},
			wantConditions: []string{retryPendingSeries, "Ready/True/ScaledToZero"},
			wantTimestamp:  &sep10Unix,
		},
		{
			name:           "a retry that succeeds counts one completed swap",
			passes:         []deploymentPass{{retrying, deployment("ds-b", "260912", readyCondition(), upToDate(osrmv1alpha1.DeployReasonUpToDate))}},
			wantCounters:   counterValues{completed: 1},
			wantConditions: []string{upToDateSeries, readySeries},
			wantTimestamp:  &sep12Unix,
		},
		{
			name: "condition type gone without a delete pass",
			passes: []deploymentPass{
				{deployment("ds-a", "260910", readyCondition(), tracking), deployment("ds-a", "260910", readyCondition(), tracking)},
				{deployment("ds-a", "260910", readyCondition()), deployment("ds-a", "260910", readyCondition())},
			},
			wantConditions: []string{readySeries},
			wantTimestamp:  &sep10Unix,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			observer := New(reg)
			for _, pass := range tc.passes {
				observer.ObserveDeployment(pass.before, pass.after)
			}

			assertCounters(t, observer, tc.wantCounters)
			assertConditions(t, reg, observer, tc.wantConditions)
			assertServedSourceTimestamp(t, observer, tc.wantTimestamp)
		})
	}
}

// A scrape between two observes must still see a condition that did not change.
func TestObserveDeploymentKeepsUnchangedConditionSeries(t *testing.T) {
	observer := New(prometheus.NewRegistry())
	ready := deployment("ds-a", "260910", readyCondition())
	readyLabels := append([]string{testNamespace, testName}, strings.Split(readySeries, "/")...)
	observer.ObserveDeployment(ready, ready)
	series := observer.deploymentCondition.WithLabelValues(readyLabels...)

	observer.ObserveDeployment(ready, ready)

	if observer.deploymentCondition.WithLabelValues(readyLabels...) != series {
		t.Error("the unchanged Ready series was deleted and set again, leaving a gap a scrape can see")
	}
}

// Observing one deployment leaves another deployment's series alone, even one with the same name.
func TestObserveDeploymentKeepsOtherDeployments(t *testing.T) {
	reg := prometheus.NewRegistry()
	observer := New(reg)
	first := types.NamespacedName{Namespace: "ns-a", Name: "x"}
	second := types.NamespacedName{Namespace: "ns-b", Name: "x"}
	for _, key := range []types.NamespacedName{first, second} {
		dep := deployment("ds-a", "260910", readyCondition())
		dep.Namespace, dep.Name = key.Namespace, key.Name
		observer.ObserveDeployment(dep, dep)
	}

	if got := seriesOf(t, reg, "osrm_deployment_condition", first, labelType, labelStatus, labelReason); !slices.Equal(got, []string{readySeries}) {
		t.Errorf("condition series of %s = %v, want [%s]", first, got, readySeries)
	}
}

// A deployment's pass makes the build counters of its dataset exist at 0, so a build that
// fails before the dataset's own first pass is observed still shows in increase().
func TestObserveDeploymentTouchesItsBuildCounters(t *testing.T) {
	observer := New(prometheus.NewRegistry())
	const otherRegion = "europe/andorra"
	otherBuild := succeededAfter(90 * time.Minute)
	otherBuild.Spec.Region = otherRegion
	observer.ObserveDataset(dataset(), otherBuild)

	served := deployment("ds-a", "260910", readyCondition())
	observer.ObserveDeployment(served, served)

	// Counted before any WithLabelValues read, which would create a missing series.
	if got, want := testutil.CollectAndCount(observer.datasetBuilds), 2*len(finalBuildReasons()); got != want {
		t.Errorf("build counter series = %d, want %d", got, want)
	}
	for _, reason := range finalBuildReasons() {
		if got := testutil.ToFloat64(observer.datasetBuilds.WithLabelValues(testNamespace, testRegion, testProfile, string(reason))); got != 0 {
			t.Errorf("builds of %s with reason %s = %v, want 0", testRegion, reason, got)
		}
	}
	if got := testutil.ToFloat64(observer.datasetBuilds.WithLabelValues(testNamespace, otherRegion, testProfile, string(osrmv1alpha1.ReasonSucceeded))); got != 1 {
		t.Errorf("succeeded builds of %s = %v, want 1", otherRegion, got)
	}
}

func TestForgetDeployment(t *testing.T) {
	reg := prometheus.NewRegistry()
	observer := New(reg)
	forgotten := types.NamespacedName{Namespace: "ns-a", Name: "x"}
	kept := types.NamespacedName{Namespace: "ns-b", Name: "x"}
	for _, key := range []types.NamespacedName{forgotten, kept} {
		dep := deployment("ds-a", "260910", readyCondition())
		dep.Namespace, dep.Name = key.Namespace, key.Name
		observer.ObserveDeployment(dep, dep)
	}

	observer.ForgetDeployment(forgotten)

	if got, want := testutil.CollectAndCount(observer.datasetBuilds), 2*len(finalBuildReasons()); got != want {
		t.Errorf("build counter series after forget = %d, want %d, one set per namespace: builds belong to datasets, not deployments", got, want)
	}
	for metric, wantKept := range map[string]int{
		"osrm_deployment_condition":                       1,
		"osrm_deployment_swaps_total":                     2,
		"osrm_deployment_upstream_checks_total":           2,
		"osrm_deployment_served_source_timestamp_seconds": 1,
	} {
		if got := len(seriesOf(t, reg, metric, forgotten)); got != 0 {
			t.Errorf("%s series for %s after forget = %d, want 0", metric, forgotten, got)
		}
		if got := len(seriesOf(t, reg, metric, kept)); got != wantKept {
			t.Errorf("%s series for %s after forget = %d, want %d", metric, kept, got, wantKept)
		}
	}
}

func assertCounters(t *testing.T, observer *Observer, want counterValues) {
	t.Helper()
	// Counted before any WithLabelValues read, which would create a missing series.
	if got := testutil.CollectAndCount(observer.deploymentSwaps); got != 2 {
		t.Errorf("swap counter series = %d, want 2", got)
	}
	if got := testutil.CollectAndCount(observer.deploymentUpstreamChecks); got != 2 {
		t.Errorf("upstream check counter series = %d, want 2", got)
	}

	got := counterValues{
		completed: testutil.ToFloat64(observer.deploymentSwaps.WithLabelValues(testNamespace, testName, swapCompleted)),
		reverted:  testutil.ToFloat64(observer.deploymentSwaps.WithLabelValues(testNamespace, testName, swapReverted)),
		succeeded: testutil.ToFloat64(observer.deploymentUpstreamChecks.WithLabelValues(testNamespace, testName, upstreamCheckSucceeded)),
		failed:    testutil.ToFloat64(observer.deploymentUpstreamChecks.WithLabelValues(testNamespace, testName, upstreamCheckFailed)),
	}
	if got != want {
		t.Errorf("counters = %+v, want %+v", got, want)
	}
}

func assertConditions(t *testing.T, reg *prometheus.Registry, observer *Observer, want []string) {
	t.Helper()
	got := seriesOf(t, reg, "osrm_deployment_condition", types.NamespacedName{Namespace: testNamespace, Name: testName}, labelType, labelStatus, labelReason)
	if !slices.Equal(got, want) {
		t.Fatalf("condition series = %v, want %v", got, want)
	}
	for _, series := range want {
		labels := append([]string{testNamespace, testName}, strings.Split(series, "/")...)
		if value := testutil.ToFloat64(observer.deploymentCondition.WithLabelValues(labels...)); value != 1 {
			t.Errorf("condition %s = %v, want 1", series, value)
		}
	}
}

func assertServedSourceTimestamp(t *testing.T, observer *Observer, want *float64) {
	t.Helper()
	count := testutil.CollectAndCount(observer.deploymentServedSourceTimestamp)
	if want == nil {
		if count != 0 {
			t.Errorf("served source timestamp series = %d, want 0", count)
		}
		return
	}
	if count != 1 {
		t.Fatalf("served source timestamp series = %d, want 1", count)
	}
	if got := testutil.ToFloat64(observer.deploymentServedSourceTimestamp.WithLabelValues(testNamespace, testName)); got != *want {
		t.Errorf("served source timestamp = %v, want %v", got, *want)
	}
}

// seriesOf lists the series of metric labelled with key, each as the values of labels joined by "/", sorted.
func seriesOf(t *testing.T, reg *prometheus.Registry, metric string, key types.NamespacedName, labels ...string) []string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var series []string
	for _, sample := range samplesOf(families, metric) {
		values := labelsOf(sample.GetLabel())
		if values[labelNamespace] != key.Namespace || values[labelName] != key.Name {
			continue
		}
		series = append(series, joinLabelValues(values, labels))
	}
	slices.Sort(series)
	return series
}

// metricFamily and labelPair are the parts of a gathered family the tests read; naming
// them here keeps the Prometheus data model out of the module's direct dependencies.
type metricFamily[M any] interface {
	GetName() string
	GetMetric() []M
}

type labelPair interface {
	GetName() string
	GetValue() string
}

// samplesOf is the samples of the family called name, or none.
func samplesOf[F metricFamily[M], M any](families []F, name string) []M {
	for _, family := range families {
		if family.GetName() == name {
			return family.GetMetric()
		}
	}
	return nil
}

func labelsOf[P labelPair](pairs []P) map[string]string {
	labels := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		labels[pair.GetName()] = pair.GetValue()
	}
	return labels
}

func joinLabelValues(values map[string]string, labels []string) string {
	picked := make([]string, 0, len(labels))
	for _, label := range labels {
		picked = append(picked, values[label])
	}
	return strings.Join(picked, "/")
}

func deployment(servedDataset, servedSourceDate string, conditions ...metav1.Condition) *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testName},
		Spec:       osrmv1alpha1.OSRMDeploymentSpec{Dataset: osrmv1alpha1.DatasetSpec{Region: testRegion, Profile: testProfile}},
		Status: osrmv1alpha1.OSRMDeploymentStatus{
			Conditions: conditions,
			Served:     osrmv1alpha1.ServedStatus{Dataset: servedDataset, SourceDate: servedSourceDate},
		},
	}
}

func withChecks(dep *osrmv1alpha1.OSRMDeployment, lastCheck, lastSuccessfulCheck *metav1.Time) *osrmv1alpha1.OSRMDeployment {
	checked := dep.DeepCopy()
	checked.Status.Upgrade.LastCheckTime = lastCheck
	checked.Status.Upgrade.LastSuccessfulCheckTime = lastSuccessfulCheck
	return checked
}

func withFailedSwap(dep *osrmv1alpha1.OSRMDeployment, failedDataset string, attempts int32,
	lastFailure *metav1.Time) *osrmv1alpha1.OSRMDeployment {
	failed := dep.DeepCopy()
	failed.Status.DatasetSwap = osrmv1alpha1.DatasetSwapStatus{
		FailedDataset: failedDataset, Attempts: attempts, LastFailureTime: lastFailure,
	}
	return failed
}

func withRetryStart(dep *osrmv1alpha1.OSRMDeployment, start *metav1.Time) *osrmv1alpha1.OSRMDeployment {
	retrying := dep.DeepCopy()
	retrying.Status.DatasetSwap.RetryStartTime = start
	return retrying
}

func scaledToZeroCondition() metav1.Condition {
	return metav1.Condition{Type: string(osrmv1alpha1.DeployConditionReady), Status: metav1.ConditionTrue, Reason: string(osrmv1alpha1.DeployReasonScaledToZero)}
}

func readyCondition() metav1.Condition {
	return metav1.Condition{Type: string(osrmv1alpha1.DeployConditionReady), Status: metav1.ConditionTrue, Reason: string(osrmv1alpha1.DeployReasonReady)}
}

func deployingCondition() metav1.Condition {
	return metav1.Condition{Type: string(osrmv1alpha1.DeployConditionReady), Status: metav1.ConditionFalse, Reason: string(osrmv1alpha1.DeployReasonDeploying)}
}

func upToDate(reason osrmv1alpha1.OSRMDeploymentConditionReason) metav1.Condition {
	status := metav1.ConditionFalse
	if reason == osrmv1alpha1.DeployReasonUpToDate {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: string(osrmv1alpha1.DeployConditionDatasetUpToDate), Status: status, Reason: string(reason)}
}
