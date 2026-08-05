package compiler

import "fmt"

const (
	compileJobNamePattern = "%s-compile"

	// osrmImageRepo is the OSRM backend image repository. The tag is supplied
	// per-dataset via GetOSRMImage.
	osrmImageRepo = "ghcr.io/project-osrm/osrm-backend"

	// geofabrikBaseURL is the host serving the immutable dated PBF snapshots.
	geofabrikBaseURL = "https://download.geofabrik.de"

	// dataMountPath is where the build PVC is mounted inside the compile Job.
	dataMountPath = "/data"

	// Environment variable names carrying the per-dataset values the compile
	// script reads. Shared with the Job builder so the names cannot drift.
	envRegion     = "REGION"
	envProfile    = "PROFILE"
	envSourceDate = "SOURCE_DATE"

	// buildVolumeName is the pod volume name referencing the build PVC.
	buildVolumeName = "osrm-build-data"

	// compileContainerName is the name of the compile container.
	compileContainerName = "compile"

	// compileBackoffLimit bounds Job retries on failure.
	compileBackoffLimit int32 = 3

	// compileTTLSeconds keeps a finished Job around for 7 days before the TTL
	// controller garbage-collects it.
	compileTTLSeconds int32 = 604800

	// compileActiveDeadlineSeconds bounds total Job runtime (24h). Generous
	// default; large continents can compile for hours. Tunable later.
	compileActiveDeadlineSeconds int64 = 86400

	// sourceNotFoundExitCode is the exit code the compile script uses for a
	// definitive HTTP 404 on the download — the dated Geofabrik extract does not
	// exist and never will. It is chosen distinct from curl's own exit codes (the
	// script only ever produces it via an explicit `exit`), so the Job's
	// podFailurePolicy can fail fast on exactly this case. Any other download
	// failure (5xx, network) exits non-zero without this code, so it counts
	// against backoffLimit and is retried as transient.
	sourceNotFoundExitCode int32 = 44
)

func GetCompileJobName(datasetName string) string {
	return fmt.Sprintf(compileJobNamePattern, datasetName)
}

// GetOSRMImage returns the fully-qualified OSRM backend image reference for the
// given backend version, e.g. "ghcr.io/project-osrm/osrm-backend:latest".
func GetOSRMImage(version string) string {
	return fmt.Sprintf("%s:%s", osrmImageRepo, version)
}

// buildCompileScript returns the shell script run by the compile Job. It reads
// the per-dataset REGION, PROFILE and SOURCE_DATE from the environment, downloads
// the immutable dated Geofabrik snapshot ({region}-YYMMDD.osm.pbf) and its .md5,
// verifies the download, then runs osrm-extract + osrm-contract into /data.
//
// The download distinguishes a definitive HTTP 404 (missing/wrong dated extract —
// exit sourceNotFoundExitCode so the Job fails fast and terminally) from any other
// failure (5xx, network — non-zero without that code, so backoffLimit retries it
// as transient).
//
// bash is required for `set -o pipefail`; the osrm-backend image is Debian-based
// and includes it (but ships neither wget nor curl, hence the apt-get install).
func buildCompileScript() string {
	return fmt.Sprintf(`set -euo pipefail
apt-get update && apt-get install -y curl
cd %[1]s

# Strip the Geofabrik continent prefix (e.g. "europe/croatia" -> "croatia") so the
# local filename matches the basename embedded in the .md5 checksum file.
BASENAME="${%[2]s##*/}-${%[4]s}"
PBF="${BASENAME}.osm.pbf"

# fetch <url> <output>: exit %[6]d on a definitive HTTP 404 (the dated extract does
# not exist and never will), which the Job's podFailurePolicy fails fast on. Any
# other failure returns 1 so the Job's backoffLimit retries it (transient 5xx or
# network). curl without --fail exits 0 for an HTTP error response, so the real
# status is read from %%{http_code}.
fetch() {
  url="$1"; out="$2"
  if ! code="$(curl -sSL --retry 3 --retry-connrefused -o "$out" -w '%%{http_code}' "$url")"; then
    echo "transport error fetching $url" >&2
    return 1
  fi
  case "$code" in
    200) return 0 ;;
    404) echo "source extract not found (HTTP 404): $url" >&2; exit %[6]d ;;
    *)   echo "unexpected HTTP $code fetching $url" >&2; return 1 ;;
  esac
}

fetch "%[5]s/${%[2]s}-${%[4]s}.osm.pbf"     "${PBF}"
fetch "%[5]s/${%[2]s}-${%[4]s}.osm.pbf.md5" "${PBF}.md5"
md5sum -c "${PBF}.md5"

osrm-extract -p "/opt/${%[3]s}.lua" "${PBF}"
osrm-contract "${BASENAME}.osrm"
`, dataMountPath, envRegion, envProfile, envSourceDate, geofabrikBaseURL, sourceNotFoundExitCode)
}
