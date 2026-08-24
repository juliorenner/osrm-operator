package serving

import (
	"context"
	"errors"
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

func New(c client.Client) *ServingHandler {
	return &ServingHandler{newK8sHandler(c)}
}

// Reconcile ensures the serving Deployment and Service exist and match the desired
// state derived from the OSRMDeployment and the built dataset, and reports the serving
// phase. Both resources are server-side applied toward the built spec on every pass —
// the explicit serving carve-out from ADR-0008's write-once rule (ADR-0011) — so drift
// on operator-asserted fields is corrected. Same-named resources not owned by the
// OSRMDeployment are never adopted (ErrDeploymentConflict / ErrServiceConflict).
func (h *ServingHandler) Reconcile(ctx context.Context, osrmDeployment *v1alpha1.OSRMDeployment,
	ds *v1alpha1.OSRMDataset) (ServePhase, error) {
	// Force ownership only over an object the guard verified as ours: on the
	// not-found branch an unforced apply still creates the object, but a foreign
	// same-named object raced in between the cached read and the apply fails with
	// an apply conflict instead of being silently adopted (ADR-0011).
	deployKey := client.ObjectKey{Name: GetServingName(osrmDeployment), Namespace: osrmDeployment.Namespace}
	currentDeploy, deployFound, err := h.k8s.getDeployment(ctx, deployKey)
	if err != nil {
		return "", fmt.Errorf("retrieving deployment: %w", err)
	}
	if deployFound && !metav1.IsControlledBy(currentDeploy, osrmDeployment) {
		return "", ErrDeploymentConflict
	}
	forceDeploy := deployFound // verified ours above, so we may force-take ownership of its fields
	deploy, err := h.k8s.applyDeployment(ctx, osrmDeployment, ds, forceDeploy)
	if err != nil {
		return "", fmt.Errorf("applying deployment: %w", err)
	}

	svcKey := client.ObjectKey{Name: GetServiceName(osrmDeployment), Namespace: osrmDeployment.Namespace}
	currentSvc, svcFound, err := h.k8s.getService(ctx, svcKey)
	if err != nil {
		return "", fmt.Errorf("retrieving service: %w", err)
	}
	if svcFound && !metav1.IsControlledBy(currentSvc, osrmDeployment) {
		return "", ErrServiceConflict
	}
	forceSvc := svcFound // verified ours above, so we may force-take ownership of its fields
	if err := h.k8s.applyService(ctx, osrmDeployment, forceSvc); err != nil {
		return "", fmt.Errorf("applying service: %w", err)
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
