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

package dataset

import (
	"slices"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HistoryAfterServing is status.history once a completed rollout serves the dataset
// named current. A swap off previous pushes it to the front, stamped now. The dataset
// now served leaves the list, which is what rolling back to it looks like. The most
// recently served comes first.
//
// It does not apply the limit: an entry whose dataset is gone must not count
// towards it, and only KeptHistory, which sees the datasets, can tell. Cutting here
// could push a kept dataset out and into garbage collection.
//
// Only a completed rollout calls this, so only a dataset that really served traffic
// ever enters the history: a failed build or a swap given up on never does.
func HistoryAfterServing(history []osrmv1alpha1.PreviousDataset, previous osrmv1alpha1.ServedStatus,
	current string, now metav1.Time) []osrmv1alpha1.PreviousDataset {
	var next []osrmv1alpha1.PreviousDataset
	if previous.Dataset != "" && previous.Dataset != current {
		next = append(next, osrmv1alpha1.PreviousDataset{
			Dataset:        previous.Dataset,
			SourceDate:     previous.SourceDate,
			BackendVersion: previous.BackendVersion,
			Algorithm:      previous.Algorithm,
			ServedUntil:    now,
		})
	}
	for _, entry := range history {
		if entry.Dataset != current && entry.Dataset != previous.Dataset {
			next = append(next, entry)
		}
	}
	return next
}

// KeptHistory is the part of history that garbage collection keeps: the entries
// whose dataset is still owned and built, at most limit of them, in order. An entry
// whose dataset is gone is dropped rather than counted, so status never lists a
// rollback that would rebuild.
func KeptHistory(history []osrmv1alpha1.PreviousDataset, owned []osrmv1alpha1.OSRMDataset,
	limit int) []osrmv1alpha1.PreviousDataset {
	var kept []osrmv1alpha1.PreviousDataset
	for _, entry := range history {
		if slices.ContainsFunc(owned, func(ds osrmv1alpha1.OSRMDataset) bool {
			return ds.Name == entry.Dataset && BuildPhaseOf(&ds) == BuildSucceeded
		}) {
			kept = append(kept, entry)
		}
	}
	return firstN(kept, limit)
}

// inHistory reports whether history has an entry for the dataset named name.
func inHistory(history []osrmv1alpha1.PreviousDataset, name string) bool {
	return slices.ContainsFunc(history, func(entry osrmv1alpha1.PreviousDataset) bool {
		return entry.Dataset == name
	})
}

// firstN is the first n entries of history, or nil when that is none, so an empty
// history is left out of status rather than written as an empty list.
func firstN(history []osrmv1alpha1.PreviousDataset, n int) []osrmv1alpha1.PreviousDataset {
	if n <= 0 || len(history) == 0 {
		return nil
	}
	return history[:min(n, len(history))]
}
