// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/paging"
)

func SetAgentProject(ctx context.Context, tx pgx.Tx, agentID, projectID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO gw_agent_projects (agent_id, project_id) VALUES ($1, $2) ON CONFLICT (agent_id) DO NOTHING`, agentID, projectID); err != nil {
		return fmt.Errorf("projection: record the agent's project: %w", err)
	}
	return nil
}

// SessionList is the sessions of a project or of an agent that are not deleted, the newest first.
type SessionList struct {
	Of       string // the project or the agent
	Activity bool   // sorts by the last activity instead of the creation
	where    string
	only     any
}

func ProjectSessions(projectID string, agents []string) SessionList {
	return SessionList{Of: projectID, only: agents, where: `s.project_id = $1
AND (coalesce(cardinality($2::text[]), 0) = 0 OR s.agent_id = ANY($2))
AND NOT EXISTS (SELECT 1 FROM gw_agent_state a WHERE a.agent_id = s.agent_id AND a.deleted)`}
}

// AgentSessions is one session alone when it is given.
func AgentSessions(agentID, sessionID string) SessionList {
	return SessionList{Of: agentID, only: sessionID, where: `s.agent_id = $1 AND ($2 = '' OR s.session_id = $2)`}
}

// Read gives up to limit sessions behind a place in the list, and one more when there is one.
func (l SessionList) Read(ctx context.Context, q Querier, after paging.TimeID, limit int) ([]*Session, error) {
	column := "s.created_at"
	if l.Activity {
		column = "s.last_activity_at"
	}
	return querySessions(ctx, q, l.where+` AND NOT s.deleted AND (`+column+`, s.session_id) < ($3, $4)
ORDER BY `+column+` DESC, s.session_id DESC LIMIT $5`, l.Of, l.only, after.T, after.I, limit+1)
}

// Place is where a session stands in the list.
func (l SessionList) Place(s *Session) paging.TimeID {
	if l.Activity {
		return paging.TimeID{T: s.LastActivityAt, I: s.ID}
	}
	return paging.TimeID{T: s.CreatedAt, I: s.ID}
}

// openTypes are the events of an agent that change what its sessions with something open show, and allTypes those that
// change what all of them do. No session has them in its own log.
var (
	openTypes = append([]string{"agent.sandbox.slept", "agent.sandbox.failed", "agent.sandbox.woke"}, view.ChildKillTypes()...)
	allTypes  = []string{"agent.commit.accepted", "agent.lifecycle.deleted"}
)

// SessionChanges names the sessions of an agent that changed up to the event Head, which is 0 when the agent
// has no log. Away says that nobody hears its daemon.
type SessionChanges struct {
	Head         int64
	AgentDeleted bool
	Away         bool
	Sessions     []string
}

// AgentSessionChanges reads what changed after an event, or because the daemon is away now and was not before, or the
// other way round. Nobody knows that when was is nil.
func AgentSessionChanges(ctx context.Context, q Querier, agentID, sessionID string, after int64, was *bool, now time.Time) (*SessionChanges, error) {
	out := &SessionChanges{}
	var disconnected, heard *time.Time
	err := q.QueryRow(ctx, `SELECT a.last_seq, coalesce(s.deleted, true), k.disconnected_since, k.last_heard
FROM gw_agents a LEFT JOIN gw_agent_state s USING (agent_id) LEFT JOIN gw_links k USING (agent_id) WHERE a.agent_id = $1`,
		agentID).Scan(&out.Head, &out.AgentDeleted, &disconnected, &heard)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read the agent's log head: %w", err)
	}
	out.Away = livefacts.Away(disconnected, heard, now)
	turned := was == nil || *was != out.Away
	if out.Head <= after && !turned {
		return out, nil
	}
	var types []string
	rows, err := q.Query(ctx, `SELECT t FROM unnest($2::text[]) t WHERE (SELECT seq FROM gw_events
  WHERE agent_id = $1 AND (type, seq) > (t, $3) AND (type, seq) <= (t, $4) ORDER BY type, seq LIMIT 1) IS NOT NULL`,
		agentID, slices.Concat(openTypes, allTypes), after, out.Head)
	if err == nil {
		types, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read the agent's events: %w", err)
	}
	where := `last_seq > $2 AND last_seq <= $3`
	if slices.ContainsFunc(types, func(t string) bool { return slices.Contains(allTypes, t) }) {
		where += ` OR NOT deleted`
	} else if turned || len(types) > 0 {
		where += ` OR NOT deleted AND session_id IN (` + inWork + ` AND kind <> 'item')`
	}
	rows, err = q.Query(ctx, `SELECT session_id FROM gw_sessions WHERE agent_id = $1 AND (`+where+`) AND ($4 = '' OR session_id = $4)
ORDER BY last_seq, session_id`, agentID, after, out.Head, sessionID)
	if err == nil {
		out.Sessions, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read the agent's session changes: %w", err)
	}
	return out, nil
}
