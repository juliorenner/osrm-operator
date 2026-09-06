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

// Package testutil holds assertion helpers shared by test files across
// packages, so per-package copies cannot drift apart.
package testutil

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// AssertResourceList checks that a container ResourceList carries exactly the
// wanted name->quantity entries — an unset leaf must be absent from the map,
// not present as a zero quantity that would cap the container at nothing.
func AssertResourceList(t *testing.T, field string, got corev1.ResourceList,
	want map[corev1.ResourceName]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s = %v, want exactly %v", field, got, want)
		return
	}
	for name, wantValue := range want {
		quantity, ok := got[name]
		if !ok || quantity.Cmp(resource.MustParse(wantValue)) != 0 {
			t.Errorf("%s[%s] = %s, want %s", field, name, quantity.String(), wantValue)
		}
	}
}
