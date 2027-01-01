// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type Change struct {
	AgentID string
	Commit  string
	Author  string
	Entries map[string]string
	Files   []string
	Loaded  *linkv1.LoadedEntries
	// Actor and Cause are those of the plan's events.
	Actor *corev1.Actor
	Cause *string
}

type Plan struct {
	Problems []string
	Lines    []string
	Reruns   []*linkv1.InboxRunRef
	Events   []*corev1.Event
	Apply    func(tx pgx.Tx) error
}

// Plan says what a commit does to the entries. Its effects, Events and Apply, hold only in the transaction it read in.
func (s *Service) Plan(ctx context.Context, q projection.Querier, c Change) (*Plan, error) {
	if msg := c.Loaded.GetError(); msg != "" {
		return &Plan{Problems: []string{msg}}, nil
	}
	b, p := s.open(ctx, q, c.AgentID), &Plan{}
	b.actor, b.cause = c.Actor, c.Cause
	entries, loaded := b.all(), map[string]*linkv1.LoadedEntry{}
	for _, l := range c.Loaded.GetEntries() {
		loaded[l.GetName()] = l
	}
	names := slices.AppendSeq(slices.Collect(maps.Keys(entries)), maps.Keys(c.Entries))
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		line, problem := b.commit(p, c, name, entries[name], loaded[name])
		if line != "" {
			p.Lines = append(p.Lines, "inbox "+name+": "+line)
		}
		if problem != "" {
			p.Problems = append(p.Problems, "inbox "+name+": "+problem)
		}
	}
	if len(p.Problems) > 0 {
		return &Plan{Problems: p.Problems}, b.err
	}
	p.Events, p.Apply = b.said, b.save
	return p, b.err
}

func (b *box) commit(p *Plan, c Change, name string, e *entry, l *linkv1.LoadedEntry) (line, problem string) {
	file, listed := c.Entries[name]
	known := e != nil && e.listed()
	switch {
	case !listed && !known:
		return "", ""
	case !listed:
		e.Status, e.RemovedAt, e.CommitID, e.NextRunAt, e.Connected, e.ConnectError = removed, &b.now, c.Commit, nil, false, ""
		b.close(name, "removed")
		b.drop(b.waiting(name), "removed")
		if e.Kind == schedule {
			return "closed", ""
		}
		return "closed. Listing it again within 30 days brings back its address", ""
	case e == nil:
		e = &entry{AgentID: b.agentID, Name: name, Address: newAddress()}
		b.entries.Add(e)
	case !known:
		b.drop(b.waiting(name), "removed")
		address := e.Address
		if b.now.Sub(*e.RemovedAt) >= addressKept {
			address = newAddress()
		}
		*e = entry{AgentID: b.agentID, Name: name, Address: address, LastNumber: e.LastNumber}
	}
	was, changed := *e, !known || e.File != file
	if digest := e.Found.GetDigest(); !changed && digest != "" && l.GetDigest() != "" {
		changed = digest != l.GetDigest()
	} else if !changed {
		changed = e.uses(c.Files, l.GetInputs()...)
	}
	if changed {
		e.replace(file, c.Commit)
	}
	if !known {
		e.Status = open
	}
	if l != nil {
		e.load(l, b.now)
	}
	if changed && e.LoadError != "" {
		return "", cmp.Or(l.GetError(), e.LoadError)
	}
	var awaited *time.Time
	if c.Author == directory.ByAgent {
		until := b.now.Add(awaitedFor)
		awaited = &until
	}
	for _, again := range b.settle(was, e, changed, c.Commit, awaited) {
		p.Reruns = append(p.Reruns, again.ref())
	}
	if !changed {
		return "", ""
	}
	return b.line(e), ""
}

// settle does what follows from what is now known of an entry. Events of another kind of entry are given up, and those that
// failed run again on a version that may handle them.
func (b *box) settle(was entry, e *entry, changed bool, commit string, awaited *time.Time) (again []*event) {
	switch {
	case e.Kind != was.Kind && (was.Kind != "" || e.Kind == schedule):
		b.drop(b.waiting(e.Name), "removed")
	case changed || (was.LoadError != "" && e.Loaded):
		again = b.retry(e, awaited)
	}
	if e.Loaded && (e.Kind != was.Kind || (was.Status != open && e.Status == open)) {
		b.say(&corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentInboxOpened{
			AgentInboxOpened: &corev1.AgentInboxOpenedData{Name: e.Name, Commit: commit, Kind: e.Kind, NextRunAt: stamp(e.NextRunAt)}}}})
	}
	return again
}

// ReportEntries takes over what a daemon found when it loaded and connected the entries of a commit.
func (s *Service) ReportEntries(ctx context.Context, agentID string, r *linkv1.ReportInboxEntriesRequest) error {
	err := s.change(ctx, agentID, func(b *box) error {
		live, entries := b.directory().Live, b.all()
		current := func(name string) *entry {
			if e := entries[name]; e != nil && e.listed() && (r.GetCommit() == live || r.GetCommit() == e.CommitID) {
				return e
			}
			return nil
		}
		for _, l := range r.GetLoaded().GetEntries() {
			e := current(l.GetName())
			if e == nil || e.File != l.GetFile() {
				continue
			}
			was := *e
			e.load(l, b.now)
			if !e.Loaded {
				e.tell(b.now.Add(reloadedBy))
				continue
			}
			b.settle(was, e, false, live, nil)
		}
		for _, c := range r.GetConnections() {
			problem, action := oneLine(c.GetError()), "close"
			if !c.GetClose() {
				e := current(c.GetName())
				if e == nil {
					continue
				}
				action, e.Connected, e.ConnectError = "open", problem == "", problem
			}
			if problem != "" {
				b.say(&corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentInboxConnectFailed{
					AgentInboxConnectFailed: &corev1.AgentInboxConnectFailedData{Name: c.GetName(), Action: action, Message: problem}}}})
			}
		}
		return nil
	})
	if gone(err) {
		return nil
	}
	return err
}

func (s *Service) NeedsLoading(ctx context.Context, q projection.Querier, agentID string, entries map[string]string, files []string) (bool, error) {
	b := s.open(ctx, q, agentID)
	before := b.all()
	code := slices.ContainsFunc(files, func(f string) bool { return f != "paddock.yaml" })
	for name, file := range entries {
		e := before[name]
		if e == nil || !e.listed() || e.File != file || e.uses(files) || (code && e.Found.GetDigest() == "") {
			return true, b.err
		}
	}
	return false, b.err
}

func (s *Service) VersionEntries(ctx context.Context, q projection.Querier, agentID string) ([]*linkv1.VersionEntry, error) {
	b := s.open(ctx, q, agentID)
	var out []*linkv1.VersionEntry
	for _, e := range b.list() {
		v := &linkv1.VersionEntry{Name: e.Name, Url: s.url(e), Closed: e.Status == closed}
		if e.Loaded {
			v.Digest, v.Connected = e.Found.GetDigest(), e.Connected || !e.Found.GetConnects()
		}
		out = append(out, v)
	}
	return out, b.err
}
