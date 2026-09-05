package serving

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Clearing spec.serving.resources must actually unbound the pods: the builder omits
// the field rather than asserting an empty requirements struct, so the SSA apply
// releases the operator's ownership and the live container drops both requests and
// limits.
func TestReconcileClearedResourcesUnpinsDeployment(t *testing.T) {
	ctx := context.Background()
	dep, ds := newDeployment(), newBuiltDataset()
	dep.Spec.Serving.Resources = servingResourcesBlock()

	h := setup(t, dep, ds)

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	live := &appsv1.Deployment{}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	container := live.Spec.Template.Spec.Containers[0]
	if len(container.Resources.Requests) == 0 || len(container.Resources.Limits) == 0 {
		t.Fatal("first apply must set the serving container's resources")
	}

	// The user clears the block; the next apply must remove both maps.
	dep.Spec.Serving.Resources = nil

	if _, err := reconcileServing(ctx, t, h, dep, ds); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := h.k8s.client.Get(ctx, key, live); err != nil {
		t.Fatalf("deployment not found: %v", err)
	}
	container = live.Spec.Template.Spec.Containers[0]
	if got := container.Resources.Requests; len(got) != 0 {
		t.Errorf("requests = %v, want removed after the block is cleared", got)
	}
	if got := container.Resources.Limits; len(got) != 0 {
		t.Errorf("limits = %v, want removed after the block is cleared", got)
	}
}
