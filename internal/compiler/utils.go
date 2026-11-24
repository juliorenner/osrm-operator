package compiler

import (
	"fmt"

	"github.com/juliorenner/osrm-operator/api/v1alpha1"
)

const (
	compileJobNamePattern = "%s-compile"

	// osrmImageRepo is the OSRM backend image repository. The tag is supplied
	// per-dataset via GetOSRMImage.
	osrmImageRepo = "ghcr.io/project-osrm/osrm-backend"

	// curlImage is a minimal, non-root image with curl used by the download
	// initContainer. The osrm-backend image ships no HTTP client, and installing
	// one at runtime (apt-get) would require running the container as root.
	curlImage = "curlimages/curl:8.11.1"

	// GeofabrikBaseURL is the host serving the immutable dated PBF snapshots.
	GeofabrikBaseURL = "https://download.geofabrik.de"

	// dataMountPath is where the build PVC is mounted inside the compile Job.
	dataMountPath = "/data"

	// shellInterpreter runs both container scripts. POSIX sh, not bash: recent
	// osrm-backend images (v6.0.0+) ship no bash, and neither script needs one.
	shellInterpreter = "/bin/sh"

	// Environment variable names carrying the per-dataset values the compile
	// script reads. Shared with the Job builder so the names cannot drift.
	envRegion     = "REGION"
	envProfile    = "PROFILE"
	envSourceDate = "SOURCE_DATE"
	envAlgorithm  = "ALGORITHM"

	// buildVolumeName is the pod volume name referencing the build PVC.
	buildVolumeName = "osrm-build-data"

	// compileContainerName is the name of the main compile container;
	// downloadContainerName is the name of the download initContainer.
	compileContainerName  = "compile"
	downloadContainerName = "download"

	// compileRunAsUser / compileRunAsGroup run the Job's pods as a fixed non-root
	// identity. The same value is reused for fsGroup so the build PVC is
	// group-writable and shared between the download initContainer and the
	// compile container.
	compileRunAsUser  int64 = 65532
	compileRunAsGroup int64 = 65532

	// compileBackoffLimit bounds Job retries on failure.
	compileBackoffLimit int32 = 3

	// compileTTLSeconds keeps a finished Job around for 7 days before the TTL
	// controller garbage-collects it.
	compileTTLSeconds int32 = 604800

	// compileActiveDeadlineSeconds bounds total Job runtime (24h). Generous
	// default; large continents can compile for hours. Tunable later.
	compileActiveDeadlineSeconds int64 = 86400

	// The download initContainer's fixed compute envelope. curl's footprint is
	// workload-independent — it streams the .pbf straight to the PVC — so the
	// dataset's user-set compile resources never apply to it; fixed values also
	// satisfy kube-linter's per-container checks, which demand a CPU request and
	// a memory limit on every container, initContainers included.
	downloadCPURequest    = "50m"
	downloadMemoryRequest = "64Mi"
	downloadCPULimit      = "200m"
	downloadMemoryLimit   = "256Mi"

	// sourceNotFoundExitCode is the exit code the download script uses for a
	// definitive HTTP 404 on the download — the dated Geofabrik extract does not
	// exist and never will. It is chosen distinct from curl's own exit codes (the
	// script only ever produces it via an explicit `exit`), so the Job's
	// podFailurePolicy can fail fast on exactly this case. Any other download
	// failure (5xx, network) exits non-zero without this code, so it counts
	// against backoffLimit and is retried as transient.
	sourceNotFoundExitCode int32 = 44

	// oomKilledExitCode is the exit code of a container killed with SIGKILL
	// (128+9) — what the kernel OOM killer delivers when the container exceeds
	// its memory limit. The Job's podFailurePolicy fails fast on it for the
	// compile container, but only when the dataset spec sets a memory limit:
	// against the spec's own limit the OOM recurs on every retry, so retrying
	// is doomed (see BuildCompileJob).
	oomKilledExitCode int32 = 137

	// oomKilledTerminationReason is the container termination reason the kubelet
	// stamps for a memory-limit kill. Failure attribution accepts either this
	// reason or a bare exit 137: cgroup-v1 nodes and some runtimes report
	// reason "Error" with exit code 137 for the same kill.
	oomKilledTerminationReason = "OOMKilled"
)

func GetCompileJobName(datasetName string) string {
	return fmt.Sprintf(compileJobNamePattern, datasetName)
}

// GetOSRMImage returns the fully-qualified OSRM backend image reference for the
// given backend version, e.g. "ghcr.io/project-osrm/osrm-backend:latest".
func GetOSRMImage(version string) string {
	return fmt.Sprintf("%s:%s", osrmImageRepo, version)
}

// buildDownloadScript returns the POSIX-sh script run by the download initContainer
// (curlImage). It reads REGION and SOURCE_DATE from the environment, downloads the
// immutable dated Geofabrik snapshot ({region}/{name}-YYMMDD.osm.pbf, where {name} is
// the region's last path segment) and its .md5 into /data, and verifies the checksum.
// Geofabrik serves each region's extracts from the region's own directory; the flat
// path beside it only redirects there, and that redirect answers 503 or hangs often
// enough to fail a build, so the canonical path is the one fetched.
//
// It distinguishes a definitive HTTP 404 (missing/wrong dated extract — exit
// sourceNotFoundExitCode so the Job fails fast and terminally) from any other failure
// (5xx, network — non-zero without that code, so backoffLimit retries it as transient).
// curl without --fail exits 0 for an HTTP error response, so the real status is read
// from %{http_code}.
func buildDownloadScript() string {
	return fmt.Sprintf(`set -eu
cd %[1]s

# Strip the Geofabrik region prefix (e.g. "europe/croatia" -> "croatia"): it is both
# the file name upstream serves inside the region's directory and the basename embedded
# in the .md5 checksum file, which md5sum -c reads back.
BASENAME="${%[2]s##*/}-${%[3]s}"
PBF="${BASENAME}.osm.pbf"

fetch() {
  url="$1"; out="$2"
  if ! code="$(curl -sSL --retry 3 --retry-connrefused -o "$out" -w '%%{http_code}' "$url")"; then
    echo "transport error fetching $url" >&2
    return 1
  fi
  case "$code" in
    200) return 0 ;;
    404) echo "source extract not found (HTTP 404): $url" >&2; exit %[5]d ;;
    *)   echo "unexpected HTTP $code fetching $url" >&2; return 1 ;;
  esac
}

fetch "%[4]s/${%[2]s}/${BASENAME}.osm.pbf"     "${PBF}"
fetch "%[4]s/${%[2]s}/${BASENAME}.osm.pbf.md5" "${PBF}.md5"
md5sum -c "${PBF}.md5"
`, dataMountPath, envRegion, envSourceDate, GeofabrikBaseURL, sourceNotFoundExitCode)
}

// buildCompileScript returns the POSIX sh script run by the main compile container. The
// download initContainer has already staged the verified .pbf in /data, so this only
// runs osrm-extract and then the ALGORITHM's preprocessing into /data: osrm-contract
// for CH, osrm-partition then osrm-customize for MLD, and finally deletes the source
// extract: osrm-routed never reads the .pbf, and leaving it in /data would put a file
// nearly as big as the compiled data itself into every snapshot and per-pod restore.
// The script text is the same for every dataset; only the env var differs. It must
// stay /bin/sh-compatible: recent
// osrm-backend images (e.g. v6.0.0) ship no bash, and the script has no pipelines, so
// `set -eu` gives the same failure semantics.
func buildCompileScript() string {
	return fmt.Sprintf(`set -eu
cd %[1]s

BASENAME="${%[2]s##*/}-${%[4]s}"
PBF="${BASENAME}.osm.pbf"

osrm-extract -p "/opt/${%[3]s}.lua" "${PBF}"
case "${%[5]s}" in
  %[6]s)
    osrm-partition "${BASENAME}.osrm"
    osrm-customize "${BASENAME}.osrm"
    ;;
  *)
    osrm-contract "${BASENAME}.osrm"
    ;;
esac
rm -f "${PBF}" "${PBF}.md5"
`, dataMountPath, envRegion, envProfile, envSourceDate, envAlgorithm, v1alpha1.AlgorithmMLD)
}
