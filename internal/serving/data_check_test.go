package serving

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// monacoRegion is the region the e2e suite and the runbook serve.
const monacoRegion = "europe/monaco"

func TestRouteCheckPath(t *testing.T) {
	got := RouteCheckPath([2][2]float64{{7.4197, 43.7307}, {7.43, 43.742}})
	want := "/route/v1/driving/7.4197,43.7307;7.43,43.742?overview=false&radiuses=2000;2000"
	if got != want {
		t.Errorf("RouteCheckPath = %q, want %q", got, want)
	}
}

// The regions Geofabrik serves at its top level. Every built-in key must sit under one
// of them, which catches a key that was typed or mangled rather than generated.
var geofabrikTopLevel = []string{
	"africa", "antarctica", "asia", "australia-oceania", "central-america",
	"europe", "north-america", "russia", "south-america",
}

func TestBuiltInRouteChecksAreWellFormed(t *testing.T) {
	checks, err := parseRouteChecks(builtInRouteChecksJSON)
	if err != nil {
		t.Fatalf("parsing the embedded points file: %v", err)
	}
	if len(checks) == 0 {
		t.Fatal("the embedded points file has no entries")
	}
	regionPattern := regexp.MustCompile(`^[a-z-]+(/[a-z-]+)*$`)
	for region, check := range checks {
		if !regionPattern.MatchString(region) {
			t.Errorf("%s: not a region spec.dataset.region admits", region)
		}
		if !slices.Contains(geofabrikTopLevel, strings.Split(region, "/")[0]) {
			t.Errorf("%s: not under a Geofabrik top-level region", region)
		}
		if check.City == "" {
			t.Errorf("%s: no city", region)
		}
		if len(check.Points) != 2 {
			t.Errorf("%s: %d points, want 2", region, len(check.Points))
			continue
		}
		for _, p := range check.Points {
			if len(p) != 2 || p[0] < -180 || p[0] > 180 || p[1] < -90 || p[1] > 90 || (p[0] == 0 && p[1] == 0) {
				t.Errorf("%s: point %v is not a [lon, lat] pair", region, p)
			}
		}
		if check.Points[0][0] == check.Points[1][0] && check.Points[0][1] == check.Points[1][1] {
			t.Errorf("%s: both points are the same", region)
		}
	}
}

// The e2e suite and the runbook serve Monaco, so the default path through the
// built-in points is exercised there only while Monaco has an entry.
func TestBuiltInRouteChecksCoverRegionsTheSuitesServe(t *testing.T) {
	for _, region := range []string{"europe", monacoRegion} {
		if _, ok := builtInRouteChecks[region]; !ok {
			t.Errorf("%s has no built-in route check", region)
		}
	}
}

func TestParseRouteChecksRejectsMalformedEntries(t *testing.T) {
	cases := map[string]string{
		"not JSON":     `{`,
		"one point":    `{"europe/monaco": {"city": "Monaco", "points": [[7.4, 43.7]]}}`,
		"three values": `{"europe/monaco": {"city": "Monaco", "points": [[7.4, 43.7, 1], [7.5, 43.8]]}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRouteChecks([]byte(raw)); err == nil {
				t.Error("parseRouteChecks accepted a malformed file")
			}
		})
	}
}

func TestStartupProbePath(t *testing.T) {
	monaco := RouteCheckPath(builtInRouteChecks[monacoRegion].pair())
	custom := "/route/v1/driving/7.41,43.73;7.42,43.74?radiuses=500;500"
	cases := []struct {
		name   string
		region string
		check  *osrmv1alpha1.DataCheckSpec
		want   string
	}{
		{"unset, region in the file", monacoRegion, nil, monaco},
		{"Auto, region in the file", monacoRegion, &osrmv1alpha1.DataCheckSpec{Mode: osrmv1alpha1.DataCheckModeAuto}, monaco},
		{"unset, region not in the file", "europe/nowhere", nil, healthzPath},
		{"Custom wins over the file", monacoRegion,
			&osrmv1alpha1.DataCheckSpec{Mode: osrmv1alpha1.DataCheckModeCustom, Path: custom}, custom},
		{"Custom for a region not in the file", "europe/nowhere",
			&osrmv1alpha1.DataCheckSpec{Mode: osrmv1alpha1.DataCheckModeCustom, Path: custom}, custom},
		{"Off keeps the health path", monacoRegion, &osrmv1alpha1.DataCheckSpec{Mode: osrmv1alpha1.DataCheckModeOff}, healthzPath},
		// A parent's points are never used for a child the file does not list.
		{"no fallback to the parent region", "europe/monaco/nowhere", nil, healthzPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := startupProbePath(tc.region, tc.check); got != tc.want {
				t.Errorf("startupProbePath = %q, want %q", got, tc.want)
			}
		})
	}
}
