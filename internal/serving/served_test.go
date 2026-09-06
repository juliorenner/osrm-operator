package serving

import (
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	appsv1 "k8s.io/api/apps/v1"
)

// newTargetDataset is the dataset the deployment's spec currently targets, at the
// deterministic name the controller would mint for it.
func newTargetDataset(dep *osrmv1alpha1.OSRMDeployment) *osrmv1alpha1.OSRMDataset {
	ds := newBuiltDataset()
	ds.Name = dataset.GetTargetDatasetName(dep)
	ds.UID = "target-uid"
	return ds
}

// liveDeployment is the serving Deployment as the builder renders it for ds, with a
// caller-chosen rollout status. Built objects carry generation 0, so a status at one
// replica across the board reads as a complete rollout.
func liveDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	status appsv1.DeploymentStatus) *appsv1.Deployment {
	t.Helper()
	live := buildDeployment(t, dep, ds)
	live.Status = status
	return live
}

var (
	completeRollout   = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	incompleteRollout = appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}
)

func TestResolveServedDatasetFromLiveTemplate(t *testing.T) {
	dep := newDeployment()
	owned := []osrmv1alpha1.OSRMDataset{*newBuiltDataset()}
	live := liveDeployment(t, dep, &owned[0], completeRollout)

	if got := ResolveServedDataset(dep, owned, live); got != &owned[0] {
		t.Errorf("served = %v, want the dataset the live template restores from", got)
	}
}

func TestResolveServedDatasetFallsBackToRecordedStatus(t *testing.T) {
	dep := newDeployment()
	owned := []osrmv1alpha1.OSRMDataset{*newBuiltDataset()}

	if got := ResolveServedDataset(dep, owned, nil); got != nil {
		t.Errorf("nothing recorded and no Deployment must resolve to nil, got %q", got.Name)
	}

	dep.Status.Served.Dataset = owned[0].Name
	if got := ResolveServedDataset(dep, owned, nil); got != &owned[0] {
		t.Errorf("served = %v, want the recorded dataset when the Deployment is gone", got)
	}

	dep.Status.Served.Dataset = "deleted-generation"
	if got := ResolveServedDataset(dep, owned, nil); got != nil {
		t.Errorf("a recorded dataset that no longer exists must resolve to nil, got %q", got.Name)
	}
}

func TestResolveServedDatasetIgnoresForeignDeployment(t *testing.T) {
	dep := newDeployment()
	owned := []osrmv1alpha1.OSRMDataset{*newBuiltDataset()}
	foreign := liveDeployment(t, dep, &owned[0], completeRollout)
	foreign.OwnerReferences = nil

	if got := ResolveServedDataset(dep, owned, foreign); got != nil {
		t.Errorf("a Deployment the OSRMDeployment does not control must not resolve, got %q", got.Name)
	}
}

// Mid-swap the template already restores from the target while the old ReplicaSet
// still serves the previous dataset: the target only counts as served once its
// rollout is complete.
func TestResolveServedDatasetGatesTargetOnRolloutCompletion(t *testing.T) {
	dep := newDeployment()
	owned := []osrmv1alpha1.OSRMDataset{*newBuiltDataset(), *newTargetDataset(dep)}
	served, target := &owned[0], &owned[1]
	dep.Status.Served.Dataset = served.Name

	if got := ResolveServedDataset(dep, owned, liveDeployment(t, dep, target, incompleteRollout)); got != served {
		t.Errorf("served = %v during an incomplete rollout, want the recorded dataset", got)
	}
	if got := ResolveServedDataset(dep, owned, liveDeployment(t, dep, target, completeRollout)); got != target {
		t.Errorf("served = %v after a complete rollout, want the target", got)
	}
}

func TestTemplateRestoresFrom(t *testing.T) {
	dep := newDeployment()
	served, target := newBuiltDataset(), newTargetDataset(dep)
	live := liveDeployment(t, dep, served, completeRollout)

	if TemplateRestoresFrom(nil, served) {
		t.Error("no Deployment must mean no rollout toward anything")
	}
	if !TemplateRestoresFrom(live, served) {
		t.Error("the template restores from the served dataset's snapshot")
	}
	if TemplateRestoresFrom(live, target) {
		t.Error("the template does not restore from the target's snapshot")
	}
}
