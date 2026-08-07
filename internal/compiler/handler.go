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
)

type CompilerHandler struct {
	k8s *k8sHandler
}

func New(c client.Client, s *runtime.Scheme) *CompilerHandler {
	return &CompilerHandler{newK8sHandler(c, s)}
}

// Reconcile ensures the compile Job exists and reports its phase. When the Job is
// missing it is created and JobRunning is returned; otherwise the phase is read
// from the Job's conditions so that a failed compile is surfaced rather than
// looping forever.
func (c *CompilerHandler) Reconcile(ctx context.Context, ds *v1alpha1.OSRMDataset) (JobPhase, error) {
	key := client.ObjectKey{Name: GetCompileJobName(ds.Name), Namespace: ds.Namespace}

	job, exists, err := c.k8s.getJob(ctx, key)
	if err != nil {
		return "", fmt.Errorf("retrieving compile job: %w", err)
	}

	if exists {
		if !metav1.IsControlledBy(job, ds) {
			return "", ErrCompileJobConflict
		}
		return jobPhase(job), nil
	}

	if _, err := c.k8s.createCompileJob(ctx, ds); err != nil {
		return "", fmt.Errorf("creating compile job: %w", err)
	}

	return JobRunning, nil
}

// jobPhase maps a Job's conditions to a JobPhase. A Job is terminal only when it
// carries a JobComplete or JobFailed condition set to True; otherwise it is still
// running. A JobFailed condition stamped with reason PodFailurePolicy is our
// download-server-error (404) rule firing — the dated extract is missing, which
// no retry will fix — so it is surfaced distinctly as JobSourceNotFound.
func jobPhase(job *batchv1.Job) JobPhase {
	for _, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}

		switch cond.Type {
		case batchv1.JobComplete:
			return JobSucceeded
		case batchv1.JobFailed:
			if cond.Reason == batchv1.JobReasonPodFailurePolicy {
				return JobSourceNotFound
			}
			return JobFailed
		}
	}
	return JobRunning
}
