// SPDX-License-Identifier: AGPL-3.0-only

package inbox

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/rows"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	queuedEvent  = "queued"
	runningEvent = "running"
	doneEvent    = "done"
	failedEvent  = "failed"
	droppedEvent = "dropped"

	requestEvent = "request"
	tickEvent    = "tick"
)

// event is a row of gw_inbox_events, but for the request, its body and the response, which can be large.
type event struct {
	AgentID       string
	Name          string
	Number        int64
	Kind          string
	Question      bool
	Status        string
	Reason        string
	ReceivedEvent *string
	ReceivedAt    time.Time
	ScheduledAt   *time.Time
	Size          int64
	Run           int64
	CommitID      *string
	EndedAt       *time.Time
	EndedEvent    *string
	// Result is how the latest run ended.
	Result *result
	// RerunRequest is the last request to run the event again, RerunRun the run that it got.
	RerunRequest *string
	RerunRun     *int64
	// AwaitedUntil is how long somebody waits for the run and prints how it ends.
	AwaitedUntil *time.Time
}

type result struct {
	DurationMs int64
	HTTPStatus *int32
	Error      *corev1.InboxError
	SessionIDs []string
	Answer     *linkv1.FinishInboxRunResponse
}

const over = `excluded.status IN ('done', 'dropped') OR (excluded.status = 'failed' AND excluded.question)`

var eventRows = rows.Table[event]{Name: "gw_inbox_events", Key: 3, Touch: `changed = DEFAULT, response = NULL,
  request = CASE WHEN ` + over + ` THEN NULL ELSE gw_inbox_events.request END, body = CASE WHEN ` + over + ` THEN NULL ELSE gw_inbox_events.body END`}

// ref names the latest run of an event, or the next one when the event waits for it.
func (e *event) ref() *linkv1.InboxRunRef {
	r := &linkv1.InboxRunRef{Name: e.Name, Number: e.Number, Run: e.Run}
	if e.Status == queuedEvent {
		r.Run++
	}
	return r
}

func (e *event) again(awaited *time.Time) { e.Status, e.AwaitedUntil = queuedEvent, awaited }

// box is an agent's inbox while it is changed, under the lock of the agent's log. What is changed in it and what it says in
// the log are committed together, or not at all. A read that fails ends the change: err keeps it, and nothing is written.
type box struct {
	*Service
	ctx context.Context
	q   projection.Querier
	// tx is the transaction of a change, and nil when the box is open only to be read.
	tx      *eventstore.Tx
	agentID string
	now     time.Time
	entries *rows.Set[entry]
	events  *rows.Set[event]
	said    []*corev1.Event
	// actor says it, and cause is the event that made it do so.
	actor *corev1.Actor
	cause *string
	// sessions are those that the change creates, by their external ids.
	sessions map[string]string
	// after runs once the rows are written.
	after []func(tx *eventstore.Tx) error
	err   error
}

var system = &corev1.Actor{Kind: "system"}

func (s *Service) open(ctx context.Context, q projection.Querier, agentID string) *box {
	return &box{Service: s, ctx: ctx, q: q, agentID: agentID, now: s.now(), actor: system,
		entries: rows.NewSet(entryRows), events: rows.NewSet(eventRows), sessions: map[string]string{}}
}

func (b *box) fail(err error) {
	if b.err == nil && err != nil {
		b.err = fmt.Errorf("inbox of %s: %w", b.agentID, err)
	}
}

func (b *box) directory() *projection.Directory {
	dir, err := projection.ReadDirectory(b.ctx, b.q, b.agentID)
	if err != nil {
		if !errors.Is(err, projection.ErrNotFound) {
			b.fail(err)
		}
		return &projection.Directory{}
	}
	return dir
}

// all returns the entries with these names, or every one, with those that were taken out.
func (b *box) all(names ...string) map[string]*entry {
	list, err := b.entries.Read(b.ctx, b.q, `agent_id = $1 AND ($2::text[] IS NULL OR name = ANY($2))`, b.agentID, names)
	b.fail(err)
	out := map[string]*entry{}
	for _, e := range list {
		out[e.Name] = e
	}
	return out
}

// list returns the entries that the live version lists, by name.
func (b *box) list() []*entry {
	list, err := b.entries.Read(b.ctx, b.q, `agent_id = $1 AND status <> 'removed' ORDER BY name`, b.agentID)
	b.fail(err)
	return list
}

// find returns the events of the agent that rest selects, whose arguments start at $2.
func (b *box) find(rest string, args ...any) []*event {
	list, err := b.events.Read(b.ctx, b.q, `agent_id = $1 AND `+rest, append([]any{b.agentID}, args...)...)
	b.fail(err)
	return list
}

func (b *box) event(name string, number int64) *event {
	if list := b.find(`name = $2 AND number = $3`, name, number); len(list) > 0 {
		return list[0]
	}
	return nil
}

// waiting returns the events that an entry has still to handle, queued or failed, the oldest first.
func (b *box) waiting(name string) []*event {
	list := b.find(`name = $2 AND (status = 'queued' OR (status = 'failed' AND NOT question)) ORDER BY number`, name)
	return slices.DeleteFunc(list, func(e *event) bool { return e.Status != queuedEvent && e.Status != failedEvent })
}

// say adds an event to those that the change appends to the log, and returns its id.
func (b *box) say(e *corev1.Event) string {
	e.Id, e.Actor, e.OccurredAt = cmp.Or(e.Id, ids.New("evt")), b.actor, corejson.FormatTime(b.now)
	if e.Cause == nil {
		e.Cause = b.cause
	}
	b.said = append(b.said, e)
	return e.Id
}

func (b *box) drop(events []*event, reason string) {
	counts := map[string]int64{}
	for _, e := range events {
		e.Status, e.Reason, e.EndedAt = droppedEvent, reason, &b.now
		counts[e.Name]++
	}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		b.say(&corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentInboxDropped{
			AgentInboxDropped: &corev1.AgentInboxDroppedData{Name: name, Count: counts[name], Reason: reason}}}})
	}
}

func (b *box) close(name, reason string) {
	b.say(&corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentInboxClosed{
		AgentInboxClosed: &corev1.AgentInboxClosedData{Name: name, Reason: reason}}}})
}

// retry queues what failed, and returns it. Of a schedule only the latest event counts, whether it failed or waits.
func (b *box) retry(e *entry, awaited *time.Time) []*event {
	waiting := b.waiting(e.Name)
	if last := len(waiting) - 1; e.Kind == schedule && last > 0 {
		b.drop(waiting[:last], "superseded")
		waiting = waiting[last:]
	}
	again := slices.DeleteFunc(waiting, func(ev *event) bool { return ev.Status != failedEvent })
	for _, ev := range again {
		ev.again(awaited)
	}
	return again
}

// exec runs a statement once the rows are written, for what is no field of a row.
func (b *box) exec(sql string, args ...any) {
	b.after = append(b.after, func(tx *eventstore.Tx) error {
		_, err := tx.Exec(b.ctx, sql, args...)
		return err
	})
}

// save writes the rows that changed, all in one round trip.
func (b *box) save(tx pgx.Tx) error {
	batch := &pgx.Batch{}
	b.entries.Write(batch, b.entries.Changed()...)
	b.events.Write(batch, b.events.Changed()...)
	b.fail(tx.SendBatch(b.ctx, batch).Close())
	return b.err
}

func (s *Service) change(ctx context.Context, agentID string, do func(b *box) error) error {
	return s.changeAt(ctx, agentID, nil, do)
}

// changeAt has do change the inbox of an agent. A change that a link makes holds only while its epoch is the current one.
func (s *Service) changeAt(ctx context.Context, agentID string, epoch *int64, do func(b *box) error) error {
	err := s.opts.Store.Log(agentID).Change(ctx, func(tx *eventstore.Tx) error {
		if epoch != nil && *epoch != tx.Epoch {
			return eventstore.ErrFenced
		}
		if err := control.Writable(ctx, tx, agentID); err != nil {
			return err
		}
		b := s.open(ctx, tx, agentID)
		b.tx = tx
		if err := do(b); err != nil || b.err != nil {
			return cmp.Or(b.err, err)
		}
		if epoch == nil && len(b.said) == 0 && len(b.after)+len(b.entries.Changed())+len(b.events.Changed()) > 0 {
			tx.Tell(eventstore.AgentTopic(agentID))
		}
		if err := tx.Append(ctx, b.said...); err != nil {
			return err
		}
		if err := b.save(tx); err != nil {
			return err
		}
		for _, do := range b.after {
			if err := do(tx); err != nil {
				return fmt.Errorf("inbox of %s: %w", agentID, err)
			}
		}
		return nil
	})
	if errors.Is(err, eventstore.ErrDeleted) {
		return fmt.Errorf("%w: agent %s: %w", control.ErrNotFound, agentID, err)
	}
	return err
}

// send is a change that may give messages to sessions. The first one wakes the agent's sandbox.
func (s *Service) send(ctx context.Context, agentID string, do func(b *box) error) error {
	var said []*corev1.Event
	err := s.change(ctx, agentID, func(b *box) error {
		err := do(b)
		said = b.said
		return err
	})
	if i := slices.IndexFunc(said, func(e *corev1.Event) bool { return e.Type == "message.queued" }); err == nil && i >= 0 {
		s.opts.Lifecycle.Wake(ctx, agentID, "message", said[i].Id)
	}
	return err
}

func gone(err error) bool {
	return errors.Is(err, control.ErrNotFound) || errors.Is(err, projection.ErrRefused)
}
