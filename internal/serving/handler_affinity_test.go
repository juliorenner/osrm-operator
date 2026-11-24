package serving

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// P17: an affinity edit is serving config — it rolls the same serving Deployment's
// pod template in place through the apply, never replacing the object.
func TestReconcileAffinityEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// The deployment already serves, with the operator's default affinity.
	h := setup(t, dep, ds, seededServingDeployment(t, dep, ds))

	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertRolledInPlace(ctx, t, h, dep)
	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the edited one %+v", got, want)
	}
}

// Q4 through the apply: switching from the default to a required-only anti-affinity
// must leave nothing of the preferred list behind on the live object. The edit
// replaces a list the operator owns with an empty one, which a payload-level test
// cannot prove — only a real server-side apply can.
func TestReconcileRequiredAffinityReplacesTheDefaultTerm(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	h := setup(t, dep, ds)
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	live := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	if live == nil || live.PodAntiAffinity == nil ||
		len(live.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("first apply must carry the default preferred term, got %+v", live)
	}

	dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()}
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := appliedDeployment(ctx, t, h, dep).Spec.Template.Spec.Affinity
	want := &corev1.Affinity{PodAntiAffinity: requiredPodAntiAffinity()}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("affinity = %+v, want the required rule alone %+v", got, want)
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
