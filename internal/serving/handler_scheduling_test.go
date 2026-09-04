package serving

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Clearing the serving scheduling pair must actually unpin the pods: the builder
// omits the fields rather than asserting empty collections, so the SSA apply
// releases the operator's ownership and the live pod template drops both fields.
func TestReconcileClearedSchedulingUnpinsDeployment(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.NodeSelector, dep.Spec.Serving.Tolerations = servingSchedulingPair()

	h := setup(t, dep, ds)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live := &appsv1.Deployment{}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if len(live.Spec.Template.Spec.NodeSelector) == 0 || len(live.Spec.Template.Spec.Tolerations) == 0 {
		t.Fatal("first apply must pin the pod template with the scheduling pair")
	}

	// The user clears the pair; the next apply must remove both fields.
	dep.Spec.Serving.NodeSelector = nil
	dep.Spec.Serving.Tolerations = nil

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	if got := live.Spec.Template.Spec.NodeSelector; len(got) != 0 {
		t.Errorf("nodeSelector = %v, want removed after the pair is cleared", got)
	}
	if got := live.Spec.Template.Spec.Tolerations; len(got) != 0 {
		t.Errorf("tolerations = %v, want removed after the pair is cleared", got)
	}
}
