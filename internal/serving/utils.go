package serving

import (
	"fmt"
	"strings"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

const (
	// fieldManager identifies the operator's server-side-apply field ownership on
	// the serving resources — every write to them is an apply under this manager
	// (see applyDeployment/applyService/applyAutoscaler/applyDisruptionBudget). The
	// value is frozen: renaming it would strand the fields owned by the old manager
	// on live objects.
	fieldManager = "osrm-operator-serving"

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

	// The serving command: the osrm-routed binary and the flags the operator
	// sets on it — the routing algorithm the dataset was compiled for, and the
	// opt-in to map the data files instead of loading them into process memory.
	// The mmap value is spelled out because osrm-routed's option parser takes
	// the token after a bare --mmap as its value: `--mmap /data/x.osrm` is
	// rejected as an invalid boolean (verified on v6.0.0).
	servingBinary = "osrm-routed"
	algorithmFlag = "--algorithm"
	mmapFlag      = "--mmap=true"

	// servingPort is the port osrm-routed listens on; servicePort is the
	// stable port the Service exposes in front of it. The Service's targetPort
	// and the container port agree because both are set from servingPort;
	// servingPortName only labels the two port entries.
	servingPort     int32 = 5000
	servicePort     int32 = 80
	servingPortName       = "http"

	// osrmFileExtension is the suffix of the compiled dataset file osrm-routed opens.
	osrmFileExtension = ".osrm"

	// healthzPath is the probe endpoint: a trivial nearest-neighbor query that only
	// answers once the dataset is loaded.
	healthzPath = "/nearest/v1/healthz/0,0"

	// The startup window must cover dataset load PLUS lazy snapshot hydration —
	// restored cloud disks pull blocks on first read at ~50-100 MB/s — so the
	// ceiling is generous. The period is short because the kubelet notices a
	// started server only on the next tick, and a tick costs one refused
	// connection while the server is still loading. Liveness and readiness only
	// run after startup passes and use modest defaults.
	startupProbePeriodSeconds    int32 = 2
	startupProbeFailureThreshold int32 = 900
	probePeriodSeconds           int32 = 10
	probeFailureThreshold        int32 = 3

	// The Deployment's progress deadline must be explicit: the API default is far
	// below the startup-probe ceiling above, so every healthy dataset swap would be
	// stamped ProgressDeadlineExceeded mid-rollout. Derived from the startup probe
	// constants so the arithmetic has one owner; the margin absorbs pod scheduling,
	// snapshot-restore provisioning, and image pull — the time before the startup
	// probe even begins counting.
	servingProgressDeadlineMarginSeconds int32 = 300
	servingProgressDeadlineSeconds             = startupProbePeriodSeconds*startupProbeFailureThreshold +
		servingProgressDeadlineMarginSeconds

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

	// snapshotAPIGroup / volumeSnapshotKind identify the VolumeSnapshot dataSource of
	// the serving pods' ephemeral volume. Shared by the builder and by
	// ServedSnapshotName so the writer and the reader can never disagree on what a
	// snapshot reference looks like.
	snapshotAPIGroup   = "snapshot.storage.k8s.io"
	volumeSnapshotKind = "VolumeSnapshot"

	// servingRunAsUser / servingRunAsGroup run the serving pods as a fixed non-root
	// identity. The osrm-backend image declares no USER, so runAsNonRoot alone would
	// be rejected by the kubelet (ADR-0005); the values mirror the compile Job's.
	servingRunAsUser  int64 = 65532
	servingRunAsGroup int64 = 65532

	// defaultReplicas is the fallback when spec.serving.replicas is nil (the CRD
	// defaults it to 1, but a pure builder cannot rely on API-server defaulting).
	defaultReplicas int32 = 1

	// The operator's default pod anti-affinity: spread this deployment's serving
	// pods across hosts, at weight 100 — the maximum the API allows, so the
	// preference is as strong as a soft rule can be. Host and not zone on purpose —
	// see defaultPodAntiAffinity.
	defaultAntiAffinityTopologyKey       = corev1.LabelHostname
	defaultAntiAffinityWeight      int32 = 100

	// The autoscaler's behavior, which the operator sets itself and does not surface
	// in the API. Both directions are deliberately slow, and the numbers cannot be
	// recovered from the workload by reading them:
	//
	//   - Up: a new pod restores its own disk snapshot and loads a multi-GB graph, so
	//     it costs minutes rather than seconds. One pod per 600s is six per hour,
	//     which is at or under the roughly six disk-restores per snapshot, per target
	//     zone, per hour that GCP Compute Engine allows — the one provider limit this
	//     repo has measured, not a figure that holds everywhere. Past the limit the
	//     extra pods sit Pending until the window resets.
	//   - Down: removing a pod is instant and free, but RE-ADDING one costs the price
	//     above, so flapping is expensive in one direction only. The half-hour
	//     stabilization window is what keeps the count from flipping: a pod is
	//     dropped only after demand stayed low for the whole window.
	//
	// Kubernetes' own defaults are the opposite — scale up by doubling, scale down
	// after 300s — which suits a cheap stateless pod and not one that restores a disk.
	autoscalerScaleUpStabilizationSeconds   int32 = 120
	autoscalerScaleDownStabilizationSeconds int32 = 1800
	autoscalerPolicyPods                    int32 = 1
	autoscalerPolicyPeriodSeconds           int32 = 600

	// defaultTargetCPUUtilizationPercentage is the fallback when
	// spec.serving.autoscaling.targetCPUUtilizationPercentage is nil: the CRD carries
	// the same default, but a pure builder cannot rely on API-server defaulting.
	defaultTargetCPUUtilizationPercentage int32 = 60

	// osrmDeploymentKind is the kind the autoscaler scales through the OSRMDeployment's
	// own scale subresource. Spelled out beside the owner reference's kind so the two
	// strings this package writes into payloads have one home.
	osrmDeploymentKind = "OSRMDeployment"

	// progressDeadlineExceededReason is the reason the Deployment controller stamps
	// on Progressing once progressDeadlineSeconds elapses without progress. The
	// upstream constant lives in an internal package, so it is mirrored here rather
	// than imported.
	progressDeadlineExceededReason = "ProgressDeadlineExceeded"
)

// GetServingName returns the name of the OSRMDeployment's serving Deployment.
func GetServingName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetServiceName returns the name of the OSRMDeployment's Service.
func GetServiceName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetAutoscalerName returns the name of the OSRMDeployment's HorizontalPodAutoscaler.
func GetAutoscalerName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetDisruptionBudgetName returns the name of the OSRMDeployment's
// PodDisruptionBudget.
func GetDisruptionBudgetName(dep *osrmv1alpha1.OSRMDeployment) string {
	return dep.Name
}

// DatasetBasename returns the on-disk basename of a compiled dataset:
// "<region-leaf>-<sourceDate>". The Geofabrik prefix is stripped (e.g.
// "europe/croatia" -> "croatia"), mirroring the compile script's ${REGION##*/}
// so the serving command opens exactly the file the compile Job produced.
func DatasetBasename(region, sourceDate string) string {
	leaf := region[strings.LastIndex(region, "/")+1:]
	return fmt.Sprintf("%s-%s", leaf, sourceDate)
}
