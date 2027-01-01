// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/rows"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	open    = "open"
	closed  = "closed"
	removed = "removed"

	webhook  = "webhook"
	schedule = "schedule"
)

// entry is a row of gw_inbox_entries.
type entry struct {
	AgentID   string
	Name      string
	Address   string
	Status    string
	File      string
	CommitID  string
	Kind      string
	Loaded    bool
	LoadError string
	// Found is what loading the entry found: its digest, inputs, schedule and whether it connects.
	Found        *linkv1.LoadedEntry
	Connected    bool
	ConnectError string
	NextRunAt    *time.Time
	RemovedAt    *time.Time
	LastNumber   int64
	// TellAt is when the agent is told that the entry fails, ToldCommit the version of which it knows that, ToldSince since when.
	TellAt     *time.Time
	ToldCommit string
	ToldSince  *time.Time
}

var entryRows = rows.Table[entry]{Name: "gw_inbox_entries", Key: 2}

func (e *entry) listed() bool { return e.Status != removed }

func (e *entry) problem() string {
	switch {
	case e.LoadError != "":
		return e.LoadError
	case e.ConnectError != "":
		return "not connected: " + e.ConnectError
	}
	return ""
}

func (e *entry) uses(changed []string, more ...string) bool {
	return slices.ContainsFunc(slices.Concat([]string{e.File}, e.Found.GetInputs(), more), func(p string) bool {
		return slices.ContainsFunc(changed, func(f string) bool { return f == p || strings.HasPrefix(f, p+"/") })
	})
}

// replace makes the entry one of another version, of which nothing is known yet but the kind and the time of its next run.
func (e *entry) replace(file, commit string) {
	e.File, e.CommitID = file, commit
	e.Found = &linkv1.LoadedEntry{Schedule: e.Found.GetSchedule()}
	e.Loaded, e.LoadError, e.Connected, e.ConnectError = false, "", false, ""
}

// load takes over what loading the entry found. What a failed attempt could not find stays as it was.
func (e *entry) load(l *linkv1.LoadedEntry, now time.Time) {
	found := &linkv1.LoadedEntry{Digest: l.GetDigest(), Inputs: l.GetInputs(), Connects: l.GetConnects(), Schedule: l.GetSchedule()}
	if found.Digest == "" {
		found.Digest, found.Inputs = e.Found.GetDigest(), e.Found.GetInputs()
	}
	e.LoadError = oneLine(l.GetError())
	switch sc := l.GetSchedule(); {
	case e.LoadError != "":
	case sc == nil:
		e.Kind, e.Status, e.NextRunAt = webhook, open, nil
	case e.Kind != schedule || !proto.Equal(sc, e.Found.GetSchedule()):
		next, err := firstRun(sc, now)
		if err != nil {
			e.LoadError = oneLine(e.File + ": " + err.Error())
			break
		}
		e.Kind, e.Status, e.NextRunAt = schedule, open, &next
	}
	if e.Loaded = e.LoadError == ""; !e.Loaded {
		found.Schedule = e.Found.GetSchedule()
	}
	if !proto.Equal(found, e.Found) {
		e.Found = found
	}
}

// tell has the agent told at at that the entry fails. When it knows that of this version, its next notice stays where it is.
func (e *entry) tell(at time.Time) {
	if e.ToldCommit != e.CommitID && (e.TellAt == nil || at.Before(*e.TellAt)) {
		e.TellAt = &at
	}
}

// told records that the agent knows at now that this version of the entry fails.
func (e *entry) told(now time.Time) {
	if e.ToldCommit != e.CommitID {
		e.ToldCommit, e.ToldSince = e.CommitID, &now
	}
	again := now.Add(tellAgain)
	e.TellAt = &again
}

// due is the planned time of the run that has come, which is the latest of those that were missed, and the time of the next one.
func (e *entry) due(now time.Time) (scheduled time.Time, next *time.Time, err error) {
	if e.Found.GetSchedule().GetAt() != "" {
		return *e.NextRunAt, nil, nil
	}
	t, err := parseTimes(e.Found.GetSchedule().GetCron(), e.Found.GetSchedule().GetTimezone())
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("inbox: the schedule %s: %w", e.Name, err)
	}
	scheduled = t.latest(*e.NextRunAt, now)
	if after := t.next(scheduled); !after.IsZero() {
		next = &after
	}
	return scheduled, next, nil
}

func (s *Service) url(e *entry) string {
	if e.Kind == schedule {
		return ""
	}
	return s.opts.PublicURL + AddressPath + e.Address
}

// line is what a commit prints of an entry that it changed.
func (s *Service) line(e *entry) string {
	switch {
	case e.Kind != schedule:
		line := s.url(e)
		if onlyHere(s.opts.PublicURL) {
			line += " (only this machine can reach it)"
		}
		return line
	case e.Status == closed:
		return "closed. Its one run was due " + moment(e.Found.GetSchedule(), time.Time{}) + "; a new time opens it again"
	case e.NextRunAt == nil:
		return "its one run, due " + moment(e.Found.GetSchedule(), time.Time{}) + ", has not ended yet"
	}
	return "next run " + moment(e.Found.GetSchedule(), *e.NextRunAt)
}

const AddressPath = "/v1/inbox/"

var addresses = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func newAddress() string {
	b := make([]byte, 16)
	rand.Read(b)
	return addresses.EncodeToString(b)
}

func validAddress(s string) bool {
	b, err := addresses.DecodeString(s)
	return err == nil && len(b) == 16
}

func onlyHere(publicURL string) bool {
	u, err := url.Parse(publicURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
}

const maxLine = 2000

func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return clean(strings.TrimSpace(s), maxLine)
}

func clean(s string, max int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "�")
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
