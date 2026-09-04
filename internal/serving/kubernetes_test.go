package serving

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
)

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
// serving pod follows the dataset, not the spec (R23).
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

// servingSchedulingPair is the representative spec.serving scheduling pair the
// scheduling tests pin and clear.
func servingSchedulingPair() (map[string]string, []corev1.Toleration) {
	return map[string]string{"pool": "serve"},
		[]corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "serve",
			Effect: corev1.TaintEffectNoSchedule,
		}}
}

// buildDeployment renders the Deployment apply configuration as a typed Deployment so
// assertions navigate plain fields; apply-configuration types marshal to the same
// JSON shape as the API types, so the conversion preserves every asserted value.
func buildDeployment(t *testing.T, dep *osrmv1alpha1.OSRMDeployment,
	ds *osrmv1alpha1.OSRMDataset) *appsv1.Deployment {
	t.Helper()
	obj, err := fromApply[appsv1.Deployment](BuildServingDeployment(dep, ds))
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

func TestDatasetBasename(t *testing.T) {
	tests := []struct {
		name       string
		region     string
		sourceDate string
		want       string
	}{
		{"strips continent prefix", testRegion, "260711", "croatia-260711"},
		{"no prefix", "monaco", "260711", "monaco-260711"},
		{"nested prefix keeps only the leaf", "north-america/us/california", "260801", "california-260801"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DatasetBasename(tt.region, tt.sourceDate); got != tt.want {
				t.Errorf("DatasetBasename(%q, %q) = %q, want %q", tt.region, tt.sourceDate, got, tt.want)
			}
		})
	}
}

// The serving image must be the version the dataset was BUILT with, never the
// deployment's desired build version — compiled OSRM data only loads with the
// engine that produced it (R23).
func TestBuildServingDeploymentImageFollowsDataset(t *testing.T) {
	dep, ds := newDeployment(), newBuiltDataset()
	if dep.Spec.Dataset.BackendVersion == ds.Spec.BackendVersion {
		t.Fatal("test fixtures must disagree on backendVersion to prove R23")
	}

	c := servingContainerOf(t, buildDeployment(t, dep, ds))

	want := "ghcr.io/project-osrm/osrm-backend:v6.0.0"
	if c.Image != want {
		t.Errorf("image = %q, want %q (the dataset's version, not the deployment's %q)",
			c.Image, want, dep.Spec.Dataset.BackendVersion)
	}
}

func TestBuildServingDeploymentCommand(t *testing.T) {
	c := servingContainerOf(t, buildDeployment(t, newDeployment(), newBuiltDataset()))

	want := []string{"osrm-routed", "--algorithm", "ch", "/data/croatia-260711.osrm"}
	if len(c.Command) != len(want) {
		t.Fatalf("command = %v, want %v", c.Command, want)
	}
	for i := range want {
		if c.Command[i] != want[i] {
			t.Fatalf("command = %v, want %v", c.Command, want)
		}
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

// The snapshot a Deployment's pod template restores from is read off the ephemeral
// volume's dataSource/dataSourceRef kind+name — never the volume's own name, which is a
// fixed mount label. Snapshot garbage collection keys its keep-set on this value.
func TestServedSnapshotName(t *testing.T) {
	dep, ds := newDeployment(), newBuiltDataset()
	wantSnapshot := snapshot.GetSnapshotName(ds.Name)

	claimOf := func(t *testing.T, obj *appsv1.Deployment) *corev1.PersistentVolumeClaimSpec {
		t.Helper()
		vols := obj.Spec.Template.Spec.Volumes
		if len(vols) != 1 || vols[0].Ephemeral == nil || vols[0].Ephemeral.VolumeClaimTemplate == nil {
			t.Fatalf("expected exactly one ephemeral volume, got %v", vols)
		}
		return &vols[0].Ephemeral.VolumeClaimTemplate.Spec
	}

	t.Run("reads dataSource from the built payload", func(t *testing.T) {
		name, ok := ServedSnapshotName(buildDeployment(t, dep, ds))
		if !ok || name != wantSnapshot {
			t.Errorf("ServedSnapshotName = (%q, %t), want (%q, true)", name, ok, wantSnapshot)
		}
	})

	t.Run("reads dataSourceRef when the API server mirrored the source", func(t *testing.T) {
		obj := buildDeployment(t, dep, ds)
		claim := claimOf(t, obj)
		claim.DataSourceRef = &corev1.TypedObjectReference{
			APIGroup: claim.DataSource.APIGroup,
			Kind:     claim.DataSource.Kind,
			Name:     claim.DataSource.Name,
		}
		claim.DataSource = nil

		name, ok := ServedSnapshotName(obj)
		if !ok || name != wantSnapshot {
			t.Errorf("ServedSnapshotName = (%q, %t), want (%q, true)", name, ok, wantSnapshot)
		}
	})

	t.Run("ignores a non-snapshot data source", func(t *testing.T) {
		obj := buildDeployment(t, dep, ds)
		claim := claimOf(t, obj)
		claim.DataSource.APIGroup = nil
		claim.DataSource.Kind = "PersistentVolumeClaim"

		if name, ok := ServedSnapshotName(obj); ok || name != "" {
			t.Errorf("ServedSnapshotName = (%q, %t), want (\"\", false)", name, ok)
		}
	})

	t.Run("no ephemeral volume at all", func(t *testing.T) {
		bare := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				// A volume whose NAME looks like a snapshot must not match: only
				// the data-source reference binds pods to a snapshot.
				Name:         wantSnapshot,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}}},
		}}}
		if name, ok := ServedSnapshotName(bare); ok || name != "" {
			t.Errorf("ServedSnapshotName = (%q, %t), want (\"\", false)", name, ok)
		}
	})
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
	// 10s * 180 ≈ a 30-minute ceiling.
	checkHTTPGet(t, "startup", c.StartupProbe)
	if c.StartupProbe.PeriodSeconds != 10 {
		t.Errorf("startup periodSeconds = %d, want 10", c.StartupProbe.PeriodSeconds)
	}
	if c.StartupProbe.FailureThreshold != 180 {
		t.Errorf("startup failureThreshold = %d, want 180", c.StartupProbe.FailureThreshold)
	}

	checkHTTPGet(t, "readiness", c.ReadinessProbe)
	checkHTTPGet(t, "liveness", c.LivenessProbe)
}

func TestBuildServingDeploymentReplicasAndStrategy(t *testing.T) {
	tests := []struct {
		name     string
		replicas *int32
		want     int32
	}{
		{"nil defaults to one", nil, 1},
		{"explicit value plumbed", ptr.To(int32(3)), 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Serving.Replicas = tt.replicas

			obj := buildDeployment(t, dep, newBuiltDataset())

			if obj.Spec.Replicas == nil || *obj.Spec.Replicas != tt.want {
				t.Errorf("replicas = %v, want %d", obj.Spec.Replicas, tt.want)
			}

			// Surge cost is one extra restored disk; never trade away availability.
			ru := obj.Spec.Strategy.RollingUpdate
			if obj.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType || ru == nil {
				t.Fatalf("strategy = %+v, want RollingUpdate", obj.Spec.Strategy)
			}
			if ru.MaxSurge == nil || ru.MaxSurge.IntValue() != 1 {
				t.Errorf("maxSurge = %v, want 1", ru.MaxSurge)
			}
			if ru.MaxUnavailable == nil || ru.MaxUnavailable.IntValue() != 0 {
				t.Errorf("maxUnavailable = %v, want 0", ru.MaxUnavailable)
			}
		})
	}
}

// Rollout mechanics for dataset swaps: revisionHistoryLimit 0 removes the
// kubectl-rollout-undo path, which could resurrect a pod template pointing at an
// already-garbage-collected snapshot (operator rollback is a spec edit that rebuilds
// desired state, so retained ReplicaSets serve no purpose). The progress deadline must
// be explicit and clear the startup-probe ceiling — the 600s API default is far below
// the ~30-minute startup window, so every healthy swap would be stamped
// ProgressDeadlineExceeded.
func TestBuildServingDeploymentRolloutMechanics(t *testing.T) {
	obj := buildDeployment(t, newDeployment(), newBuiltDataset())

	if obj.Spec.RevisionHistoryLimit == nil || *obj.Spec.RevisionHistoryLimit != 0 {
		t.Errorf("revisionHistoryLimit = %v, want 0", obj.Spec.RevisionHistoryLimit)
	}

	// Ceiling spelled with the same literals the probe test pins (10s * 180), so a
	// probe change that silently outgrows the deadline fails here.
	const startupCeilingSeconds = int32(10 * 180)
	if servingProgressDeadlineSeconds < startupCeilingSeconds {
		t.Errorf("servingProgressDeadlineSeconds = %d, want >= startup-probe ceiling %d",
			servingProgressDeadlineSeconds, startupCeilingSeconds)
	}
	if obj.Spec.ProgressDeadlineSeconds == nil {
		t.Fatal("progressDeadlineSeconds must be set explicitly (the 600s default is below the startup window)")
	}
	if *obj.Spec.ProgressDeadlineSeconds != servingProgressDeadlineSeconds {
		t.Errorf("progressDeadlineSeconds = %d, want %d",
			*obj.Spec.ProgressDeadlineSeconds, servingProgressDeadlineSeconds)
	}
}

func TestBuildServingDeploymentSelectorMatchesPodLabels(t *testing.T) {
	dep := newDeployment()
	obj := buildDeployment(t, dep, newBuiltDataset())

	if obj.Name != GetServingName(dep) || obj.Namespace != dep.Namespace {
		t.Errorf("name/namespace = %s/%s, want %s/%s", obj.Namespace, obj.Name, dep.Namespace, GetServingName(dep))
	}
	podLabels := obj.Spec.Template.Labels
	if len(podLabels) == 0 {
		t.Fatal("pod template must carry labels")
	}
	for k, v := range obj.Spec.Selector.MatchLabels {
		if podLabels[k] != v {
			t.Errorf("selector %s=%s not present on pod template labels %v", k, v, podLabels)
		}
	}
}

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

// The spec.serving scheduling pair must ride the SSA payload into the pod
// template when set, and emit nothing at all when unset — an asserted-but-empty
// collection would become an operator-owned field that keeps pods pinned after
// the user clears the pair.
func TestBuildServingDeploymentScheduling(t *testing.T) {
	t.Run("pair set lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.NodeSelector, dep.Spec.Serving.Tolerations = servingSchedulingPair()
		dep.Spec.Serving.Tolerations[0].TolerationSeconds = ptr.To(int64(30))

		pod := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec
		if !reflect.DeepEqual(pod.NodeSelector, dep.Spec.Serving.NodeSelector) {
			t.Errorf("nodeSelector = %v, want %v", pod.NodeSelector, dep.Spec.Serving.NodeSelector)
		}
		if !reflect.DeepEqual(pod.Tolerations, dep.Spec.Serving.Tolerations) {
			t.Errorf("tolerations = %v, want %v", pod.Tolerations, dep.Spec.Serving.Tolerations)
		}
	})

	t.Run("unset pair emits no fields in the payload", func(t *testing.T) {
		raw, err := json.Marshal(BuildServingDeployment(newDeployment(), newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		for _, key := range []string{"nodeSelector", "tolerations"} {
			if bytes.Contains(raw, []byte(`"`+key+`"`)) {
				t.Errorf("payload must not carry %q when the serving pair is unset", key)
			}
		}
	})

	t.Run("unset toleration subfields are not asserted", func(t *testing.T) {
		dep := newDeployment()
		// Exists-on-key form: value, effect, and tolerationSeconds all unset.
		dep.Spec.Serving.Tolerations = []corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpExists,
		}}

		raw, err := json.Marshal(BuildServingDeployment(dep, newBuiltDataset()))
		if err != nil {
			t.Fatalf("marshaling deployment apply configuration: %v", err)
		}
		for _, key := range []string{"value", "effect", "tolerationSeconds"} {
			if bytes.Contains(raw, []byte(`"`+key+`"`)) {
				t.Errorf("payload must not assert unset toleration field %q", key)
			}
		}
	})
}

// An apply configuration must carry only the fields the operator asserts. The ac
// types guarantee this structurally — every field is optional, so zero-valued
// status/creationTimestamp can never leak into the payload the way they did from a
// fully-populated typed struct.
func TestBuildServingDeploymentPayloadShape(t *testing.T) {
	raw, err := json.Marshal(BuildServingDeployment(newDeployment(), newBuiltDataset()))
	if err != nil {
		t.Fatalf("marshaling deployment apply configuration: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshaling payload: %v", err)
	}

	if _, ok := payload["status"]; ok {
		t.Error("apply payload must not carry a status key")
	}

	var findKey func(v any, key string) bool
	findKey = func(v any, key string) bool {
		switch val := v.(type) {
		case map[string]any:
			if _, ok := val[key]; ok {
				return true
			}
			for _, nested := range val {
				if findKey(nested, key) {
					return true
				}
			}
		case []any:
			for _, item := range val {
				if findKey(item, key) {
					return true
				}
			}
		}
		return false
	}
	if findKey(payload, "creationTimestamp") {
		t.Error("apply payload must not carry any creationTimestamp key")
	}
}
