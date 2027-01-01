// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func utc(s string) time.Time {
	t, err := time.Parse("2006-01-02T15:04Z", s)
	if err != nil {
		panic(err)
	}
	return t
}

func fires(t *testing.T, s *times, from time.Time, n int) []string {
	t.Helper()
	var out []string
	at := from
	for range n {
		at = s.next(at)
		if at.IsZero() {
			break
		}
		out = append(out, at.UTC().Format("2006-01-02T15:04Z"))
	}
	return out
}

func TestScheduleDaylightSaving(t *testing.T) {
	fallBack, springForward := utc("2026-11-01T06:00Z"), utc("2026-03-08T07:00Z")
	cases := []struct {
		cron string
		from time.Time
		want []string
	}{
		{"30 1 * * *", fallBack, []string{"2026-11-01T08:30Z", "2026-11-02T09:30Z"}},
		{"0,30 1 * * *", fallBack, []string{"2026-11-01T08:00Z", "2026-11-01T08:30Z", "2026-11-02T09:00Z"}},
		{"*/30 1 * * *", fallBack, []string{"2026-11-01T08:00Z", "2026-11-01T08:30Z", "2026-11-02T09:00Z"}},
		{"30 * * * *", fallBack, []string{"2026-11-01T06:30Z", "2026-11-01T07:30Z", "2026-11-01T08:30Z", "2026-11-01T09:30Z",
			"2026-11-01T10:30Z"}},
		{"30 2 * * *", springForward, []string{"2026-03-08T10:00Z", "2026-03-09T09:30Z"}},
		{"0,30 2 * * *", springForward, []string{"2026-03-08T10:00Z", "2026-03-09T09:00Z", "2026-03-09T09:30Z"}},
		{"0 2,3 * * *", springForward, []string{"2026-03-08T10:00Z", "2026-03-09T09:00Z", "2026-03-09T10:00Z"}},
		{"0 3 * * *", springForward, []string{"2026-03-08T10:00Z", "2026-03-09T10:00Z"}},
		{"30 * * * *", springForward, []string{"2026-03-08T07:30Z", "2026-03-08T08:30Z", "2026-03-08T09:30Z", "2026-03-08T10:30Z"}},
		{"30 2 9 3 *", springForward, []string{"2026-03-09T09:30Z", "2027-03-09T10:30Z"}},
		{"30 2 8 3 *", springForward, []string{"2026-03-08T10:00Z", "2027-03-08T10:30Z"}},
	}
	for _, c := range cases {
		s, err := parseTimes(c.cron, "America/Los_Angeles")
		if err != nil {
			t.Fatalf("%s: %v", c.cron, err)
		}
		if got := fires(t, s, c.from, len(c.want)); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s from %s:\n got  %v\n want %v", c.cron, c.from.Format(time.RFC3339), got, c.want)
		}
	}
}

func TestScheduleNext(t *testing.T) {
	cases := []struct {
		cron, zone string
		from, next string
	}{
		{"0 9 * * 1-5", "Europe/Berlin", "2026-11-20T08:00Z", "2026-11-23T08:00Z"},
		{"0 9 * * 1-5", "Europe/Berlin", "2026-11-21T11:00Z", "2026-11-23T08:00Z"},
		{"*/15 * * * *", "UTC", "2026-11-23T10:07Z", "2026-11-23T10:15Z"},
		{"30 2 * * *", "Europe/Berlin", "2026-03-28T02:00Z", "2026-03-29T01:00Z"},
		{"0 0 29 2 *", "UTC", "2026-01-01T00:00Z", "2028-02-29T00:00Z"},
		{"0 12 1 * 0", "UTC", "2026-11-23T13:00Z", "2026-11-29T12:00Z"},
		{"0 12 * * sun", "UTC", "2026-11-23T13:00Z", "2026-11-29T12:00Z"},
		{"5/20 * * * *", "UTC", "2026-11-23T10:07Z", "2026-11-23T10:25Z"},
		{"0 0 1,15 jan-mar *", "UTC", "2026-11-23T00:00Z", "2027-01-01T00:00Z"},
		{"* * * * *", "UTC", "2026-11-23T10:07Z", "2026-11-23T10:08Z"},
		{"0 9 * * *", "Asia/Kolkata", "2026-11-23T00:00Z", "2026-11-23T03:30Z"},
	}
	for _, c := range cases {
		s, err := parseTimes(c.cron, c.zone)
		if err != nil {
			t.Fatalf("%s: %v", c.cron, err)
		}
		if got := s.next(utc(c.from)); !got.Equal(utc(c.next)) {
			t.Errorf("%s in %s after %s = %s, want %s", c.cron, c.zone, c.from, got.UTC().Format(time.RFC3339), c.next)
		}
	}
}

func TestScheduleLatest(t *testing.T) {
	s, err := parseTimes("*/5 * * * *", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ from, now, want string }{
		{"2026-11-23T10:00Z", "2026-11-23T10:00Z", "2026-11-23T10:00Z"},
		{"2026-11-23T10:00Z", "2026-11-23T10:04Z", "2026-11-23T10:00Z"},
		{"2026-11-23T10:00Z", "2026-11-23T10:17Z", "2026-11-23T10:15Z"},
		{"2026-11-23T10:00Z", "2026-12-20T07:03Z", "2026-12-20T07:00Z"},
	}
	for _, c := range cases {
		if got := s.latest(utc(c.from), utc(c.now)); !got.Equal(utc(c.want)) {
			t.Errorf("Latest(%s, %s) = %s, want %s", c.from, c.now, got.UTC().Format(time.RFC3339), c.want)
		}
	}
	yearly, err := parseTimes("0 0 1 1 *", "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if got := yearly.latest(utc("2024-01-01T00:00Z"), utc("2026-11-23T10:00Z")); !got.Equal(utc("2026-01-01T00:00Z")) {
		t.Errorf("yearly Latest = %s", got)
	}
}

func TestSchedulesRefused(t *testing.T) {
	now := utc("2026-11-23T10:00Z")
	for _, c := range []struct {
		cron, zone, at, want string
	}{
		{"0 9 * *", "UTC", "", `cron "0 9 * *" must have five fields: minute, hour, day of month, month, day of week`},
		{"0 0 9 * * *", "UTC", "", `cron "0 0 9 * * *" must have five fields`},
		{"@daily", "UTC", "", `cron "@daily" must have five fields`},
		{"TZ=UTC 0 9 * * *", "UTC", "", `must not name a time zone; timezone does`},
		{"61 * * * *", "UTC", "", `cron "61 * * * *" is not valid: end of range (61) above maximum (59): 61`},
		{"0 0 30 2 *", "UTC", "", `cron "0 0 30 2 *" names no time in the next five years`},
		{"0 9 * * mon", "", "", `a cron needs a timezone, an IANA name such as Europe/Berlin`},
		{"0 9 * * mon", "Local", "", `timezone "Local" is not an IANA name`},
		{"0 9 * * mon", "Mars/Base", "", `timezone "Mars/Base" is not an IANA name such as Europe/Berlin`},
		{"", "", "tomorrow", `at "tomorrow" is not a moment in ISO 8601 with its offset, such as 2027-01-05T09:00:00-05:00`},
		{"", "", "2027-01-05T09:00:00", `is not a moment in ISO 8601 with its offset`},
		{"", "", "2026-11-23T10:00:00Z", `at "2026-11-23T10:00:00Z" has passed. Give a moment in the future`},
	} {
		_, err := firstRun(&linkv1.EntrySchedule{Cron: c.cron, Timezone: c.zone, At: c.at}, now)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q %q %q: %v, want %q", c.cron, c.zone, c.at, err, c.want)
		}
	}
	for at, want := range map[string]string{
		"2027-01-05T09:00:00-05:00": "2027-01-05T14:00Z", "2027-01-05T09:00-05:00": "2027-01-05T14:00Z", "2027-01-05T09:00:00.000Z": "2027-01-05T09:00Z",
	} {
		if got, err := firstRun(&linkv1.EntrySchedule{At: at}, now); err != nil || !got.Equal(utc(want)) {
			t.Errorf("at %s = %v, %v, want %s", at, got, err, want)
		}
	}
}

func TestMomentsAsTheAgentReadsThem(t *testing.T) {
	for _, c := range []struct {
		sc   *linkv1.EntrySchedule
		want string
	}{
		{&linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "America/New_York"}, "2027-01-11 09:00 America/New_York"},
		{&linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"}, "2027-01-11 14:00 UTC"},
		{&linkv1.EntrySchedule{At: "2027-01-11T09:00:00-05:00"}, "2027-01-11 09:00 -05:00"},
		{&linkv1.EntrySchedule{At: "2027-01-11T14:00:30Z"}, "2027-01-11 14:00:30 +00:00"},
	} {
		if got := moment(c.sc, utc("2027-01-11T14:00Z")); got != c.want {
			t.Errorf("%v: %q, want %q", c.sc, got, c.want)
		}
	}
}

func TestScheduleHalfHourShifts(t *testing.T) {
	cases := []struct {
		cron, zone, from string
		want             []string
	}{
		{"0 0 * * *", "Australia/Lord_Howe", "2026-04-04T12:00Z", []string{"2026-04-04T13:00Z", "2026-04-05T13:30Z", "2026-04-06T13:30Z"}},
		{"0 2 * * *", "Australia/Lord_Howe", "2026-04-04T10:00Z", []string{"2026-04-04T15:30Z", "2026-04-05T15:30Z"}},
		{"30 1 * * *", "Australia/Lord_Howe", "2026-10-02T16:00Z", []string{"2026-10-03T15:00Z", "2026-10-04T14:30Z"}},
		{"0 0 * * *", "Australia/Lord_Howe", "2026-10-03T12:00Z", []string{"2026-10-03T13:30Z", "2026-10-04T13:00Z"}},
		{"15 2 * * *", "Australia/Lord_Howe", "2026-10-03T12:00Z", []string{"2026-10-03T15:30Z", "2026-10-04T15:15Z"}},
	}
	for _, c := range cases {
		s, err := parseTimes(c.cron, c.zone)
		if err != nil {
			t.Fatalf("%s: %v", c.cron, err)
		}
		if got := fires(t, s, utc(c.from), len(c.want)); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s in %s from %s:\n got  %v\n want %v", c.cron, c.zone, c.from, got, c.want)
		}
	}
}

func wallFires(t *testing.T, cron, zone string, from, to time.Time) []string {
	t.Helper()
	wall, err := parseTimes(cron, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	wallOf := func(u time.Time) time.Time {
		w := u.In(loc)
		return time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), 0, 0, time.UTC)
	}
	named := func(w time.Time) bool { return wall.next(w.Add(-time.Minute)).Equal(w) }
	hourStar := strings.Fields(cron)[1] == "*"
	var out []string
	for u := from.Truncate(time.Minute).Add(time.Minute); !u.After(to); u = u.Add(time.Minute) {
		w, prev := wallOf(u), wallOf(u.Add(-time.Minute))
		fire := named(w)
		if !hourStar && fire {
			for d := time.Minute; d <= 3*time.Hour; d += time.Minute {
				if wallOf(u.Add(-d)).Equal(w) {
					fire = false
				}
			}
		}
		if !hourStar && w.Sub(prev) > time.Minute {
			for g := prev.Add(time.Minute); g.Before(w); g = g.Add(time.Minute) {
				fire = fire || named(g)
			}
		}
		if fire {
			out = append(out, u.UTC().Format("2006-01-02T15:04Z"))
		}
	}
	return out
}

func TestScheduleFollowsWallClockRulesInEveryShift(t *testing.T) {
	zones := []string{"America/Los_Angeles", "Europe/Berlin", "Australia/Lord_Howe", "Pacific/Chatham", "America/St_Johns",
		"America/Santiago", "Pacific/Auckland", "America/Havana", "Asia/Gaza"}
	crons := []string{"30 2 * * *", "0 2 * * *", "30 1 * * *", "0 0 * * *", "45 3 * * *", "15 2,3 * * *", "*/3 */2 * * *",
		"0,30 0-4 * * *", "* 2 * * *", "30 * * * *", "*/7 * * * *", "45 2 * * 0", "0 3 * * *"}
	for _, zone := range zones {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for at := utc("2026-01-01T00:00Z"); ; {
			_, end := at.In(loc).ZoneBounds()
			if end.IsZero() || end.Year() > 2026 {
				break
			}
			at = end
			from, to := end.UTC().Add(-50*time.Hour), end.UTC().Add(50*time.Hour)
			for _, cron := range crons {
				s, err := parseTimes(cron, zone)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for f := s.next(from); !f.IsZero() && !f.After(to); f = s.next(f) {
					got = append(got, f.UTC().Format("2006-01-02T15:04Z"))
				}
				if want := wallFires(t, cron, zone, from, to); strings.Join(got, " ") != strings.Join(want, " ") {
					t.Errorf("%s in %s around %s:\n got  %v\n want %v", cron, zone, end.UTC().Format(time.RFC3339), got, want)
				}
			}
		}
	}
}

func TestScheduleZonesNeedNoSystemDatabase(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	if !slices.Contains(strings.Fields(string(out)), "time/tzdata") {
		t.Fatal("the inbox does not embed time/tzdata, so a host without a zone database rejects every IANA time zone but UTC")
	}
}
