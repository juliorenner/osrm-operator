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
	newYork := mustParse(t, "0 3 * * *", "America/New_York")
	for _, day := range []time.Time{
		time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC),   // spring forward on 2026-03-08 at 02:00
		time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), // fall back on 2026-11-01 at 02:00
	} {
		first := newYork.Next(day.Add(-24 * time.Hour))
		second := newYork.Next(first)
		if gap := second.Sub(first); gap < 23*time.Hour || gap > 25*time.Hour {
			t.Errorf("slots around %s are %s apart, want about one day", day.Format(time.DateOnly), gap)
		}
	}
}

// The repeated hour of a fall-back day must not fire the slot twice.
func TestNextSkipsTheRepeatedHourOfAFallBackDay(t *testing.T) {
	for _, tc := range []struct {
		zone, schedule string
		start, want    time.Time
	}{
		{"America/New_York", "0 1 * * *", time.Date(2026, 11, 1, 5, 0, 30, 0, time.UTC), time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC)},
		{"Europe/Berlin", "0 2 * * *", time.Date(2026, 10, 25, 0, 0, 30, 0, time.UTC), time.Date(2026, 10, 26, 1, 0, 0, 0, time.UTC)},
	} {
		s := mustParse(t, tc.schedule, tc.zone)
		if got := s.Next(tc.start); !got.Equal(tc.want) {
			t.Errorf("%s %q after the first slot: Next = %s, want the next day's %s", tc.zone, tc.schedule, got.UTC(), tc.want)
		}
		if got := s.Next(tc.start.Add(-2 * time.Hour)); !got.Equal(tc.start.Add(-30 * time.Second)) {
			t.Errorf("%s %q before the first slot: Next = %s, want the first occurrence", tc.zone, tc.schedule, got.UTC())
		}
	}
}

func TestNextIsZeroWhenNoSlotExists(t *testing.T) {
	never := mustParse(t, "0 0 31 2 *", "")
	if got := never.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); !got.IsZero() {
		t.Errorf("Next for February 31 = %s, want the zero time", got)
	}
}

// A day some months lack is skipped in those months, not moved to their last day.
func TestNextSkipsMonthsWithoutTheDay(t *testing.T) {
	the31st := mustParse(t, "0 3 31 * *", "")
	first := the31st.Next(time.Date(2026, 1, 31, 4, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 3, 31, 3, 0, 0, 0, time.UTC); !first.Equal(want) {
		t.Errorf("Next after 31 January = %s, want %s", first, want)
	}
	if got, want := the31st.Next(first), time.Date(2026, 5, 31, 3, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next after 31 March = %s, want %s", got, want)
	}

	the29thOfFebruary := mustParse(t, "0 3 29 2 *", "")
	if got, want := the29thOfFebruary.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), time.Date(2028, 2, 29, 3, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Next for 29 February = %s, want the next leap year's %s", got, want)
	}
	if got := mustParse(t, "0 3 30 2 *", "").Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); !got.IsZero() {
		t.Errorf("Next for 30 February = %s, want the zero time", got)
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
