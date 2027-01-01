// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func some(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func stamp(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return new(corejson.FormatTime(*t))
}

// Entries lists the entries of an agent by name.
func (s *Service) Entries(ctx context.Context, q projection.Querier, agentID string) ([]*publicv1.InboxEntry, error) {
	b := s.open(ctx, q, agentID)
	var out []*publicv1.InboxEntry
	named := map[string]*publicv1.InboxEntry{}
	for _, e := range b.list() {
		named[e.Name] = &publicv1.InboxEntry{Name: e.Name, File: e.File, Status: e.Status, Url: some(s.url(e)),
			NextRunAt: stamp(e.NextRunAt), Commit: e.CommitID, Error: some(e.problem())}
		out = append(out, named[e.Name])
	}
	if b.err != nil {
		return nil, b.err
	}
	var name string
	var queued, failed int64
	counted, _ := q.Query(ctx, `SELECT name, count(*) FILTER (WHERE status = 'queued'), count(*) FILTER (WHERE status = 'failed') FROM (
  SELECT name, status, question FROM gw_inbox_events WHERE agent_id = $1 AND status IN ('queued', 'running')
  UNION ALL SELECT name, status, question FROM gw_inbox_events WHERE agent_id = $1 AND status = 'failed') e WHERE NOT question GROUP BY name`, agentID)
	if _, err := pgx.ForEachRow(counted, []any{&name, &queued, &failed}, func() error {
		if e := named[name]; e != nil {
			e.QueuedEvents, e.FailedEvents = queued, failed
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("inbox: count the events of %s: %w", agentID, err)
	}
	return out, nil
}

func (e *event) public() *publicv1.InboxEvent {
	out := &publicv1.InboxEvent{Number: e.Number, Status: e.Status, ReceivedAt: corejson.FormatTime(e.ReceivedAt), Runs: e.Run, Commit: e.CommitID}
	if r := e.Result; r != nil {
		out.DurationMs, out.HttpStatus, out.SessionIds = &r.DurationMs, r.HTTPStatus, r.SessionIDs
		if r.Error != nil {
			out.Error = &r.Error.Message
		}
	}
	return out
}

type EventQuery struct {
	AgentID string
	Name    string
	Status  string
	Before  int64
	Limit   int
}

func (s *Service) Events(ctx context.Context, q projection.Querier, r EventQuery) ([]*publicv1.InboxEvent, error) {
	b := s.open(ctx, q, r.AgentID)
	if _, err := b.entry(r.Name); err != nil {
		return nil, cmp.Or(b.err, err)
	}
	var out []*publicv1.InboxEvent
	for _, e := range b.find(`name = $2 AND ($3 = '' OR status = $3) AND ($4 = 0 OR number < $4) ORDER BY number DESC LIMIT $5`, r.Name, r.Status, r.Before, r.Limit) {
		out = append(out, e.public())
	}
	return out, b.err
}

const (
	stateEvery   = time.Second
	stateEvents  = 500
	stateSize    = 1 << 20
	previousSlip = time.Minute
)

// feed tells a daemon what it cannot know by itself for status/inbox: every entry when one of them changed, and the events
// that wait or were dropped.
type feed struct {
	s       *Service
	c       connection
	since   time.Time
	cursor  int64
	entries []*linkv1.InboxEntryState
	next    time.Time
}

func (s *Service) newFeed(c connection) *feed {
	since := c.heard.Add(-previousSlip)
	if c.heard.IsZero() {
		since = s.now()
	}
	return &feed{s: s, c: c, since: since}
}

func (f *feed) push(ctx context.Context) (<-chan time.Time, error) {
	if wait := time.Until(f.next); wait > 0 {
		return time.After(wait), nil
	}
	f.next = time.Now().Add(stateEvery)
	listed, err := f.s.Entries(ctx, f.s.opts.Pool, f.c.agentID)
	if err != nil {
		return nil, err
	}
	entries := make([]*linkv1.InboxEntryState, len(listed))
	for i, e := range listed {
		entries[i] = &linkv1.InboxEntryState{Name: e.Name, File: e.File, Status: e.Status, Url: e.Url, NextRunAt: e.NextRunAt, Commit: e.Commit,
			QueuedEvents: e.QueuedEvents, FailedEvents: e.FailedEvents, Error: e.Error}
	}
	st := &linkv1.InboxState{}
	if !slices.EqualFunc(entries, f.entries, func(a, b *linkv1.InboxEntryState) bool { return proto.Equal(a, b) }) {
		st.Entries = entries
	}
	for more := true; more; {
		if st.Events, more, err = f.eventsAfter(ctx); err != nil {
			return nil, err
		}
		if len(st.Entries)+len(st.Events) == 0 {
			return nil, nil
		}
		if !f.c.send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_InboxState{InboxState: st}}) {
			return nil, ctx.Err()
		}
		f.entries, st = entries, &linkv1.InboxState{}
	}
	return nil, nil
}

func (f *feed) eventsAfter(ctx context.Context) (events []*linkv1.InboxEventState, more bool, err error) {
	rows, err := f.s.opts.Pool.Query(ctx, `SELECT changed, name, number, status, received_at, reason, request FROM gw_inbox_events
WHERE agent_id = $1 AND changed > $2 AND status IN ('queued', 'dropped') AND (status = 'queued' OR ended_at >= $3) ORDER BY changed LIMIT $4`,
		f.c.agentID, f.cursor, f.since, stateEvents)
	if err != nil {
		return nil, false, fmt.Errorf("inbox: read the changed events of %s: %w", f.c.agentID, err)
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		if size > stateSize {
			return events, true, nil
		}
		ev := &linkv1.InboxEventState{}
		var changed int64
		var received time.Time
		var request []byte
		if err := rows.Scan(&changed, &ev.Name, &ev.Number, &ev.Status, &received, &ev.Reason, &request); err != nil {
			return nil, false, fmt.Errorf("inbox: read the changed events of %s: %w", f.c.agentID, err)
		}
		ev.ReceivedAt = corejson.FormatTime(received)
		if request != nil {
			ev.Request = &linkv1.InboxRequest{}
			if err := proto.Unmarshal(request, ev.Request); err != nil {
				return nil, false, fmt.Errorf("inbox: decode the request of %s %d: %w", ev.Name, ev.Number, err)
			}
		}
		size += len(request)
		f.cursor = changed
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("inbox: read the changed events of %s: %w", f.c.agentID, err)
	}
	return events, len(events) == stateEvents, nil
}
