package compiler

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrCompileJobConflict means a Job with the compile Job's name already exists but is not
// owned by this OSRMDataset — the operator won't adopt a resource it doesn't control.
var ErrCompileJobConflict = errors.New("compile job exists but is not owned by OSRMDataset")

// JobPhase is the terminal-or-running state of the compile Job, derived from its
// conditions rather than the raw succeeded/failed pod counts.
type JobPhase string

const (
	JobRunning        JobPhase = "Running"
	JobSucceeded      JobPhase = "Succeeded"
	JobFailed         JobPhase = "Failed"
	JobSourceNotFound JobPhase = "SourceNotFound"
	// JobCompileOOMKilled means the compile container was killed for exceeding
	// the memory limit the dataset spec itself sets — permanent until the user
	// raises spec.job.resources.limits.memory on a new dataset.
	JobCompileOOMKilled JobPhase = "CompileOOMKilled"
)

// JobOutcome pairs the compile Job's phase with the failure detail the caller
// needs to build a diagnosable condition message.
type JobOutcome struct {
	Phase JobPhase
	// FailureDetail relays the Job's own Failed condition as "Reason: Message"
	// (e.g. "BackoffLimitExceeded: Job has reached the specified backoff limit")
	// when Phase is JobFailed; empty for every other phase, which carries its
	// own fixed meaning.
	FailureDetail string
}

type CompilerHandler struct {
	k8s *k8sHandler
}

func New(c client.Client, uncached client.Reader, s *runtime.Scheme) *CompilerHandler {
	return &CompilerHandler{newK8sHandler(c, uncached, s)}
}

// Reconcile ensures the compile Job exists and reports its outcome. When the Job is
// missing it is created and JobRunning is returned; otherwise the outcome is read
// from the Job's conditions so that a failed compile is surfaced rather than
// looping forever.
func (c *CompilerHandler) Reconcile(ctx context.Context, ds *v1alpha1.OSRMDataset) (JobOutcome, error) {
	key := client.ObjectKey{Name: GetCompileJobName(ds.Name), Namespace: ds.Namespace}

	job, exists, err := c.k8s.getJob(ctx, key)
	if err != nil {
		return JobOutcome{}, fmt.Errorf("retrieving compile job: %w", err)
	}

	if exists {
		if !metav1.IsControlledBy(job, ds) {
			return JobOutcome{}, ErrCompileJobConflict
		}
		return c.jobOutcome(ctx, job)
	}

	if _, err := c.k8s.createCompileJob(ctx, ds); err != nil {
		return JobOutcome{}, fmt.Errorf("creating compile job: %w", err)
	}

	return JobOutcome{Phase: JobRunning}, nil
}

// ReclaimPods deletes the finished compile Job's pods, releasing the build PVC
// they pin: Kubernetes holds kubernetes.io/pvc-protection on a PVC for as long as
// a pod references it, whatever the pod's phase, so the PVC the controller already
// deleted cannot finalize until these are gone. The Job object itself is left for
// its TTL, so a finished build stays visible and alertable.
//
// Ownership is verified at both levels before anything is deleted, because a
// delete cannot be taken back: the job-name label is client-forgeable, so a
// labeled pod the Job does not control — forged, or left by an earlier same-name
// Job incarnation — must not be destroyed (ADR-0008's verify-before-adopt rule,
// the same reason newestFailedPod checks it).
//
// Reports whether pods remain to be reclaimed. A delete only asks a pod to go: one
// can sit Terminating while it still pins the volume, so the caller comes back
// until a pass finds none left.
//
// Called only once a dataset is terminal, which is what makes deleting a failed pod
// safe: its termination state has already been attributed into the dataset's
// condition (see attributePolicyFailure).
func (c *CompilerHandler) ReclaimPods(ctx context.Context, ds *v1alpha1.OSRMDataset) (bool, error) {
	key := client.ObjectKey{Name: GetCompileJobName(ds.Name), Namespace: ds.Namespace}

	job, exists, err := c.k8s.getJob(ctx, key)
	if err != nil {
		return false, fmt.Errorf("retrieving compile job: %w", err)
	}
	if !exists || !metav1.IsControlledBy(job, ds) {
		return false, nil
	}

	pods, err := c.k8s.listJobPods(ctx, job)
	if err != nil {
		return false, fmt.Errorf("listing compile job pods: %w", err)
	}
	owned := podsControlledBy(job, pods)
	if len(owned) == 0 {
		return false, nil
	}

	if err := c.k8s.deleteJobPods(ctx, owned); err != nil {
		return false, err
	}
	return true, nil
}

// podsControlledBy returns only the pods the Job controller-owns.
func podsControlledBy(job *batchv1.Job, pods []corev1.Pod) []corev1.Pod {
	owned := make([]corev1.Pod, 0, len(pods))
	for i := range pods {
		if metav1.IsControlledBy(&pods[i], job) {
			owned = append(owned, pods[i])
		}
	}
	return owned
}

// jobOutcome maps a Job's conditions to a JobOutcome. A Job is terminal only when
// it carries a JobComplete or JobFailed condition set to True; otherwise it is
// still running. A JobFailed condition stamped with reason PodFailurePolicy means
// one of the Job's fail-fast rules fired; which one is attributed from the failed
// pod's container termination states, since every rule shares that Job reason.
func (c *CompilerHandler) jobOutcome(ctx context.Context, job *batchv1.Job) (JobOutcome, error) {
	cond := finishedJobCondition(job)
	switch {
	case cond == nil:
		return JobOutcome{Phase: JobRunning}, nil
	case cond.Type == batchv1.JobComplete:
		return JobOutcome{Phase: JobSucceeded}, nil
	case cond.Reason == batchv1.JobReasonPodFailurePolicy:
		phase, err := c.attributePolicyFailure(ctx, job)
		if err != nil {
			return JobOutcome{}, err
		}
		if phase != JobFailed {
			return JobOutcome{Phase: phase}, nil
		}
		// Unattributable — fall through to the generic failure with the Job's
		// own condition relayed, so the cause is not silently dropped.
	}
	return JobOutcome{Phase: JobFailed, FailureDetail: jobFailureDetail(cond)}, nil
}

// attributePolicyFailure names which fail-fast rule failed the Job by reading the
// newest failed pod's container termination states: with backoffLimit retries,
// earlier transient failures leave older failed pods behind, and the pod that
// tripped a FailJob rule is always the most recently created. Returns JobFailed
// when no failed pod survives to attribute from (e.g. deleted post-mortem).
func (c *CompilerHandler) attributePolicyFailure(ctx context.Context, job *batchv1.Job) (JobPhase, error) {
	pods, err := c.k8s.listJobPods(ctx, job)
	if err != nil {
		return "", fmt.Errorf("listing compile job pods: %w", err)
	}

	pod := newestFailedPod(job, pods)
	if pod == nil {
		return JobFailed, nil
	}
	return classifyFailedPod(pod), nil
}

// newestFailedPod returns the most recently created pod in the Failed phase that
// this Job controller-owns, or nil when none is. Ownership is verified because
// the job-name label alone is client-forgeable (ADR-0008's verify-before-adopt
// rule): a labeled pod the Job does not control — forged, or left behind by an
// earlier same-name Job incarnation — must never drive failure attribution.
func newestFailedPod(job *batchv1.Job, pods []corev1.Pod) *corev1.Pod {
	var newest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodFailed || !metav1.IsControlledBy(pod, job) {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&pod.CreationTimestamp) {
			newest = pod
		}
	}
	return newest
}

// classifyFailedPod maps a failed build pod's container termination states to a
// phase: the download initContainer's dedicated exit code means the dated source
// extract does not exist, and a compile container OOM kill means the spec's own
// memory limit was exceeded. Anything else stays a generic failure.
func classifyFailedPod(pod *corev1.Pod) JobPhase {
	if term := containerTermination(pod.Status.InitContainerStatuses, downloadContainerName); term != nil &&
		term.ExitCode == sourceNotFoundExitCode {
		return JobSourceNotFound
	}
	// Accept either the OOMKilled reason or a bare exit 137: cgroup-v1 nodes and
	// some runtimes report reason "Error" with 137 for the same memory-limit kill.
	if term := containerTermination(pod.Status.ContainerStatuses, compileContainerName); term != nil &&
		(term.Reason == oomKilledTerminationReason || term.ExitCode == oomKilledExitCode) {
		return JobCompileOOMKilled
	}
	return JobFailed
}

// containerTermination returns the named container's terminated state, or nil if
// the container is absent or not terminated.
func containerTermination(statuses []corev1.ContainerStatus,
	name string) *corev1.ContainerStateTerminated {
	for _, status := range statuses {
		if status.Name == name {
			return status.State.Terminated
		}
	}
	return nil
}

// finishedJobCondition returns the Job's first True JobComplete or JobFailed
// condition, or nil while the Job is still running.
func finishedJobCondition(job *batchv1.Job) *batchv1.JobCondition {
	for i, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		if cond.Type == batchv1.JobComplete || cond.Type == batchv1.JobFailed {
			return &job.Status.Conditions[i]
		}
	}
	return nil
}

// jobFailureDetail renders a Failed condition as "Reason: Message", dropping
// whichever half is empty.
func jobFailureDetail(cond *batchv1.JobCondition) string {
	switch {
	case cond.Reason != "" && cond.Message != "":
		return fmt.Sprintf("%s: %s", cond.Reason, cond.Message)
	case cond.Reason != "":
		return cond.Reason
	default:
		return cond.Message
	}
}
