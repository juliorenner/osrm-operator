package serving

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// servingDeployment is a serving Deployment at spec generation 2 asking for replicas,
// with status as the Deployment controller last wrote it.
func servingDeployment(replicas int32, status appsv1.DeploymentStatus) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
		Status:     status,
	}
}

// RolloutComplete is the single predicate both the serving phase and the snapshot-GC
// release decision key on: all four conditions at desired means the swap finished;
// anything less — including a freshly applied template with no new-RS pods yet — must
// read as incomplete, or GC could release the snapshot the pods still serve.
func TestRolloutComplete(t *testing.T) {
	tests := []struct {
		name     string
		replicas int32
		status   appsv1.DeploymentStatus
		want     bool
	}{
		{
			"complete: all four conditions at desired", 2,
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2,
			},
			true,
		},
		{
			"incomplete mid-rollout: updated replicas below desired", 2,
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 1, AvailableReplicas: 2,
			},
			false,
		},
		{
			"incomplete: template applied but no new-RS pods yet", 2,
			appsv1.DeploymentStatus{
				ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 0, AvailableReplicas: 2,
			},
			false,
		},
		{
			// Every count is at its desired 0, but no pod ran the template.
			"incomplete: scaled to zero proves no template", 0,
			appsv1.DeploymentStatus{ObservedGeneration: 2},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RolloutComplete(servingDeployment(tt.replicas, tt.status)); got != tt.want {
				t.Errorf("RolloutComplete = %t, want %t (status %+v)", got, tt.want, tt.status)
			}
		})
	}
}

func TestScaledToZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deploy *appsv1.Deployment
		want   bool
	}{
		{"no Deployment applied", nil, false},
		{"applied at 0", servingDeployment(0, appsv1.DeploymentStatus{}), true},
		{"applied at 1", servingDeployment(1, appsv1.DeploymentStatus{}), false},
		{"unset count reads as 1", &appsv1.Deployment{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ScaledToZero(tc.deploy); got != tc.want {
				t.Errorf("ScaledToZero = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestOtherDatasetsUnused(t *testing.T) {
	available := func(n int32) appsv1.DeploymentStatus {
		return appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: n, UpdatedReplicas: n, AvailableReplicas: n}
	}
	for _, tc := range []struct {
		name            string
		deploy          *appsv1.Deployment
		datasetUpToDate bool
		want            bool
	}{
		{"up to date, rollout complete", servingDeployment(1, available(1)), true, true},
		{"up to date, rollout not complete", servingDeployment(1, available(0)), true, false},
		{"rollout complete on a dataset that is not the target", servingDeployment(1, available(1)), false, false},
		{"applied at 0, not up to date", servingDeployment(0, available(0)), false, true},
		{"no Deployment applied", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := OtherDatasetsUnused(tc.deploy, tc.datasetUpToDate); got != tc.want {
				t.Errorf("OtherDatasetsUnused = %t, want %t", got, tc.want)
			}
		})
	}
}

// RolloutStalled must be scoped to the rollout under way, not merely to the
// presence of a timed-out condition: the Deployment controller latches
// ProgressDeadlineExceeded until replica counters move upward, and a template
// repoint momentarily moves them down.
func TestRolloutStalled(t *testing.T) {
	deployment := func(observedGeneration int64, updatedReplicas int32,
		cond *appsv1.DeploymentCondition) *appsv1.Deployment {
		status := appsv1.DeploymentStatus{ObservedGeneration: observedGeneration, UpdatedReplicas: updatedReplicas}
		if cond != nil {
			status.Conditions = []appsv1.DeploymentCondition{*cond}
		}
		return servingDeployment(2, status)
	}
	progressing := func(status corev1.ConditionStatus, reason string) *appsv1.DeploymentCondition {
		return &appsv1.DeploymentCondition{
			Type:   appsv1.DeploymentProgressing,
			Status: status,
			Reason: reason,
		}
	}

	tests := []struct {
		name   string
		deploy *appsv1.Deployment
		want   bool
	}{
		{
			"stalled: timed out, template observed, a pod object exists",
			deployment(2, 1, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			true,
		},
		// All this pins is that zero updated replicas is read as "the timeout may be
		// latched from a previous rollout". It swallows a genuine timeout on the
		// current rollout too: a new ReplicaSet that creates no pods exceeds the
		// progress deadline with UpdatedReplicas still 0, and the swap is left
		// unreverted. Telling the two apart is a design change on the swap path,
		// filed as its own issue; the predicate itself is unchanged by this move.
		{
			"not stalled: zero updated replicas, a latched and a current timeout alike",
			deployment(2, 0, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			false,
		},
		{
			"not stalled: the Deployment has not observed the current template yet",
			deployment(1, 1, progressing(corev1.ConditionFalse, progressDeadlineExceededReason)),
			false,
		},
		{
			"not stalled: still progressing",
			deployment(2, 1, progressing(corev1.ConditionTrue, "ReplicaSetUpdated")),
			false,
		},
		{
			"not stalled: not progressing for an unrelated reason",
			deployment(2, 1, progressing(corev1.ConditionFalse, "ReplicaSetCreateError")),
			false,
		},
		{
			"not stalled: no Progressing condition",
			deployment(2, 1, nil),
			false,
		},
		{
			"not stalled: no serving Deployment at all",
			nil,
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RolloutStalled(tt.deploy); got != tt.want {
				t.Errorf("RolloutStalled = %t, want %t", got, tt.want)
			}
		})
	}
}

// ReplicaFailure relays the Deployment's own ReplicaFailure condition only while it
// is True: a False or absent condition means the Deployment can create its pods.
func TestReplicaFailure(t *testing.T) {
	replicaFailure := func(status corev1.ConditionStatus) appsv1.DeploymentStatus {
		return appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
			Type:    appsv1.DeploymentReplicaFailure,
			Status:  status,
			Reason:  "FailedCreate",
			Message: `pods "osrm-abc-" is forbidden: exceeded quota: serving`,
		}}}
	}

	tests := []struct {
		name   string
		deploy *appsv1.Deployment
		want   string
	}{
		{"True: relayed as reason and message", servingDeployment(2, replicaFailure(corev1.ConditionTrue)),
			`FailedCreate: pods "osrm-abc-" is forbidden: exceeded quota: serving`},
		{"False: nothing to relay", servingDeployment(2, replicaFailure(corev1.ConditionFalse)), ""},
		{"absent: nothing to relay", servingDeployment(2, appsv1.DeploymentStatus{}), ""},
		{"no serving Deployment at all", nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ReplicaFailure(tt.deploy); got != tt.want {
				t.Errorf("ReplicaFailure = %q, want %q", got, tt.want)
			}
		})
	}
}
