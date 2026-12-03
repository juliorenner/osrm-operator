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

package main

import (
	"maps"
	"slices"
	"testing"
)

func TestCacheOptionsForWatchNamespace(t *testing.T) {
	tests := []struct {
		name           string
		watchNamespace string
		wantNamespaces []string
	}{
		{name: "empty watches every namespace", watchNamespace: "", wantNamespaces: nil},
		{name: "a name watches only that namespace", watchNamespace: "osrm-a", wantNamespaces: []string{"osrm-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cacheOptionsForWatchNamespace(tt.watchNamespace)

			gotNamespaces := slices.Sorted(maps.Keys(got.DefaultNamespaces))
			if !slices.Equal(gotNamespaces, tt.wantNamespaces) {
				t.Errorf("DefaultNamespaces = %v, want %v", gotNamespaces, tt.wantNamespaces)
			}
		})
	}
}
