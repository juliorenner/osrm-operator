package serving

import (
	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResolveServedDataset returns the OSRMDataset the deployment currently serves, or
// nil when nothing is served yet. The live serving Deployment's pod-template snapshot
// reference is the primary source; status.served.dataset is the fallback when the live
// reference resolves to no owned dataset (e.g. the Deployment was deleted). Both
// resolve against the owned datasets, so a serving payload can never be built from a
// dataset object that no longer exists.
func ResolveServedDataset(dep *v1alpha1.OSRMDeployment, owned []v1alpha1.OSRMDataset,
	live *appsv1.Deployment) *v1alpha1.OSRMDataset {
	if ds := datasetServedByDeployment(dep, owned, live); ds != nil {
		return ds
	}
	return dataset.FindNamed(owned, dep.Status.Served.Dataset)
}

// datasetServedByDeployment maps the live serving Deployment's pod-template snapshot
// reference to the owned dataset it restores from, or nil when the Deployment is
// absent, foreign, or references no owned dataset.
func datasetServedByDeployment(dep *v1alpha1.OSRMDeployment, owned []v1alpha1.OSRMDataset,
	live *appsv1.Deployment) *v1alpha1.OSRMDataset {
	if live == nil || !metav1.IsControlledBy(live, dep) {
		return nil
	}
	snapshotName, ok := ServedSnapshotName(live)
	if !ok {
		return nil
	}
	ds := dataset.FindForSnapshot(owned, snapshotName)
	if ds == nil {
		return nil
	}
	// The pod template repoints to the target at apply time, before any target pod
	// runs; with maxUnavailable 0 the old ReplicaSet keeps serving the previous
	// dataset until the rollout completes. Only a completed rollout makes the
	// template's dataset the served one — until then the caller falls back to the
	// recorded served dataset.
	if ds.Name == dataset.GetTargetDatasetName(dep) && !RolloutComplete(live) {
		return nil
	}
	return ds
}

// TemplateRestoresFrom reports whether deploy's pod template restores from ds's
// VolumeSnapshot — i.e. a rollout toward ds is what is under way. Nil-safe: no
// Deployment means no rollout toward anything.
func TemplateRestoresFrom(deploy *appsv1.Deployment, ds *v1alpha1.OSRMDataset) bool {
	if deploy == nil {
		return false
	}
	name, ok := ServedSnapshotName(deploy)
	return ok && name == snapshot.GetSnapshotName(ds.Name)
}
