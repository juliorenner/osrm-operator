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

// withAutoscaling sets the autoscaling block and the CPU request admission requires
// beside it.
func withAutoscaling(dep *osrmv1alpha1.OSRMDeployment, minReplicas, maxReplicas int32) {
	dep.Spec.Serving.Autoscaling = &osrmv1alpha1.AutoscalingSpec{
		MinReplicas: minReplicas,
		MaxReplicas: maxReplicas,
	}
	dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("2"))},
	}
}

// foreignHPA holds the generated autoscaler name without the OSRMDeployment's owner
// reference.
func foreignHPA(dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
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

// getHPA fetches the autoscaler of the generated name.
func getHPA(t *testing.T, c client.Client, dep *osrmv1alpha1.OSRMDeployment) *autoscalingv2.HorizontalPodAutoscaler {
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
	withAutoscaling(dep, 2, 10)

	s := deployUnitScheme(t)
	rec := events.NewFakeRecorder(10)
	c := deployFakeClientBuilder(s).
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignHPA(dep)).
		Build()

	result, err := reconcileDeploy(t, newDeployReconciler(c, s, rec), dep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != terminalRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, terminalRequeueAfter)
	}
	assertDeployReadyFalse(t, c, dep, osrmv1alpha1.DeployReasonAutoscalerConflict)
	if e := drainEvent(rec); !strings.Contains(e, string(EventAutoscalerConflict)) {
		t.Errorf("event %q should mention %q", e, EventAutoscalerConflict)
	}
	// The pass completed: step 4 still ran, so a swap is never blocked by a
	// contended autoscaler.
	assertDatasetUpToDate(t, c, dep, metav1.ConditionTrue, osrmv1alpha1.DeployReasonUpToDate)
	assertScaleStatus(t, c, dep, 1)
	if got := getHPA(t, c, dep); got.Spec.MaxReplicas != 99 {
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
		WithObjects(dep, wffcStorageClass(), defaultSnapshotClass(), ds, live, foreignHPA(dep)).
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
	if got := getHPA(t, c, dep); got.Spec.MaxReplicas != 99 {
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

// P4: the operator never writes its own spec. Autoscaling on, replicas left unset —
// the pass must not seed a count into spec.serving.replicas, because the autoscaler
// owns that field through the scale subresource and a second writer would fight it.
func TestDeployAutoscalingSeedsNothingIntoSpecReplicas(t *testing.T) {
	dep, ds, live := servedFixture()
	withAutoscaling(dep, 2, 10)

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
	withAutoscaling(dep, 2, 10)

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
	if got := ptr.Deref(getHPA(t, c, dep).Spec.MinReplicas, 0); got != 2 {
		t.Errorf("autoscaler minReplicas = %d, want 2", got)
	}
}
