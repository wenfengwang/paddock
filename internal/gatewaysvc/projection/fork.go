// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

const forkEndedKept = 24 * time.Hour

func LockForks(ctx context.Context, tx pgx.Tx, agentIDs ...string) error {
	agentIDs = slices.Sorted(slices.Values(agentIDs))
	for _, id := range slices.Compact(agentIDs) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('gw_fork:' || $1, 0))`, id); err != nil {
			return fmt.Errorf("projection: lock the fork of %s: %w", id, err)
		}
	}
	return nil
}

func EndForkOp(ctx context.Context, q Execer, agentID, op string, now time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO gw_fork_ended (agent_id, op_id, ended_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, agentID, op, now); err != nil {
		return fmt.Errorf("projection: record the fork's end: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM gw_fork_ended WHERE ended_at < $1`, now.Add(-forkEndedKept)); err != nil {
		return fmt.Errorf("projection: prune ended forks: %w", err)
	}
	return nil
}

func ForkOpEnded(ctx context.Context, q Querier, op string, agentIDs ...string) (bool, error) {
	var ended bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM gw_fork_ended WHERE op_id = $1 AND agent_id = ANY($2))`, op, agentIDs).Scan(&ended); err != nil {
		return false, fmt.Errorf("projection: read the fork's end: %w", err)
	}
	return ended, nil
}

// CopyAgentRows copies what is kept of an agent beside its log. It is copied when a fork begins, and once more with the log.
func CopyAgentRows(ctx context.Context, tx pgx.Tx, from, to string) error {
	if err := purge(ctx, tx, to, "gw_agent_state", "gw_agent_directory"); err != nil {
		return err
	}
	a, err := ReadAgent(ctx, tx, from)
	if err == nil && a != nil {
		_, err = tx.Exec(ctx, `INSERT INTO gw_agent_state (agent_id, deleted, metadata, slept_seq, activity_at, inbox_at, woke_for_inbox_at, lost_event, reboot_event, reboot_reason)
SELECT $2, deleted, metadata, slept_seq, activity_at, inbox_at, woke_for_inbox_at, $3, $4, reboot_reason FROM gw_agent_state WHERE agent_id = $1`,
			from, to, ids.In(to, a.LostEvent), ids.In(to, a.RebootEvent))
	}
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO gw_agent_directory (agent_id, live_commit, good_commit, self_edit, template_name)
SELECT $2, live_commit, good_commit, self_edit, template_name FROM gw_agent_directory WHERE agent_id = $1`, from, to)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO gw_agent_lifecycle (agent_id, own_idle_sleep) SELECT $2, own_idle_sleep FROM gw_agent_lifecycle WHERE agent_id = $1
ON CONFLICT (agent_id) DO UPDATE SET own_idle_sleep = excluded.own_idle_sleep`, from, to)
	}
	if err != nil {
		return fmt.Errorf("projection: copy the agent's rows: %w", err)
	}
	return nil
}

// CopySessions copies the rows of an agent's sessions for the copy of its log. They say what a fold of the copied events would.
func CopySessions(ctx context.Context, tx pgx.Tx, from, to string) error {
	var old, copies []string
	var states [][]byte
	rows, err := tx.Query(ctx, `SELECT session_id, state FROM gw_sessions WHERE agent_id = $1`, from)
	if err == nil {
		var id string
		var state []byte
		_, err = pgx.ForEachRow(rows, []any{&id, &state}, func() error {
			r := view.Row{Kind: view.ChangeSession, ID: id, Data: state}
			r.Rename(to)
			old, copies, states, state = append(old, id), append(copies, r.ID), append(states, r.Data), nil
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("projection: read the sessions to copy: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO gw_sessions (session_id, agent_id, project_id, key, harness, cwd, system_prompt, metadata, settings, last_applied, deleted,
  created_seq, created_at, last_seq, last_activity_at, fold, state)
SELECT c.copy, $2, (SELECT project_id FROM gw_agent_projects WHERE agent_id = $2), key, harness, cwd, system_prompt, metadata, settings, last_applied, deleted,
  created_seq, created_at, last_seq, last_activity_at, fold, c.state
FROM gw_sessions s JOIN unnest($3::text[], $4::text[], $5::bytea[]) c(old, copy, state) ON c.old = s.session_id WHERE s.agent_id = $1`, from, to, old, copies, states); err != nil {
		return fmt.Errorf("projection: copy the sessions: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO gw_message_ids (agent_id, message_id, event_id, session_id, seq, session_created)
SELECT $2, m.message_id, e.id, e.session_id, m.seq, m.session_created FROM gw_message_ids m
CROSS JOIN LATERAL (SELECT * FROM gw_events WHERE agent_id = $2 AND seq = m.seq OFFSET 0) e WHERE m.agent_id = $1`, from, to); err != nil {
		return fmt.Errorf("projection: copy the message ids: %w", err)
	}
	const objects = ` FROM gw_view_objects o JOIN unnest($2::text[], $3::text[]) c(old, copy) ON c.old = o.session_id WHERE o.agent_id = $1 AND position('evt_'::bytea IN coalesce(o.data, ''))`
	if _, err := tx.Exec(ctx, `INSERT INTO gw_view_objects (session_id, agent_id, `+objectColumns+`) SELECT c.copy, $4, `+objectColumns+objects+` = 0`, from, old, copies, to); err != nil {
		return fmt.Errorf("projection: copy the views: %w", err)
	}
	var named [][]any
	if rows, err = tx.Query(ctx, `SELECT c.copy, `+objectColumns+objects+` > 0`, from, old, copies); err == nil {
		named, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]any, error) {
			var session string
			var r view.Row
			err := row.Scan(&session, &r.Kind, &r.ID, &r.Parent, &r.Start, &r.Seq, &r.Open, &r.Data)
			r.Rename(to)
			return []any{session, to, r.Kind, r.ID, r.Parent, r.Start, r.Seq, r.Open, r.Data}, err
		})
	}
	if err == nil {
		_, err = tx.CopyFrom(ctx, pgx.Identifier{"gw_view_objects"}, append([]string{"session_id", "agent_id"}, strings.Split(objectColumns, ", ")...), pgx.CopyFromRows(named))
	}
	if err != nil {
		return fmt.Errorf("projection: copy the views that name events: %w", err)
	}
	return nil
}

// CopiedSessions are the sessions that an agent has as copies of another one's, by the id of the original.
func CopiedSessions(ctx context.Context, q Querier, from, to string) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT s.session_id, c.session_id FROM gw_sessions s JOIN gw_sessions c ON c.agent_id = $2 AND c.created_seq = s.created_seq WHERE s.agent_id = $1`, from, to)
	out := map[string]string{}
	if err == nil {
		var old, id string
		_, err = pgx.ForEachRow(rows, []any{&old, &id}, func() error {
			if id == ids.In(to, old) {
				out[old] = id
			}
			return nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read the copied sessions: %w", err)
	}
	return out, nil
}

type ForkCut struct {
	Queued []ForkQueued
	Open   []OpenMainTurn
}

type ForkQueued struct{ SessionID, MessageID string }

func ReadForkCut(ctx context.Context, q Querier, agentID string) (ForkCut, error) {
	sessions, err := openSessions(ctx, q, agentID)
	cut := ForkCut{Open: openMainTurns(sessions)}
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		for _, in := range sessions[id].Queue() {
			cut.Queued = append(cut.Queued, ForkQueued{SessionID: id, MessageID: in.GetId()})
		}
	}
	return cut, err
}
