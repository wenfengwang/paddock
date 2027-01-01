// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/changes"
)

// LiveFrame is an event that is not stored, as the text of a message so far. Of each key only the latest frame counts.
type LiveFrame struct {
	Key   string
	Event *corev1.Event
}

// Publish shows a frame to the log's readers, if epoch is still the log's.
func (l Log) Publish(ctx context.Context, epoch int64, f LiveFrame) error {
	if f.Key == "" {
		return &InvalidEventError{Index: -1, Reason: "live frame has no key"}
	}
	e := f.Event
	raw, err := l.encode(e)
	if err != nil {
		return &InvalidEventError{Index: -1, Reason: err.Error()}
	}
	err = changes.BeginFunc(ctx, l.s.writes, func(tx *changes.Tx) error {
		tx.Tell(logTopic(l.agentID))
		if err := createLog(ctx, tx, l.agentID); err != nil {
			return err
		}
		var now int64
		var deleted bool
		if err := tx.QueryRow(ctx, `SELECT epoch, deleted_at IS NOT NULL FROM gw_agents WHERE agent_id = $1 FOR SHARE`, l.agentID).Scan(&now, &deleted); err != nil {
			return err
		}
		switch {
		case deleted:
			return ErrDeleted
		case now != epoch:
			return ErrFenced
		}
		_, err := tx.Exec(ctx, `INSERT INTO gw_live (agent_id, key, pos, published_at, type, session_id, thread_id, turn_id, event)
VALUES ($1, $2, nextval('gw_live_pos'), clock_timestamp(), $3, $4, $5, $6, $7)
ON CONFLICT (agent_id, key) DO UPDATE SET pos = excluded.pos, published_at = excluded.published_at, type = excluded.type,
  session_id = excluded.session_id, thread_id = excluded.thread_id, turn_id = excluded.turn_id, event = excluded.event`,
			l.agentID, f.Key, e.Type, e.SessionId, e.ThreadId, e.TurnId, raw)
		return err
	})
	switch {
	case errors.Is(err, ErrDeleted), errors.Is(err, ErrFenced):
		return err
	case err != nil:
		return fmt.Errorf("eventstore: publish live frame: %w", err)
	}
	return nil
}

const liveColumns = `pos, event, key`

func scanLive(r pgx.CollectableRow, more ...any) (f LiveFrame, err error) {
	f.Event, err = scan(r, append([]any{&f.Key}, more...)...)
	return f, err
}

// Latest reads the live frames of a session.
func (l Log) Latest(ctx context.Context, q Querier, sessionID string) ([]LiveFrame, error) {
	rows, err := q.Query(ctx, `SELECT `+liveColumns+` FROM gw_live
WHERE agent_id = $1 AND session_id = $2 AND published_at > clock_timestamp() - $3::interval ORDER BY pos`, l.agentID, sessionID, l.s.opts.LiveTTL)
	if err == nil {
		var out []LiveFrame
		if out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LiveFrame, error) { return scanLive(r) }); err == nil {
			return out, nil
		}
	}
	return nil, fmt.Errorf("eventstore: read live frames: %w", err)
}

func (s *Store) SweepLive(ctx context.Context) error {
	if _, err := s.writes.Exec(ctx, `DELETE FROM gw_live WHERE published_at < clock_timestamp() - $1::interval`, s.opts.LiveTTL); err != nil {
		return fmt.Errorf("eventstore: sweep live frames: %w", err)
	}
	return nil
}

// LiveEnd names the frames that an event ends. What it leaves out does not matter: an empty one ends them all.
type LiveEnd struct {
	Key       string
	SessionID string
	ThreadID  string
	TurnID    string
}

func (t *Tx) EndLive(ctx context.Context, ends []LiveEnd) error {
	if len(ends) == 0 {
		return nil
	}
	cols := make([][]string, 4)
	for _, e := range ends {
		cols[0] = append(cols[0], e.Key)
		cols[1] = append(cols[1], e.SessionID)
		cols[2] = append(cols[2], e.ThreadID)
		cols[3] = append(cols[3], e.TurnID)
	}
	if _, err := t.Exec(ctx, `DELETE FROM gw_live l USING unnest($2::text[], $3::text[], $4::text[], $5::text[]) AS e(key, session_id, thread_id, turn_id)
WHERE l.agent_id = $1 AND (e.key = '' OR l.key = e.key) AND (e.session_id = '' OR l.session_id = e.session_id)
  AND (e.thread_id = '' OR l.thread_id = e.thread_id) AND (e.turn_id = '' OR l.turn_id = e.turn_id)`,
		t.AgentID, cols[0], cols[1], cols[2], cols[3]); err != nil {
		return fmt.Errorf("eventstore: end live frames: %w", err)
	}
	return nil
}
