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

	// wgetServerErrorExitCode is wget's exit code for "server issued an error
	// response" (e.g. a 404 for a missing/wrong region+date snapshot). Under
	// `set -e` it becomes the container's exit code. Such a download will never
	// succeed on retry, so the Job fails fast on it instead of exhausting
	// backoffLimit.
	wgetServerErrorExitCode int32 = 8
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
// bash is required for `set -o pipefail`; the osrm-backend image is Debian-based
// and includes it (but ships neither wget nor curl, hence the apt-get install).
func buildCompileScript() string {
	return fmt.Sprintf(`set -euo pipefail
apt-get update && apt-get install -y wget
cd %[1]s

# Strip the Geofabrik continent prefix (e.g. "europe/croatia" -> "croatia") so the
# local filename matches the basename embedded in the .md5 checksum file.
BASENAME="${%[2]s##*/}-${%[4]s}"
PBF="${BASENAME}.osm.pbf"

wget --tries=3 -O "${PBF}"     "%[5]s/${%[2]s}-${%[4]s}.osm.pbf"
wget --tries=3 -O "${PBF}.md5" "%[5]s/${%[2]s}-${%[4]s}.osm.pbf.md5"
md5sum -c "${PBF}.md5"

osrm-extract -p "/opt/${%[3]s}.lua" "${PBF}"
osrm-contract "${BASENAME}.osrm"
`, dataMountPath, envRegion, envProfile, envSourceDate, geofabrikBaseURL)
}
