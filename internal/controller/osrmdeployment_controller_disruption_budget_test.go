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
	"github.com/juliorenner/osrm-operator/internal/serving"

	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ---------------------------------------------------------------------------
// The PodDisruptionBudget the operator owns: what a conflict on it reports, and
// which conflict leads when both stand at once.
// ---------------------------------------------------------------------------

const (
	// fixtureMinAvailable is the budget every fixture sets, in pods.
	fixtureMinAvailable int32 = 1

	// foreignBudgetBound is what a foreign budget asserts: a floor holding every
	// pod, which is both something the operator never writes and plain to read in a
	// failure message.
	foreignBudgetBound = "100%"
)

// enableDisruptionBudget sets a minAvailable budget and the replica count admission
// requires above it, mirroring the serving package's fixture helper.
func enableDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) {
	dep.Spec.Serving.DisruptionBudget = &osrmv1alpha1.DisruptionBudgetSpec{
		MinAvailable: ptr.To(intstr.FromInt32(fixtureMinAvailable)),
	}
	dep.Spec.Serving.Replicas = ptr.To(fixtureMinAvailable + 1)
}

// foreignDisruptionBudget holds the generated budget name without the
// OSRMDeployment's owner reference.
func foreignDisruptionBudget(dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name: serving.GetDisruptionBudgetName(dep), Namespace: dep.Namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromString(foreignBudgetBound)),
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "something-else"}},
		},
	}
}

// budgetBound renders a PodDisruptionBudget bound for comparison, "<unset>" when the
// field is absent.
func budgetBound(bound *intstr.IntOrString) string {
	if bound == nil {
		return "<unset>"
	}
	return bound.String()
}

// getDisruptionBudget fetches the budget of the generated name.
func getDisruptionBudget(t *testing.T, c client.Client,
	dep *osrmv1alpha1.OSRMDeployment) *policyv1.PodDisruptionBudget {
	t.Helper()
	pdb := &policyv1.PodDisruptionBudget{}
	key := types.NamespacedName{Name: serving.GetDisruptionBudgetName(dep), Namespace: dep.Namespace}
	if err := c.Get(context.Background(), key, pdb); err != nil {
		t.Fatalf("get PodDisruptionBudget: %v", err)
	}
	return pdb
}

// A foreign budget holding the generated name is a conflict — Ready=False with a
// warning event and the terminal poll. The rest of the pass still runs, because the
// conflict is an outcome field rather than a sentinel: the scale status is written and
// the dataset state is still reported.
func TestDeployDisruptionBudgetConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	// The message has to name the object the user must remove or rename.
	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, serving.GetDisruptionBudgetName(dep)) {
		t.Errorf("Ready message = %q, should name the disruption budget %q",
			msg, serving.GetDisruptionBudgetName(dep))
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q should mention %q", e, EventDisruptionBudgetConflict)
	}
	// The pass completed: step 4 still ran, so a swap is never blocked by a
	// contended budget.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertScaleStatus(t, c, dep, 1)
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// With the block unset the operator wants no budget, so a foreign object of the
// same name reports nothing and stays untouched.
func TestDeployForeignDisruptionBudgetWithoutTheBlockIsIgnored(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0", result.RequeueAfter)
	}
	assertDeployReadyTrue(t, c, dep)
	if e := drainEvent(rec); e != "" {
		t.Errorf("unexpected event %q", e)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// An ordinary deployment declares no budget, so a full pass creates none of its
// own.
func TestDeployWithoutDisruptionBudgetCreatesNone(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	list := &policyv1.PodDisruptionBudgetList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list disruption budgets: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("disruption budgets = %d, want none without spec.serving.disruptionBudget", len(list.Items))
	}
}

// At the controller layer: the budget is created on a pass that serves, and no
// conflict is reported for an object the operator owns.
func TestDeployDisruptionBudgetIsCreatedAndOwned(t *testing.T) {
	dep, ds, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyTrue(t, c, dep)
	pdb := getDisruptionBudget(t, c, dep)
	if !metav1.IsControlledBy(pdb, dep) {
		t.Error("the created disruption budget must be controller-owned by the OSRMDeployment")
	}
	if got := ptr.Deref(pdb.Spec.MinAvailable, intstr.FromInt32(0)); got.IntValue() != 1 {
		t.Errorf("minAvailable = %v, want 1", got)
	}
}

// Both conflicts can stand on one pass. Ready carries one reason and the pass emits
// one warning event, so the two must name the same object — and the autoscaler leads,
// because a foreign autoscaler is also driving the replica count the operator is
// responsible for, while a foreign budget only misstates the eviction floor.
func TestDeployAutoscalerConflictLeadsTheDisruptionBudgetConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 2, 10)
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live,
			foreignAutoscaler(dep), foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventAutoscalerConflict)
	}
	if strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q names the budget conflict while Ready names the autoscaler", e)
	}
	// One event, so a pass cannot announce two causes for one Ready reason.
	if extra := drainEvent(rec); extra != "" {
		t.Errorf("a second warning event %q was emitted beside the autoscaler conflict", extra)
	}
	// Neither contended object was written.
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign disruption budget was written to: %+v", got.Spec)
	}
}

// ---------------------------------------------------------------------------
// Precedence, and the message that names the right object. The autoscaler has the
// same two rows; these are their budget twins, and they are the only budget rows
// whose fixture is not already healthy.
// ---------------------------------------------------------------------------

// The precedence the other rows do not reach: a foreign budget while the rollout is
// genuinely down. Every other budget fixture has a healthy rollout, so they would
// still pass with the conflict checked after the serving verdict — this one would not.
func TestDeployDisruptionBudgetConflictLeadsAnUnavailableRollout(t *testing.T) {
	dep := unitOSRMDeployment()
	enableDisruptionBudget(dep)
	ds := builtDataset(dep)
	markServed(dep, ds)
	// Serving, but no replica is available: on its own this is Ready=False
	// Unavailable.
	live := liveServingDeployment(dep, ds, 1, appsv1.DeploymentStatus{
		ObservedGeneration: 999,
		Replicas:           1,
		UpdatedReplicas:    1,
		AvailableReplicas:  0,
	})

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live,
			foreignDisruptionBudget(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if got := getDisruptionBudget(t, c, dep); budgetBound(got.Spec.MinAvailable) != foreignBudgetBound {
		t.Errorf("foreign budget was written to: %+v", got.Spec)
	}
}

// The same precedence against a failed target: Ready names the conflict, and the one
// warning the pass emits is the conflict's, not the target's.
func TestDeployDisruptionBudgetConflictLeadsTheTargetWarning(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableDisruptionBudget(dep)
	// The spec now targets a new dataset identity, whose build failed terminally.
	retargetDatasetSpec(dep)
	failed := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live,
			foreignDisruptionBudget(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonDisruptionBudgetConflict)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventDisruptionBudgetConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventDisruptionBudgetConflict)
	}
	if strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q names the target failure while Ready names the conflict", e)
	}
}

// The conflict must name the budget, not just the object's name. The generated name
// equals the deployment's, and the autoscaler's message carries it too, so asserting
// the name alone cannot tell the two conflicts apart.
func TestDeployDisruptionBudgetConflictMessageNamesTheBudget(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableDisruptionBudget(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, live,
			foreignDisruptionBudget(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, "disruption budget") {
		t.Errorf("Ready message = %q, want it to name the disruption budget", msg)
	}
	if e := drainEvent(rec); !strings.Contains(e, "disruption budget") {
		t.Errorf("event %q should carry the same message naming the budget", e)
	}
}
