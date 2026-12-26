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
	"path"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
	"github.com/juliorenner/osrm-operator/internal/compiler"
	"k8s.io/utils/clock"
)

// ErrNoExtractFound means no dated extract answered within the probe window.
var ErrNoExtractFound = errors.New("no dated extract found upstream")

// transientProbeError is a probe failure worth asking the same day again: a
// transport error, a timeout, a 5xx or a 429.
type transientProbeError struct{ err error }

func (e *transientProbeError) Error() string { return e.err.Error() }
func (e *transientProbeError) Unwrap() error { return e.err }

const (
	// DefaultProbeDays covers Geofabrik's one-week window of daily extracts with
	// room for the day-after publishing lag.
	DefaultProbeDays = 10

	// ProbeTimeout bounds one probe; the context the caller passes bounds the
	// whole check.
	ProbeTimeout = 10 * time.Second

	// probeAttempts and probeRetryBackoff ride out a blip upstream without
	// hammering it. Retries spend from the caller's budget for the whole check,
	// so they need no budget of their own.
	probeAttempts     = 3
	probeRetryBackoff = 2 * time.Second

	// userAgent identifies the operator to Geofabrik, whose robots.txt disallows
	// anonymous crawlers on *.osm.pbf.
	userAgent = "osrm-operator (+https://github.com/juliorenner/osrm-operator)"
)

// Resolver answers which dated extract upstream serves newest for a region.
type Resolver interface {
	// LatestSourceDate returns the newest available date as YYMMDD.
	LatestSourceDate(ctx context.Context, region string) (string, error)
}

// GeofabrikResolver finds the newest extract by probing dated file names, because
// Geofabrik publishes no dated index. Timeouts and the per-check budget belong to
// the caller: the client's timeout bounds one probe, the context bounds the whole
// check. Build one with NewGeofabrikResolver, which is what installs the
// redirect-stopping transport the probe depends on.
type GeofabrikResolver struct {
	client  *http.Client
	baseURL string
	clock   clock.Clock

	// ProbeDays is how many days back the walk goes. Exported so a caller can
	// narrow the window — the e2e suite probes one day at a time, so a day
	// upstream does not serve is skipped instead of ending the walk.
	ProbeDays int
}

// NewGeofabrikResolver probes DefaultProbeDays back from today with a copy of
// client that does not follow redirects: a redirect is read rather than chased, so
// one that still names the dated file counts as a hit and one that bounces to a
// dateless file stays an error. A nil client means the default one.
func NewGeofabrikResolver(client *http.Client, baseURL string, c clock.Clock) *GeofabrikResolver {
	if client == nil {
		client = &http.Client{}
	}
	direct := *client
	direct.CheckRedirect = stopRedirects
	return &GeofabrikResolver{client: &direct, baseURL: baseURL, clock: c, ProbeDays: DefaultProbeDays}
}

func stopRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// LatestSourceDate walks from today in UTC back ProbeDays days and returns the
// first day whose extract exists. A missing day continues; a day that keeps
// failing stops the walk, because skipping it could settle on an older extract
// than the newest.
func (r *GeofabrikResolver) LatestSourceDate(ctx context.Context, region string) (string, error) {
	today := r.clock.Now().UTC()
	for daysAgo := range r.ProbeDays {
		sourceDate := today.AddDate(0, 0, -daysAgo).Format(osrmv1alpha1.SourceDateLayout)
		exists, err := r.probeWithRetries(ctx, compiler.SourceExtractURL(r.baseURL, region, sourceDate))
		if err != nil {
			return "", fmt.Errorf("resolving the newest extract for %s: %w", region, err)
		}
		if exists {
			return sourceDate, nil
		}
	}
	return "", fmt.Errorf("%w: region %s, %d days back from %s",
		ErrNoExtractFound, region, r.ProbeDays, today.Format(osrmv1alpha1.SourceDateLayout))
}

// probeWithRetries probes url up to probeAttempts times while the failure is
// transient. Retry-After is ignored: the fixed backoff already keeps the
// request rate low, and the caller's context bounds the wait either way.
func (r *GeofabrikResolver) probeWithRetries(ctx context.Context, url string) (bool, error) {
	for attempt := 1; ; attempt++ {
		exists, err := r.probe(ctx, url)
		var transient *transientProbeError
		if !errors.As(err, &transient) || ctx.Err() != nil {
			return exists, err
		}
		if attempt == probeAttempts {
			return false, fmt.Errorf("%w (gave up after %d attempts)", err, probeAttempts)
		}
		if err := r.waitBeforeRetry(ctx); err != nil {
			return false, err
		}
	}
}

// waitBeforeRetry waits probeRetryBackoff on the resolver's clock, or until ctx
// ends.
func (r *GeofabrikResolver) waitBeforeRetry(ctx context.Context) error {
	timer := r.clock.NewTimer(probeRetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C():
		return nil
	}
}

// probe reports whether the extract at url exists: 200 does, 404 does not, a
// redirect that keeps the dated file name does. A transport error, a 5xx or a
// 429 is transient; any other status is an error. A transport error already
// names the URL.
func (r *GeofabrikResolver) probe(ctx context.Context, url string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, fmt.Errorf("building HEAD %s: %w", url, err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := r.client.Do(req)
	if err != nil {
		return false, &transientProbeError{err}
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
		return true, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case redirectsToSameFile(resp):
		return true, nil
	case transientStatus(resp.StatusCode):
		return false, &transientProbeError{fmt.Errorf("HEAD %s: unexpected status %s", url, resp.Status)}
	default:
		return false, fmt.Errorf("HEAD %s: unexpected status %s", url, resp.Status)
	}
}

func transientStatus(code int) bool {
	return code == http.StatusTooManyRequests || code/100 == 5
}

// redirectsToSameFile reports whether resp is a redirect whose target still names
// the file that was asked for. Geofabrik serves each region's extracts from a
// per-region directory and 301s the flat path into it, so the bounce is the same
// extract under a longer path. The comparison is on the file name alone, not the
// host: the name carries the date, so any server answering it serves that one
// immutable extract, while a bounce to a rolling "-latest" file fails to match and
// stays an error.
func redirectsToSameFile(resp *http.Response) bool {
	// A redirect, not merely a 3xx: 304 and 300 can both carry a Location, and neither
	// says the file is there.
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return false
	}
	target, err := resp.Location()
	if err != nil {
		return false
	}
	return path.Base(target.Path) == path.Base(resp.Request.URL.Path)
}
