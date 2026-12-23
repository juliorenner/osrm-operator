// Command datacheck generates the built-in startup check points: for each Geofabrik
// region, two on-road points a couple of kilometres apart inside one city, which a
// serving pod must route between before it counts as started.
//
// Sources (both public, downloaded by hand into -workdir, never committed):
//
//	index-v1.json   https://download.geofabrik.de/index-v1.json (region list and outlines)
//	places.geojson  Natural Earth populated places (public domain), the file
//	                geojson/ne_10m_populated_places_simple.geojson of
//	                https://github.com/nvkelso/natural-earth-vector
//
// For each region the command takes the most populous cities inside the region's
// outline (then border cities, see anchors), pairs each city's point with a second
// point about 2 km away, and proves the
// pair against a live OSRM car router (the public demo server by default) with the same
// snap radius the probe uses. A pair enters the file only when the router answers Ok,
// the route length is plausible, and both snapped points lie inside the outline. A
// region with no proven pair is left out and gets no data check.
//
// The demo server allows at most one request per second, so requests are spaced by
// -interval. Answers are cached in -workdir/proofs.json, so a rerun asks only for what
// it has not asked before.
//
// Usage:
//
//	go run ./hack/datacheck -workdir <dir outside the repo> -out internal/serving/data_check_points.json
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

func main() {
	workdir := flag.String("workdir", "", "directory holding index-v1.json and places.geojson (required)")
	out := flag.String("out", "internal/serving/data_check_points.json", "file to write")
	router := flag.String("router", "https://router.project-osrm.org", "OSRM car router to prove pairs against")
	interval := flag.Duration("interval", 1100*time.Millisecond, "pause between router requests")
	flag.Parse()
	if *workdir == "" {
		fmt.Fprintln(os.Stderr, "datacheck: -workdir is required")
		os.Exit(2)
	}
	if err := run(*workdir, *out, *router, *interval); err != nil {
		fmt.Fprintln(os.Stderr, "datacheck:", err)
		os.Exit(1)
	}
}

func run(workdir, out, routerURL string, interval time.Duration) error {
	regions, err := loadRegions(filepath.Join(workdir, "index-v1.json"))
	if err != nil {
		return err
	}
	places, err := loadPlaces(filepath.Join(workdir, "places.geojson"))
	if err != nil {
		return err
	}
	prover, err := newProver(routerURL, interval, filepath.Join(workdir, "proofs.json"))
	if err != nil {
		return err
	}

	entries := map[string]entry{}
	dropped := map[string]string{}
	for i, r := range regions {
		e, reason := pickPair(r, places, prover)
		if reason != "" {
			dropped[r.Key] = reason
		} else {
			entries[r.Key] = e
		}
		if err := prover.saveCache(); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "[%d/%d] %s: %s\n", i+1, len(regions), r.Key, outcome(e, reason))
	}

	if err := writeEntries(out, entries); err != nil {
		return err
	}
	printSummary(len(regions), entries, dropped)
	return nil
}

func outcome(e entry, reason string) string {
	if reason != "" {
		return "dropped (" + reason + ")"
	}
	return "ok (" + e.City + ")"
}
