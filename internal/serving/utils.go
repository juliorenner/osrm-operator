package serving

import (
	"fmt"
	"strings"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	// fieldManager identifies the operator's server-side-apply field ownership on
	// the serving Deployment (see updateDeployment).
	fieldManager = "osrm-operator-serving"

	// dataVolumeName is the pod volume holding the compiled dataset, restored per-pod
	// from the dataset's VolumeSnapshot via a generic ephemeral volume. Short and
	// distinctive on purpose: the per-pod PVC is named "<pod>-<volume>", and a
	// collision with a pre-existing PVC blocks pod start.
	dataVolumeName = "osrm-data"

	// tmpVolumeName is a small emptyDir mounted at /tmp as insurance for the
	// read-only root filesystem (ADR-0005).
	tmpVolumeName = "tmp"

	// dataMountPath is where the dataset volume is mounted inside the serving pod
	// (read-only); tmpMountPath is where the scratch emptyDir is mounted.
	dataMountPath = "/data"
	tmpMountPath  = "/tmp"

	// servingContainerName is the name of the osrm-routed container.
	servingContainerName = "osrm"

	// servingPort is the port osrm-routed listens on; servicePort is the
	// stable port the Service exposes in front of it.
	servingPort int32 = 5000
	servicePort int32 = 80

	// healthzPath is the probe endpoint: a trivial nearest-neighbor query that only
	// answers once the dataset is loaded.
	healthzPath = "/nearest/v1/healthz/0,0"

	// The startup window must cover dataset load PLUS lazy snapshot hydration —
	// restored cloud disks pull blocks on first read at ~50-100 MB/s — so the
	// ceiling is generous: 10s * 180 ≈ 30 minutes. Liveness/readiness only run
	// after startup passes and use modest defaults. Probe tuning knobs can be
	// added to the API later if real datasets need them.
	startupProbePeriodSeconds    int32 = 10
	startupProbeFailureThreshold int32 = 180
	probePeriodSeconds           int32 = 10
	probeFailureThreshold        int32 = 3

	// servingRunAsUser / servingRunAsGroup run the serving pods as a fixed non-root
	// identity. The osrm-backend image declares no USER, so runAsNonRoot alone would
	// be rejected by the kubelet (ADR-0005); the values mirror the compile Job's.
	servingRunAsUser  int64 = 65532
	servingRunAsGroup int64 = 65532

	// defaultReplicas is the fallback when spec.serving.replicas is nil (the CRD
	// defaults it to 1, but a pure builder cannot rely on API-server defaulting).
	defaultReplicas int32 = 1
)

// GetServingName returns the name of the OSRMDeployment's serving Deployment.
func GetServingName(dep *v1alpha1.OSRMDeployment) string {
	return dep.Name
}

// GetServiceName returns the name of the OSRMDeployment's Service.
func GetServiceName(dep *v1alpha1.OSRMDeployment) string {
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
