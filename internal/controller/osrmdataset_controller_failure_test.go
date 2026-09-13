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
	"context"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrl "sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Container names inside the compile Job's pods. Unexported by the compiler
// package; a rename there makes the seeded pod unattributable and fails these
// tests loudly, so the literals cannot drift silently.
const (
	compileContainerName         = "compile"
	compileDownloadContainerName = "download"
)

// failedDatasetCompileJob is the dataset's compile Job failed via a
// podFailurePolicy fail-fast rule.
func failedDatasetCompileJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			UID:             types.UID("compile-job-uid-" + ds.Name),
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonPodFailurePolicy},
		}},
	}
}

// failedCompilePod is a Failed pod of the dataset's compile Job (job-name
// labeled and Job-controlled — attribution verifies ownership, so the fixture
// must carry the controller ref a real Job-created pod has), shaped further by
// mutate.
func failedCompilePod(ds *osrmv1alpha1.OSRMDataset, mutate func(*corev1.Pod)) *corev1.Pod {
	job := failedDatasetCompileJob(ds)
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      compiler.GetCompileJobName(ds.Name) + "-abc12",
			Namespace: ds.Namespace,
			Labels:    map[string]string{batchv1.JobNameLabel: compiler.GetCompileJobName(ds.Name)},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1",
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
				Controller: &controller,
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
	mutate(pod)
	return pod
}

// readyMessage returns the dataset's Ready condition message (asserting the
// expected reason on the way).
func readyMessage(t *testing.T, c client.Client, ds *osrmv1alpha1.OSRMDataset,
	wantReason osrmv1alpha1.OSRMDatasetConditionReason) string {
	t.Helper()
	got := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace}, got); err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, string(osrmv1alpha1.ConditionReady))
	if cond == nil {
		t.Fatal("expected a Ready condition")
	}
	if cond.Reason != string(wantReason) {
		t.Errorf("Ready reason = %q, want %q", cond.Reason, wantReason)
	}
	return cond.Message
}

// An OOMKilled compile surfaces terminally with a message naming the dataset's
// own field to raise — the actionable half of the OOM fail-fast contract.
func TestReconcileCompileOOMKilled(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedPod := failedCompilePod(ds, func(pod *corev1.Pod) {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: compileContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137,
			}},
		}}
	})

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedDatasetCompileJob(ds), failedPod, ownedBuildPVC(ds), wffcStorageClass(), defaultSnapshotClass()).
		Build()

	result, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != (ctrl.Result{}) {
		t.Errorf("result = %+v, want no requeue (terminal failure)", result)
	}
	assertBuildPVCGone(t, c, ds)

	msg := readyMessage(t, c, ds, osrmv1alpha1.ReasonCompileOOMKilled)
	if !strings.Contains(msg, "spec.job.resources.limits.memory") {
		t.Errorf("message %q should name the dataset's own field spec.job.resources.limits.memory", msg)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventCompileOOMKilled)) {
		t.Errorf("event %q should mention %q", e, EventCompileOOMKilled)
	}
	// The spec is immutable: no retry against the same limit can succeed, so the
	// failure is terminal and the short-circuit stops further work.
	assertFinished(t, c, ds, metav1.ConditionTrue)
}

// A generic compile failure relays the Job's own condition, so e.g. a 24h
// deadline expiry is diagnosable from the dataset alone.
func TestReconcileJobFailedRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := unitDataset()
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:            compiler.GetCompileJobName(ds.Name),
			Namespace:       ds.Namespace,
			OwnerReferences: []metav1.OwnerReference{datasetOwnerRef(ds)},
		},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
			Reason:  batchv1.JobReasonDeadlineExceeded,
			Message: "Job was active longer than specified deadline",
		}}},
	}

	s := unitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&osrmv1alpha1.OSRMDataset{}).
		WithObjects(ds, failedJob, wffcStorageClass(), defaultSnapshotClass()).
		Build()

	if _, err := newFakeReconciler(c, s, rec).Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Name: ds.Name, Namespace: ds.Namespace},
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	msg := readyMessage(t, c, ds, osrmv1alpha1.ReasonCompileJobFailed)
	if !strings.Contains(msg, "DeadlineExceeded") {
		t.Errorf("message %q should relay the Job's own failure reason", msg)
	}
	assertFinished(t, c, ds, metav1.ConditionTrue)
}
