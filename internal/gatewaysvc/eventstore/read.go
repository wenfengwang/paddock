// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
)

type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// Columns are what Scan reads of a row of gw_events, which the query calls e.
const Columns = `e.seq, e.event`

// ErrUnreadable is the error of an event that no longer decodes.
var ErrUnreadable = errors.New("eventstore: the log cannot be read")

func Scan(r pgx.CollectableRow) (*corev1.Event, error) { return scan(r) }

// scan reads an event, and into more what the query selects after the event's columns.
func scan(r pgx.CollectableRow, more ...any) (*corev1.Event, error) {
	var seq int64
	var raw []byte
	if err := r.Scan(append([]any{&seq, &raw}, more...)...); err != nil {
		return nil, err
	}
	e := &corev1.Event{}
	err := proto.Unmarshal(raw, e)
	if err == nil && e.GetData().GetData() == nil {
		err = fmt.Errorf("nothing is known of the type %q", e.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: the event at %d: %w", ErrUnreadable, seq, err)
	}
	return e, nil
}

// ReadOptions selects at most Limit events after After. With Before it reads backward: the last ones below Before. Either way
// they come in the order of their offsets.
type ReadOptions struct {
	After  int64
	Before int64
	Limit  int
	Filter Filter
}

// Read reads a page of the log, and says whether more events match beyond it. Every read sees a gap-free prefix of the log.
func (l Log) Read(ctx context.Context, opts ReadOptions) ([]*corev1.Event, bool, error) {
	p, err := l.read(ctx, l.s.pool, opts)
	return p.events, p.more, err
}

// page is what a read finds, with the log's head and the clock of its transaction.
type page struct {
	events []*corev1.Event
	more   bool
	head   int64
	epoch  int64
	now    time.Time
}

func (l Log) read(ctx context.Context, q Querier, opts ReadOptions) (p page, err error) {
	if opts.Limit <= 0 {
		return p, errors.New("eventstore: read limit must be positive")
	}
	args := []any{l.agentID, opts.After, opts.Limit + 1}
	bound, order := "", ""
	if opts.Before > 0 {
		args = append(args, opts.Before)
		bound, order = ` AND e.seq < $4`, ` DESC`
	}
	var deleted, copied bool
	b := &pgx.Batch{}
	b.Queue(`SELECT coalesce(max(last_seq), 0), coalesce(max(epoch), 0), count(deleted_at) > 0, count(*) FILTER (WHERE NOT pending) > 0, now() FROM gw_agents WHERE agent_id = $1`, l.agentID).
		QueryRow(func(r pgx.Row) error { return r.Scan(&p.head, &p.epoch, &deleted, &copied, &p.now) })
	b.Queue(`SELECT `+Columns+` FROM gw_events e WHERE e.agent_id = $1 AND e.seq > $2`+bound+where(opts.Filter, &args, "e.seq")+` ORDER BY e.seq`+order+` LIMIT $3`, args...).
		Query(func(rows pgx.Rows) (err error) {
			p.events, err = pgx.CollectRows(rows, Scan)
			return err
		})
	if err := q.SendBatch(ctx, b).Close(); err != nil {
		return page{}, fmt.Errorf("eventstore: read: %w", err)
	}
	switch {
	case deleted:
		return page{}, ErrDeleted
	case !copied:
		// These are pages of a fork's copy that is not done, or that was given up.
		p.events = nil
	}
	if p.more = len(p.events) > opts.Limit; p.more {
		p.events = p.events[:opts.Limit]
	}
	if opts.Before > 0 {
		slices.Reverse(p.events)
	}
	return p, nil
}

// At reads the event at an offset. There is none when it is nil.
func At(ctx context.Context, q Querier, agentID string, seq int64) (*corev1.Event, error) {
	rows, err := q.Query(ctx, `SELECT `+Columns+` FROM gw_events e WHERE e.agent_id = $1 AND e.seq = $2`, agentID, seq)
	if err == nil {
		var e *corev1.Event
		e, err = pgx.CollectOneRow(rows, Scan)
		if err == nil || errors.Is(err, pgx.ErrNoRows) {
			return e, nil
		}
	}
	return nil, fmt.Errorf("eventstore: read the event at %d: %w", seq, err)
}

func where(f Filter, args *[]any, seq string) string {
	arg := func(v any) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}
	var scope []string
	if f.SessionID != nil {
		scope = append(scope, "session_id = "+arg(*f.SessionID))
	}
	if f.AgentLevelAfter != nil {
		scope = append(scope, "(session_id IS NULL AND "+seq+" > "+arg(*f.AgentLevelAfter)+")")
	}
	out := ""
	if len(scope) > 0 {
		out = " AND (" + strings.Join(scope, " OR ") + ")"
	}
	if len(f.Types) > 0 {
		out += " AND type = ANY(" + arg(f.Types) + ")"
	}
	return out
}
