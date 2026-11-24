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
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/serving"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ---------------------------------------------------------------------------
// The status half of the scale subresource: the live pod count and the selector
// an autoscaler reads back off the OSRMDeployment.
// ---------------------------------------------------------------------------

// assertScaleStatus asserts both status fields the scale subresource reads:
// status.replicas against the live pod count, status.selector against the labels the
// serving pods actually carry.
func assertScaleStatus(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment,
	wantReplicas int32) {
	t.Helper()
	got := getDeploy(t, c, dep)
	if got.Status.Replicas != wantReplicas {
		t.Errorf("status.replicas = %d, want %d", got.Status.Replicas, wantReplicas)
	}
	wantSelector := osrmv1alpha1.DeploymentSelector(dep.Name)
	if got.Status.Selector != wantSelector {
		t.Errorf("status.selector = %q, want %q", got.Status.Selector, wantSelector)
	}
}

// servingDesiredReplicas returns the replica count the operator asserted on the live
// serving Deployment.
func servingDesiredReplicas(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) int32 {
	t.Helper()
	deploy := &appsv1.Deployment{}
	if err := c.Get(context.Background(),
		types.NamespacedName{Name: serving.GetServingName(dep), Namespace: dep.Namespace}, deploy); err != nil {
		t.Fatalf("get serving Deployment: %v", err)
	}
	return serving.DesiredReplicas(deploy)
}

// P23: the scale subresource is part of the API, not a feature of autoscaling, so an
// ordinary pass with no autoscaling block writes both status fields. The live count
// (3) differs from the desired one (4) on purpose: status.replicas reports pods that
// exist, never the count the spec asks for.
func TestDeployScaleStatusWrittenWithoutAutoscaling(t *testing.T) {
	dep := unitOSRMDeployment()
	// No autoscaling block: the fixture leaves spec.serving.autoscaling unset.
	dep.Spec.Serving.Replicas = ptr.To(int32(4))
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 4, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           3,
		UpdatedReplicas:    3,
		AvailableReplicas:  3,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	assertScaleStatus(t, c, dep, 3)
}

// P23b records a decision rather than guarding a branch: a conflict returns at step 3,
// so no step-4 writer runs at all and the values an earlier pass recorded stand.
// Publishing a foreign object's counts would report someone else's pods. Nothing in
// the current structure can violate this — the row would pass with the scale status
// written anywhere in step 4 — so it is documentation, not coverage. The row that
// covers the step-4 guard is TestDeployScaleStatusKeptWhenNothingIsApplied.
func TestDeployScaleStatusKeptOnDeploymentConflict(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	dep.Status.Replicas = 3
	dep.Status.Selector = osrmv1alpha1.DeploymentSelector(dep.Name)
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: serving.GetServingName(dep), Namespace: dep.Namespace},
	}

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, foreign).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDeploymentConflict)
	assertScaleStatus(t, c, dep, 3)
}

// The step-4 guard: a pass that reaches step 4 having applied nothing — the target is
// still building and nothing is served — leaves the recorded scale status alone. There
// is no live Deployment to read a count from, and zeroing the fields would tell an
// autoscaler this deployment has no pods while its pods are serving.
func TestDeployScaleStatusKeptWhenNothingIsApplied(t *testing.T) {
	dep := unitOSRMDeployment()
	// Recorded by an earlier pass, when the serving Deployment was applied.
	dep.Status.Replicas = 3
	dep.Status.Selector = osrmv1alpha1.DeploymentSelector(dep.Name)
	// The target exists and is still compiling, so the serving pass applies nothing.
	target := ownedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), target).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDatasetNotReady)
	assertNoServingDeployment(t, c, dep)
	assertScaleStatus(t, c, dep, 3)
}

// P21: a CR last reconciled before the two fields existed gains them on its next pass
// and nothing else about it moves. The first pass reaches the steady state this
// operator keeps; blanking the two fields then reproduces the older shape exactly.
func TestDeployPreExistingCRGainsOnlyScaleStatus(t *testing.T) {
	ctx := context.Background()
	dep := unitOSRMDeployment()
	ds := builtDataset(dep)
	markServed(dep, ds)
	live := liveServingDeployment(dep, ds, 1, rolledOutStatus())

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("steady-state pass: %v", err)
	}
	pre := getDeploy(t, c, dep)
	pre.Status.Replicas = 0
	pre.Status.Selector = ""
	if err := c.Status().Update(ctx, pre); err != nil {
		t.Fatalf("blanking the scale status: %v", err)
	}

	if _, err := reconcileDeploy(t, r, dep); err != nil {
		t.Fatalf("upgrade pass: %v", err)
	}

	assertScaleStatus(t, c, dep, 1)
	got := getDeploy(t, c, dep)
	got.Status.Replicas = 0
	got.Status.Selector = ""
	if !reflect.DeepEqual(got.Status, pre.Status) {
		t.Errorf("status outside the two scale fields changed:\n got %+v\nwant %+v", got.Status, pre.Status)
	}
}

// P6: the Deployment's replica count is asserted from spec.serving.replicas on every
// pass, whoever last wrote that field. The operator never reads its own
// status.replicas back into the spec, so a stale status count never reaches a pod.
func TestDeployReplicasFollowSpecOnEveryPass(t *testing.T) {
	dep := unitOSRMDeployment()
	dep.Spec.Serving.Replicas = ptr.To(int32(4))
	ds := builtDataset(dep)
	markServed(dep, ds)
	// A count an earlier pass recorded, left behind by a scale-down since.
	dep.Status.Replicas = 9
	live := liveServingDeployment(dep, ds, 4, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           2,
		UpdatedReplicas:    2,
		AvailableReplicas:  2,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()
	r := newDeployReconciler(c, s, rec)

	for pass := 1; pass <= 2; pass++ {
		if _, err := reconcileDeploy(t, r, dep); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if got := servingDesiredReplicas(t, c, dep); got != 4 {
			t.Errorf("pass %d: serving Deployment spec.replicas = %d, want the spec's 4", pass, got)
		}
	}
	assertScaleStatus(t, c, dep, 2)
}

// P22: a scale write bumps metadata.generation, which re-arms a persisted SwapFailed
// verdict — the swap the previous pass gave up on is applied again. That is the
// accepted cost of putting the autoscaler on the CR, recorded in proposal 0006, not a
// defect: the retry stalls and reverts once per progress deadline, and traffic stays
// up throughout. The test pins the behaviour so the trade-off reads as a choice.
//
// The fake client does not move the generation on a spec write, so the bump is applied
// by hand here and this row cannot tell a scale write from any other spec edit. That a
// scale write really moves the generation is proven against a real API server by the
// envtest spec in osrmdeployment_scale_api_test.go; this row pins what the controller
// does once the generation has moved.
func TestDeployScaleWriteReArmsPersistedSwapFailed(t *testing.T) {
	dep, servedDS, _ := swapFixture()
	targetDS := builtDataset(dep)
	markSwapFailed(dep)
	// The autoscaler wrote spec.serving.replicas through the scale subresource: a
	// spec write, so the generation moves past the one the verdict was recorded at.
	dep.Spec.Serving.Replicas = ptr.To(int32(9))
	dep.Generation = verdictGeneration + 1
	live := liveServingDeployment(dep, servedDS, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999, Replicas: 1, UpdatedReplicas: 0, AvailableReplicas: 1,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, targetDS, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if ref := servingSnapshotRef(t, c, dep); ref != snapshot.GetSnapshotName(targetDS.Name) {
		t.Errorf("apply payload snapshot = %q, want the target's %q -- a scale write moves "+
			"the generation, which re-arms the verdict", ref, snapshot.GetSnapshotName(targetDS.Name))
	}
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonRollingOut)
	if got := servingDesiredReplicas(t, c, dep); got != 9 {
		t.Errorf("serving Deployment spec.replicas = %d, want the scaled 9", got)
	}
	assertScaleStatus(t, c, dep, 1)
}
