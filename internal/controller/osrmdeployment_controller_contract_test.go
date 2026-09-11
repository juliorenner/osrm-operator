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
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Rows of the reconcile contract that the main unit-test file does not pin. Every
// test here is black-box through Reconcile.

// terminallyFailedDataset is an ownedDataset that Finished without becoming
// Ready, with the given failure reason and message on both conditions.
func terminallyFailedDataset(dep *osrmv1alpha1.OSRMDeployment,
	reason osrmv1alpha1.OSRMDatasetConditionReason, message string) *osrmv1alpha1.OSRMDataset {
	ds := ownedDataset(dep)
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionReady), Status: metav1.ConditionFalse,
		Reason: string(reason), Message: message,
	})
	meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
		Type: string(osrmv1alpha1.ConditionFinished), Status: metav1.ConditionTrue,
		Reason: string(reason), Message: message,
	})
	return ds
}

// servingDeploymentOf fetches the live serving Deployment.
func servingDeploymentOf(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *appsv1.Deployment {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: dep.Name, Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return deploy
}

// The relayed OOM failure must name both field paths on both conditions: the
// dataset's own spec.job.resources.limits.memory (relayed verbatim) and the
// deployment-side spec.dataset.job.resources.limits.memory that deployment users edit.
func TestDeployDatasetOOMFailureRelaysBothFieldPaths(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonCompileOOMKilled,
		"Compile job failed: the compile container was OOMKilled by its memory limit; "+
			"raise spec.job.resources.limits.memory")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetFailed)
	for _, cond := range []*metav1.Condition{
		deployReadyCondition(t, c, dep),
		assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed),
	} {
		if !strings.Contains(cond.Message, "spec.job.resources.limits.memory") ||
			!strings.Contains(cond.Message, "spec.dataset.job.resources.limits.memory") {
			t.Errorf("%s message %q should carry both the dataset-side and deployment-side field paths",
				cond.Type, cond.Message)
		}
	}
}

// Non-OOM terminal failures keep the plain relay: the deployment-side resources
// path would be misleading advice for e.g. a missing source extract.
func TestDeployDatasetNonOOMFailureOmitsResourcesPath(t *testing.T) {
	dep := unitOSRMDeployment()
	target := terminallyFailedDataset(dep, osrmv1alpha1.ReasonSourceNotFound, "No source extract found")

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetFailed)
	if msg := deployReadyCondition(t, c, dep).Message; strings.Contains(msg, "spec.dataset.job.resources.limits.memory") {
		t.Errorf("message %q should not append the resources field path for a non-OOM failure", msg)
	}
}

// A same-named Service the OSRMDeployment does not own is never adopted: the pass
// records the conflict on Ready, warns, and polls.
func TestDeployReconcileServiceConflict(t *testing.T) {
	dep := unitOSRMDeployment()
	foreign := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: dep.Name, Namespace: dep.Namespace},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), builtDataset(dep), foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonServiceConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventServiceConflict)) {
		t.Errorf("event %q should mention %q", e, EventServiceConflict)
	}
}

// A persisted SwapFailed verdict only suppresses a swap while something is served.
// With nothing served there is nothing to fall back to, so the built target is
// applied as a first deploy.
func TestDeployNothingServedIgnoresPersistedSwapFailed(t *testing.T) {
	dep := unitOSRMDeployment()
	markSwapFailed(dep)
	target := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(target.Name) {
		t.Errorf("serving snapshot = %q, want the target's %q", got, snapshot.GetSnapshotName(target.Name))
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploying)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
}

// With nothing served and the target still building, the pass applies nothing: a
// live serving Deployment whose dataset no longer exists is left exactly as it is.
func TestDeployBlockedInitialDeployLeavesLiveDeploymentUntouched(t *testing.T) {
	dep := unitOSRMDeployment()
	ghost := &osrmv1alpha1.OSRMDataset{ObjectMeta: metav1.ObjectMeta{Name: "ghost-dataset"}}
	dep.Status.Served.Dataset = ghost.Name
	// Three replicas: an apply would reset them to the spec's default of one.
	live := liveServingDeployment(dep, ghost, 3, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ownedDataset(dep), live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonBuildingDataset)
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(ghost.Name) {
		t.Errorf("serving snapshot = %q, want the untouched %q", got, snapshot.GetSnapshotName(ghost.Name))
	}
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 3 {
		t.Errorf("replicas = %d, want the untouched 3", got)
	}
}

// Recorded status names the target, but the target was deleted by hand and is being
// rebuilt. Nothing resolves as served, so Ready reports the rebuild — while
// DatasetUpToDate, which compares recorded names, still reports True. This pins
// today's contradiction on purpose; fixing it is a deliberate behavior change.
func TestDeployStatusNamingDeletedTargetStaysUpToDate(t *testing.T) {
	dep := unitOSRMDeployment()
	target := ownedDataset(dep) // named, never seeded: deleted by hand
	markServed(dep, target)
	live := liveServingDeployment(dep, target, 3, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	if got := *servingDeploymentOf(t, c, dep).Spec.Replicas; got != 3 {
		t.Errorf("replicas = %d, want the untouched 3 (nothing must be applied)", got)
	}
	assertDatasetExists(t, c, target)
}

// The StorageClass is gone after the target was already built: the target-side
// blocker must still keep the pods on the served dataset. Serving cannot see the
// storage prerequisite in the dataset, so the controller withholds the target.
func TestDeployStorageClassGoneDoesNotSwapToBuiltTarget(t *testing.T) {
	dep, servedDS, live := swapFixture()
	target := builtDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, defaultSnapshotClass(), servedDS, target, live). // no StorageClass
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if got := servingSnapshotRef(t, c, dep); got != snapshot.GetSnapshotName(servedDS.Name) {
		t.Errorf("serving snapshot = %q, want the served dataset's %q", got, snapshot.GetSnapshotName(servedDS.Name))
	}
	assertDeployReadyTrue(t, c, dep)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonStorageClassNotFound)
}
