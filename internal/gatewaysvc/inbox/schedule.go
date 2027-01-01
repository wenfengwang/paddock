// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/robfig/cron/v3"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type times struct {
	spec     *cron.SpecSchedule
	wall     *cron.SpecSchedule
	loc      *time.Location
	hourStar bool
}

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

func parseTimes(expr, timezone string) (*times, error) {
	loc, err := loadZone(timezone)
	if err != nil {
		return nil, err
	}
	spec, err := parseCron(expr)
	if err != nil {
		return nil, fmt.Errorf("cron %q %w", expr, err)
	}
	wall := *spec
	wall.Location = time.UTC
	spec.Location = loc
	return &times{spec: spec, wall: &wall, loc: loc, hourStar: strings.Fields(expr)[1] == "*"}, nil
}

func parseCron(expr string) (*cron.SpecSchedule, error) {
	trimmed := strings.TrimSpace(expr)
	if strings.HasPrefix(trimmed, "TZ=") || strings.HasPrefix(trimmed, "CRON_TZ=") {
		return nil, fmt.Errorf("must not name a time zone; timezone does")
	}
	if len(strings.Fields(trimmed)) != 5 {
		return nil, fmt.Errorf("must have five fields: minute, hour, day of month, month, day of week")
	}
	s, err := cronParser.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("is not valid: %w", err)
	}
	if s.Next(time.Now()).IsZero() {
		return nil, fmt.Errorf("names no time in the next five years")
	}
	return s.(*cron.SpecSchedule), nil
}

func loadZone(name string) (*time.Location, error) {
	if name == "" {
		return nil, fmt.Errorf("a cron needs a timezone, an IANA name such as Europe/Berlin")
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, fmt.Errorf("timezone %q is not an IANA name such as Europe/Berlin", name)
	}
	return loc, nil
}

func (s *times) next(after time.Time) time.Time {
	if s.hourStar {
		return s.spec.Next(after)
	}
	l := after.In(s.loc)
	w := time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
	for {
		if w = s.wall.Next(w); w.IsZero() {
			return w
		}
		if t := s.instant(w); t.After(after) {
			return t
		}
	}
}

func (s *times) instant(wall time.Time) time.Time {
	var first time.Time
	least := 0
	for i, probe := range []time.Duration{-15 * time.Hour, 0, 15 * time.Hour} {
		_, off := wall.Add(probe).In(s.loc).Zone()
		if i == 0 || off < least {
			least = off
		}
		t := wall.Add(-time.Duration(off) * time.Second)
		if l := t.In(s.loc); l.Hour() == wall.Hour() && l.Minute() == wall.Minute() && l.Day() == wall.Day() &&
			(first.IsZero() || t.Before(first)) {
			first = t
		}
	}
	if !first.IsZero() {
		return first
	}
	start, _ := wall.Add(-time.Duration(least) * time.Second).In(s.loc).ZoneBounds()
	return start
}

func (s *times) latest(from, now time.Time) time.Time {
	last, start := from, from
	const jump = 8 * 24 * time.Hour
	if now.Sub(from) > jump {
		if t := s.next(now.Add(-jump)); !t.IsZero() && !t.After(now) {
			last, start = t, t
		}
	}
	for t := s.next(start); !t.IsZero() && !t.After(now); t = s.next(t) {
		last = t
	}
	return last
}

func parseMoment(at string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00"} {
		if t, err := time.Parse(layout, at); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("at %q is not a moment in ISO 8601 with its offset, such as 2027-01-05T09:00:00-05:00", at)
}

func firstRun(sc *linkv1.EntrySchedule, now time.Time) (time.Time, error) {
	if sc.GetAt() != "" {
		t, err := parseMoment(sc.GetAt())
		if err != nil {
			return time.Time{}, err
		}
		if !t.After(now) {
			return time.Time{}, fmt.Errorf("at %q has passed. Give a moment in the future", sc.GetAt())
		}
		return t, nil
	}
	t, err := parseTimes(sc.GetCron(), sc.GetTimezone())
	if err != nil {
		return time.Time{}, err
	}
	return t.next(now), nil
}

func moment(sc *linkv1.EntrySchedule, t time.Time) string {
	zone := sc.GetTimezone()
	if sc.GetAt() != "" {
		if own, err := parseMoment(sc.GetAt()); err == nil {
			t = own
		}
		zone = t.Format("-07:00")
	} else if loc, err := time.LoadLocation(zone); err == nil {
		t = t.In(loc)
	}
	layout := "2006-01-02 15:04"
	if t.Second() != 0 {
		layout = "2006-01-02 15:04:05"
	}
	return t.Format(layout) + " " + zone
}
