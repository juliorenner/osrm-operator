package serving

import (
	"fmt"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"github.com/juliorenner/osrm-operator/internal/snapshot"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
)

const (
	// dataVolumeName is the pod volume holding the compiled dataset, restored per-pod
	// from the dataset's VolumeSnapshot via a generic ephemeral volume. Short and
	// distinctive on purpose: the per-pod PVC is named "<pod>-<volume>", and a
	// collision with a pre-existing PVC blocks pod start.
	dataVolumeName = "osrm-data"

	// dataMountPath is where the dataset volume is mounted inside the serving pod
	// (read-only).
	dataMountPath = "/data"

	// servingContainerName is the name of the osrm-routed container.
	servingContainerName = "osrm"

	// osrmFileExtension is the suffix of the compiled dataset file osrm-routed opens.
	osrmFileExtension = ".osrm"
)

const (
	// The serving command: the osrm-routed binary and the flags the operator
	// sets on it — the routing algorithm the dataset was compiled for, and the
	// opt-in to map the data files instead of loading them into process memory.
	// The mmap value is spelled out because osrm-routed's option parser takes
	// the token after a bare --mmap as its value: `--mmap /data/x.osrm` is
	// rejected as an invalid boolean (verified on v6.0.0).
	servingBinary = "osrm-routed"
	algorithmFlag = "--algorithm"
	mmapFlag      = "--mmap=true"
)

const (
	// servingPort is the port osrm-routed listens on. The Service's targetPort and
	// the container port agree because both are set from it (see servicePort);
	// servingPortName only labels the two port entries.
	servingPort     int32 = 5000
	servingPortName       = "http"

	// healthzPath is the probe endpoint: a trivial nearest-neighbor query that only
	// answers once the dataset is loaded.
	healthzPath = "/nearest/v1/healthz/0,0"

	// The startup window must cover dataset load PLUS lazy snapshot hydration —
	// restored cloud disks pull blocks on first read at ~50-100 MB/s — so the
	// ceiling is generous: 2s * 1200 = 40 minutes. A continent-sized dataset
	// needs tens of minutes for the load alone. The period is short because the kubelet notices a
	// started server only on the next tick, and a tick costs one refused
	// connection while the server is still loading. Liveness and readiness only
	// run after startup passes.
	startupProbePeriodSeconds    int32 = 2
	startupProbeFailureThreshold int32 = 1200
	probePeriodSeconds           int32 = 10

	// osrm-routed answers probes on its request threads, so a busy or cold pod
	// answers late. Readiness takes such a pod out of the Service after ~30s,
	// which sheds its load; 2s rather than 1s keeps a briefly busy pod in rotation.
	readinessProbeTimeoutSeconds   int32 = 2
	readinessProbeFailureThreshold int32 = 3

	// Liveness kills only a pod silent for ~5 minutes (30 x 10s, 5s each to answer).
	// The old shared 1s x 3 probe killed healthy pods on a GKE cluster: cold mmap
	// pods at normal load and heap pods at their CPU limit, each kill a full reload.
	// A pod failing readiness is already out of the Service, so waiting costs
	// capacity, not errors, and a cold mmap pod was seen silent for minutes.
	livenessProbeTimeoutSeconds   int32 = 5
	livenessProbeFailureThreshold int32 = 30
)

const (
	// Graceful shutdown. A terminating pod is removed from the Service's endpoints
	// asynchronously, so for a few seconds after SIGTERM the proxies in front
	// (kube-proxy, an Envoy or HAProxy ingress) still send it requests; a process
	// that exits at once turns each of those into a connection error during every
	// rolling update. The preStop sleep holds the container up while the endpoint
	// removal propagates, and only then does the kubelet send SIGTERM. It uses the
	// native sleep lifecycle action (Kubernetes 1.30+), which needs no binary in
	// the image and no writable filesystem. The grace period is derived from the
	// sleep so the two cannot drift: the remainder is what osrm-routed gets to
	// exit, which it does immediately.
	preStopSleepSeconds                  int64 = 10
	terminationGraceMarginSeconds        int64 = 20
	servingTerminationGracePeriodSeconds       = preStopSleepSeconds + terminationGraceMarginSeconds

	// servingRunAsUser / servingRunAsGroup run the serving pods as a fixed non-root
	// identity. The osrm-backend image declares no USER, so runAsNonRoot alone would
	// be rejected by the kubelet (ADR-0005); the values mirror the compile Job's.
	servingRunAsUser  int64 = 65532
	servingRunAsGroup int64 = 65532
)

// servingPodSpec builds the serving pod spec. The optional spec.serving fields below
// are emitted only when set: an asserted-but-empty field would still be
// operator-owned in the SSA payload, whereas omitting it lets a cleared field
// actually drop off the live object. Affinity is the exception, always asserted,
// because there is always at least the operator's default anti-affinity (see
// servingAffinity).
func servingPodSpec(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	labels map[string]string) (*corev1ac.PodSpecApplyConfiguration, error) {
	serving := dep.Spec.Serving

	affinity, err := servingAffinity(serving.Affinity, labels)
	if err != nil {
		return nil, fmt.Errorf("building serving affinity: %w", err)
	}

	container := servingContainer(ds, serving)
	if requirements := resourceRequirementsApplyConfiguration(serving.Resources); requirements != nil {
		container.WithResources(requirements)
	}

	spec := corev1ac.PodSpec().
		WithSecurityContext(podSecurityContext()).
		WithTerminationGracePeriodSeconds(servingTerminationGracePeriodSeconds).
		WithAffinity(affinity).
		WithVolumes(datasetVolume(dep, ds, labels)).
		WithContainers(container)

	if len(serving.NodeSelector) > 0 {
		spec.WithNodeSelector(serving.NodeSelector)
	}
	if len(serving.Tolerations) > 0 {
		spec.WithTolerations(tolerationApplyConfigurations(serving.Tolerations)...)
	}
	if serving.PriorityClassName != "" {
		spec.WithPriorityClassName(serving.PriorityClassName)
	}
	return spec, nil
}

// resourceRequirementsApplyConfiguration converts the optional serving resources
// block to its apply-configuration counterpart, field by field like
// tolerationApplyConfigurations. Only set leaves appear in the lists, and a block
// asserting nothing converts to nil so the caller emits no resources field at all.
func resourceRequirementsApplyConfiguration(
	resources *osrmv1alpha1.ComputeResources) *corev1ac.ResourceRequirementsApplyConfiguration {
	if resources == nil {
		return nil
	}
	requests := resources.Requests.ResourceList()
	limits := resources.Limits.ResourceList()
	if requests == nil && limits == nil {
		return nil
	}

	requirements := corev1ac.ResourceRequirements()
	if requests != nil {
		requirements.WithRequests(requests)
	}
	if limits != nil {
		requirements.WithLimits(limits)
	}
	return requirements
}

// tolerationApplyConfigurations converts API tolerations to their
// apply-configuration counterparts field by field. Unset scalar fields are copied
// as-is: pod tolerations treat an empty key, operator, value, or effect as their
// documented defaults, and the tolerations list is atomic under server-side apply,
// so the operator owns the whole list regardless of which item fields are set.
func tolerationApplyConfigurations(tolerations []corev1.Toleration) []*corev1ac.TolerationApplyConfiguration {
	out := make([]*corev1ac.TolerationApplyConfiguration, 0, len(tolerations))
	for _, t := range tolerations {
		ac := corev1ac.Toleration().
			WithKey(t.Key).
			WithOperator(t.Operator).
			WithValue(t.Value).
			WithEffect(t.Effect)
		if t.TolerationSeconds != nil {
			ac = ac.WithTolerationSeconds(*t.TolerationSeconds)
		}
		out = append(out, ac)
	}
	return out
}

// datasetVolume is the generic ephemeral volume every serving pod restores its own
// dataset copy from (snapshot-per-pod): a per-pod PVC provisioned from the built
// OSRMDataset's VolumeSnapshot, sized and classed by the OSRMDeployment's storage
// spec.
func datasetVolume(dep *osrmv1alpha1.OSRMDeployment, ds *osrmv1alpha1.OSRMDataset,
	labels map[string]string) *corev1ac.VolumeApplyConfiguration {
	return corev1ac.Volume().
		WithName(dataVolumeName).
		WithEphemeral(corev1ac.EphemeralVolumeSource().
			WithVolumeClaimTemplate(corev1ac.PersistentVolumeClaimTemplate().
				WithLabels(labels).
				WithSpec(corev1ac.PersistentVolumeClaimSpec().
					WithAccessModes(corev1.ReadWriteOnce).
					WithStorageClassName(dep.Spec.Storage.StorageClassName).
					// Must be >= the snapshot's restoreSize; the snapshot is
					// cut from the build PVC sized by this same field.
					WithResources(corev1ac.VolumeResourceRequirements().
						WithRequests(corev1.ResourceList{
							corev1.ResourceStorage: dep.Spec.Storage.Size,
						})).
					WithDataSource(corev1ac.TypedLocalObjectReference().
						WithAPIGroup(snapshotAPIGroup).
						WithKind(volumeSnapshotKind).
						WithName(snapshot.GetSnapshotName(ds.Name))))))
}

// servingContainer runs osrm-routed against the restored dataset, with the engine
// version the dataset was built with and the read-only data mount.
func servingContainer(ds *osrmv1alpha1.OSRMDataset, serving osrmv1alpha1.ServingSpec) *corev1ac.ContainerApplyConfiguration {
	return corev1ac.Container().
		WithName(servingContainerName).
		WithImage(compiler.GetOSRMImage(ds.Spec.BackendVersion)).
		WithCommand(servingCommand(ds, serving)...).
		WithPorts(corev1ac.ContainerPort().
			WithContainerPort(servingPort).
			WithName(servingPortName)).
		WithSecurityContext(containerSecurityContext()).
		WithLifecycle(corev1ac.Lifecycle().
			WithPreStop(corev1ac.LifecycleHandler().
				WithSleep(corev1ac.SleepAction().WithSeconds(preStopSleepSeconds)))).
		WithVolumeMounts(corev1ac.VolumeMount().
			WithName(dataVolumeName).
			WithMountPath(dataMountPath).
			WithReadOnly(true)).
		// See startupProbePeriodSeconds for why the startup window is this wide.
		WithStartupProbe(probe(startupProbePeriodSeconds, startupProbeFailureThreshold)).
		WithLivenessProbe(probe(probePeriodSeconds, livenessProbeFailureThreshold).
			WithTimeoutSeconds(livenessProbeTimeoutSeconds)).
		WithReadinessProbe(probe(probePeriodSeconds, readinessProbeFailureThreshold).
			WithTimeoutSeconds(readinessProbeTimeoutSeconds))
}

// servingCommand is the osrm-routed command line. The algorithm comes from the
// DATASET, never from spec.dataset.algorithm: compiled data holds exactly one
// algorithm's files, and osrm-routed aborts at startup on a mismatch, so during a
// swap the old pods must keep the old dataset's flag while the new ones get the new
// (the same desired-vs-effective rule as the image tag). The load mode comes from
// spec.serving.loadMode: --mmap maps the data files instead of loading them into
// process memory. The user's extraArgs go first, before the operator's own flags:
// osrm-routed's parser takes the token after a flag with an implicit value as that
// flag's value (the --mmap=true spelling exists for this reason), so a user flag
// placed right before the dataset path could swallow it, while one placed before
// "--algorithm" cannot. A command edit is the only thing these fields move in the
// pod template, so they roll in place.
func servingCommand(ds *osrmv1alpha1.OSRMDataset, serving osrmv1alpha1.ServingSpec) []string {
	datasetPath := dataMountPath + "/" +
		compiler.DatasetBasename(ds.Spec.Region, ds.Spec.SourceDate) + osrmFileExtension

	command := append([]string{servingBinary}, serving.ExtraArgs...)
	command = append(command, algorithmFlag, ds.Spec.AlgorithmOrDefault())
	if serving.LoadMode == osrmv1alpha1.LoadModeMmap {
		command = append(command, mmapFlag)
	}
	return append(command, datasetPath)
}

// probe returns an HTTP probe against osrm-routed's health endpoint: a trivial
// nearest query that only answers once the dataset is loaded.
func probe(periodSeconds, failureThreshold int32) *corev1ac.ProbeApplyConfiguration {
	return corev1ac.Probe().
		WithHTTPGet(corev1ac.HTTPGetAction().
			WithPath(healthzPath).
			WithPort(intstr.FromInt32(servingPort))).
		WithPeriodSeconds(periodSeconds).
		WithFailureThreshold(failureThreshold)
}

// podSecurityContext runs the serving pods as a fixed non-root identity (the
// osrm-backend image declares no USER, so runAsNonRoot alone would be rejected by the
// kubelet) and sets fsGroup so the restored dataset volume is group-readable,
// mirroring the compile Job (ADR-0005).
func podSecurityContext() *corev1ac.PodSecurityContextApplyConfiguration {
	return corev1ac.PodSecurityContext().
		WithRunAsNonRoot(true).
		WithRunAsUser(servingRunAsUser).
		WithRunAsGroup(servingRunAsGroup).
		WithFSGroup(servingRunAsGroup).
		WithSeccompProfile(corev1ac.SeccompProfile().
			WithType(corev1.SeccompProfileTypeRuntimeDefault))
}

// containerSecurityContext hardens the serving container: drop all Linux
// capabilities, block privilege escalation, and run with a read-only root filesystem.
// osrm-routed serves entirely from the read-only dataset mount and writes nothing at
// runtime — verified by running it with no writable volume at all. If a future image
// ever needs scratch space, its pod fails the startup probe and the rollout stalls
// without dropping availability (maxUnavailable=0).
func containerSecurityContext() *corev1ac.SecurityContextApplyConfiguration {
	return corev1ac.SecurityContext().
		WithAllowPrivilegeEscalation(false).
		WithReadOnlyRootFilesystem(true).
		WithCapabilities(corev1ac.Capabilities().WithDrop("ALL"))
}
