// SPDX-License-Identifier: AGPL-3.0-only

package eventstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/changes"
)

func MarkPending(ctx context.Context, tx pgx.Tx, agentID, source string) error {
	tag, err := tx.Exec(ctx, `INSERT INTO gw_agents (agent_id, last_recorded_at, pending, fork_source) VALUES ($1, '-infinity', true, $2) ON CONFLICT DO NOTHING`, agentID, source)
	if err != nil {
		return fmt.Errorf("eventstore: create the pending log: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("eventstore: log %s exists", agentID)
	}
	return nil
}

func LockPending(ctx context.Context, tx pgx.Tx, agentID string) (pending bool, err error) {
	err = tx.QueryRow(ctx, `SELECT pending FROM gw_agents WHERE agent_id = $1 FOR UPDATE`, agentID).Scan(&pending)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("eventstore: lock the pending log: %w", err)
	}
	return pending, nil
}

// DropPending drops a log that waits for its copy. Purge takes the copied pages away then.
func DropPending(ctx context.Context, tx pgx.Tx, agentID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM gw_agents WHERE agent_id = $1`, agentID); err != nil {
		return fmt.Errorf("eventstore: drop the pending log: %w", err)
	}
	return nil
}

type ForkOptions struct {
	Source string
	Stop   string
	Check  func(ctx context.Context, tx pgx.Tx) error
	// Rename gives an event the ids that it has in the copy.
	Rename func(e *corev1.Event)
	// Copied writes what follows from the copy, and appends the events that cut off what was open in the source.
	Copied func(ctx context.Context, tx *Tx) error
}

// Fork makes this log, which is pending (MarkPending from opts.Source), a copy of the source's: every event up to the source's
// head, at its offset and recorded when it was, under the ids of opts.Rename. It copies page by page, without a lock on the
// source, and nobody reads a page before the last one is in: that one is read in the same snapshot as all that opts.Copied
// copies, and opens the log. A copy that was cut goes on where it stopped, and one that is done is left as it is. Fork fails
// with ErrStopMissing when the source has no event opts.Stop, and with ErrNotPending when the log is no copy of the source.
func (l Log) Fork(ctx context.Context, opts ForkOptions) error {
	for whole := false; !whole; {
		err := changes.BeginTxFunc(ctx, l.s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx *changes.Tx) (err error) {
			if whole, err = l.forkPage(ctx, tx, opts); whole {
				tx.Tell(logTopic(l.agentID))
			}
			return err
		})
		var other *pgconn.PgError
		switch {
		case errors.As(err, &other) && other.Code == "40001":
			whole = false
		case err != nil:
			return fmt.Errorf("eventstore: fork: %w", err)
		}
	}
	return nil
}

func (l Log) forkPage(ctx context.Context, tx *changes.Tx, opts ForkOptions) (whole bool, err error) {
	var pending, stop bool
	var head, copied int64
	// The update has two copies at once take turns: the one that comes second fails, and begins anew behind the other's page.
	err = tx.QueryRow(ctx, `UPDATE gw_agents t SET fork_source = $2 FROM gw_agents s
WHERE t.agent_id = $1 AND t.fork_source = $2 AND t.deleted_at IS NULL AND s.agent_id = $2 AND s.deleted_at IS NULL
RETURNING t.pending, s.last_seq, (SELECT coalesce(max(seq), 0) FROM gw_events WHERE agent_id = $1), coalesce((SELECT agent_id = $2 FROM gw_events WHERE id = $3), false)`,
		l.agentID, opts.Source, opts.Stop).Scan(&pending, &head, &copied, &stop)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotPending
	}
	if err == nil {
		err = opts.Check(ctx, tx)
	}
	switch {
	case err != nil || !pending:
		return true, err
	case !stop:
		return false, fmt.Errorf("%w: %s", ErrStopMissing, opts.Stop)
	}
	last := copied + int64(l.s.opts.PageSize)
	page, err := tx.Query(ctx, `SELECT `+Columns+` FROM gw_events e WHERE e.agent_id = $1 AND e.seq > $2 AND e.seq <= $3`, opts.Source, copied, last)
	if err != nil {
		return false, err
	}
	var copies rows
	if _, err = pgx.CollectRows(page, func(r pgx.CollectableRow) (struct{}, error) {
		var raw []byte
		e, err := Scan(r)
		if err == nil {
			e.AgentId = l.agentID
			opts.Rename(e)
			raw, err = proto.Marshal(e)
			copies.add(e, raw)
		}
		return struct{}{}, err
	}); err == nil {
		b := &pgx.Batch{}
		copies.insert(b, l.agentID)
		err = tx.SendBatch(ctx, b).Close()
	}
	if err != nil || last < head {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE gw_agents t SET last_seq = s.last_seq, last_recorded_at = s.last_recorded_at, pending = false
FROM gw_agents s WHERE t.agent_id = $1 AND s.agent_id = $2`, l.agentID, opts.Source); err != nil {
		return false, err
	}
	held, err := l.Hold(ctx, tx)
	if err != nil {
		return false, err
	}
	return true, opts.Copied(ctx, held)
}

// GiveUpCopy makes a log that waits for a fork's copy one of its own, without what was copied.
func (l Log) GiveUpCopy(ctx context.Context) error {
	tag, err := l.s.pool.Exec(ctx, `UPDATE gw_agents SET fork_source = NULL WHERE agent_id = $1 AND pending`, l.agentID)
	if err == nil && tag.RowsAffected() > 0 {
		if err = l.Purge(ctx); err == nil {
			_, err = l.s.pool.Exec(ctx, `UPDATE gw_agents SET pending = false WHERE agent_id = $1 AND pending`, l.agentID)
		}
	}
	if err != nil {
		return fmt.Errorf("eventstore: give up the copy: %w", err)
	}
	return nil
}

// Delete deletes the log, in the transaction in which do deletes what follows from it. Its id is never used again. The events go
// after that, as Purge takes them away: a deletion that was cut goes on when it is asked for again.
func (l Log) Delete(ctx context.Context, do func(tx *Tx) error) error {
	err := changes.BeginFunc(ctx, l.s.pool, func(tx *changes.Tx) error {
		tx.Tell(logTopic(l.agentID))
		held, err := l.Hold(ctx, tx)
		if err == nil {
			err = do(held)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE gw_agents SET deleted_at = clock_timestamp() WHERE agent_id = $1`, l.agentID)
		}
		if err == nil {
			_, err = tx.Exec(ctx, `DELETE FROM gw_live WHERE agent_id = $1`, l.agentID)
		}
		return err
	})
	if err != nil && !errors.Is(err, ErrDeleted) {
		return fmt.Errorf("eventstore: delete the log: %w", err)
	}
	return l.Purge(ctx)
}

// kept is the offset up to which a log has its events. While its copy is made it has every page.
const kept = `coalesce((SELECT CASE WHEN fork_source IS NULL THEN last_seq ELSE 9223372036854775807 END FROM gw_agents WHERE agent_id = $1 AND deleted_at IS NULL), 0)`

// Purge takes away, page by page, the events that belong to no log: those of one that is deleted or was dropped, and the pages of
// a copy that was given up.
func (l Log) Purge(ctx context.Context) error {
	var after, last int64
	err := l.s.pool.QueryRow(ctx, `SELECT `+kept+`, coalesce(max(seq), 0) FROM gw_events WHERE agent_id = $1`, l.agentID).Scan(&after, &last)
	for page := int64(l.s.opts.PageSize); err == nil && after < last; after += page {
		_, err = l.s.pool.Exec(ctx, `DELETE FROM gw_events WHERE agent_id = $1 AND seq > greatest($2, `+kept+`) AND seq <= $3`, l.agentID, after, after+page)
	}
	if err != nil {
		return fmt.Errorf("eventstore: purge the log: %w", err)
	}
	return nil
}
