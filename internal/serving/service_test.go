package serving

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestBuildServingService(t *testing.T) {
	dep := newDeployment()
	ds := newBuiltDataset()
	svc := buildService(t, dep)

	if svc.Name != GetServiceName(dep) || svc.Namespace != dep.Namespace {
		t.Errorf("name/namespace = %s/%s, want %s/%s", svc.Namespace, svc.Name, dep.Namespace, GetServiceName(dep))
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("type = %q, want ClusterIP", svc.Spec.Type)
	}
	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("ports = %v, want exactly one", svc.Spec.Ports)
	}
	port := svc.Spec.Ports[0]
	if port.Port != 80 {
		t.Errorf("port = %d, want 80", port.Port)
	}
	if port.TargetPort != intstr.FromInt32(5000) {
		t.Errorf("targetPort = %v, want 5000", port.TargetPort)
	}

	// The Service must select exactly the serving pods.
	podLabels := buildDeployment(t, dep, ds).Spec.Template.Labels
	if len(svc.Spec.Selector) == 0 {
		t.Fatal("service selector must be set")
	}
	for k, v := range svc.Spec.Selector {
		if podLabels[k] != v {
			t.Errorf("selector %s=%s not present on pod labels %v", k, v, podLabels)
		}
	}
}
