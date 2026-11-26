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

	"k8s.io/utils/clock"
)

// ErrNoExtractFound means no dated extract answered within the probe window.
var ErrNoExtractFound = errors.New("no dated extract found upstream")

const (
	// DefaultProbeDays covers Geofabrik's one-week window of daily extracts with
	// room for the day-after publishing lag.
	DefaultProbeDays = 10

	// ProbeTimeout bounds one probe; the context the caller passes bounds the
	// whole check.
	ProbeTimeout = 10 * time.Second

	// userAgent identifies the operator to Geofabrik, whose robots.txt disallows
	// anonymous crawlers on *.osm.pbf.
	userAgent = "osrm-operator (+https://github.com/juliorenner/osrm-operator)"

	// sourceDateLayout is the YYMMDD form Geofabrik puts in dated file names.
	sourceDateLayout = "060102"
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
// first day whose extract exists. A missing day continues; anything else stops.
func (r *GeofabrikResolver) LatestSourceDate(ctx context.Context, region string) (string, error) {
	today := r.clock.Now().UTC()
	for daysAgo := range r.ProbeDays {
		sourceDate := today.AddDate(0, 0, -daysAgo).Format(sourceDateLayout)
		exists, err := r.probe(ctx, r.extractURL(region, sourceDate))
		if err != nil {
			return "", fmt.Errorf("resolving the newest extract for %s: %w", region, err)
		}
		if exists {
			return sourceDate, nil
		}
	}
	return "", fmt.Errorf("%w: region %s, %d days back from %s",
		ErrNoExtractFound, region, r.ProbeDays, today.Format(sourceDateLayout))
}

// extractURL addresses the extract inside the per-region directory Geofabrik serves
// it from: europe/monaco becomes europe/monaco/monaco-261124.osm.pbf. The flat path
// beside that directory now only redirects into it, and that redirect answers 503 or
// hangs often enough to exhaust the probe window, so the canonical path is the one to
// ask for. The rule holds at any depth: europe/germany/bayern becomes
// europe/germany/bayern/bayern-261124.osm.pbf.
func (r *GeofabrikResolver) extractURL(region, sourceDate string) string {
	return fmt.Sprintf("%s/%s/%s-%s.osm.pbf", r.baseURL, region, path.Base(region), sourceDate)
}

// probe reports whether the extract at url exists: 200 does, 404 does not, a
// redirect that keeps the dated file name does, and any other status is an error.
// A transport error already names the URL.
func (r *GeofabrikResolver) probe(ctx context.Context, url string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, fmt.Errorf("building HEAD %s: %w", url, err)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := r.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
		return true, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case redirectsToSameFile(resp):
		return true, nil
	default:
		return false, fmt.Errorf("HEAD %s: unexpected status %s", url, resp.Status)
	}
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
