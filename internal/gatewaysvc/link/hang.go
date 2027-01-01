// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type Hung struct {
	AgentID string
	Reason  string
	Since   time.Time
}

// Hung are the awake sandboxes whose daemon said nothing for too long, or did not come since the sandbox was started. No
// time before watching counts.
func (s *Server) Hung(ctx context.Context, awake []*svcv1.AwakeSandbox, watching time.Time) ([]Hung, error) {
	agents, started := make([]string, len(awake)), make([]time.Time, len(awake))
	for i, sb := range awake {
		agents[i], started[i] = sb.GetAgentId(), sb.GetStartedAt().AsTime()
	}
	rows, err := s.opts.Pool.Query(ctx, `SELECT agent_id, reason, since FROM (
  SELECT agent_id, 'silent' AS reason, last_heard AS since, $4::interval AS after
  FROM unnest($1::text[], $2::timestamptz[]) a(agent_id, started_at) JOIN gw_links USING (agent_id)
  WHERE disconnected_since IS NULL AND last_heard >= started_at
  UNION ALL
  SELECT agent_id, 'disconnected', greatest(started_at, disconnected_since), $5
  FROM unnest($1::text[], $2::timestamptz[]) a(agent_id, started_at) LEFT JOIN gw_links USING (agent_id)
  WHERE (disconnected_since IS NULL AND last_heard >= started_at) IS NOT TRUE) hung
WHERE greatest(since, $6) < $3::timestamptz - after ORDER BY agent_id`,
		agents, started, s.now(), s.opts.SilentAfter, s.opts.DisconnectedAfter, watching)
	if err == nil {
		var hung []Hung
		if hung, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Hung]); err == nil {
			return hung, nil
		}
	}
	return nil, fmt.Errorf("link: read links: %w", err)
}

func Purge(ctx context.Context, tx pgx.Tx, agentID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM gw_links WHERE agent_id = $1`, agentID); err != nil {
		return fmt.Errorf("link: purge: %w", err)
	}
	return nil
}
