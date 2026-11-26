package compiler

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

const (
	// prefixedRegion and bareRegion are the two Geofabrik region shapes every
	// derivation here has to handle: one inside a continent directory, one at the root.
	prefixedRegion = "europe/croatia"
	bareRegion     = "monaco"
)

func TestDatasetBasename(t *testing.T) {
	tests := []struct {
		name       string
		region     string
		sourceDate string
		want       string
	}{
		{"strips continent prefix", prefixedRegion, "260711", "croatia-260711"},
		{"no prefix", bareRegion, "260711", "monaco-260711"},
		{"nested prefix keeps only the leaf", "north-america/us/california", "260801", "california-260801"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DatasetBasename(tt.region, tt.sourceDate); got != tt.want {
				t.Errorf("DatasetBasename(%q, %q) = %q, want %q", tt.region, tt.sourceDate, got, tt.want)
			}
		})
	}
}

// The extract lives inside the region's own directory, at every depth. The flat path
// beside it only redirects, so a URL built without the directory costs the resolver its
// probe window and the Job its download.
func TestSourceExtractURL(t *testing.T) {
	tests := []struct {
		name       string
		region     string
		sourceDate string
		want       string
	}{
		{"one level", "europe/monaco", "261124",
			"https://example.test/europe/monaco/monaco-261124.osm.pbf"},
		{"nested region", "europe/germany/bayern", "261124",
			"https://example.test/europe/germany/bayern/bayern-261124.osm.pbf"},
		{"no prefix", bareRegion, "261124",
			"https://example.test/monaco/monaco-261124.osm.pbf"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SourceExtractURL("https://example.test", tt.region, tt.sourceDate)
			if got != tt.want {
				t.Errorf("SourceExtractURL = %q, want %q", got, tt.want)
			}
		})
	}
}

// basenameAssignment pulls the BASENAME="..." line out of a rendered script. The two
// scripts still derive the basename in shell, and a structural PR will replace that
// with an environment variable; until then this is what couples them to the Go helper.
var basenameAssignment = regexp.MustCompile(`(?m)^BASENAME=.*$`)

// shellBasename runs a script's own BASENAME assignment under /bin/sh with the
// environment the compile Job gives it, and returns what the shell computed. Running
// the derivation rather than matching its text is what makes this a coupling: an edit to
// either side changes a value, not a string the test also had to be taught.
func shellBasename(t *testing.T, script, region, sourceDate string) string {
	t.Helper()
	assignment := basenameAssignment.FindString(script)
	if assignment == "" {
		t.Fatalf("no BASENAME assignment in script:\n%s", script)
	}
	cmd := exec.Command(shellInterpreter, "-c", assignment+"\nprintf %s \"${BASENAME}\"")
	cmd.Env = []string{envRegion + "=" + region, envSourceDate + "=" + sourceDate}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running %q: %v", assignment, err)
	}
	return string(out)
}

// Both container scripts name the compiled dataset, and so does the serving pod via
// DatasetBasename. They must agree: a compile script writing croatia-260711.osrm while
// osrm-routed opens something else leaves the pods unable to start, and the two scripts
// disagreeing breaks the checksum the download verifies.
func TestScriptsDeriveTheSameBasename(t *testing.T) {
	scripts := map[string]string{
		"download": buildDownloadScript(),
		"compile":  buildCompileScript(),
	}

	for _, region := range []string{prefixedRegion, bareRegion, "north-america/us/california"} {
		const sourceDate = "260711"
		want := DatasetBasename(region, sourceDate)

		for name, script := range scripts {
			t.Run(name+"/"+region, func(t *testing.T) {
				if got := shellBasename(t, script, region, sourceDate); got != want {
					t.Errorf("%s script derived %q, want DatasetBasename's %q", name, got, want)
				}
			})
		}
	}
}

// The download script fetches the URL SourceExtractURL names. The script assembles it
// in shell from REGION and the basename, so this pins the assembled shape against the
// Go builder's instead of against a literal.
func TestDownloadScriptFetchesTheCanonicalExtractURL(t *testing.T) {
	const region, sourceDate = prefixedRegion, "260711"
	script := buildDownloadScript()

	// What the script's own fetch lines expand to, with the shell's substitutions
	// resolved the way the initContainer's environment resolves them.
	expanded := strings.NewReplacer(
		"${"+envRegion+"}", region,
		"${BASENAME}", shellBasename(t, script, region, sourceDate),
	).Replace(script)

	pbf := SourceExtractURL(GeofabrikBaseURL, region, sourceDate)
	for _, want := range []string{`fetch "` + pbf + `"`, `fetch "` + pbf + `.md5"`} {
		if !strings.Contains(expanded, want) {
			t.Errorf("download script missing %s\nexpanded script:\n%s", want, expanded)
		}
	}
	if flat := "/${" + envRegion + "}-${" + envSourceDate + "}.osm.pbf"; strings.Contains(script, flat) {
		t.Error("download script still fetches the flat path, which only redirects")
	}
}
