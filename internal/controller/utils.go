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

package controller

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
)

// Helpers both controllers share. They know nothing about either kind.

// blockedPollInterval is the poll interval for the human-fixable conditions no watch
// recovers from (a conflicting build PVC, a missing snapshot class): we set a condition
// and re-check after this delay once the operator's user fixes it, rather than backing off.
const blockedPollInterval = 5 * time.Minute

// triggerWarningEvent emits a Warning event through the shared recorder shape both
// reconcilers use (ADR-0001: warning-only events, one helper).
func triggerWarningEvent(rec events.EventRecorder, obj runtime.Object, reason, msg string) {
	rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Syncing", "%s", msg)
}

// earliest is the smallest non-zero duration; zero means "no requeue", alone or for each.
func earliest(durations ...time.Duration) time.Duration {
	var first time.Duration
	for _, d := range durations {
		if d != 0 && (first == 0 || d < first) {
			first = d
		}
	}
	return first
}
