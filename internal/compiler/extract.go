package compiler

import (
	"fmt"
	"path"
)

// GeofabrikBaseURL is the host serving the immutable dated PBF extracts. It sits beside
// SourceExtractURL, the one place that addresses them.
const GeofabrikBaseURL = "https://download.geofabrik.de"

// DatasetBasename is "<region leaf>-<sourceDate>": the file name Geofabrik serves and
// the name every compiled .osrm file carries. The region prefix is stripped at any
// depth ("europe/croatia" and "north-america/us/california" become "croatia" and
// "california"), so the serving pod opens exactly the file the compile Job produced.
func DatasetBasename(region, sourceDate string) string {
	return path.Base(region) + "-" + sourceDate
}

// SourceExtractURL addresses the dated extract inside the region's own directory:
// europe/monaco becomes europe/monaco/monaco-261124.osm.pbf. The flat path beside that
// directory only redirects into it, and that redirect answers 503 or hangs often enough
// to fail a build and to exhaust the upgrade resolver's probe window, so the canonical
// path is the one to ask for. The rule holds at any depth: europe/germany/bayern
// becomes europe/germany/bayern/bayern-261124.osm.pbf.
func SourceExtractURL(baseURL, region, sourceDate string) string {
	return fmt.Sprintf("%s/%s/%s.osm.pbf", baseURL, region, DatasetBasename(region, sourceDate))
}
