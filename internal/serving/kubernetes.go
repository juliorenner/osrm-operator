package serving

import (
	"context"
	"encoding/json"
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// fieldManager identifies the operator's server-side-apply field ownership on
	// the serving resources — every write to them is an apply under this manager
	// (see applyDeployment/applyService/applyOwned). The value is frozen: renaming it
	// would strand the fields owned by the old manager on live objects.
	fieldManager = "osrm-operator-serving"

	// osrmDeploymentKind is the kind the autoscaler scales through the OSRMDeployment's
	// own scale subresource. Spelled out beside the owner reference's kind so the two
	// strings this package writes into payloads have one home.
	osrmDeploymentKind = "OSRMDeployment"
)

type k8sHandler struct {
	client client.Client
	// uncached reads past the informer cache, for the one read a stale answer would
	// miscount: whether a retry's template is really off the target.
	uncached client.Reader
}

func newK8sHandler(c client.Client, uncached client.Reader) *k8sHandler {
	return &k8sHandler{client: c, uncached: uncached}
}

// getIfExists reads the object at key into obj and reports whether it is there, a
// missing object being the absence it is and not an error. One reader for the optional
// serving objects, so the steps that reconcile them cannot drift apart on what
// "exists" means.
func (k *k8sHandler) getIfExists(ctx context.Context, key client.ObjectKey, obj client.Object) (bool, error) {
	err := k.client.Get(ctx, key, obj)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// applyOwned reconciles an optional serving object toward the desired payload via
// server-side apply under the operator's field manager, creating it if absent, so a
// hand edit to the fields the operator asserts is corrected on the next pass
// (ADR-0011). owned has the same ownership-verdict semantics as in applyDeployment.
func (k *k8sHandler) applyOwned(ctx context.Context, kind string,
	desired runtime.ApplyConfiguration, owned bool) error {
	if err := k.client.Apply(ctx, desired, applyOpts(owned)...); err != nil {
		return fmt.Errorf("applying %s: %w", kind, err)
	}
	return nil
}

// deleteVerified removes an object the operator no longer wants, preconditioned on the
// UID of the object whose ownership the caller verified. That closes the
// verify-then-delete race: the ownership check ran against the object read at the top
// of the step, and an object created under that name afterwards carries a different
// UID, so the API server refuses the delete with Conflict instead of letting the
// operator remove an object it never owned. Conflict and NotFound both mean the
// verified object is already gone, which is the state the caller wanted, so both count
// as success and the step stays idempotent across retries (the dataset delete idiom).
func (k *k8sHandler) deleteVerified(ctx context.Context, kind string, obj client.Object) error {
	uid := obj.GetUID()
	err := k.client.Delete(ctx, obj, client.Preconditions{UID: &uid})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting %s %q: %w", kind, obj.GetName(), err)
	}
	return nil
}

// applyOpts builds the server-side-apply options for the operator's field manager,
// adding ForceOwnership only over an object the caller verified as ours.
func applyOpts(owned bool) []client.ApplyOption {
	opts := []client.ApplyOption{client.FieldOwner(fieldManager)}
	if owned {
		opts = append(opts, client.ForceOwnership)
	}
	return opts
}

// fromApply converts an apply configuration to its typed counterpart:
// apply-configuration types marshal to the same JSON shape as the API types, so a
// JSON round-trip is a faithful conversion.
func fromApply[T any](ac any) (*T, error) {
	return jsonRoundTrip[T](ac)
}

// jsonRoundTrip converts between two types that marshal to the same JSON shape, by
// marshaling one and unmarshaling into the other. The single chokepoint for the
// conversions this package makes in both directions: apply configuration to typed
// object (fromApply) and typed object to apply configuration
// (affinityApplyConfiguration).
func jsonRoundTrip[T any](obj any) (*T, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("marshaling %T: %w", obj, err)
	}
	out := new(T)
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("unmarshaling into %T: %w", out, err)
	}
	return out, nil
}

// getOwnedDataset fetches the OSRMDataset called name, returning nil when the name is
// empty, the dataset does not exist, or it is not controlled by dep — a dataset this
// OSRMDeployment does not own is never served or swapped to.
func (k *k8sHandler) getOwnedDataset(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment,
	name string) (*osrmv1alpha1.OSRMDataset, error) {
	if name == "" {
		return nil, nil
	}
	ds := &osrmv1alpha1.OSRMDataset{}
	err := k.client.Get(ctx, client.ObjectKey{Name: name, Namespace: dep.Namespace}, ds)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(ds, dep) {
		return nil, nil
	}
	return ds, nil
}

// controllerOwnerRef is the controller owner reference every serving builder stamps on
// its resource: controller=true is what metav1.IsControlledBy and the manager's
// Owns() watches key on, and blockOwnerDeletion=true keeps the owner around until its
// children are gone, so deleting the OSRMDeployment garbage-collects the serving
// resources (ADR-0009).
func controllerOwnerRef(dep *osrmv1alpha1.OSRMDeployment) *metav1ac.OwnerReferenceApplyConfiguration {
	return metav1ac.OwnerReference().
		WithAPIVersion(osrmv1alpha1.GroupVersion.String()).
		WithKind(osrmDeploymentKind).
		WithName(dep.Name).
		WithUID(dep.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}
