package serving

import (
	"encoding/json"
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
)

// testNow is the fixed time every serving test's clock reads.
var testNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// testRegion carries a Geofabrik continent prefix so tests exercise the leaf strip.
const testRegion = "europe/croatia"

func buildScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		osrmv1alpha1.AddToScheme, clientgoscheme.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("failed to build scheme: %v", err)
		}
	}
	return s
}

// newDeployment returns an OSRMDeployment whose desired backendVersion (v6.1.0)
// deliberately differs from the built dataset's (v6.0.0) so tests can prove the
// serving pod follows the dataset, not the spec.
func newDeployment() *osrmv1alpha1.OSRMDeployment {
	return &osrmv1alpha1.OSRMDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "croatia-routing", Namespace: "default", UID: "dep-uid"},
		Spec: osrmv1alpha1.OSRMDeploymentSpec{
			Dataset: osrmv1alpha1.DatasetSpec{
				Region:         testRegion,
				Profile:        "car",
				BackendVersion: "v6.1.0",
				SourceDate:     "260711",
			},
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "csi-hostpath-sc",
				Size:             resource.MustParse("2Gi"),
			},
		},
	}
}

// newBuiltDataset returns the OSRMDataset the deployment serves, compiled with an
// older engine (v6.0.0) than the deployment currently desires.
func newBuiltDataset() *osrmv1alpha1.OSRMDataset {
	return &osrmv1alpha1.OSRMDataset{
		ObjectMeta: metav1.ObjectMeta{Name: "croatia-routing-abc123", Namespace: "default", UID: "ds-uid"},
		Spec: osrmv1alpha1.OSRMDatasetSpec{
			Region:         testRegion,
			Profile:        "car",
			SourceDate:     "260711",
			BackendVersion: "v6.0.0",
			Storage: osrmv1alpha1.StorageSpec{
				StorageClassName: "csi-hostpath-sc",
				Size:             resource.MustParse("2Gi"),
			},
		},
	}
}

// servingDeploymentOf builds the serving Deployment's apply configuration, failing
// the test on a build error so the callers read as the pure builders they test.
func servingDeploymentOf(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) *appsv1ac.DeploymentApplyConfiguration {
	t.Helper()
	ac, err := BuildServingDeployment(dep, ds)
	if err != nil {
		t.Fatalf("building deployment apply configuration: %v", err)
	}
	return ac
}

// deploymentPayload marshals the Deployment apply configuration, so absence
// assertions read the exact JSON the operator sends to the API server.
func deploymentPayload(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) []byte {
	t.Helper()
	raw, err := json.Marshal(servingDeploymentOf(t, dep, ds))
	if err != nil {
		t.Fatalf("marshaling deployment apply configuration: %v", err)
	}
	return raw
}

// buildDeployment renders the Deployment apply configuration as a typed Deployment so
// assertions navigate plain fields; apply-configuration types marshal to the same
// JSON shape as the API types, so the conversion preserves every asserted value.
func buildDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) *appsv1.Deployment {
	t.Helper()
	obj, err := fromApply[appsv1.Deployment](servingDeploymentOf(t, dep, ds))
	if err != nil {
		t.Fatalf("converting deployment apply configuration: %v", err)
	}
	return obj
}

// buildService renders the Service apply configuration as a typed Service, mirroring
// buildDeployment.
func buildService(t *testing.T, dep *osrmv1alpha1.OSRMDeployment) *corev1.Service {
	t.Helper()
	svc, err := fromApply[corev1.Service](BuildServingService(dep))
	if err != nil {
		t.Fatalf("converting service apply configuration: %v", err)
	}
	return svc
}

func servingContainerOf(t *testing.T, obj *appsv1.Deployment) *corev1.Container {
	t.Helper()
	containers := obj.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	return &containers[0]
}
