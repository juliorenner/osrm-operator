package serving

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBuildOwnerReferences(t *testing.T) {
	dep := newDeployment()
	ds := newBuiltDataset()

	obj := buildDeployment(t, dep, ds)
	if !metav1.IsControlledBy(obj, dep) {
		t.Error("Deployment must be controller-owned by the OSRMDeployment")
	}

	svc := buildService(t, dep)
	if !metav1.IsControlledBy(svc, dep) {
		t.Error("Service must be controller-owned by the OSRMDeployment")
	}

	// blockOwnerDeletion keeps the owner around until its children are gone so
	// deleting the OSRMDeployment garbage-collects the serving resources (ADR-0009).
	ref := metav1.GetControllerOf(obj)
	if ref.APIVersion != "osrm.juliorenner/v1alpha1" || ref.Kind != "OSRMDeployment" {
		t.Errorf("controller ref = %s/%s, want osrm.juliorenner/v1alpha1/OSRMDeployment", ref.APIVersion, ref.Kind)
	}
	if ref.BlockOwnerDeletion == nil || !*ref.BlockOwnerDeletion {
		t.Error("controller ref must set blockOwnerDeletion=true")
	}
}
