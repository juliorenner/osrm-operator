package compiler

import (
	"context"
	"strings"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// policyFailedJob is a compile Job whose Failed condition carries the
// PodFailurePolicy reason — what any of the Job's fail-fast rules stamps.
func policyFailedJob(ds *osrmv1alpha1.OSRMDataset) *batchv1.Job {
	return existingJob(ds, batchv1.JobCondition{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason:  batchv1.JobReasonPodFailurePolicy,
		Message: "Pod default/test-ds-compile-abc12 has condition matching FailJob rule at index 0",
	})
}

// failedJobPod is a Failed pod labeled and controller-owned as one of the compile
// Job's pods, created at the given time so tests can order retries.
func failedJobPod(ds *osrmv1alpha1.OSRMDataset, name string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ds.Namespace,
			Labels:            map[string]string{batchv1.JobNameLabel: GetCompileJobName(ds.Name)},
			CreationTimestamp: metav1.NewTime(created),
			OwnerReferences:   []metav1.OwnerReference{compileJobOwnerRef(ds)},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
}

// compileJobOwnerRef is a controller owner reference to the compile Job built by
// existingJob, so IsControlledBy(pod, job) is true.
func compileJobOwnerRef(ds *osrmv1alpha1.OSRMDataset) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       GetCompileJobName(ds.Name),
		UID:        compileJobUID,
		Controller: new(true),
	}
}

// withoutJobOwner strips the pod's owner references: a pod carrying the job-name
// label but no controller reference to the Job — forged, or left behind by an
// earlier same-name Job incarnation.
func withoutJobOwner(pod *corev1.Pod) *corev1.Pod {
	pod.OwnerReferences = nil
	return pod
}

// withCompileTermination records the compile container as terminated with the
// given reason and exit code.
func withCompileTermination(pod *corev1.Pod, reason string, exitCode int32) *corev1.Pod {
	pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
		Name: compileContainerName,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: exitCode},
		},
	})
	return pod
}

// withDownloadTermination records the download initContainer as terminated with
// the given exit code.
func withDownloadTermination(pod *corev1.Pod, exitCode int32) *corev1.Pod {
	pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
		Name: downloadContainerName,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: exitCode},
		},
	})
	return pod
}

// Every fail-fast rule stamps the same PodFailurePolicy Job reason, so the cause
// must be attributed from the newest failed pod's container termination states.
func TestReconcilePolicyFailureAttribution(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)

	makePods := func(ds *osrmv1alpha1.OSRMDataset) map[string][]client.Object {
		return map[string][]client.Object{
			"compile OOMKilled": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), oomKilledTerminationReason, oomKilledExitCode),
			},
			// cgroup-v1 nodes and some runtimes report reason "Error" with a
			// bare 137 for the same memory-limit kill.
			"compile exit 137 with reason Error": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), "Error", oomKilledExitCode),
			},
			"download dedicated source-not-found exit code": {
				withDownloadTermination(failedJobPod(ds, "pod-a", base), sourceNotFoundExitCode),
			},
			// backoffLimit retries leave older failed pods behind; the pod that
			// tripped the fail-fast rule is always the newest, so it must win.
			"newest failed pod wins over an older transient failure": {
				withDownloadTermination(failedJobPod(ds, "pod-old", base.Add(-10*time.Minute)), 7),
				withCompileTermination(failedJobPod(ds, "pod-new", base), oomKilledTerminationReason, oomKilledExitCode),
			},
			"no surviving pods": {},
			"failed pod without a classifiable termination": {
				failedJobPod(ds, "pod-a", base),
			},
			// A compile crash that is not an OOM kill must stay generic — the
			// raise-your-memory-limit advice would be wrong.
			"compile failed with a non-OOM exit code": {
				withCompileTermination(failedJobPod(ds, "pod-a", base), "Error", 1),
			},
			// The job-name label is client-forgeable: a labeled pod the Job does
			// not control must never drive attribution, even when it is newer
			// than the owned pod that actually tripped the rule.
			"unowned labeled pod loses to an owned pod": {
				withDownloadTermination(failedJobPod(ds, "pod-owned", base.Add(-10*time.Minute)), sourceNotFoundExitCode),
				withoutJobOwner(withCompileTermination(failedJobPod(ds, "pod-forged", base), oomKilledTerminationReason, oomKilledExitCode)),
			},
			// With only an unowned labeled pod there is nothing trustworthy to
			// attribute from — the failure must stay generic.
			"unowned labeled pod alone stays generic": {
				withoutJobOwner(withCompileTermination(failedJobPod(ds, "pod-forged", base), oomKilledTerminationReason, oomKilledExitCode)),
			},
			// A pod that is not Failed (e.g. the running retry of an ignored
			// eviction) must not be attributed from.
			"non-failed pods are skipped": {
				func() client.Object {
					pod := withCompileTermination(failedJobPod(ds, "pod-running", base), oomKilledTerminationReason, oomKilledExitCode)
					pod.Status.Phase = corev1.PodRunning
					return pod
				}(),
			},
		}
	}

	wants := map[string]JobPhase{
		"compile OOMKilled":                                      JobCompileOOMKilled,
		"compile exit 137 with reason Error":                     JobCompileOOMKilled,
		"download dedicated source-not-found exit code":          JobSourceNotFound,
		"newest failed pod wins over an older transient failure": JobCompileOOMKilled,
		"no surviving pods":                                      JobFailed,
		"unowned labeled pod loses to an owned pod":              JobSourceNotFound,
		"unowned labeled pod alone stays generic":                JobFailed,
		"failed pod without a classifiable termination":          JobFailed,
		"compile failed with a non-OOM exit code":                JobFailed,
		"non-failed pods are skipped":                            JobFailed,
	}

	for name, want := range wants {
		t.Run(name, func(t *testing.T) {
			ds := newOSRMDataset()
			objs := append([]client.Object{ds, policyFailedJob(ds)}, makePods(ds)[name]...)

			h := setup(t, objs...)

			outcome, err := h.Reconcile(ctx, ds)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if outcome.Phase != want {
				t.Errorf("phase = %q, want %q", outcome.Phase, want)
			}
		})
	}
}

// A generic failure must relay the Job's own Failed condition so the dataset
// condition reads e.g. "DeadlineExceeded: ..." instead of a bare failure.
func TestReconcileGenericFailureRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()
	job := existingJob(ds, batchv1.JobCondition{
		Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
		Reason:  batchv1.JobReasonDeadlineExceeded,
		Message: "Job was active longer than specified deadline",
	})

	h := setup(t, ds, job)

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome.Phase != JobFailed {
		t.Errorf("phase = %q, want %q", outcome.Phase, JobFailed)
	}
	if !strings.Contains(outcome.FailureDetail, "DeadlineExceeded") ||
		!strings.Contains(outcome.FailureDetail, "active longer") {
		t.Errorf("FailureDetail = %q, want the Job's own reason and message relayed", outcome.FailureDetail)
	}
}

// A policy failure that cannot be attributed still relays the Job's condition
// as generic detail rather than losing it.
func TestReconcileUnattributedPolicyFailureRelaysJobCondition(t *testing.T) {
	ctx := context.Background()
	ds := newOSRMDataset()

	h := setup(t, ds, policyFailedJob(ds))

	outcome, err := h.Reconcile(ctx, ds)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if outcome.Phase != JobFailed {
		t.Errorf("phase = %q, want %q", outcome.Phase, JobFailed)
	}
	if !strings.Contains(outcome.FailureDetail, batchv1.JobReasonPodFailurePolicy) {
		t.Errorf("FailureDetail = %q, want the PodFailurePolicy condition relayed", outcome.FailureDetail)
	}
}
