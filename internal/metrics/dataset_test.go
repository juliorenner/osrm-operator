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
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	testDatasetName = "monaco-car-260910"
	testRegion      = "europe/monaco"
	testProfile     = "car"
)

var datasetCreated = time.Date(2026, 9, 10, 4, 0, 0, 0, time.UTC)

type datasetPass struct{ before, after *osrmv1alpha1.OSRMDataset }

// buildCounts maps a final reason to its builds_total value; a reason left out is 0.
type buildCounts map[osrmv1alpha1.OSRMDatasetConditionReason]float64

// buildDurationSample is one series of the build duration histogram.
type buildDurationSample struct {
	labels         string
	count          uint64
	seconds        float64
	smallestBucket float64
}

// finishedBuild is what a row expects of the one histogram series it leaves behind.
type finishedBuild struct {
	result         string
	count          uint64
	seconds        float64
	smallestBucket float64
}

func TestObserveDataset(t *testing.T) {
	compiling := dataset(notFinished(), notReady(osrmv1alpha1.ReasonCompiling))

	for _, tc := range []struct {
		name         string
		passes       []datasetPass
		wantCounts   buildCounts
		wantDuration *finishedBuild
	}{
		{
			name:         "build succeeds",
			passes:       []datasetPass{{compiling, succeededAfter(90 * time.Minute)}},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonSucceeded: 1},
			wantDuration: &finishedBuild{result: buildSucceeded, count: 1, seconds: 5400, smallestBucket: 7200},
		},
		{
			name:         "build fails terminally",
			passes:       []datasetPass{{compiling, failedAfter(osrmv1alpha1.ReasonCompileOOMKilled, 30*time.Minute)}},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonCompileOOMKilled: 1},
			wantDuration: &finishedBuild{result: buildFailed, count: 1, seconds: 1800, smallestBucket: 1800},
		},
		{
			name: "build fails but will retry",
			passes: []datasetPass{{
				compiling,
				dataset(notFinished(), notReady(osrmv1alpha1.ReasonCompileJobSyncFailed)),
			}},
		},
		{
			name:   "already finished before",
			passes: []datasetPass{{succeededAfter(90 * time.Minute), succeededAfter(90 * time.Minute)}},
		},
		{
			name:   "first pass of a building dataset",
			passes: []datasetPass{{dataset(), compiling}},
		},
		{
			name:         "source missing on the first pass",
			passes:       []datasetPass{{dataset(), failedAfter(osrmv1alpha1.ReasonSourceNotFound, 10*time.Second)}},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonSourceNotFound: 1},
			wantDuration: &finishedBuild{result: buildFailed, count: 1, seconds: 10, smallestBucket: 60},
		},
		{
			name:         "build longer than eighteen hours",
			passes:       []datasetPass{{compiling, succeededAfter(20 * time.Hour)}},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonSucceeded: 1},
			wantDuration: &finishedBuild{result: buildSucceeded, count: 1, seconds: 72000, smallestBucket: 86400},
		},
		{
			name:         "finish time before creation time",
			passes:       []datasetPass{{compiling, succeededAfter(-time.Minute)}},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonSucceeded: 1},
			wantDuration: &finishedBuild{result: buildSucceeded, count: 1, seconds: 0, smallestBucket: 60},
		},
		{
			name: "two builds of one region and profile",
			passes: []datasetPass{
				{compiling, succeededAfter(90 * time.Minute)},
				{renamed(compiling, "monaco-car-260912"), renamed(succeededAfter(90*time.Minute), "monaco-car-260912")},
			},
			wantCounts:   buildCounts{osrmv1alpha1.ReasonSucceeded: 2},
			wantDuration: &finishedBuild{result: buildSucceeded, count: 2, seconds: 10800, smallestBucket: 7200},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()
			observer := New(reg)
			for _, pass := range tc.passes {
				observer.ObserveDataset(pass.before, pass.after)
			}

			assertBuildCounts(t, observer, tc.wantCounts)
			assertBuildDuration(t, reg, tc.wantDuration)
		})
	}
}

func assertBuildCounts(t *testing.T, observer *Observer, want buildCounts) {
	t.Helper()
	finalReasons := finalBuildReasons()
	// Counted before any WithLabelValues read, which would create a missing series.
	if got := testutil.CollectAndCount(observer.datasetBuilds); got != len(finalReasons) {
		t.Errorf("build counter series = %d, want %d", got, len(finalReasons))
	}

	got := buildCounts{}
	for _, reason := range finalReasons {
		count := testutil.ToFloat64(observer.datasetBuilds.WithLabelValues(testNamespace, testRegion, testProfile, string(reason)))
		if count != 0 {
			got[reason] = count
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("build counts = %v, want %v", got, want)
	}
}

func finalBuildReasons() []osrmv1alpha1.OSRMDatasetConditionReason {
	return append([]osrmv1alpha1.OSRMDatasetConditionReason{osrmv1alpha1.ReasonSucceeded},
		osrmv1alpha1.TerminalFailureReasons()...)
}

func assertBuildDuration(t *testing.T, reg *prometheus.Registry, want *finishedBuild) {
	t.Helper()
	got := buildDurationSamples(t, reg)
	if want == nil {
		if len(got) != 0 {
			t.Errorf("build duration series = %+v, want none", got)
		}
		return
	}
	wantSample := buildDurationSample{
		labels:         strings.Join([]string{testNamespace, testRegion, testProfile, want.result}, "/"),
		count:          want.count,
		seconds:        want.seconds,
		smallestBucket: want.smallestBucket,
	}
	if len(got) != 1 || got[0] != wantSample {
		t.Errorf("build duration series = %+v, want [%+v]", got, wantSample)
	}
}

func buildDurationSamples(t *testing.T, reg *prometheus.Registry) []buildDurationSample {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	histograms := samplesOf(families, "osrm_dataset_build_duration_seconds")
	samples := make([]buildDurationSample, 0, len(histograms))
	for _, sample := range histograms {
		histogram := sample.GetHistogram()
		samples = append(samples, buildDurationSample{
			labels:         joinLabelValues(labelsOf(sample.GetLabel()), []string{labelNamespace, labelRegion, labelProfile, labelResult}),
			count:          histogram.GetSampleCount(),
			seconds:        histogram.GetSampleSum(),
			smallestBucket: smallestFilledBucket(histogram.GetBucket()),
		})
	}
	return samples
}

type histogramBucket interface {
	GetCumulativeCount() uint64
	GetUpperBound() float64
}

// smallestFilledBucket is the lowest upper bound whose cumulative count is not 0, or 0.
func smallestFilledBucket[B histogramBucket](buckets []B) float64 {
	for _, bucket := range buckets {
		if bucket.GetCumulativeCount() > 0 {
			return bucket.GetUpperBound()
		}
	}
	return 0
}

func dataset(conditions ...metav1.Condition) *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         testNamespace,
			Name:              testDatasetName,
			CreationTimestamp: metav1.NewTime(datasetCreated),
		},
		Spec:   osrmv1alpha1.OSRMDatasetSpec{Region: testRegion, Profile: testProfile},
		Status: osrmv1alpha1.OSRMDatasetStatus{Conditions: conditions},
	}
}

func renamed(ds *osrmv1alpha1.OSRMDataset, name string) *osrmv1alpha1.OSRMDataset {
	copied := ds.DeepCopy()
	copied.Name = name
	return copied
}

func succeededAfter(took time.Duration) *osrmv1alpha1.OSRMDataset {
	return dataset(
		finishedAfter(osrmv1alpha1.ReasonSucceeded, took),
		metav1.Condition{Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionTrue, Reason: string(osrmv1alpha1.ReasonSucceeded)},
	)
}

func failedAfter(reason osrmv1alpha1.OSRMDatasetConditionReason, took time.Duration) *osrmv1alpha1.OSRMDataset {
	return dataset(finishedAfter(reason, took), notReady(reason))
}

func finishedAfter(reason osrmv1alpha1.OSRMDatasetConditionReason, took time.Duration) metav1.Condition {
	return metav1.Condition{
		Type:               string(osrmv1alpha1.ConditionFinished),
		Status:             metav1.ConditionTrue,
		Reason:             string(reason),
		LastTransitionTime: metav1.NewTime(datasetCreated.Add(took)),
	}
}

func notFinished() metav1.Condition {
	return metav1.Condition{Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionFalse, Reason: string(osrmv1alpha1.ReasonCompiling)}
}

func notReady(reason osrmv1alpha1.OSRMDatasetConditionReason) metav1.Condition {
	return metav1.Condition{Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse, Reason: string(reason)}
}
