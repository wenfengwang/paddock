// SPDX-License-Identifier: AGPL-3.0-only

// Package projectiontest compares what is stored of an agent with what follows from its log.
package projectiontest

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/changes"
)

// Replay writes anew what follows from the agent's events, as if they were appended once more. What no event says stays as it is.
func Replay(ctx context.Context, tx pgx.Tx, agentID string) error {
	kept, err := tx.Query(ctx, `SELECT session_id, system_prompt FROM gw_sessions WHERE agent_id = $1 AND system_prompt IS NOT NULL`, agentID)
	if err != nil {
		return err
	}
	type session struct{ ID, Prompt string }
	prompts, err := pgx.CollectRows(kept, pgx.RowToStructByPos[session])
	if err != nil {
		return err
	}
	var paused bool
	var staged []byte
	if err := tx.QueryRow(ctx, `SELECT delivery_paused, staged_wake FROM gw_agent_lifecycle WHERE agent_id = $1`, agentID).Scan(&paused, &staged); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	for _, table := range []string{"gw_message_ids", "gw_view_objects", "gw_sessions", "gw_agent_state"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE agent_id = $1`, agentID); err != nil {
			return err
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+eventstore.Columns+` FROM gw_events e WHERE e.agent_id = $1 ORDER BY e.seq`, agentID)
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, eventstore.Scan)
	if err != nil {
		return err
	}
	if err := projection.Apply(ctx, &eventstore.Tx{Tx: &changes.Tx{Tx: tx}, AgentID: agentID}, events); err != nil {
		return fmt.Errorf("replay the log of %s: %w", agentID, err)
	}
	for _, s := range prompts {
		if _, err := tx.Exec(ctx, `UPDATE gw_sessions SET system_prompt = $2 WHERE session_id = $1`, s.ID, s.Prompt); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE gw_agent_lifecycle SET delivery_paused = $2, staged_wake = $3 WHERE agent_id = $1`, agentID, paused, staged)
	return err
}
