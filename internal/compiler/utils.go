package compiler

import (
	"fmt"
	"time"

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
	// default; large continents can compile for hours.
	compileActiveDeadlineSeconds int64 = 86400

	// safeToEvictAnnotation is the cluster-autoscaler's per-pod eviction opt-out.
	safeToEvictAnnotation = "cluster-autoscaler.kubernetes.io/safe-to-evict"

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

	// oomKilledExitCode is 128+9: a container killed with SIGKILL. It names the
	// signal, not what sent it, so it is a fallback rather than proof of an OOM
	// kill — it is treated as one for the runtimes that stamp reason "Error"
	// instead of oomKilledTerminationReason.
	oomKilledExitCode int32 = 137

	// oomKilledTerminationReason is the container termination reason the kubelet
	// stamps for a memory-limit kill, and the one reliable sign of one. Failure
	// attribution accepts this reason or a bare oomKilledExitCode: cgroup-v1 nodes
	// and some runtimes report reason "Error" with exit code 137 for the same kill.
	oomKilledTerminationReason = "OOMKilled"

	// downloadProgressInterval is how often the download script logs how far the .pbf
	// download is. A continent takes an hour or more, and curl -s prints nothing until
	// it ends, so without these lines a running download looks stuck.
	downloadProgressInterval = time.Minute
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
// immutable dated Geofabrik extract and its .md5 into /data, and verifies the checksum.
// The URL it assembles in shell is SourceExtractURL's — that function owns the shape
// and the reason for it, and TestScriptsDeriveTheSameBasename holds the two sides
// together.
//
// It distinguishes a definitive HTTP 404 (missing/wrong dated extract — exit
// sourceNotFoundExitCode so the Job fails fast and terminally) from any other failure
// (5xx, network — non-zero without that code, so backoffLimit retries it as transient).
// curl's exit code does not name the HTTP status, so the script reads it from
// %{http_code}.
//
// The build volume outlives a failed pod (backoffLimit retries run in the same Job,
// ADR-0004), so a retry reuses a .pbf that already matches its checksum and resumes a
// partial one instead of fetching it again from the start: a continent is tens of GB,
// and the extract server asks clients not to download the same large files again.
func buildDownloadScript() string {
	return renderDownloadScript(dataMountPath, GeofabrikBaseURL, downloadProgressInterval)
}

// renderDownloadScript is buildDownloadScript with the data directory, the download
// server and the progress interval as parameters, so a test can run the real script
// against a local server in a temporary directory without waiting a minute per line.
func renderDownloadScript(dataDir, baseURL string, progressInterval time.Duration) string {
	return fmt.Sprintf(`set -eu
cd %[1]s

# Strip the Geofabrik region prefix (e.g. "europe/croatia" -> "croatia"): it is both
# the file name upstream serves inside the region's directory and the basename embedded
# in the .md5 checksum file, which md5sum -c reads back.
BASENAME="${%[2]s##*/}-${%[3]s}"
PBF="${BASENAME}.osm.pbf"
HEADERS="${PBF}.headers"

fail() { echo "$*" >&2; exit 1; }

# progress_line prints how much of the .pbf is on the volume and, when the answer
# named it, the size of the whole file. A resumed answer (206) gives that size after
# the "/" of its Content-Range; its Content-Length is only the rest. ls -ln reads the
# size without reading the file.
progress_line() {
  size="$(ls -ln "${PBF}" | awk '{ print $5 }')"
  cat "${HEADERS}" | awk -v name="${PBF}" -v size="${size:-0}" '
    function human(bytes) {
      if (bytes >= 1e9) return sprintf("%%.1f GB", bytes / 1e9)
      if (bytes >= 1e6) return sprintf("%%.1f MB", bytes / 1e6)
      return sprintf("%%.0f KB", bytes / 1e3)
    }
    { sub(/\r$/, ""); header = tolower($0) }
    header ~ /^http\// { status = $2; total = 0 }
    status == 200 && header ~ /^content-length: *[0-9]+$/ { total = $2 + 0 }
    status == 206 && header ~ /^content-range: *bytes [0-9]+-[0-9]+\/[0-9]+$/ { total = substr(header, index(header, "/") + 1) + 0 }
    END {
      if (total > 0) printf "downloading %%s: %%s of %%s (%%d %%%%)\n", name, human(size), human(total), size * 100 / total
      else printf "downloading %%s: %%s\n", name, human(size)
    }'
}

# report_progress prints a progress line every interval until it is stopped, or until
# the script's shell ($$) is gone, whatever ended it. It runs without set -e and with
# its errors discarded: a line it cannot print is skipped, never a failure. The sleep
# runs in the background so the TERM trap stops it too; a sleep left behind would hold
# the container's output open.
report_progress() {
  set +e
  nap=""
  trap 'kill "$nap"; exit 0' TERM
  while :; do
    sleep %[6]d &
    nap=$!
    wait "$nap"
    kill -0 "$$" || exit 0
    progress_line
  done
}

reporter=""
start_progress() {
  report_progress 2>/dev/null &
  reporter=$!
}

# stop_progress runs after every .pbf fetch and again on exit, because fetch exits by
# itself on a 404. It cannot fail, so it never changes the script's exit code. The
# headers file would otherwise end up in the snapshot.
stop_progress() {
  if [ -n "$reporter" ]; then
    kill "$reporter" 2>/dev/null || true
    wait "$reporter" 2>/dev/null || true
    reporter=""
  fi
  rm -f "${HEADERS}" || true
}
trap stop_progress EXIT

# fetch URL FILE [CURL_FLAGS...] leaves the HTTP status in code (000: no answer) and
# curl's exit code in curl_exit. --fail keeps an HTTP error page out of FILE, which may
# hold a partial download worth keeping.
fetch() {
  url="$1"; out="$2"; shift 2
  curl_exit=0
  code="$(curl -fsSL --retry 3 --retry-connrefused "$@" -o "$out" -w '%%{http_code}' "$url")" || curl_exit=$?
  if [ "$code" = 404 ]; then
    echo "source extract not found (HTTP 404): $url" >&2
    exit %[5]d
  fi
  return "$curl_exit"
}

# fetch_pbf [CURL_FLAGS...] is fetch for the extract, with progress lines while it
# runs. curl writes the answer's headers to HEADERS (-D), so the total size costs no
# extra request.
fetch_pbf() {
  start_progress
  pbf_exit=0
  fetch "%[4]s/${%[2]s}/${BASENAME}.osm.pbf" "${PBF}" -D "${HEADERS}" "$@" || pbf_exit=$?
  stop_progress
  return "$pbf_exit"
}

# The checksum first: it is small, and it decides whether a .pbf on the volume is usable.
# A bad one (an HTML page, a cut-off answer) would fail every check and throw away a
# good .pbf on each retry, so stop before using it.
fetch "%[4]s/${%[2]s}/${BASENAME}.osm.pbf.md5" "${PBF}.md5" ||
  fail "could not fetch $url (curl exit $curl_exit, HTTP $code)"
if [ "$(grep -c '' "${PBF}.md5")" -ne 1 ] || ! grep -Eqx "[0-9a-fA-F]{32} [ *]${PBF}" "${PBF}.md5"; then
  fail "${PBF}.md5 is not a checksum line for ${PBF}; not touching the volume"
fi

# A .pbf found on the volume is used only if the checksum says so. Usually it was left
# by an earlier pod of this Job; the compile script deletes it once a build succeeds.
if [ -f "${PBF}" ] && md5sum -c "${PBF}.md5" >/dev/null 2>&1; then
  echo "${PBF} from an earlier attempt matches its checksum, skipping the download"
  exit 0
fi

if [ -f "${PBF}" ]; then
  echo "resuming ${PBF} from an earlier attempt"
  # curl takes HTTP 416 (the file is already full length) as success, so the checksum
  # decides.
  if fetch_pbf -C - && md5sum -c "${PBF}.md5"; then
    exit 0
  fi
  # Resuming cannot work when the resumed file fails the checksum (curl exit 0), the
  # range is ignored (33) or refused with a 4xx (22). Anything else (no answer, a cut
  # transfer, a timeout, a rate limit, a 5xx) can pass: keep the partial file.
  case "$curl_exit:$code" in
    22:408|22:429) fail "could not resume $url (curl exit $curl_exit, HTTP $code)" ;;
    0:*|33:*|22:4??) ;;
    *) fail "could not resume $url (curl exit $curl_exit, HTTP $code)" ;;
  esac
  echo "the server did not resume ${PBF} (curl exit $curl_exit, HTTP $code); downloading it again from the start"
  rm -f "${PBF}"
fi

fetch_pbf ||
  fail "could not fetch $url (curl exit $curl_exit, HTTP $code)"
md5sum -c "${PBF}.md5"
`, dataDir, envRegion, envSourceDate, baseURL, sourceNotFoundExitCode, int(progressInterval/time.Second))
}

// buildCompileScript returns the POSIX sh script run by the main compile container.
// Deletes the .pbf after preprocessing: osrm-routed never reads it, and it would nearly
// double every snapshot and per-pod restore.
// Flushes the volume last: the snapshot is cut seconds after the Job completes, while the
// kernel can still hold gigabytes of the last-written file in memory, so without it the
// snapshot can capture a truncated file.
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
sync -f %[1]s
`, dataMountPath, envRegion, envProfile, envSourceDate, envAlgorithm, v1alpha1.AlgorithmMLD)
}
