// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

const (
	tellAgain    = 24 * time.Hour
	tellFor      = 30 * 24 * time.Hour
	reloadedBy   = 2 * time.Minute
	responseKept = 10 * time.Second
	atOnce       = 4
	dueAgents    = 1000
)

// Run does what time makes due: the runs of schedules, notices of failures, and giving up what nobody waits for any more.
func (s *Service) Run(ctx context.Context) {
	var loops sync.WaitGroup
	for _, l := range []struct {
		every time.Duration
		what  string
		do    func(context.Context) error
	}{
		{time.Second, "store due runs", s.Tick},
		{time.Second, "tell of failures", s.Tell},
		{5 * time.Second, "sweep", s.Sweep},
		{time.Minute, "keep to the limits", s.Trim},
	} {
		loops.Go(func() {
			t := time.NewTicker(l.every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				if err := l.do(ctx); err != nil && ctx.Err() == nil {
					s.log.WarnContext(ctx, "inbox: "+l.what, "error", err)
				}
			}
		})
	}
	loops.Wait()
}

type changer func(ctx context.Context, agentID string, do func(b *box) error) error

// each changes the inbox of every agent that a query finds, a few at a time. do decides under the lock what is still due.
func (s *Service) each(ctx context.Context, change changer, do func(b *box) error, query string, args ...any) error {
	found, _ := s.opts.Pool.Query(ctx, query, args...)
	agents, err := pgx.CollectRows(found, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("inbox: find what is due: %w", err)
	}
	errs := make([]error, len(agents))
	slots := make(chan struct{}, atOnce)
	var all sync.WaitGroup
	for i, agentID := range agents {
		slots <- struct{}{}
		all.Go(func() {
			defer func() { <-slots }()
			if err := change(ctx, agentID, do); !gone(err) {
				errs[i] = err
			}
		})
	}
	all.Wait()
	return errors.Join(errs...)
}

// Tick stores the runs of schedules whose time has come.
func (s *Service) Tick(ctx context.Context) error {
	return s.each(ctx, s.change, (*box).tick, `SELECT n.agent_id FROM gw_inbox_entries n JOIN gw_agent_state a USING (agent_id)
WHERE n.status = 'open' AND n.next_run_at <= $1 AND NOT a.deleted GROUP BY n.agent_id ORDER BY min(n.next_run_at) LIMIT $2`, s.now(), dueAgents)
}

func (b *box) tick() error {
	b.wakes()
	for _, e := range b.list() {
		if e.Status != open || e.NextRunAt == nil || e.NextRunAt.After(b.now) {
			continue
		}
		scheduled, next, err := e.due(b.now)
		if err != nil {
			return err
		}
		b.drop(slices.DeleteFunc(b.waiting(e.Name), func(ev *event) bool { return ev.Status == failedEvent }), "superseded")
		e.NextRunAt = next
		b.receive(e, &event{Kind: tickEvent, ReceivedAt: b.now, ScheduledAt: &scheduled}, 0)
	}
	return nil
}

// receive stores an event as the next one of its entry. One that has a reason to be dropped never runs.
func (b *box) receive(e *entry, ev *event, bytes int64) {
	e.LastNumber++
	ev.AgentID, ev.Name, ev.Number, ev.Status = b.agentID, e.Name, e.LastNumber, queuedEvent
	data := &corev1.EventData{Data: &corev1.EventData_AgentInboxReceived{AgentInboxReceived: &corev1.AgentInboxReceivedData{
		Name: e.Name, Number: ev.Number, Kind: ev.Kind, Bytes: bytes}}}
	if ev.Reason != "" {
		ev.Status, ev.EndedAt = droppedEvent, &ev.ReceivedAt
		data = &corev1.EventData{Data: &corev1.EventData_AgentInboxRejected{AgentInboxRejected: &corev1.AgentInboxRejectedData{
			Name: e.Name, Number: ev.Number, Reason: ev.Reason, Bytes: bytes}}}
	}
	id := b.say(&corev1.Event{Data: data})
	ev.ReceivedEvent = &id
	b.events.Add(ev)
}

// Tell tells agents of entries that fail.
func (s *Service) Tell(ctx context.Context) error {
	return s.each(ctx, s.send, (*box).tellDue, `SELECT n.agent_id FROM gw_inbox_entries n JOIN gw_agent_directory d USING (agent_id) JOIN gw_agent_state a USING (agent_id)
WHERE n.tell_at <= $1 AND n.status <> 'removed' AND d.self_edit AND NOT a.deleted GROUP BY n.agent_id ORDER BY min(n.tell_at) LIMIT $2`, s.now(), dueAgents)
}

func (b *box) tellDue() error {
	if !b.directory().SelfEdit {
		return nil
	}
	for _, e := range b.list() {
		if e.TellAt == nil || e.TellAt.After(b.now) {
			continue
		}
		latest := &event{}
		if failed := b.find(`name = $2 AND status = 'failed' AND NOT question ORDER BY ended_at DESC, number DESC LIMIT 1`, e.Name); len(failed) > 0 {
			latest = failed[0]
		}
		text := e.failure(latest)
		if text == "" {
			e.TellAt, e.ToldCommit, e.ToldSince = nil, "", nil
			continue
		}
		if e.ToldSince == nil || e.ToldCommit != e.CommitID || b.now.Sub(*e.ToldSince) < tellFor {
			session := "inbox-" + e.Name
			b.cause = latest.EndedEvent
			_, _, err := b.queue("", Target{ExternalID: &session}, systemMessage("inbox_failed", text))
			var no *apierror.Error
			if errors.As(err, &no) {
				b.log.WarnContext(b.ctx, "inbox: no session can be created for a notice", "agent_id", b.agentID, "entry", e.Name, "error", err)
			} else if err != nil {
				return err
			}
		}
		e.told(b.now)
	}
	return nil
}

// failure is what an agent reads of an entry that does not load, or whose latest event failed.
func (e *entry) failure(latest *event) string {
	const home = "~/.paddock/"
	switch {
	case e.LoadError != "":
		return strings.Join([]string{
			fmt.Sprintf("The inbox entry %s does not load in this sandbox, so its events fail.", e.Name),
			"  " + e.LoadError,
			"  code    " + home + e.File,
			"Paddock tries again by itself. If the cause is in your files, fix it and commit. Once the entry loads, its failed events run again.",
		}, "\n")
	case latest.Result == nil:
		return ""
	}
	problem, code := latest.Result.Error, e.File
	if problem.GetFile() != "" {
		code = problem.GetFile()
	}
	if problem.GetLine() > 0 {
		code = fmt.Sprintf("%s:%d", code, problem.GetLine())
	}
	return strings.Join([]string{
		fmt.Sprintf("The inbox entry %s failed on event %06d. No message was sent.", e.Name, latest.Number),
		"  " + problem.GetMessage(),
		"  code    " + home + code,
		fmt.Sprintf("  record  %sstatus/inbox/%s/%06d.json", home, e.Name, latest.Number),
		"Fix it and commit. The event then runs again by itself.",
	}, "\n")
}

// Sweep drops what nobody waits for any more.
func (s *Service) Sweep(ctx context.Context) error {
	_, err := s.opts.Pool.Exec(ctx, `UPDATE gw_inbox_events e SET response = NULL FROM (
  SELECT agent_id, name, number FROM gw_inbox_events WHERE response IS NOT NULL AND ended_at <= $1 LIMIT 1000 FOR UPDATE SKIP LOCKED) o
WHERE e.agent_id = o.agent_id AND e.name = o.name AND e.number = o.number`, s.now().Add(-responseKept))
	return errors.Join(err,
		s.dropAll(ctx, "expired", `status = 'queued' AND question AND received_at <= $2`, s.now().Add(-questionLife)),
		s.dropAll(ctx, "removed", `(status = 'queued' OR (status = 'failed' AND NOT question))
  AND (agent_id, name) IN (SELECT agent_id, name FROM gw_inbox_entries WHERE status = 'removed')`))
}

// Trim drops failed events that are too old or too many, and deletes what is over and was kept to look at.
func (s *Service) Trim(ctx context.Context) error {
	err := errors.Join(
		s.dropAll(ctx, "expired", `status = 'failed' AND NOT question AND ended_at <= $2`, s.now().Add(-failedKept)),
		s.dropAll(ctx, "overflow", `(agent_id, name, number) IN (SELECT agent_id, name, number FROM (
  SELECT agent_id, name, number, row_number() OVER newer AS events, sum(size) OVER newer AS bytes FROM gw_inbox_events
  WHERE status = 'failed' AND NOT question WINDOW newer AS (PARTITION BY agent_id, name ORDER BY number DESC)) f
WHERE f.events > $2 OR f.bytes > $3)`, maxFailed, maxFailedBytes))
	// An event that was given up after a run is kept for a while, because the sandbox may not know it yet.
	_, finished := s.opts.Pool.Exec(ctx, `DELETE FROM gw_inbox_events e USING gw_inbox_entries n
WHERE n.agent_id = e.agent_id AND n.name = e.name AND n.last_number > $1 AND e.number <= n.last_number - $1
  AND (e.status = 'done' OR (e.status = 'failed' AND e.question) OR (e.status = 'dropped' AND (e.run = 0 OR e.ended_at <= $2)))`, finishedKept, s.now().Add(-failedKept))
	_, removed := s.opts.Pool.Exec(ctx, `WITH gone AS (DELETE FROM gw_inbox_entries WHERE status = 'removed' AND removed_at <= $1 RETURNING agent_id, name)
DELETE FROM gw_inbox_events e USING gone g WHERE e.agent_id = g.agent_id AND e.name = g.name`, s.now().Add(-addressKept))
	return errors.Join(err, finished, removed)
}

// dropAll drops the events of all agents that where selects, whose arguments start at $2.
func (s *Service) dropAll(ctx context.Context, reason, where string, args ...any) error {
	return s.each(ctx, s.change, func(b *box) error {
		b.drop(b.find(where, args...), reason)
		return nil
	}, `SELECT DISTINCT agent_id FROM gw_inbox_events WHERE agent_id > $1 AND `+where, append([]any{""}, args...)...)
}

// Purge deletes what the inbox keeps of a deleted agent.
func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	for _, table := range []string{"gw_inbox_events", "gw_inbox_ids", "gw_inbox_entries"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE agent_id = $1`, agentID); err != nil {
			return fmt.Errorf("inbox: purge %s: %w", table, err)
		}
	}
	return nil
}
