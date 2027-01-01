// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

// Tx is a transaction that holds an agent's log: until it ends nobody else appends to it, so what is read in it still holds
// when the events are written.
type Tx struct {
	*changes.Tx
	AgentID string
	Epoch   int64
	// Head is the offset of the log's last event.
	Head int64
	// Events are those that the transaction has appended.
	Events []*corev1.Event

	log Log
	at  time.Time
}

// Change runs do in a transaction that holds the log, and commits it when do returns no error. In a transaction that the store
// was given, the log is held until that one ends.
func (l Log) Change(ctx context.Context, do func(tx *Tx) error) error {
	change := func(tx *changes.Tx) error {
		held, err := l.Hold(ctx, tx)
		if err != nil {
			return err
		}
		return do(held)
	}
	if l.s.tx != nil {
		return change(l.s.tx)
	}
	return changes.BeginFunc(ctx, l.s.writes, change)
}

// Hold locks the log in a transaction of the caller's. After a savepoint was rolled back the log has to be held anew. A log
// that waits for a fork's copy cannot be held.
func (l Log) Hold(ctx context.Context, tx *changes.Tx) (*Tx, error) {
	t := &Tx{Tx: tx, AgentID: l.agentID, log: l}
	var pending, deleted bool
	lock := func() error {
		return tx.QueryRow(ctx, `SELECT last_seq, epoch, pending, deleted_at IS NOT NULL, greatest(date_trunc('milliseconds', clock_timestamp()), last_recorded_at)
FROM (SELECT * FROM gw_agents WHERE agent_id = $1 FOR UPDATE) head`, l.agentID).Scan(&t.Head, &t.Epoch, &pending, &deleted, &t.at)
	}
	err := lock()
	if errors.Is(err, pgx.ErrNoRows) {
		if err = createLog(ctx, tx, l.agentID); err == nil {
			err = lock()
		}
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("eventstore: lock log head: %w", err)
	case deleted:
		return nil, ErrDeleted
	case pending:
		return nil, ErrPending
	}
	return t, nil
}

func createLog(ctx context.Context, tx pgx.Tx, agentID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO gw_agents (agent_id, last_recorded_at) VALUES ($1, '-infinity') ON CONFLICT DO NOTHING`, agentID)
	return err
}

// Append appends the events and writes what follows from them. It sets their offsets, the time they are recorded at and the
// type of their data and, when they are left out, id, time and actor: a new id, now and the system.
func (t *Tx) Append(ctx context.Context, events ...*corev1.Event) error {
	if len(events) == 0 {
		return nil
	}
	var new rows
	head := t.Head
	for i, e := range events {
		head++
		e.Seq, e.RecordedAt = head, corejson.FormatTime(t.at)
		e.Id = cmp.Or(e.Id, ids.New("evt"))
		raw, err := t.log.encode(e)
		if err == nil && (!strings.HasPrefix(e.Id, "evt_") || len(e.Id) == len("evt_")) {
			err = errors.New("id must be evt_ followed by a ULID")
		}
		if err != nil {
			return &InvalidEventError{Index: i, ID: e.Id, Reason: err.Error()}
		}
		new.add(e, raw)
	}
	b := &pgx.Batch{}
	new.insert(b, t.AgentID)
	b.Queue(`UPDATE gw_agents SET last_seq = $2, last_recorded_at = $3 WHERE agent_id = $1`, t.AgentID, head, t.at)
	var known *pgconn.PgError
	switch err := t.SendBatch(ctx, b).Close(); {
	case errors.As(err, &known) && known.Code == "23505":
		return ErrKeyReused
	case err != nil:
		return fmt.Errorf("eventstore: append: %w", err)
	}
	t.Tell(logTopic(t.AgentID))
	t.Head, t.Events = head, append(t.Events, events...)
	for _, hook := range t.log.s.opts.Hooks {
		if err := hook(ctx, t, events); err != nil {
			return err
		}
	}
	return nil
}

// rows are events as gw_events has them, one list for each column. place is the turn that an event is shown in.
type rows struct {
	seqs               []int64
	ids, types, places []string
	sessions           []*string
	events             [][]byte
}

func (r *rows) add(e *corev1.Event, raw []byte) {
	r.seqs, r.ids, r.types = append(r.seqs, e.Seq), append(r.ids, e.Id), append(r.types, e.Type)
	r.sessions, r.places, r.events = append(r.sessions, e.SessionId), append(r.places, view.Place(e)), append(r.events, raw)
}

func (r *rows) insert(b *pgx.Batch, agentID string) {
	b.Queue(`INSERT INTO gw_events (agent_id, seq, id, type, session_id, place, event)
SELECT $1, * FROM unnest($2::bigint[], $3::text[], $4::text[], $5::text[], $6::text[], $7::bytea[])`, agentID, r.seqs, r.ids, r.types, r.sessions, r.places, r.events)
}

// encode fills in what was left out of an event, checks it and gives it as it is stored. What a text of Postgres cannot hold is
// replaced, in the event too.
func (l Log) encode(e *corev1.Event) ([]byte, error) {
	if e.AgentId = cmp.Or(e.AgentId, l.agentID); e.AgentId != l.agentID {
		return nil, fmt.Errorf("agentId %q is not the log's agent %q", e.AgentId, l.agentID)
	}
	if ids := e.Id + e.GetSessionId() + e.GetThreadId() + e.GetTurnId() + e.GetCause(); !utf8.ValidString(ids) || strings.IndexByte(ids, 0) >= 0 {
		return nil, errors.New("an id is not text without NUL")
	}
	if e.Actor == nil {
		e.Actor = &corev1.Actor{Kind: "system"}
	}
	e.Type = cmp.Or(e.Type, corejson.EventType(e.GetData()))
	e.OccurredAt = cmp.Or(e.OccurredAt, corejson.FormatTime(l.s.opts.Now()))
	e.RecordedAt = cmp.Or(e.RecordedAt, e.OccurredAt)
	text, err := corejson.Marshal(e)
	if err != nil {
		return nil, err
	}
	raw, err := proto.Marshal(e)
	if err != nil || bytes.Contains(text, []byte(`\u0000`)) {
		if err = corejson.Unmarshal(corejson.JSONB(text), e); err == nil {
			raw, err = proto.Marshal(e)
		}
	}
	return raw, err
}

// Repeated says whether the log has the events already, appended together, and sets their offsets then. It is asked before
// anything is decided, by who may send the same events again.
func (t *Tx) Repeated(ctx context.Context, events ...*corev1.Event) (bool, error) {
	want := make([]string, len(events))
	for i, e := range events {
		want[i], e.Seq = e.Id, 0
	}
	rows, err := t.Query(ctx, `SELECT agent_id, seq, id FROM gw_events WHERE id = ANY($1) ORDER BY seq`, want)
	if err != nil {
		return false, fmt.Errorf("eventstore: look up the events: %w", err)
	}
	type row struct {
		Agent string
		Seq   int64
		ID    string
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return false, fmt.Errorf("eventstore: look up the events: %w", err)
	}
	if len(found) == 0 {
		return false, nil
	}
	if len(found) != len(events) {
		return false, ErrKeyReused
	}
	for i, r := range found {
		if r != (row{t.AgentID, found[0].Seq + int64(i), want[i]}) {
			return false, ErrKeyReused
		}
		events[i].Seq = r.Seq
	}
	return true, nil
}

// Raise gives the log its next epoch: whoever holds an earlier one is fenced off, and is told.
func (t *Tx) Raise(ctx context.Context) error {
	if _, err := t.Exec(ctx, `UPDATE gw_agents SET epoch = epoch + 1 WHERE agent_id = $1`, t.AgentID); err != nil {
		return fmt.Errorf("eventstore: raise epoch: %w", err)
	}
	t.Epoch++
	t.Tell(logTopic(t.AgentID))
	return nil
}
