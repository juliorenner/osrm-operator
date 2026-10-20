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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

// ErrZonePrefix means the expression carries its own time zone, which would
// silently override spec.upgrade.timeZone.
var ErrZonePrefix = errors.New("schedule must not start with TZ= or CRON_TZ=; set spec.upgrade.timeZone instead")

// Schedule is a parsed spec.upgrade: the cron expression and the zone it is
// evaluated in.
type Schedule struct {
	spec cron.Schedule
	zone *time.Location
}

// ParseSchedule parses spec.upgrade with the same library and syntax the
// Kubernetes CronJob controller uses. Admission already rejects a zone prefix
// and an unknown zone; this is the line of defense that keeps the handler
// honest when it runs against an older CRD.
func ParseSchedule(spec osrmv1alpha1.UpgradeSpec) (Schedule, error) {
	if hasZonePrefix(spec.Schedule) {
		return Schedule{}, ErrZonePrefix
	}
	zone := time.UTC
	if spec.TimeZone != "" {
		loaded, err := time.LoadLocation(spec.TimeZone)
		if err != nil {
			return Schedule{}, fmt.Errorf("loading time zone %q: %w", spec.TimeZone, err)
		}
		zone = loaded
	}
	schedule := spec.Schedule
	if strings.HasPrefix(schedule, "@") {
		// The CRD pattern is case-insensitive; the library's descriptor table is not.
		schedule = strings.ToLower(schedule)
	}
	parsed, err := cron.ParseStandard(schedule)
	if err != nil {
		return Schedule{}, fmt.Errorf("parsing schedule %q: %w", spec.Schedule, err)
	}
	return Schedule{spec: parsed, zone: zone}, nil
}

func hasZonePrefix(schedule string) bool {
	upper := strings.ToUpper(schedule)
	return strings.HasPrefix(upper, "TZ=") || strings.HasPrefix(upper, "CRON_TZ=")
}

// Next is the first slot strictly after now, or the zero time when the schedule
// has no slot within the next five years. A schedule fires at most once per
// local day: when daylight saving time repeats an hour, the library yields the
// slot twice, and the second one is skipped.
func (s Schedule) Next(now time.Time) time.Time {
	next := s.spec.Next(now.In(s.zone))
	if next.IsZero() {
		return next
	}
	year, month, day := next.Date()
	dayStart := time.Date(year, month, day, 0, 0, 0, 0, s.zone)
	if first := s.spec.Next(dayStart.Add(-time.Second)); first.Before(next) {
		return s.spec.Next(next)
	}
	return next
}
