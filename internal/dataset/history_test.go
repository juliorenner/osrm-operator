package dataset

import (
	"reflect"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// testBackendVersion is the engine every dataset in this package's fixtures is built with.
const testBackendVersion = "v6.0.0"

var (
	earlier = metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	swapAt  = metav1.NewTime(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
)

func servedAs(name, date string) osrmv1alpha1.ServedStatus {
	return osrmv1alpha1.ServedStatus{Dataset: name, SourceDate: date, BackendVersion: testBackendVersion, Algorithm: osrmv1alpha1.AlgorithmCH}
}

func entry(name, date string, until metav1.Time) osrmv1alpha1.PreviousDataset {
	return osrmv1alpha1.PreviousDataset{
		Dataset: name, SourceDate: date, BackendVersion: testBackendVersion, Algorithm: osrmv1alpha1.AlgorithmCH, ServedUntil: until,
	}
}

func historyNames(history []osrmv1alpha1.PreviousDataset) []string {
	names := make([]string, 0, len(history))
	for _, e := range history {
		names = append(names, e.Dataset)
	}
	return names
}

func TestHistoryAfterServing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		history  []osrmv1alpha1.PreviousDataset
		previous osrmv1alpha1.ServedStatus
		current  string
		limit    int
		want     []osrmv1alpha1.PreviousDataset
	}{
		{name: "first serve records nothing",
			current: "a", limit: 1, want: nil},
		{name: "no swap leaves history as it is",
			history:  []osrmv1alpha1.PreviousDataset{entry("a", "260101", earlier)},
			previous: servedAs("b", "260201"), current: "b", limit: 1,
			want: []osrmv1alpha1.PreviousDataset{entry("a", "260101", earlier)}},
		{name: "a swap keeps the dataset it moved off, stamped now",
			previous: servedAs("a", "260101"), current: "b", limit: 1,
			want: []osrmv1alpha1.PreviousDataset{entry("a", "260101", swapAt)}},
		{name: "a second swap drops the oldest past the limit",
			history:  []osrmv1alpha1.PreviousDataset{entry("a", "260101", earlier)},
			previous: servedAs("b", "260201"), current: "c", limit: 1,
			want: []osrmv1alpha1.PreviousDataset{entry("b", "260201", swapAt)}},
		{name: "a larger limit keeps both, newest first",
			history:  []osrmv1alpha1.PreviousDataset{entry("a", "260101", earlier)},
			previous: servedAs("b", "260201"), current: "c", limit: 2,
			want: []osrmv1alpha1.PreviousDataset{entry("b", "260201", swapAt), entry("a", "260101", earlier)}},
		{name: "a rollback takes the dataset back out and keeps the one rolled away from",
			history:  []osrmv1alpha1.PreviousDataset{entry("a", "260101", earlier)},
			previous: servedAs("b", "260201"), current: "a", limit: 1,
			want: []osrmv1alpha1.PreviousDataset{entry("b", "260201", swapAt)}},
		{name: "limit 0 keeps nothing",
			previous: servedAs("a", "260101"), current: "b", limit: 0, want: nil},
		{name: "a lowered limit trims on the next pass",
			history:  []osrmv1alpha1.PreviousDataset{entry("b", "260201", swapAt), entry("a", "260101", earlier)},
			previous: servedAs("c", "260301"), current: "c", limit: 1,
			want: []osrmv1alpha1.PreviousDataset{entry("b", "260201", swapAt)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := HistoryAfterServing(tc.history, tc.previous, tc.current, tc.limit, swapAt)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("history = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestKeptHistory(t *testing.T) {
	dep := newDeployment()
	built := func(name string) osrmv1alpha1.OSRMDataset {
		return *withCondition(withCondition(ownedDatasetNamed(t, dep, name),
			osrmv1alpha1.ConditionReady, metav1.ConditionTrue),
			osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	}
	failed := *withCondition(ownedDatasetNamed(t, dep, "f"), osrmv1alpha1.ConditionFinished, metav1.ConditionTrue)
	history := []osrmv1alpha1.PreviousDataset{
		entry("gone", "260401", swapAt), entry("f", "260301", swapAt),
		entry("b", "260201", earlier), entry("a", "260101", earlier),
	}
	owned := []osrmv1alpha1.OSRMDataset{built("a"), built("b"), failed}

	for _, tc := range []struct {
		name  string
		limit int
		want  []string
	}{
		{"an entry whose dataset is gone or not built is dropped", 1, []string{"b"}},
		{"a larger limit keeps more, in order", 3, []string{"b", "a"}},
		{"limit 0 keeps nothing", 0, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := historyNames(KeptHistory(history, owned, tc.limit)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("kept = %v, want %v", got, tc.want)
			}
		})
	}
}
