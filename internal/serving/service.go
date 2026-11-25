package serving

import (
	"context"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// servicePort is the stable port the Service exposes in front of osrm-routed's own
// servingPort.
const servicePort int32 = 80

func (k *k8sHandler) getService(ctx context.Context, key client.ObjectKey) (*corev1.Service, bool, error) {
	svc := &corev1.Service{}
	err := k.client.Get(ctx, key, svc)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return svc, true, nil
}

// applyService reconciles the serving Service toward the desired spec, creating it if
// absent, so drift on the fields the operator asserts is corrected on every reconcile
// (ADR-0011). owned has the same meaning as in applyDeployment.
func (k *k8sHandler) applyService(ctx context.Context, dep *osrmv1alpha1.OSRMDeployment, owned bool) error {
	return k.client.Apply(ctx, BuildServingService(dep), applyOpts(owned)...)
}

// BuildServingService constructs the apply configuration for the ClusterIP Service in
// front of the serving pods (stable port 80 -> osrm-routed's 5000), controller-owned
// by the OSRMDeployment. Exported so the manifest renderer (hack/render) can emit the
// generated Service for static scanning.
func BuildServingService(dep *osrmv1alpha1.OSRMDeployment) *corev1ac.ServiceApplyConfiguration {
	labels := osrmv1alpha1.DeploymentLabels(dep.Name)

	return corev1ac.Service(GetServiceName(dep), dep.Namespace).
		WithLabels(labels).
		WithOwnerReferences(controllerOwnerRef(dep)).
		WithSpec(corev1ac.ServiceSpec().
			WithType(corev1.ServiceTypeClusterIP).
			WithSelector(labels).
			WithPorts(corev1ac.ServicePort().
				WithName(servingPortName).
				WithPort(servicePort).
				WithTargetPort(intstr.FromInt32(servingPort))))
}
