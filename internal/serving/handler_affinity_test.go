package serving

import (
	"context"
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// appliedDeployment fetches the serving Deployment the apply pass wrote.
func appliedDeployment(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment) *appsv1.Deployment {
	t.Helper()
	live := &appsv1.Deployment{}
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	return live
}

// assertOneDeployment proves the pass rolled the pod template in place rather than
// replacing the object: the same Deployment, and no second one beside it.
func assertOneDeployment(ctx context.Context, t *testing.T, h *ServingHandler,
	dep *osrmv1alpha1.OSRMDeployment, wantUID string) {
	t.Helper()
	list := &appsv1.DeploymentList{}
	if err := h.k8s.client.List(ctx, list, client.InNamespace(dep.Namespace)); err != nil {
		t.Fatalf("listing deployments: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("deployments = %d, want 1 rolled in place", len(list.Items))
	}
	if got := string(list.Items[0].UID); got != wantUID {
		t.Errorf("deployment UID = %q, want %q — the object was replaced, not rolled", got, wantUID)
	}
}

// P17: an affinity edit is serving config — it rolls the same serving Deployment's
// pod template in place through the apply, never creating a second Deployment.
func TestReconcileAffinityEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	uid := string(appliedDeployment(ctx, t, h, dep).UID)

	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertOneDeployment(ctx, t, h, dep, uid)
	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the edited one %+v", got, want)
	}
}

// Q6: clearing spec.serving.affinity must restore the operator's default — the user
// going back to "unset" is the same input as never having set it.
func TestReconcileClearedAffinityRestoresDefault(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity; !reflect.DeepEqual(
		got, &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}) {
		t.Fatalf("first apply must carry the user's affinity, got %+v", got)
	}

	dep.Spec.Serving.Affinity = nil
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(dep.Name)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the default restored %+v", got, want)
	}
}

// P18: a priorityClassName edit rolls the same serving Deployment in place.
func TestReconcilePriorityClassNameEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	uid := string(appliedDeployment(ctx, t, h, dep).UID)

	dep.Spec.Serving.PriorityClassName = testPriorityClass
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertOneDeployment(ctx, t, h, dep, uid)
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got != testPriorityClass {
		t.Errorf("priorityClassName = %q, want %q", got, testPriorityClass)
	}
}

// Clearing priorityClassName must remove the key from the pod template rather than
// pin an empty string there: the builder omits the field, so the apply releases the
// operator's ownership of it.
func TestReconcileClearedPriorityClassNameLeavesPodTemplate(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.PriorityClassName = testPriorityClass

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got == "" {
		t.Fatal("first apply must set the pod template's priorityClassName")
	}

	dep.Spec.Serving.PriorityClassName = ""
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.PriorityClassName; got != "" {
		t.Errorf("priorityClassName = %q, want removed after it is cleared", got)
	}
}
