// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// inWork selects the sessions of the agent $1 with something open. The main thread is always open.
const inWork = `SELECT session_id FROM gw_view_objects WHERE agent_id = $1 AND open AND kind IN ('thread', 'turn', 'task', 'item') AND (kind, parent) <> ('thread', 'main')`

func openSessions(ctx context.Context, q Querier, agentID string) (map[string]*session, error) {
	rows, err := q.Query(ctx, `SELECT session_id FROM gw_sessions WHERE agent_id = $1 AND NOT deleted AND (fold <> $2 OR session_id IN (`+inWork+`))`, agentID, view.Version)
	if err != nil {
		return nil, fmt.Errorf("projection: read open sessions: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("projection: read open sessions: %w", err)
	}
	return loadSessions(ctx, q, &pgx.Batch{}, ids, math.MaxInt64, false)
}

// Busy names the sessions in which something goes on that does not wait for an answer, and says whether any session asks.
func Busy(ctx context.Context, q Querier, agentID string) (busy []string, asks bool, err error) {
	sessions, err := openSessions(ctx, q, agentID)
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		if sessions[id].Busy() {
			busy = append(busy, id)
		}
		asks = asks || sessions[id].Asks()
	}
	return busy, asks, err
}

// Left are the ends of what a daemon that is gone left running in the sessions of its agent.
func Left(ctx context.Context, q Querier, agentID string) ([]*corev1.Event, error) {
	sessions, err := openSessions(ctx, q, agentID)
	var out []*corev1.Event
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		out = append(out, sessions[id].Left()...)
	}
	return out, err
}

// OpenMainTurn is an open main turn, with the stop that it has to end with, if there is one.
type OpenMainTurn struct {
	SessionID string
	TurnID    string
	Stop      *linkv1.TurnStop
}

func openMainTurns(sessions map[string]*session) []OpenMainTurn {
	var out []OpenMainTurn
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		if turn := sessions[id].OpenTurn(); turn != "" {
			out = append(out, OpenMainTurn{SessionID: id, TurnID: turn})
		}
	}
	return out
}

// OpenMainTurns are the main turns that nothing has ended. A stop counts for them although no daemon has accepted it yet.
func OpenMainTurns(ctx context.Context, q Querier, agentID string) ([]OpenMainTurn, error) {
	sessions, err := openSessions(ctx, q, agentID)
	if err != nil {
		return nil, err
	}
	turns := openMainTurns(sessions)
	for i := range turns {
		t := &turns[i]
		var queued int64
		if t.Stop, queued = sessions[t.SessionID].Stop(); queued > 0 {
			if err := q.QueryRow(ctx, `SELECT id FROM gw_events WHERE agent_id = $1 AND seq = $2`, agentID, queued).Scan(&t.Stop.EventId); err != nil {
				return nil, fmt.Errorf("projection: read the stop of %s: %w", t.TurnID, err)
			}
		}
	}
	return turns, nil
}

func Welcome(ctx context.Context, q Querier, a *Agent, instanceID string) (*linkv1.Welcome, []*linkv1.SessionState, error) {
	w := &linkv1.Welcome{}
	if a.RebootEvent != "" && a.BoundReboot == a.RebootEvent && a.BoundInstance == instanceID {
		w.Reboot = &linkv1.Reboot{EventId: a.RebootEvent, Reason: a.RebootReason}
	}
	sessions, err := sessionStates(ctx, q, `agent_id = $1 AND NOT deleted`, a.ID, 0)
	return w, sessions, err
}

// SessionState is a session as Welcome gives it, but of the queued messages and the answers only the one at seq, if seq is not 0.
func SessionState(ctx context.Context, q Querier, sessionID string, seq int64) (*linkv1.SessionState, error) {
	states, err := sessionStates(ctx, q, `session_id = $1`, sessionID, seq)
	if err != nil {
		return nil, err
	}
	if len(states) == 0 {
		return nil, ErrNotFound
	}
	return states[0], nil
}

func sessionStates(ctx context.Context, q Querier, where, id string, only int64) ([]*linkv1.SessionState, error) {
	rows, err := q.Query(ctx, `SELECT session_id, key, cwd, harness, system_prompt, settings, last_applied, last_applied IS NULL FROM gw_sessions WHERE `+where+` ORDER BY created_seq`, id)
	if err != nil {
		return nil, fmt.Errorf("projection: read sessions: %w", err)
	}
	var sessions []string
	states, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*linkv1.SessionState, error) {
		st, applied, none := &linkv1.SessionState{Config: &corev1.LayerConfig{}}, &corev1.Config{}, false
		err := r.Scan(&st.SessionId, &st.Name, &st.Cwd, &st.Harness, &st.SystemPrompt, corejson.Column{Message: st.Config}, corejson.Column{Message: applied}, &none)
		if !none {
			st.LastApplied = applied
		}
		sessions = append(sessions, st.SessionId)
		return st, err
	})
	if err != nil {
		return nil, fmt.Errorf("projection: read sessions: %w", err)
	}
	folds, err := loadSessions(ctx, q, &pgx.Batch{}, sessions, math.MaxInt64, false)
	if err != nil {
		return nil, err
	}
	byID, openers := map[string]*linkv1.SessionState{}, map[string]*linkv1.MainTurn{}
	var agent string
	var seqs, taken []int64
	for _, st := range states {
		s := folds[st.SessionId]
		facts := s.Facts()
		agent, byID[st.SessionId] = s.src.agent, st
		st.HarnessSessionId, st.MainTurn, st.SandboxChange = facts.State.HarnessSessionId, facts.State.MainTurn, facts.State.SandboxChange
		seqs = slices.Concat(seqs, facts.Queued, facts.Taken, facts.Answers)
		taken = append(taken, facts.Taken...)
		if facts.OpenedBy != "" {
			openers[facts.OpenedBy] = st.MainTurn
		}
	}
	if only > 0 {
		seqs = slices.DeleteFunc(seqs, func(seq int64) bool { return seq != only })
	}
	return states, readMessages(ctx, q, agent, seqs, taken, byID, openers)
}

func readMessages(ctx context.Context, q Querier, agentID string, seqs, taken []int64, states map[string]*linkv1.SessionState, openers map[string]*linkv1.MainTurn) error {
	if len(seqs)+len(openers) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT `+eventstore.Columns+` FROM (SELECT unnest($2::bigint[]) AS seq UNION SELECT seq FROM gw_events WHERE id = ANY($3)) x
CROSS JOIN LATERAL (SELECT * FROM gw_events WHERE agent_id = $1 AND seq = x.seq OFFSET 0) e ORDER BY e.seq`,
		agentID, seqs, slices.Collect(maps.Keys(openers)))
	if err != nil {
		return fmt.Errorf("projection: read messages: %w", err)
	}
	events, err := pgx.CollectRows(rows, eventstore.Scan)
	if err != nil {
		return fmt.Errorf("projection: read messages: %w", err)
	}
	var causes []string
	for _, e := range events {
		causes = append(causes, e.GetCause())
	}
	numbers, err := inboxEvents(ctx, q, causes)
	if err != nil {
		return err
	}
	for _, e := range events {
		st, number := states[e.GetSessionId()], numbers[e.GetCause()]
		switch d := e.Data; e.Type {
		case "session.question.answered":
			a := d.GetSessionQuestionAnswered()
			st.Answers = append(st.Answers, &linkv1.Answer{SessionId: st.SessionId, EventId: e.Id, QuestionId: a.GetQuestionId(), Answers: a.GetAnswers()})
		case "message.queued":
			m := d.GetMessageQueued().GetMessage()
			if turn := openers[e.Id]; turn != nil {
				turn.Opener = &linkv1.Opener{Actor: e.Actor, InboxEvent: number}
				if m.GetSystem() != nil {
					turn.Opener.Notice = &m.GetSystem().Reason
				}
			}
			message := &linkv1.Queued{EventId: e.Id, Actor: e.Actor, Message: m, InboxEvent: number}
			switch {
			case !slices.Contains(seqs, e.Seq):
			case slices.Contains(taken, e.Seq):
				st.MainTurn.Taken = append(st.MainTurn.Taken, message)
			default:
				st.Queued = append(st.Queued, message)
			}
		}
	}
	return nil
}

func inboxEvents(ctx context.Context, q Querier, eventIDs []string) (map[string]*int64, error) {
	out := map[string]*int64{}
	rows, err := q.Query(ctx, `SELECT `+eventstore.Columns+` FROM gw_events e WHERE e.id = ANY($1) AND e.type = 'agent.inbox.handled'`, eventIDs)
	if err == nil {
		var events []*corev1.Event
		events, err = pgx.CollectRows(rows, eventstore.Scan)
		for _, e := range events {
			out[e.Id] = proto.Int64(e.Data.GetAgentInboxHandled().GetNumber())
		}
	}
	if err != nil {
		return nil, fmt.Errorf("projection: read inbox events: %w", err)
	}
	return out, nil
}
