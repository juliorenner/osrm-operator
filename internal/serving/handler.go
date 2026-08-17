package serving

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrDeploymentConflict means a Deployment with the serving name already exists but is
// not owned by this OSRMDeployment — the operator won't adopt a resource it doesn't
// control.
var ErrDeploymentConflict = errors.New("deployment exists but is not owned by OSRMDeployment")

// ErrServiceConflict means a Service with the service name already exists but is not
// owned by this OSRMDeployment.
var ErrServiceConflict = errors.New("service exists but is not owned by OSRMDeployment")

// ServePhase is the state of the serving resources, derived from the Deployment's
// availability.
type ServePhase string

const (
	ServingPending ServePhase = "Pending"
	ServingReady   ServePhase = "Ready"
)

type ServingHandler struct {
	k8s *k8sHandler
}

func New(c client.Client, s *runtime.Scheme) *ServingHandler {
	return &ServingHandler{newK8sHandler(c, s)}
}

// Reconcile ensures the serving Deployment and Service exist and match the desired
// state derived from the OSRMDeployment and the built dataset, and reports the serving
// phase. The Deployment is updated in place toward the built spec — the explicit
// serving carve-out from ADR-0008's write-once rule; the Service is create-only for
// now. Same-named resources not owned by the OSRMDeployment are never adopted
// (ErrDeploymentConflict / ErrServiceConflict).
func (h *ServingHandler) Reconcile(ctx context.Context, dep *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset) (ServePhase, error) {
	key := client.ObjectKey{Name: GetServingName(dep), Namespace: dep.Namespace}
	deploy, exists, err := h.k8s.getDeployment(ctx, key)
	if err != nil {
		return "", fmt.Errorf("retrieving deployment: %w", err)
	}

	switch {
	case !exists:
		if deploy, err = h.k8s.createDeployment(ctx, dep, ds); err != nil {
			return "", fmt.Errorf("creating deployment: %w", err)
		}
	case !metav1.IsControlledBy(deploy, dep):
		return "", ErrDeploymentConflict
	default:
		if deploy, err = h.k8s.updateDeployment(ctx, dep, ds); err != nil {
			return "", fmt.Errorf("updating deployment: %w", err)
		}
	}

	svcKey := client.ObjectKey{Name: GetServiceName(dep), Namespace: dep.Namespace}
	svc, svcExists, err := h.k8s.getService(ctx, svcKey)
	if err != nil {
		return "", fmt.Errorf("retrieving service: %w", err)
	}
	if !svcExists {
		if _, err := h.k8s.createService(ctx, dep); err != nil {
			return "", fmt.Errorf("creating service: %w", err)
		}
	} else if !metav1.IsControlledBy(svc, dep) {
		return "", ErrServiceConflict
	}

	return servePhase(deploy), nil
}

// servePhase derives the serving phase from the Deployment, mirroring the conditions
// `kubectl rollout status` uses for completion. Availability alone is not enough: with
// maxUnavailable 0, old-ReplicaSet pods keep AvailableReplicas >= desired through the
// whole rollout, so a dataset swap would look Ready while pods still serve the old
// dataset. Ready therefore also requires every replica to be updated to the current
// spec (UpdatedReplicas) and old/surge pods to be gone (Replicas == desired).
func servePhase(deploy *appsv1.Deployment) ServePhase {
	desired := ptr.Deref(deploy.Spec.Replicas, defaultReplicas)
	if deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas >= desired &&
		deploy.Status.Replicas == desired &&
		deploy.Status.AvailableReplicas >= desired {
		return ServingReady
	}
	return ServingPending
}
