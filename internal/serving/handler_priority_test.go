package serving

import (
	"context"
	"testing"
)

// testPriorityClass is the PriorityClass name the priority tests set and clear.
const testPriorityClass = "routing-critical"

// P18: a priorityClassName edit is serving config — it rolls the same serving
// Deployment's pod template in place through the apply, never creating a second one.
func TestReconcilePriorityClassNameEditRollsDeploymentInPlace(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()

	// The deployment already serves, at the cluster's default pod priority.
	h := setup(t, dep, ds, seededServingDeployment(t, dep, ds))

	dep.Spec.Serving.PriorityClassName = testPriorityClass
	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	assertRolledInPlace(ctx, t, h, dep)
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
