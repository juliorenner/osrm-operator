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
	"testing"
	"time"

	osrmv1alpha1 "github.com/juliorenner/osrm-operator/api/v1alpha1"
)

func mustParse(t *testing.T, schedule, zone string) Schedule {
	t.Helper()
	s, err := ParseSchedule(osrmv1alpha1.UpgradeSpec{Schedule: schedule, TimeZone: zone})
	if err != nil {
		t.Fatalf("ParseSchedule(%q, %q): %v", schedule, zone, err)
	}
	return s
}

func TestParseScheduleRejectsAZonePrefix(t *testing.T) {
	// The cron library would accept the prefix and bake that zone into the
	// schedule, silently overriding spec.upgrade.timeZone.
	for _, schedule := range []string{"TZ=UTC 0 3 * * *", "CRON_TZ=Europe/Berlin 0 3 * * *", "tz=UTC 0 3 * * *"} {
		if _, err := ParseSchedule(osrmv1alpha1.UpgradeSpec{Schedule: schedule}); err == nil {
			t.Errorf("ParseSchedule(%q) accepted a zone prefix", schedule)
		}
	}
}

func TestParseScheduleRejectsWhatTheLibraryRejects(t *testing.T) {
	for _, schedule := range []string{"", "0 3 * *", "61 3 * * *"} {
		if _, err := ParseSchedule(osrmv1alpha1.UpgradeSpec{Schedule: schedule}); err == nil {
			t.Errorf("ParseSchedule(%q) accepted a malformed schedule", schedule)
		}
	}
	if _, err := ParseSchedule(osrmv1alpha1.UpgradeSpec{Schedule: "0 3 * * *", TimeZone: "Nope/Zone"}); err == nil {
		t.Error("ParseSchedule accepted an unknown time zone")
	}
}

func TestNextIsEvaluatedInTheDeclaredZone(t *testing.T) {
	berlin := mustParse(t, "0 3 * * *", "Europe/Berlin")
	// 2026-07-01 00:00 UTC is 02:00 in Berlin (CEST): the next slot is 03:00 Berlin, 01:00 UTC.
	now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	if got, want := berlin.Next(now), time.Date(2026, 7, 1, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next = %s, want %s", got, want)
	}

	utc := mustParse(t, "0 3 * * *", "")
	if got, want := utc.Next(now), time.Date(2026, 7, 1, 3, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next in the default zone = %s, want %s", got, want)
	}
}

func TestNextStaysDailyAcrossDaylightSavingTransitions(t *testing.T) {
	vancouver := mustParse(t, "0 3 * * *", "America/Vancouver")
	for _, day := range []time.Time{
		time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC),   // spring forward on 2026-03-08 at 02:00
		time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), // fall back on 2026-11-01 at 02:00
	} {
		first := vancouver.Next(day.Add(-24 * time.Hour))
		second := vancouver.Next(first)
		if gap := second.Sub(first); gap < 23*time.Hour || gap > 25*time.Hour {
			t.Errorf("slots around %s are %s apart, want about one day", day.Format(time.DateOnly), gap)
		}
	}
}

func TestNextIsZeroWhenNoSlotExists(t *testing.T) {
	never := mustParse(t, "0 0 31 2 *", "")
	if got := never.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); !got.IsZero() {
		t.Errorf("Next for February 31 = %s, want the zero time", got)
	}
}

func TestParseScheduleAcceptsDescriptorsInAnyCase(t *testing.T) {
	for _, schedule := range []string{"@Daily", "@WEEKLY", "@monthly", "@Yearly"} {
		s := mustParse(t, schedule, "")
		if s.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
			t.Errorf("ParseSchedule(%q) has no next slot", schedule)
		}
	}
}
