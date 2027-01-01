// SPDX-License-Identifier: AGPL-3.0-only

package projection

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
)

const (
	DefaultAskUserTimeout = 24 * time.Hour
	ReasonNotPending      = view.ReasonNotPending
)

func (p *projector) timeOut(ctx context.Context, e *corev1.Event) error {
	s, err := ReadSession(ctx, p.tx, *e.SessionId)
	if err != nil {
		return err
	}
	asked, err := corejson.ParseTime(e.OccurredAt)
	if err != nil {
		return refuse("occurredAt: %v", err)
	}
	timeout := DefaultAskUserTimeout
	if s.Config.AskUserTimeout != nil {
		timeout = time.Duration(*s.Config.AskUserTimeout) * time.Second
	}
	_, err = jobs.Queue.InsertTx(ctx, p.tx, jobs.QuestionTimeoutArgs{AgentID: p.agentID, SessionID: *e.SessionId, QuestionID: e.Id, TimeoutAt: asked.Add(timeout)}, nil)
	return err
}

type Question struct {
	ID        string
	AgentID   string
	SessionID string
	ThreadID  string
	TurnID    string
	Questions []*corev1.Question
	Answered  bool
}

func PendingQuestion(ctx context.Context, q Querier, sessionID, questionID string) (*Question, error) {
	sessions, err := loadSessions(ctx, q, &pgx.Batch{}, []string{sessionID}, math.MaxInt64, false)
	if err != nil {
		return nil, fmt.Errorf("projection: read question %s: %w", questionID, err)
	}
	s := sessions[sessionID]
	if s == nil || s.Question(questionID) == nil {
		return nil, nil
	}
	it := s.Question(questionID)
	return &Question{ID: questionID, AgentID: s.src.agent, SessionID: sessionID, ThreadID: it.ThreadId, TurnID: it.GetTurnId(),
		Questions: it.Data.GetSessionQuestionAsked().GetQuestions(), Answered: it.Answer != nil}, nil
}
