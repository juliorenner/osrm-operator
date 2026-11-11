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

// terminalRequeueAfter is the poll interval for terminal, human-fixable conditions
// (a conflicting build PVC, a missing snapshot class): we set a condition and re-check
// after this delay to recover once the operator's user fixes it, rather than backing off.
const terminalRequeueAfter = 5 * time.Minute

// compilePodRetention keeps a finished compile Job's pods around for a while before
// they are deleted, so a log collector — or a person running kubectl logs — still has
// them. The window is short because the pods pin the build PVC, and the disk behind
// it, through kubernetes.io/pvc-protection for as long as they exist.
const compilePodRetention = time.Hour

// triggerWarningEvent emits a Warning event through the shared recorder shape both
// reconcilers use (ADR-0001: warning-only events, one helper).
func triggerWarningEvent(rec events.EventRecorder, obj runtime.Object, reason, msg string) {
	rec.Eventf(obj, nil, corev1.EventTypeWarning, reason, "Syncing", "%s", msg)
}

// earliest is the smaller non-zero duration; zero means "no requeue" on both sides.
func earliest(a, b time.Duration) time.Duration {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	}
	return min(a, b)
}
