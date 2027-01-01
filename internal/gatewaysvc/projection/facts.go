// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

var ErrNotFound error = apierror.NotFound("no such agent, session or question")

type Session struct {
	ID             string
	AgentID        string
	Harness        string
	Key            *string
	Cwd            *string
	Metadata       *structpb.Struct
	CreatedAt      time.Time
	CreatedSeq     int64
	LastActivityAt time.Time
	Deleted        bool
	// Agent is the config of the agent's live version, Own the session's, and Config the one with the other on top.
	Agent  *corev1.Config
	Own    *corev1.LayerConfig
	Config *corev1.Config
}

// ReadSession reads a session, which may be deleted, or nil when there is none.
func ReadSession(ctx context.Context, q Querier, sessionID string) (*Session, error) {
	list, err := ReadSessions(ctx, q, []string{sessionID})
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// ReadSessions reads the sessions that there are, in the order of the ids.
func ReadSessions(ctx context.Context, q Querier, sessionIDs []string) ([]*Session, error) {
	return querySessions(ctx, q, `s.session_id = ANY($1::text[]) ORDER BY array_position($1::text[], s.session_id)`, sessionIDs)
}

func querySessions(ctx context.Context, q Querier, where string, args ...any) ([]*Session, error) {
	rows, err := q.Query(ctx, `SELECT s.session_id, s.agent_id, s.harness, s.key, s.cwd, s.metadata, s.created_at, s.created_seq, s.last_activity_at,
  s.deleted, v.definition->'config', s.settings
FROM gw_sessions s LEFT JOIN gw_agent_directory d ON d.agent_id = s.agent_id
LEFT JOIN gw_agent_commits v ON v.agent_id = d.agent_id AND v.commit_id = d.live_commit WHERE `+where, args...)
	var list []*Session
	if err == nil {
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Session, error) {
			s := &Session{Metadata: &structpb.Struct{}, Agent: &corev1.Config{}, Own: &corev1.LayerConfig{}}
			err := r.Scan(&s.ID, &s.AgentID, &s.Harness, &s.Key, &s.Cwd, corejson.Column{Message: s.Metadata}, &s.CreatedAt, &s.CreatedSeq, &s.LastActivityAt,
				&s.Deleted, corejson.Column{Message: s.Agent}, corejson.Column{Message: s.Own})
			s.CreatedAt, s.LastActivityAt, s.Config = s.CreatedAt.UTC(), s.LastActivityAt.UTC(), configmerge.Merge(s.Agent, s.Own)
			return s, err
		})
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read sessions: %w", err)
	}
	return list, nil
}

func SetSystemPrompt(ctx context.Context, tx pgx.Tx, sessionID string, prompt *string) error {
	if prompt == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE gw_sessions SET system_prompt = $2 WHERE session_id = $1`, sessionID, *prompt); err != nil {
		return fmt.Errorf("projection: store system prompt: %w", err)
	}
	return nil
}

type QueuedMessage struct {
	EventID        string
	SessionID      string
	Seq            int64
	SessionCreated bool
}

func MessageByID(ctx context.Context, q Querier, agentID, messageID string) (*QueuedMessage, error) {
	m := &QueuedMessage{}
	err := q.QueryRow(ctx, `SELECT event_id, session_id, seq, session_created FROM gw_message_ids WHERE agent_id = $1 AND message_id = $2`, agentID, messageID).
		Scan(&m.EventID, &m.SessionID, &m.Seq, &m.SessionCreated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("projection: find message %s: %w", messageID, err)
	}
	return m, nil
}

func SessionByKey(ctx context.Context, q Querier, agentID, key string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT session_id FROM gw_sessions WHERE agent_id = $1 AND key = $2 AND NOT deleted`, agentID, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("projection: find the session of key %q: %w", key, err)
	}
	return id, nil
}
