package main

import (
	"fmt"
	"math"
)

const (
	// citiesPerRegion bounds how many of a region's most populous cities are tried.
	citiesPerRegion = 3
	// pairSpacingKm is how far the second point sits from the city's point: far
	// enough that the route is a real one, near enough to stay inside one city.
	pairSpacingKm = 2.0
	// borderShiftKm is how far a city just outside the outline is moved to start
	// inside it.
	borderShiftKm = 1.0
	// The route length a proven pair may have. Below the floor both points snapped
	// to the same spot; above the ceiling the route detours (a river, a ferry) and
	// is likely to break when the extract's edge cuts the detour.
	minRouteMeters = 500
	maxRouteMeters = 15000
	kmPerDegreeLat = 111.32
)

// entry is one region's line in the generated file. City is for the human reading
// the file; Points are [lon, lat] pairs, in OSRM's coordinate order.
type entry struct {
	City   string        `json:"city"`
	Points [2][2]float64 `json:"points"`
}

// offsets are the directions a point is moved in, as (east, north) units: the four
// main directions first, then the diagonals.
var offsets = [][2]float64{{1, 0}, {0, 1}, {-1, 0}, {0, -1}, {1, 1}, {-1, 1}, {-1, -1}, {1, -1}}

// anchor is where a region's pair starts, and the city it belongs to.
type anchor struct {
	City  string
	Point point
}

// pickPair returns the first proven pair for the region, or the reason it has none.
func pickPair(r region, places []place, p *prover) (entry, string) {
	if !regionKeyPattern.MatchString(r.Key) {
		return entry{}, "path not admitted by spec.dataset.region"
	}
	starts := anchors(r, places)
	if len(starts) == 0 {
		return entry{}, "no Natural Earth city in or next to the outline"
	}

	tried := 0
	for _, a := range starts {
		from := roundPoint(a.Point)
		for _, o := range offsets {
			to := roundPoint(offsetPoint(from, o, pairSpacingKm))
			if !r.contains(to) {
				continue
			}
			tried++
			proof, err := p.prove(from, to)
			if err != nil {
				return entry{}, fmt.Sprintf("router error: %v", err)
			}
			if accepted(r, proof) {
				return entry{City: a.City, Points: [2][2]float64{{from.Lon, from.Lat}, {to.Lon, to.Lat}}}, ""
			}
		}
	}
	return entry{}, fmt.Sprintf("no pair proven (%d tried)", tried)
}

// anchors lists the region's most populous cities whose point lies inside the
// outline, then, when there are fewer than citiesPerRegion, cities whose point lies
// just outside it. A border city's listed point can sit a few hundred metres across
// the border (Monaco's does), so such a city starts from the first point
// borderShiftKm away from its listed one that is inside. Never a parent region's
// city: every point is tested against this region's own outline.
func anchors(r region, places []place) []anchor {
	var found []anchor
	for _, pl := range places {
		if r.contains(pl.Location) {
			found = append(found, anchor{City: pl.Name, Point: pl.Location})
			if len(found) == citiesPerRegion {
				return found
			}
		}
	}
	for _, pl := range places {
		if r.contains(pl.Location) {
			continue
		}
		for _, o := range offsets {
			if shifted := offsetPoint(pl.Location, o, borderShiftKm); r.contains(shifted) {
				found = append(found, anchor{City: pl.Name, Point: shifted})
				break
			}
		}
		if len(found) == citiesPerRegion {
			break
		}
	}
	return found
}

// offsetPoint moves a point km kilometres along each unit of the direction, so a
// diagonal moves km east (or west) and km north (or south).
func offsetPoint(from point, unit [2]float64, km float64) point {
	dLat := unit[1] * km / kmPerDegreeLat
	dLon := unit[0] * km / (kmPerDegreeLat * math.Cos(from.Lat*math.Pi/180))
	return point{Lon: from.Lon + dLon, Lat: from.Lat + dLat}
}

// roundPoint keeps five decimals (about a metre), so the pair that is proven is
// exactly the pair that is written.
func roundPoint(pt point) point {
	return point{Lon: math.Round(pt.Lon*1e5) / 1e5, Lat: math.Round(pt.Lat*1e5) / 1e5}
}

func accepted(r region, p proof) bool {
	if p.Code != "Ok" || p.Distance < minRouteMeters || p.Distance > maxRouteMeters {
		return false
	}
	for _, s := range p.Snapped {
		if !r.contains(s) {
			return false
		}
	}
	return len(p.Snapped) == 2
}
