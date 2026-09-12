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
			w.Header().Set("Location", u.URL+"/redirected.osm.pbf")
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

func extractPath(sourceDate string) string {
	return "/" + region + "-" + sourceDate + ".osm.pbf"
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
	if !errors.Is(err, ErrNoSnapshotFound) {
		t.Fatalf("err = %v, want ErrNoSnapshotFound", err)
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
		{"redirect on the first probe", []int{http.StatusFound}, today},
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
