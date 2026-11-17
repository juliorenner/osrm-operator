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
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ---------------------------------------------------------------------------
// The autoscaler the operator owns: what a conflict on it reports, and what a
// pass with autoscaling on leaves alone.
// ---------------------------------------------------------------------------

// enableAutoscaling sets the autoscaling block and the CPU request admission
// requires beside it, mirroring the serving package's fixture helper.
func enableAutoscaling(dep *osrmv1alpha1.OSRMDeployment, minReplicas, maxReplicas int32) {
	dep.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
	dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
	}
}

// foreignAutoscaler holds the generated autoscaler name without the OSRMDeployment's
// owner reference.
func foreignAutoscaler(dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "something-else"},
			MaxReplicas: 99,
		},
	}
}

// getAutoscaler fetches the autoscaler of the generated name.
func getAutoscaler(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
	t.Helper()
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	key := types.NamespacedName{Name: serving.GetAutoscalerName(dep), Namespace: dep.Namespace}
	if err := c.Get(context.Background(), key, hpa); err != nil {
		t.Fatalf("get HorizontalPodAutoscaler: %v", err)
	}
	return hpa
}

// P10: a foreign autoscaler holding the generated name is a conflict — Ready=False
// with a warning event and the terminal poll. The rest of the pass still runs,
// because the conflict is an outcome field rather than a sentinel: the scale status
// is written and the dataset state is still reported.
func TestDeployAutoscalerConflict(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 2, 10)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignAutoscaler(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	// The message has to name the object the user must remove or rename.
	if msg := deployReadyCondition(t, c, dep).Message; !strings.Contains(msg, serving.GetAutoscalerName(dep)) {
		t.Errorf("Ready message = %q, should name the autoscaler %q", msg, serving.GetAutoscalerName(dep))
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should mention %q", e, EventAutoscalerConflict)
	}
	// The pass completed: step 4 still ran, so a swap is never blocked by a
	// contended autoscaler.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertScaleStatus(t, c, dep, 1)
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// P10b: with autoscaling unset the operator wants no autoscaler, so a foreign object
// of the same name reports nothing and stays untouched.
func TestDeployForeignAutoscalerWithoutAutoscalingIsIgnored(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignAutoscaler(dep)).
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
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}

// P1: an ordinary deployment declares no autoscaling, so a full pass creates no
// autoscaler of its own.
func TestDeployWithoutAutoscalingCreatesNoAutoscaler(t *testing.T) {
	dep, ds, live := servedFixture()

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	list := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := c.List(context.Background(), list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("list autoscalers: %v", err)
	}
	if len(list.Items) != 0 {
		t.Errorf("autoscalers = %d, want none without spec.serving.autoscaling", len(list.Items))
	}
}

// The operator never writes its own spec. Autoscaling on, replicas left unset — the
// pass must not seed a count into spec.serving.replicas, because the autoscaler owns
// that field through the scale subresource and a second writer would fight it. (The
// serving pass's own row for "nothing served yet, so no autoscaler" is one layer down,
// in the serving package.)
func TestDeployAutoscalingSeedsNothingIntoSpecReplicas(t *testing.T) {
	dep, ds, live := servedFixture()
	enableAutoscaling(dep, 3, 9)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := getDeploy(t, c, dep).Spec.Serving.Replicas; got != nil {
		t.Errorf("spec.serving.replicas = %d, want unset — the operator writes no spec field", *got)
	}
}

// P5: enabling autoscaling on a live deployment leaves the pod count alone. The
// Deployment keeps the six pods the spec asks for, not the autoscaler's floor of two.
func TestDeployEnablingAutoscalingKeepsTheReplicaCount(t *testing.T) {
	dep, ds, live := servedFixture()
	dep.Spec.Serving.Replicas = ptr.To(int32(6))
	enableAutoscaling(dep, 2, 10)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := servingDesiredReplicas(t, c, dep); got != 6 {
		t.Errorf("serving Deployment replicas = %d, want 6", got)
	}
	if got := ptr.Deref(getAutoscaler(t, c, dep).Spec.MinReplicas, 0); got != 2 {
		t.Errorf("autoscaler minReplicas = %d, want 2", got)
	}
}

// Both signals can be live on one pass: something is served, the next target failed to
// build, and a foreign autoscaler holds the generated name. Only one warning event is
// emitted per pass, and it must be the conflict — the same failure the Ready condition
// reports, so the two never name different causes. The target failure is still carried
// by DatasetUpToDate.
func TestDeployAutoscalerConflictLeadsTheTargetWarning(t *testing.T) {
	dep, servedDS, live := servedFixture()
	enableAutoscaling(dep, 2, 10)
	// The spec now targets a new dataset identity, whose build failed terminally.
	retargetDatasetSpec(dep)
	failed := failedDataset(dep)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), servedDS, failed, live,
			foreignAutoscaler(dep)).
		Build()

	if _, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	assertDatasetUpToDate(t, c, dep, metav1.ConditionFalse, osrmv1alpha1.DeployReasonTargetDatasetFailed)
	e := drainEvent(rec)
	if !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should be the %q warning", e, EventAutoscalerConflict)
	}
	if strings.Contains(e, string(EventDatasetFailed)) {
		t.Errorf("event %q names the target failure while Ready names the conflict", e)
	}
}

// The precedence that matters, and the one the other rows do not reach: a foreign
// autoscaler while the rollout is genuinely down. Every other fixture here has a
// healthy rollout, so they would still pass with the conflict checked after the
// serving verdict — this one would not.
//
// The conflict wins deliberately. Unavailable is a state the cluster recovers from on
// its own and a watch delivers the recovery; a contended autoscaler recovers only
// when a human removes or renames the object, and nothing else reports it. The cost is
// real and is the reason this row exists rather than being left implicit: while the
// conflict stands, Ready stops saying that no replicas are available, so the
// traffic-down signal is hidden behind it and has to be read off the serving
// Deployment instead.
func TestDeployAutoscalerConflictLeadsAnUnavailableRollout(t *testing.T) {
	dep := unitOSRMDeployment()
	enableAutoscaling(dep, 2, 10)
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
			foreignAutoscaler(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	if e := drainEvent(rec); !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should mention %q", e, EventAutoscalerConflict)
	}
	// The serving state is still readable where it actually lives, so the hidden
	// Ready reason is a reporting choice rather than lost information.
	if got := getAutoscaler(t, c, dep); got.Spec.MaxReplicas != 99 {
		t.Errorf("foreign autoscaler was written to: %+v", got.Spec)
	}
}
