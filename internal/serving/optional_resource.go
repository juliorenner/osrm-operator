package serving

import (
	"context"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// optionalResource is a serving object that exists only while its spec block is set:
// the autoscaler and the disruption budget. It is what reconcileOptionalResource needs
// to know about one of them, and nothing else.
type optionalResource struct {
	// kind names the object in error messages, e.g. "autoscaler".
	kind string
	name string
	// live is an empty typed object the step reads the live one into.
	live client.Object
	// wanted is whether the spec block that asks for this object is set.
	wanted bool
	// build renders the apply payload. Called only when the object is wanted.
	build func() runtime.ApplyConfiguration
}

// reconcileOptionalResource brings one optional serving object in line with the spec
// block that asks for it: applied while the block is set, deleted once it is gone. It
// reports a conflict instead of writing when an object of the generated name exists
// that this OSRMDeployment does not control.
//
// A conflict this step SEES is reported, not returned as an error: the Deployment and
// the Service are already reconciled by the time it runs, so a foreign object holding
// one of these names must not hold up a dataset swap or the status that follows
// (ADR-0011).
//
// A foreign object that races in between the read and the apply is refused only when
// the read found nothing: the apply is then unforced, so its field ownership fails the
// pass instead of claiming the object. When the read found an object this deployment
// controls, the apply forces ownership — a foreign object that took the same name in
// between is adopted. That window is open for all four serving resources, and
// ADR-0011 records it as a known gap.
//
// With the block unset there is nothing to contend over, so a foreign object is left
// alone and reported as nothing: the operator wants no object, and whose object holds
// the name is then not its business. Only the delete is guarded, so an object the
// operator never created is never removed either.
//
// A user-made object of another name on the serving Deployment — their own autoscaler,
// say — is a hazard this step cannot see, because it reads only by this object's name.
// That is what spec.serving.autoscaling's own field documentation warns about.
func (h *ServingHandler) reconcileOptionalResource(ctx context.Context,
	dep *osrmv1alpha1.OSRMDeployment, res optionalResource) (conflict bool, err error) {
	key := client.ObjectKey{Name: res.name, Namespace: dep.Namespace}
	exists, err := h.k8s.getIfExists(ctx, key, res.live)
	if err != nil {
		return false, fmt.Errorf("retrieving %s %q: %w", res.kind, res.name, err)
	}
	owned := exists && metav1.IsControlledBy(res.live, dep)

	switch {
	case !res.wanted && owned:
		return false, h.k8s.deleteVerified(ctx, res.kind, res.live)
	case !res.wanted:
		return false, nil
	case exists && !owned:
		return true, nil
	}

	return false, h.k8s.applyOwned(ctx, res.kind, res.build(), owned)
}
