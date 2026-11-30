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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestExposition pins the exposed names, types, and labels: they are a contract with every
// user's alert rules and dashboards.
func TestExposition(t *testing.T) {
	reg := prometheus.NewRegistry()
	observer := New(reg)
	served := deployment("ds-a", "260910", readyCondition())
	observer.ObserveDeployment(served, served)
	observer.ObserveDataset(dataset(), succeededAfter(90*time.Minute))

	const expected = `
# HELP osrm_dataset_build_duration_seconds Time from dataset creation to the end of its build, by result.
# TYPE osrm_dataset_build_duration_seconds histogram
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="60"} 0
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="300"} 0
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="900"} 0
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="1800"} 0
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="3600"} 0
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="7200"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="14400"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="28800"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="43200"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="64800"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="86400"} 1
osrm_dataset_build_duration_seconds_bucket{namespace="routing",profile="car",region="europe/monaco",result="succeeded",le="+Inf"} 1
osrm_dataset_build_duration_seconds_sum{namespace="routing",profile="car",region="europe/monaco",result="succeeded"} 5400
osrm_dataset_build_duration_seconds_count{namespace="routing",profile="car",region="europe/monaco",result="succeeded"} 1
# HELP osrm_dataset_builds_total Dataset builds that finished, by final Ready reason.
# TYPE osrm_dataset_builds_total counter
osrm_dataset_builds_total{namespace="routing",profile="car",reason="CompileJobFailed",region="europe/monaco"} 0
osrm_dataset_builds_total{namespace="routing",profile="car",reason="CompileOOMKilled",region="europe/monaco"} 0
osrm_dataset_builds_total{namespace="routing",profile="car",reason="SnapshotFailed",region="europe/monaco"} 0
osrm_dataset_builds_total{namespace="routing",profile="car",reason="SourceNotFound",region="europe/monaco"} 0
osrm_dataset_builds_total{namespace="routing",profile="car",reason="Succeeded",region="europe/monaco"} 1
# HELP osrm_deployment_condition 1 for the current status and reason of each OSRMDeployment condition.
# TYPE osrm_deployment_condition gauge
osrm_deployment_condition{name="berlin-car",namespace="routing",reason="Ready",status="True",type="Ready"} 1
# HELP osrm_deployment_served_source_timestamp_seconds Source date of the served dataset, as a Unix time at 00:00 UTC.
# TYPE osrm_deployment_served_source_timestamp_seconds gauge
osrm_deployment_served_source_timestamp_seconds{name="berlin-car",namespace="routing"} 1.7889984e+09
# HELP osrm_deployment_swaps_total Dataset swaps that ended, by result.
# TYPE osrm_deployment_swaps_total counter
osrm_deployment_swaps_total{name="berlin-car",namespace="routing",result="completed"} 0
osrm_deployment_swaps_total{name="berlin-car",namespace="routing",result="reverted"} 0
# HELP osrm_deployment_upstream_checks_total Upstream checks that ran, by result.
# TYPE osrm_deployment_upstream_checks_total counter
osrm_deployment_upstream_checks_total{name="berlin-car",namespace="routing",result="failed"} 0
osrm_deployment_upstream_checks_total{name="berlin-car",namespace="routing",result="succeeded"} 0
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(expected)); err != nil {
		t.Errorf("exposition differs from the contract:\n%v", err)
	}

	problems, err := testutil.GatherAndLint(reg)
	if err != nil {
		t.Fatalf("lint: %v", err)
	}
	for _, problem := range problems {
		t.Errorf("lint %s: %s", problem.Metric, problem.Text)
	}
}
