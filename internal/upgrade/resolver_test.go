/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package upgrade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juliorenner/osrm-operator/internal/compiler"
	clocktesting "k8s.io/utils/clock/testing"
)

// ---------------------------------------------------------------------------
// Fixtures: a Geofabrik stand-in that answers probes in request order and
// records what it was asked, and a resolver pointed at it on a frozen day.
// ---------------------------------------------------------------------------

const (
	region = "europe/croatia"
	// today is the frozen UTC day the resolver probes back from; yesterday is
	// its first fallback.
	today     = "260911"
	yesterday = "260910"
)

var frozenNow = time.Date(2026, time.September, 11, 12, 0, 0, 0, time.UTC)

// probeRequest is what the stand-in records about one request.
type probeRequest struct {
	method, path, userAgent string
}

// upstream answers the n-th request with statuses[n], and 404 once the list runs
// out, so a scenario reads as the status sequence it expects.
type upstream struct {
	*httptest.Server
	statuses []int
	// redirectTo builds the Location for a 3xx from the requested path. Nil bounces
	// to a dateless file, the shape the resolver must keep rejecting.
	redirectTo func(reqPath string) string

	mu       sync.Mutex
	requests []probeRequest
}

func newUpstream(t *testing.T, statuses ...int) *upstream {
	t.Helper()
	u := &upstream{statuses: statuses}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		status := http.StatusNotFound
		if n := len(u.requests); n < len(u.statuses) {
			status = u.statuses[n]
		}
		u.requests = append(u.requests, probeRequest{r.Method, r.URL.Path, r.UserAgent()})
		if status/100 == 3 {
			location := u.URL + "/redirected.osm.pbf"
			if u.redirectTo != nil {
				location = u.redirectTo(r.URL.Path)
			}
			w.Header().Set("Location", location)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) recorded() []probeRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]probeRequest(nil), u.requests...)
}

// extractPath is the canonical path the resolver asks for. It comes from the URL
// builder itself, with an empty base, so a change to the upstream path shape moves this
// expectation with it instead of leaving the test pinning the old one.
func extractPath(sourceDate string) string {
	return compiler.SourceExtractURL("", region, sourceDate)
}

func newResolver(u *upstream, now time.Time) *GeofabrikResolver {
	return NewGeofabrikResolver(nil, u.URL, clocktesting.NewFakeClock(now))
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

func TestLatestSourceDate_TakesTheFirstDayThatExists(t *testing.T) {
	u := newUpstream(t, http.StatusNotFound, http.StatusOK)

	got, err := newResolver(u, frozenNow).LatestSourceDate(context.Background(), region)
	if err != nil {
		t.Fatalf("LatestSourceDate: %v", err)
	}
	if got != yesterday {
		t.Fatalf("date = %q, want %q", got, yesterday)
	}
	want := []probeRequest{
		{http.MethodHead, extractPath(today), userAgent},
		{http.MethodHead, extractPath(yesterday), userAgent},
	}
	if reqs := u.recorded(); len(reqs) != len(want) || reqs[0] != want[0] || reqs[1] != want[1] {
		t.Fatalf("requests = %+v, want %+v", reqs, want)
	}
}

func TestLatestSourceDate_ReportsNoSnapshotAfterTheWholeWindow(t *testing.T) {
	const probeDays = 3
	u := newUpstream(t)
	r := newResolver(u, frozenNow)
	r.ProbeDays = probeDays

	_, err := r.LatestSourceDate(context.Background(), region)
	if !errors.Is(err, ErrNoExtractFound) {
		t.Fatalf("err = %v, want ErrNoExtractFound", err)
	}
	if n := len(u.recorded()); n != probeDays {
		t.Fatalf("requests = %d, want %d", n, probeDays)
	}
}

func TestLatestSourceDate_StopsOnAnUnexpectedStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		badProbe string
	}{
		{"server error on the second probe", []int{http.StatusNotFound, http.StatusInternalServerError}, yesterday},
		{"redirect to a dateless file on the first probe", []int{http.StatusFound}, today},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, tc.statuses...)

			_, err := newResolver(u, frozenNow).LatestSourceDate(context.Background(), region)
			if err == nil {
				t.Fatal("LatestSourceDate: want error, got nil")
			}
			if badURL := u.URL + extractPath(tc.badProbe); !strings.Contains(err.Error(), badURL) {
				t.Fatalf("err = %q, want it to name %s", err, badURL)
			}
			if n := len(u.recorded()); n != len(tc.statuses) {
				t.Fatalf("requests = %d, want %d (no probe past the bad one, no redirect followed)", n, len(tc.statuses))
			}
		})
	}
}

// A redirect that still names the dated file is the extract that was asked for, so a
// mirror or a moved directory counts as a hit rather than an error.
func TestLatestSourceDate_AcceptsARedirectThatKeepsTheDatedFile(t *testing.T) {
	u := newUpstream(t, http.StatusMovedPermanently)
	u.redirectTo = func(reqPath string) string {
		return u.URL + "/mirror" + reqPath
	}

	got, err := newResolver(u, frozenNow).LatestSourceDate(context.Background(), region)
	if err != nil {
		t.Fatalf("LatestSourceDate: %v", err)
	}
	if got != today {
		t.Fatalf("date = %q, want %q", got, today)
	}
	if n := len(u.recorded()); n != 1 {
		t.Fatalf("requests = %d, want 1 (the redirect is read, not followed)", n)
	}
}

// A 3xx that is not a redirect says nothing about the file, even when it carries a
// Location naming it: 304 answers a conditional request and 300 offers a choice.
func TestLatestSourceDate_RejectsANonRedirect3xxNamingTheDatedFile(t *testing.T) {
	for _, status := range []int{http.StatusNotModified, http.StatusMultipleChoices} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			u := newUpstream(t, status)
			u.redirectTo = func(reqPath string) string { return u.URL + "/mirror" + reqPath }

			_, err := newResolver(u, frozenNow).LatestSourceDate(context.Background(), region)
			if err == nil {
				t.Fatal("a non-redirect 3xx must not count as a hit")
			}
			if badURL := u.URL + extractPath(today); !strings.Contains(err.Error(), badURL) {
				t.Errorf("err = %q, want it to name %s", err, badURL)
			}
		})
	}
}

// A relative Location is resolved against the request before the file names are
// compared, because RFC 7231 permits one and Geofabrik is free to send it.
func TestLatestSourceDate_AcceptsARelativeRedirectToTheDatedFile(t *testing.T) {
	u := newUpstream(t, http.StatusMovedPermanently)
	u.redirectTo = func(reqPath string) string {
		return "/mirror" + reqPath
	}

	got, err := newResolver(u, frozenNow).LatestSourceDate(context.Background(), region)
	if err != nil {
		t.Fatalf("LatestSourceDate: %v", err)
	}
	if got != today {
		t.Fatalf("date = %q, want %q", got, today)
	}
}

func TestLatestSourceDate_HonorsACancelledContext(t *testing.T) {
	u := newUpstream(t, http.StatusOK)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := newResolver(u, frozenNow).LatestSourceDate(ctx, region)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := len(u.recorded()); n > 1 {
		t.Fatalf("requests = %d, want at most 1", n)
	}
}

func TestLatestSourceDate_FormatsDatesAcrossMonthAndYear(t *testing.T) {
	u := newUpstream(t, http.StatusNotFound, http.StatusOK)
	newYear := time.Date(2026, time.January, 1, 0, 30, 0, 0, time.UTC)

	got, err := newResolver(u, newYear).LatestSourceDate(context.Background(), region)
	if err != nil {
		t.Fatalf("LatestSourceDate: %v", err)
	}
	if got != "251231" {
		t.Fatalf("date = %q, want 251231", got)
	}
}
