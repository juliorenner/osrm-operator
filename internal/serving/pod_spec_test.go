package serving

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	"github.com/juliorenner/osrm-operator/internal/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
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

// Every probe hits the operator's endpoint: a trivial nearest query that answers only
// once the dataset is loaded.
func TestBuildServingDeploymentProbes(t *testing.T) {
	c := servingContainerOf(t, buildDeployment(t, newDeployment(), newBuiltDataset()))

	for name, p := range map[string]*corev1.Probe{
		"startup": c.StartupProbe, "readiness": c.ReadinessProbe, "liveness": c.LivenessProbe,
	} {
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
}

// The pod template carries each probe's resolved timing. Startup has a short period
// so a fast load is noticed within seconds. Readiness takes a slow pod out of the
// Service quickly; liveness kills only a pod silent for about five minutes, so a busy
// or cold pod is drained instead of restarted.
func TestBuildServingDeploymentProbeTiming(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		probes                               osrmv1alpha1.ServingProbesSpec
		wantStartup, wantReadiness, wantLive probeTiming
	}{
		{
			name:          "defaults",
			wantStartup:   probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 450},
			wantReadiness: probeTiming{periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30},
		},
		{
			name: "overrides",
			probes: osrmv1alpha1.ServingProbesSpec{
				Startup:   &osrmv1alpha1.ServingProbeSpec{FailureThreshold: ptr.To[int32](900)},
				Readiness: &osrmv1alpha1.ServingProbeSpec{TimeoutSeconds: ptr.To[int32](4)},
				Liveness:  &osrmv1alpha1.ServingProbeSpec{PeriodSeconds: ptr.To[int32](20)},
			},
			wantStartup:   probeTiming{periodSeconds: 2, timeoutSeconds: 1, failureThreshold: 900},
			wantReadiness: probeTiming{periodSeconds: 10, timeoutSeconds: 4, failureThreshold: 3},
			wantLive:      probeTiming{periodSeconds: 20, timeoutSeconds: 5, failureThreshold: 30},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep := newDeployment()
			dep.Spec.Serving.Probes = tc.probes
			c := servingContainerOf(t, buildDeployment(t, dep, newBuiltDataset()))

			if got := timingOf(c.StartupProbe); got != tc.wantStartup {
				t.Errorf("startup = %+v, want %+v", got, tc.wantStartup)
			}
			if got := timingOf(c.ReadinessProbe); got != tc.wantReadiness {
				t.Errorf("readiness = %+v, want %+v", got, tc.wantReadiness)
			}
			if got := timingOf(c.LivenessProbe); got != tc.wantLive {
				t.Errorf("liveness = %+v, want %+v", got, tc.wantLive)
			}
		})
	}
}

func timingOf(p *corev1.Probe) probeTiming {
	if p == nil {
		return probeTiming{}
	}
	return probeTiming{periodSeconds: p.PeriodSeconds, timeoutSeconds: p.TimeoutSeconds,
		failureThreshold: p.FailureThreshold}
}

// The serve command takes --algorithm from the DATASET (the effective value, never
// spec.dataset.algorithm: a swap must keep the old pods on the old dataset's flag)
// and --mmap from spec.serving.loadMode, with unset fields reading as ch and heap.
// spec.serving.args adds --threads and the extra flags.
func TestBuildServingDeploymentCommand(t *testing.T) {
	const datasetPath = "/data/croatia-260711.osrm"
	for _, tc := range []struct {
		name, specAlgorithm, datasetAlgorithm, loadMode string
		args                                            osrmv1alpha1.ServingArgsSpec
		resources                                       *osrmv1alpha1.ComputeResources
		want                                            []string
	}{
		{
			name: "defaults render the pre-field command unchanged",
			want: []string{"osrm-routed", "--algorithm", "ch", datasetPath},
		},
		{
			name:             "algorithm follows the dataset, not the spec",
			specAlgorithm:    osrmv1alpha1.AlgorithmCH,
			datasetAlgorithm: osrmv1alpha1.AlgorithmMLD,
			want:             []string{servingBinary, algorithmFlag, "mld", datasetPath},
		},
		{
			name:             "spec ahead of the dataset mid-swap keeps the dataset's algorithm",
			specAlgorithm:    osrmv1alpha1.AlgorithmMLD,
			datasetAlgorithm: osrmv1alpha1.AlgorithmCH,
			want:             []string{servingBinary, algorithmFlag, "ch", datasetPath},
		},
		{
			name:     "mmap appends --mmap=true",
			loadMode: osrmv1alpha1.LoadModeMmap,
			want:     []string{servingBinary, algorithmFlag, "ch", "--mmap=true", datasetPath},
		},
		{
			name:     "heap renders no --mmap=true",
			loadMode: osrmv1alpha1.LoadModeHeap,
			want:     []string{servingBinary, algorithmFlag, "ch", datasetPath},
		},
		{
			name:             "mld and mmap combine",
			datasetAlgorithm: osrmv1alpha1.AlgorithmMLD,
			loadMode:         osrmv1alpha1.LoadModeMmap,
			want:             []string{servingBinary, algorithmFlag, "mld", mmapFlag, datasetPath},
		},
		{
			name: "explicit threads come before the algorithm",
			args: osrmv1alpha1.ServingArgsSpec{Threads: ptr.To[int32](6)},
			want: []string{servingBinary, threadsFlag, "6", algorithmFlag, "ch", datasetPath},
		},
		{
			name:      "a CPU limit derives the thread count",
			resources: &osrmv1alpha1.ComputeResources{Limits: &osrmv1alpha1.ComputeQuantities{CPU: ptr.To(resource.MustParse("3"))}},
			want:      []string{servingBinary, threadsFlag, "6", algorithmFlag, "ch", datasetPath},
		},
		{
			name: "max table size comes after the threads, before the algorithm",
			args: osrmv1alpha1.ServingArgsSpec{Threads: ptr.To[int32](6), MaxTableSize: ptr.To[int32](8000)},
			want: []string{servingBinary, threadsFlag, "6", maxTableSizeFlag, "8000", algorithmFlag, "ch", datasetPath},
		},
		{
			name: "max table size alone passes no thread count",
			args: osrmv1alpha1.ServingArgsSpec{MaxTableSize: ptr.To[int32](8000)},
			want: []string{servingBinary, maxTableSizeFlag, "8000", algorithmFlag, "ch", datasetPath},
		},
		{
			// Extra flags sit before the operator's flags, never next to the
			// dataset path, so a multi-value flag cannot swallow the path.
			name:     "extra flags go first, in order",
			loadMode: osrmv1alpha1.LoadModeMmap,
			args: osrmv1alpha1.ServingArgsSpec{
				Threads: ptr.To[int32](4),
				Extra: []osrmv1alpha1.ServingExtraArg{
					matchingSizeArg, {Name: featureDatasetName, Value: "ROUTE_STEPS"}},
			},
			want: []string{servingBinary, matchingSizeFlag, "--disable-feature-dataset=ROUTE_STEPS",
				threadsFlag, "4", algorithmFlag, "ch", mmapFlag, datasetPath},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, ds := newDeployment(), newBuiltDataset()
			dep.Spec.Dataset.Algorithm = tc.specAlgorithm
			dep.Spec.Serving.LoadMode = tc.loadMode
			dep.Spec.Serving.Args = tc.args
			dep.Spec.Serving.Resources = tc.resources
			ds.Spec.Algorithm = tc.datasetAlgorithm

			c := servingContainerOf(t, buildDeployment(t, dep, ds))
			if !slices.Equal(c.Command, tc.want) {
				t.Errorf("command = %v, want %v", c.Command, tc.want)
			}
		})
	}
}

// servingResourcesBlock is the representative spec.serving.resources block the
// resources tests pin and clear: both request leaves set but only the memory
// limit, so an unset leaf (limits.cpu) can be proven absent rather than zeroed.
func servingResourcesBlock() *osrmv1alpha1.ComputeResources {
	return &osrmv1alpha1.ComputeResources{
		Requests: &osrmv1alpha1.ComputeQuantities{
			CPU:    ptr.To(resource.MustParse("500m")),
			Memory: ptr.To(resource.MustParse("1Gi")),
		},
		Limits: &osrmv1alpha1.ComputeQuantities{
			Memory: ptr.To(resource.MustParse("2Gi")),
		},
	}
}

// servingContainerJSON returns the serving container's raw JSON object from the
// marshaled Deployment apply configuration. Absence assertions must be scoped to
// the container: the ephemeral volume's claim template legitimately carries its
// own "resources" key (requests.storage), so a whole-payload scan would lie.
func servingContainerJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var payload struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []map[string]any `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshaling deployment payload: %v", err)
	}
	containers := payload.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(containers))
	}
	return containers[0]
}

// spec.serving.resources must ride the SSA payload onto the serving container when
// set — with exactly the set leaves — and emit no "resources" key at all when it
// asserts nothing: an asserted-but-empty field would stay operator-owned under
// server-side apply and keep a cleared block pinned on the live object.
func TestBuildServingDeploymentResources(t *testing.T) {
	t.Run("set leaves land verbatim, unset leaves stay absent", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Resources = servingResourcesBlock()

		got := servingContainerOf(t, buildDeployment(t, dep, newBuiltDataset())).Resources
		testutil.AssertResourceList(t, "requests", got.Requests, map[corev1.ResourceName]string{
			corev1.ResourceCPU:    "500m",
			corev1.ResourceMemory: "1Gi",
		})
		testutil.AssertResourceList(t, "limits", got.Limits, map[corev1.ResourceName]string{
			corev1.ResourceMemory: "2Gi",
		})
	})

	t.Run("unset block emits no resources key in the payload", func(t *testing.T) {
		raw := deploymentPayload(t, newDeployment(), newBuiltDataset())
		if _, ok := servingContainerJSON(t, raw)["resources"]; ok {
			t.Error(`payload must not carry a container "resources" key when the block is unset`)
		}
	})

	t.Run("unset block emits no resources key in mmap load mode either", func(t *testing.T) {
		// mmap trades committed memory for page cache, which could tempt a
		// load-mode-dependent default; the operator derives no resources in
		// either mode.
		dep := newDeployment()
		dep.Spec.Serving.LoadMode = osrmv1alpha1.LoadModeMmap

		raw := deploymentPayload(t, dep, newBuiltDataset())
		if _, ok := servingContainerJSON(t, raw)["resources"]; ok {
			t.Error(`payload must not carry a container "resources" key in mmap mode when the block is unset`)
		}
	})

	t.Run("block with no leaves emits no resources key in the payload", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Resources = &osrmv1alpha1.ComputeResources{}

		raw := deploymentPayload(t, dep, newBuiltDataset())
		if _, ok := servingContainerJSON(t, raw)["resources"]; ok {
			t.Error(`payload must not carry a container "resources" key when the block asserts nothing`)
		}
	})
}

// The pod template always carries an affinity: there is at least the operator's own
// default anti-affinity, so unlike the other optional scheduling fields it is never
// omitted from the payload.
func TestBuildServingDeploymentAffinity(t *testing.T) {
	t.Run("default affinity lands on the pod template", func(t *testing.T) {
		dep := newDeployment()

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.Affinity
		want := &corev1.Affinity{PodAntiAffinity: wantDefaultPodAntiAffinity(dep.Name)}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("affinity =\n%+v\nwant\n%+v", got, want)
		}
	})

	t.Run("declared affinity lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.Affinity = &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.Affinity
		want := &corev1.Affinity{PodAntiAffinity: userPodAntiAffinity()}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("affinity =\n%+v\nwant\n%+v", got, want)
		}
	})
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
		raw := deploymentPayload(t, newDeployment(), newBuiltDataset())
		for _, key := range []string{"nodeSelector", "tolerations"} {
			if bytes.Contains(raw, []byte(`"`+key+`"`)) {
				t.Errorf("payload must not carry %q when the serving pair is unset", key)
			}
		}
	})

	t.Run("nil tolerationSeconds is never asserted", func(t *testing.T) {
		dep := newDeployment()
		// Exists-on-key form. Unset scalar subfields (value, effect) may ride the
		// payload as empty values — pod semantics treat them as their defaults and
		// the tolerations list is atomic under SSA — but an unset tolerationSeconds
		// must stay absent: asserting 0 would mean "evict immediately" instead of
		// "tolerate forever".
		dep.Spec.Serving.Tolerations = []corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpExists,
		}}

		raw := deploymentPayload(t, dep, newBuiltDataset())
		if bytes.Contains(raw, []byte(`"tolerationSeconds"`)) {
			t.Error(`payload must not assert "tolerationSeconds" when it is unset`)
		}
	})
}

// spec.serving.priorityClassName must ride the SSA payload onto the pod template when
// set, and emit no key at all when unset: an asserted empty string would stay
// operator-owned under server-side apply and pin a cleared field on the live object.
func TestBuildServingDeploymentPriorityClassName(t *testing.T) {
	t.Run("set priorityClassName lands on the pod template", func(t *testing.T) {
		dep := newDeployment()
		dep.Spec.Serving.PriorityClassName = testPriorityClass

		got := buildDeployment(t, dep, newBuiltDataset()).Spec.Template.Spec.PriorityClassName
		if got != testPriorityClass {
			t.Errorf("priorityClassName = %q, want %q", got, testPriorityClass)
		}
	})

	t.Run("unset priorityClassName emits no key in the payload", func(t *testing.T) {
		// A whole-payload scan is honest for this key: no other field of the
		// generated Deployment is named priorityClassName.
		raw := deploymentPayload(t, newDeployment(), newBuiltDataset())
		if bytes.Contains(raw, []byte(`"priorityClassName"`)) {
			t.Error(`payload must not carry "priorityClassName" when it is unset`)
		}
	})
}

// A serving pod must outlive its endpoint removal: the preStop sleep keeps the
// container up while proxies stop routing to it, and the grace period must leave
// room for the sleep plus osrm-routed's own exit, or the kubelet would SIGKILL
// the pod in the middle of the sleep and defeat it.
func TestBuildServingDeploymentGracefulShutdown(t *testing.T) {
	deploy := buildDeployment(t, newDeployment(), newBuiltDataset())
	c := servingContainerOf(t, deploy)

	if c.Lifecycle == nil || c.Lifecycle.PreStop == nil || c.Lifecycle.PreStop.Sleep == nil {
		t.Fatalf("lifecycle = %+v, want a preStop sleep", c.Lifecycle)
	}
	if got := c.Lifecycle.PreStop.Sleep.Seconds; got != 10 {
		t.Errorf("preStop sleep = %ds, want 10", got)
	}

	grace := deploy.Spec.Template.Spec.TerminationGracePeriodSeconds
	if grace == nil {
		t.Fatal("terminationGracePeriodSeconds not set")
	}
	if *grace != 30 {
		t.Errorf("terminationGracePeriodSeconds = %d, want 30", *grace)
	}
	if *grace <= c.Lifecycle.PreStop.Sleep.Seconds {
		t.Errorf("grace period %ds must exceed the preStop sleep %ds", *grace, c.Lifecycle.PreStop.Sleep.Seconds)
	}
}
