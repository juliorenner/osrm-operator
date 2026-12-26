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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

// statusHang makes the stand-in answer nothing until the client gives up, the
// shape of a probe that runs into its timeout.
const statusHang = -1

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
		status := u.record(r)
		if status == statusHang {
			<-r.Context().Done()
			return
		}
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

// record logs r and returns the status scripted for it.
func (u *upstream) record(r *http.Request) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	status := http.StatusNotFound
	if n := len(u.requests); n < len(u.statuses) {
		status = u.statuses[n]
	}
	u.requests = append(u.requests, probeRequest{r.Method, r.URL.Path, r.UserAgent()})
	return status
}

// probedDates lists the date of each request in order, so a scenario asserts how
// many times each day was asked.
func (u *upstream) probedDates() []string {
	var dates []string
	for _, req := range u.recorded() {
		for _, date := range []string{today, yesterday} {
			if req.path == extractPath(date) {
				dates = append(dates, date)
			}
		}
	}
	return dates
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
		{"client error on the second probe", []int{http.StatusNotFound, http.StatusForbidden}, yesterday},
		{"status outside the 5xx range", []int{600}, today},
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

// probeTimeoutForTests stands in for ProbeTimeout so a hanging probe gives up at
// once.
const probeTimeoutForTests = 50 * time.Millisecond

// resolveFiringBackoffs runs the resolver and fires each backoff timer as soon as
// it is armed, so a retry costs no real time.
func resolveFiringBackoffs(t *testing.T, u *upstream) (string, error) {
	t.Helper()
	fakeClock := clocktesting.NewFakeClock(frozenNow)
	r := NewGeofabrikResolver(&http.Client{Timeout: probeTimeoutForTests}, u.URL, fakeClock)
	type result struct {
		date string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		date, err := r.LatestSourceDate(context.Background(), region)
		done <- result{date, err}
	}()
	for {
		select {
		case res := <-done:
			return res.date, res.err
		case <-time.After(time.Millisecond):
			if fakeClock.HasWaiters() {
				fakeClock.Step(probeRetryBackoff)
			}
		}
	}
}

// A transient failure is asked again for the same day; a 404 is an answer and
// moves to the previous day at once.
func TestLatestSourceDate_RetriesATransientFailureForTheSameDay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		statuses    []int
		want        string
		probedDates []string
	}{
		{"timeout then success", []int{statusHang, http.StatusOK}, today, []string{today, today}},
		{"503 then success", []int{http.StatusServiceUnavailable, http.StatusOK}, today, []string{today, today}},
		{"429 then success", []int{http.StatusTooManyRequests, http.StatusOK}, today, []string{today, today}},
		{"two 500s then success", []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusOK},
			today, []string{today, today, today}},
		{"404 is not retried", []int{http.StatusNotFound, http.StatusOK}, yesterday, []string{today, yesterday}},
		{"503 then 404 moves on", []int{http.StatusServiceUnavailable, http.StatusNotFound, http.StatusOK},
			yesterday, []string{today, today, yesterday}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, tc.statuses...)

			got, err := resolveFiringBackoffs(t, u)
			if err != nil {
				t.Fatalf("LatestSourceDate: %v", err)
			}
			if got != tc.want {
				t.Errorf("date = %q, want %q", got, tc.want)
			}
			if dates := u.probedDates(); !slices.Equal(dates, tc.probedDates) {
				t.Errorf("probed dates = %v, want %v", dates, tc.probedDates)
			}
		})
	}
}

// A day that keeps failing ends the check: skipping it could settle on an older
// extract than the newest one.
func TestLatestSourceDate_FailsAfterTheLastAttempt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
	}{
		{"timeouts", []int{statusHang, statusHang, statusHang}},
		{"server errors", []int{http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusInternalServerError}},
		{"rate limited", []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusTooManyRequests}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUpstream(t, tc.statuses...)

			_, err := resolveFiringBackoffs(t, u)
			if err == nil {
				t.Fatal("LatestSourceDate: want error, got nil")
			}
			if badURL := u.URL + extractPath(today); !strings.Contains(err.Error(), badURL) {
				t.Errorf("err = %q, want it to name %s", err, badURL)
			}
			if attempts := fmt.Sprintf("%d attempts", probeAttempts); !strings.Contains(err.Error(), attempts) {
				t.Errorf("err = %q, want it to say %q", err, attempts)
			}
			if dates := u.probedDates(); !slices.Equal(dates, []string{today, today, today}) {
				t.Errorf("probed dates = %v, want today three times and nothing older", dates)
			}
		})
	}
}

func TestLatestSourceDate_StopsWaitingWhenTheContextIsCancelled(t *testing.T) {
	u := newUpstream(t, http.StatusServiceUnavailable, http.StatusOK)
	fakeClock := clocktesting.NewFakeClock(frozenNow)
	r := NewGeofabrikResolver(nil, u.URL, fakeClock)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.LatestSourceDate(ctx, region)
		done <- err
	}()
	waitForBackoff(t, fakeClock, done)

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LatestSourceDate kept waiting after the context was cancelled")
	}
	if n := len(u.recorded()); n != 1 {
		t.Errorf("requests = %d, want 1 (no retry after the cancel)", n)
	}
}

// waitForBackoff returns once the resolver has armed its backoff timer, and fails
// the test if the resolver returns first or never waits.
func waitForBackoff(t *testing.T, fakeClock *clocktesting.FakeClock, done <-chan error) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !fakeClock.HasWaiters() {
		select {
		case err := <-done:
			t.Fatalf("LatestSourceDate returned %v before any backoff", err)
		case <-deadline:
			t.Fatal("LatestSourceDate never waited to retry")
		case <-time.After(time.Millisecond):
		}
	}
}
