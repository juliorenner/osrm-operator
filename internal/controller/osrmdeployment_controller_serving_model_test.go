package controller

import (
	"context"
	"slices"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/dataset"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// servedFixture is the steady-state seed: the deployment serves its target dataset
// (built; live Deployment rolled out at 1 replica; served* recorded) and nothing
// is pending. Tests edit the spec on top of it to exercise one edit class.
func servedFixture() (dep *osrmv1alpha1.OSRMDeployment, servedDS *osrmv1alpha1.OSRMDataset,
	live *appsv1.Deployment) {
	dep = unitOSRMDeployment()
	servedDS = builtDataset(dep)
	live = liveServingDeployment(dep, servedDS, 1, rolledOutStatus())
	markServed(dep, servedDS)
	return dep, servedDS, live
}

func servingCommand(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) []string {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return deploy.Spec.Template.Spec.Containers[0].Command
}

func datasetCount(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) int {
	t.Helper()
	list := &osrmv1alpha1.OSRMDatasetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list datasets: %v", err)
	}
	return len(list.Items)
}

// A loadMode edit is serving config: it moves the pod command in place and mints
// no dataset, so the deployment stays up to date on the one it already serves.
func TestDeployLoadModeEditRollsInPlace(t *testing.T) {
	dep, servedDS, live := servedFixture()
	dep.Spec.Serving.LoadMode = osrmv1alpha1.LoadModeMmap

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cmd := servingCommand(t, c, dep); !slices.Contains(cmd, "--mmap=true") {
		t.Errorf("command = %v, want --mmap=true after the loadMode edit", cmd)
	}
	if n := datasetCount(t, c, dep); n != 1 {
		t.Errorf("datasets = %d, want 1 (a loadMode edit never mints a dataset)", n)
	}
	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("apply payload snapshot = %q, want still the served dataset's %q",
			ref, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
}

// An algorithm edit is dataset intent: it mints a new dataset through the ordinary
// create-and-swap path, and until that dataset is built the pods keep serving the
// old dataset with the old dataset's algorithm flag.
func TestDeployAlgorithmEditMintsDatasetAndKeepsServing(t *testing.T) {
	ctx := context.Background()
	dep, servedDS, live := servedFixture()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	target := &osrmv1alpha1.OSRMDataset{}
	if err := c.Get(ctx, types.NamespacedName{Name: dataset.GetTargetDatasetName(dep),
		Namespace: dep.Namespace}, target); err != nil {
		t.Fatalf("expected the mld dataset to have been created: %v", err)
	}
	if target.Name == servedDS.Name {
		t.Fatal("the algorithm edit must mint a differently named dataset")
	}
	if target.Spec.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("target algorithm = %q, want %q", target.Spec.Algorithm, osrmv1alpha1.AlgorithmMLD)
	}
	if cmd := servingCommand(t, c, dep); !slices.Equal(cmd[:3], []string{"osrm-routed", "--algorithm", "ch"}) {
		t.Errorf("command = %v, want --algorithm ch (the served dataset's) while the mld build runs", cmd)
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	if got := getDeploy(t, c, dep); got.Status.Served.Algorithm != osrmv1alpha1.AlgorithmCH {
		t.Errorf("status.served.algorithm = %q, want still ch", got.Status.Served.Algorithm)
	}
}

// Once the mld dataset is built and rolled out, the pods run its algorithm flag
// and status.served.algorithm reports it.
func TestDeployAlgorithmSwapCompletionRecordsServedAlgorithm(t *testing.T) {
	dep, servedDS, _ := servedFixture()
	dep.Spec.Dataset.Algorithm = osrmv1alpha1.AlgorithmMLD
	targetDS := builtDataset(dep)
	live := liveServingDeployment(dep, targetDS, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cmd := servingCommand(t, c, dep); !slices.Equal(cmd[:3], []string{"osrm-routed", "--algorithm", "mld"}) {
		t.Errorf("command = %v, want --algorithm mld (the target dataset's)", cmd)
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	got := getDeploy(t, c, dep)
	if got.Status.Served.Dataset != targetDS.Name || got.Status.Served.Algorithm != osrmv1alpha1.AlgorithmMLD {
		t.Errorf("served = %q/%q, want the completed target %q/%q",
			got.Status.Served.Dataset, got.Status.Served.Algorithm, targetDS.Name, osrmv1alpha1.AlgorithmMLD)
	}
}
