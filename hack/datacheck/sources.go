package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

// geofabrikPrefix and latestSuffix wrap the region path inside a Geofabrik pbf URL. The
// index gives the file inside the region's own directory:
// https://download.geofabrik.de/europe/monaco/monaco-latest.osm.pbf is region
// europe/monaco, the same path an OSRMDeployment's spec.dataset.region holds.
const (
	geofabrikPrefix = "https://download.geofabrik.de/"
	latestSuffix    = "-latest.osm.pbf"
)

// regionKeyPattern is the pattern spec.dataset.region admits. A Geofabrik region whose
// path does not match can never be asked for, so it gets no entry.
var regionKeyPattern = regexp.MustCompile(`^[a-z-]+(/[a-z-]+)*$`)

type point struct{ Lon, Lat float64 }

// ring is a closed outline; a polygon is an outer ring followed by its holes.
type ring []point
type polygon []ring

type region struct {
	Key      string
	Outline  []polygon
	min, max point
}

type place struct {
	Name       string
	Location   point
	Population float64
}

type geometry struct {
	Type        string          `json:"type"`
	Coordinates json.RawMessage `json:"coordinates"`
}

func loadRegions(indexPath string) ([]region, error) {
	var index struct {
		Features []struct {
			Properties struct {
				URLs struct {
					PBF string `json:"pbf"`
				} `json:"urls"`
			} `json:"properties"`
			Geometry geometry `json:"geometry"`
		} `json:"features"`
	}
	if err := readJSON(indexPath, &index); err != nil {
		return nil, err
	}

	regions := make([]region, 0, len(index.Features))
	for _, f := range index.Features {
		file := strings.TrimSuffix(strings.TrimPrefix(f.Properties.URLs.PBF, geofabrikPrefix), latestSuffix)
		key := path.Dir(file)
		outline, err := parseOutline(f.Geometry)
		if err != nil {
			return nil, fmt.Errorf("parsing the outline of %s: %w", key, err)
		}
		regions = append(regions, newRegion(key, outline))
	}
	slices.SortFunc(regions, func(a, b region) int { return strings.Compare(a.Key, b.Key) })
	return regions, nil
}

func parseOutline(g geometry) ([]polygon, error) {
	switch g.Type {
	case "MultiPolygon":
		var raw [][][][2]float64
		if err := json.Unmarshal(g.Coordinates, &raw); err != nil {
			return nil, err
		}
		outline := make([]polygon, 0, len(raw))
		for _, p := range raw {
			outline = append(outline, toPolygon(p))
		}
		return outline, nil
	case "Polygon":
		var raw [][][2]float64
		if err := json.Unmarshal(g.Coordinates, &raw); err != nil {
			return nil, err
		}
		return []polygon{toPolygon(raw)}, nil
	default:
		return nil, fmt.Errorf("unexpected geometry type %q", g.Type)
	}
}

func toPolygon(raw [][][2]float64) polygon {
	p := make(polygon, 0, len(raw))
	for _, rr := range raw {
		r := make(ring, 0, len(rr))
		for _, c := range rr {
			r = append(r, point{Lon: c[0], Lat: c[1]})
		}
		p = append(p, r)
	}
	return p
}

func newRegion(key string, outline []polygon) region {
	r := region{Key: key, Outline: outline,
		min: point{Lon: 180, Lat: 90}, max: point{Lon: -180, Lat: -90}}
	for _, p := range outline {
		for _, c := range p[0] {
			r.min.Lon, r.min.Lat = min(r.min.Lon, c.Lon), min(r.min.Lat, c.Lat)
			r.max.Lon, r.max.Lat = max(r.max.Lon, c.Lon), max(r.max.Lat, c.Lat)
		}
	}
	return r
}

// contains is an even-odd ray cast over every ring, so a point inside a hole is out.
func (r region) contains(pt point) bool {
	if pt.Lon < r.min.Lon || pt.Lon > r.max.Lon || pt.Lat < r.min.Lat || pt.Lat > r.max.Lat {
		return false
	}
	inside := false
	for _, p := range r.Outline {
		for _, rg := range p {
			for i, j := 0, len(rg)-1; i < len(rg); j, i = i, i+1 {
				a, b := rg[i], rg[j]
				if (a.Lat > pt.Lat) != (b.Lat > pt.Lat) &&
					pt.Lon < (b.Lon-a.Lon)*(pt.Lat-a.Lat)/(b.Lat-a.Lat)+a.Lon {
					inside = !inside
				}
			}
		}
	}
	return inside
}

func loadPlaces(placesPath string) ([]place, error) {
	var fc struct {
		Features []struct {
			Properties struct {
				Name   string  `json:"name"`
				PopMax float64 `json:"pop_max"`
			} `json:"properties"`
			Geometry struct {
				Coordinates [2]float64 `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := readJSON(placesPath, &fc); err != nil {
		return nil, err
	}
	places := make([]place, 0, len(fc.Features))
	for _, f := range fc.Features {
		places = append(places, place{
			Name:       f.Properties.Name,
			Location:   point{Lon: f.Geometry.Coordinates[0], Lat: f.Geometry.Coordinates[1]},
			Population: f.Properties.PopMax,
		})
	}
	// Most populous first, name as the tie-break so reruns pick the same cities.
	slices.SortFunc(places, func(a, b place) int {
		if a.Population != b.Population {
			if a.Population > b.Population {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return places, nil
}

func readJSON(file string, into any) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading %s: %w", file, err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("parsing %s: %w", file, err)
	}
	return nil
}
