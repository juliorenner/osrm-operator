package serving

import (
	"testing"

	"github.com/juliorenner/osrm-operator/internal/snapshot"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// The serving image must be the version the dataset was BUILT with, never the
// deployment's desired build version — compiled OSRM data only loads with the
// engine that produced it.
func TestBuildServingDeploymentImageFollowsDataset(t *testing.T) {
	dep, ds := newDeployment(), newBuiltDataset()
	if dep.Spec.Dataset.BackendVersion == ds.Spec.BackendVersion {
		t.Fatal("test fixtures must disagree on backendVersion for this to prove anything")
	}

	c := servingContainerOf(t, buildDeployment(t, dep, ds))

	want := "ghcr.io/project-osrm/osrm-backend:v6.0.0"
	if c.Image != want {
		t.Errorf("image = %q, want %q (the dataset's version, not the deployment's %q)",
			c.Image, want, dep.Spec.Dataset.BackendVersion)
	}
}

func TestBuildServingDeploymentEphemeralVolume(t *testing.T) {
	dep, ds := newDeployment(), newBuiltDataset()
	obj := buildDeployment(t, dep, ds)

	var vol *corev1.Volume
	for i := range obj.Spec.Template.Spec.Volumes {
		if obj.Spec.Template.Spec.Volumes[i].Name == "osrm-data" {
			vol = &obj.Spec.Template.Spec.Volumes[i]
		}
	}
	if vol == nil {
		t.Fatalf("volume %q not found in %v", "osrm-data", obj.Spec.Template.Spec.Volumes)
	}
	if vol.Ephemeral == nil || vol.Ephemeral.VolumeClaimTemplate == nil {
		t.Fatal("osrm-data must be a generic ephemeral volume with a claim template")
	}

	claim := vol.Ephemeral.VolumeClaimTemplate.Spec
	if claim.DataSource == nil {
		t.Fatal("claim template must restore from a dataSource")
	}
	if claim.DataSource.Kind != "VolumeSnapshot" {
		t.Errorf("dataSource kind = %q, want VolumeSnapshot", claim.DataSource.Kind)
	}
	if want := snapshot.GetSnapshotName(ds.Name); claim.DataSource.Name != want {
		t.Errorf("dataSource name = %q, want %q", claim.DataSource.Name, want)
	}
	if claim.DataSource.APIGroup == nil || *claim.DataSource.APIGroup != "snapshot.storage.k8s.io" {
		t.Errorf("dataSource apiGroup = %v, want snapshot.storage.k8s.io", claim.DataSource.APIGroup)
	}
	if claim.StorageClassName == nil || *claim.StorageClassName != dep.Spec.Storage.StorageClassName {
		t.Errorf("storageClassName = %v, want %q", claim.StorageClassName, dep.Spec.Storage.StorageClassName)
	}
	if got := claim.Resources.Requests[corev1.ResourceStorage]; got.Cmp(dep.Spec.Storage.Size) != 0 {
		t.Errorf("requests.storage = %s, want %s", got.String(), dep.Spec.Storage.Size.String())
	}
	if len(claim.AccessModes) != 1 || claim.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("accessModes = %v, want [ReadWriteOnce]", claim.AccessModes)
	}

	c := servingContainerOf(t, obj)
	var mount *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == "osrm-data" {
			mount = &c.VolumeMounts[i]
		}
	}
	if mount == nil {
		t.Fatalf("osrm-data mount not found in %v", c.VolumeMounts)
	}
	if mount.MountPath != "/data" {
		t.Errorf("mountPath = %q, want /data", mount.MountPath)
	}
	if !mount.ReadOnly {
		t.Error("osrm-data must be mounted read-only")
	}
}

func TestBuildServingDeploymentPodSecurity(t *testing.T) {
	obj := buildDeployment(t, newDeployment(), newBuiltDataset())

	pod := obj.Spec.Template.Spec.SecurityContext
	if pod == nil {
		t.Fatal("pod securityContext must be set")
	}
	if pod.RunAsNonRoot == nil || !*pod.RunAsNonRoot {
		t.Error("runAsNonRoot must be true")
	}
	// The osrm-backend image declares no USER, so runAsNonRoot alone is rejected
	// by the kubelet — the identity must be explicit (ADR-0005 / R20).
	if pod.RunAsUser == nil || *pod.RunAsUser != 65532 {
		t.Errorf("runAsUser = %v, want 65532", pod.RunAsUser)
	}
	if pod.RunAsGroup == nil || *pod.RunAsGroup != 65532 {
		t.Errorf("runAsGroup = %v, want 65532", pod.RunAsGroup)
	}
	if pod.SeccompProfile == nil || pod.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("seccompProfile = %v, want RuntimeDefault", pod.SeccompProfile)
	}

	c := servingContainerOf(t, obj)
	sc := c.SecurityContext
	if sc == nil {
		t.Fatal("container securityContext must be set")
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("readOnlyRootFilesystem must be true")
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Error("allowPrivilegeEscalation must be false")
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("capabilities = %v, want drop ALL", sc.Capabilities)
	}
}

func TestBuildServingDeploymentProbes(t *testing.T) {
	c := servingContainerOf(t, buildDeployment(t, newDeployment(), newBuiltDataset()))

	checkHTTPGet := func(t *testing.T, name string, p *corev1.Probe) {
		t.Helper()
		if p == nil {
			t.Fatalf("%s probe must be set", name)
		}
		if p.HTTPGet == nil {
			t.Fatalf("%s probe must be an httpGet", name)
		}
		if p.HTTPGet.Path != "/nearest/v1/healthz/0,0" {
			t.Errorf("%s path = %q, want /nearest/v1/healthz/0,0", name, p.HTTPGet.Path)
		}
		if p.HTTPGet.Port != intstr.FromInt32(5000) {
			t.Errorf("%s port = %v, want 5000", name, p.HTTPGet.Port)
		}
	}

	// The startup window must cover dataset load plus lazy snapshot hydration:
	// 2s * 900 ≈ a 30-minute ceiling, with a short period so a fast load is
	// noticed within seconds, not on a 10s tick.
	checkHTTPGet(t, "startup", c.StartupProbe)
	if c.StartupProbe.PeriodSeconds != 2 {
		t.Errorf("startup periodSeconds = %d, want 2", c.StartupProbe.PeriodSeconds)
	}
	if c.StartupProbe.FailureThreshold != 900 {
		t.Errorf("startup failureThreshold = %d, want 900", c.StartupProbe.FailureThreshold)
	}

	checkHTTPGet(t, "readiness", c.ReadinessProbe)
	checkHTTPGet(t, "liveness", c.LivenessProbe)
}
