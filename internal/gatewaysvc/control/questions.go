// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/riverqueue/river"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
)

type AnswerQuestion struct {
	AgentID    string
	SessionID  string
	QuestionID string
	EventID    string
	MessageID  string
	Answers    map[string]*corev1.QuestionAnswer
	Dismiss    bool
	Requester  Requester
}

func (s *Service) AnswerQuestion(ctx context.Context, r AnswerQuestion) (int64, error) {
	by := "user"
	if r.Dismiss {
		by = "dismissed"
	}
	var prior int64
	ev := &corev1.Event{Id: r.EventID, SessionId: &r.SessionID, Actor: r.Requester.Actor}
	seq, err := s.append(ctx, r.AgentID, ev, func(tx *eventstore.Tx) error {
		var err error
		if prior, err = answeredBefore(ctx, tx, r); err != nil || prior != 0 {
			return err
		}
		q, err := projection.PendingQuestion(ctx, tx, r.SessionID, r.QuestionID)
		if err != nil {
			return err
		}
		if q == nil || q.AgentID != r.AgentID {
			return notPending(ctx, tx, r)
		}
		answers := emptyAnswers(q.Questions)
		if !r.Dismiss {
			if answers, err = checkAnswers(q.Questions, r.Answers); err != nil {
				return err
			}
		}
		if q.Answered {
			return ErrNotPending
		}
		ev.ThreadId, ev.TurnId, ev.Data = &q.ThreadID, &q.TurnID, answered(r.QuestionID, by, answers)
		ev.Data.GetSessionQuestionAnswered().MessageId = &r.MessageID
		return tx.Append(ctx, ev)
	})
	if err != nil || prior != 0 {
		return prior, err
	}
	s.wake(ctx, r.AgentID, r.EventID)
	return seq, nil
}

func answeredBefore(ctx context.Context, tx *eventstore.Tx, r AnswerQuestion) (int64, error) {
	m, err := projection.MessageByID(ctx, tx, r.AgentID, r.MessageID)
	if err != nil || m == nil {
		return 0, err
	}
	e, err := eventstore.At(ctx, tx, r.AgentID, m.Seq)
	if err != nil {
		return 0, err
	}
	a := e.GetData().GetSessionQuestionAnswered()
	if a.GetQuestionId() == r.QuestionID && m.SessionID == r.SessionID && sameAnswer(a, r) &&
		proto.Equal(e.Actor, r.Requester.Actor) {
		return m.Seq, nil
	}
	return 0, fmt.Errorf("%w: %s", ErrMessageIDExists, r.MessageID)
}

func sameAnswer(a *corev1.SessionQuestionAnsweredData, r AnswerQuestion) bool {
	if r.Dismiss {
		return a.GetBy() == "dismissed"
	}
	if a.GetBy() != "user" {
		return false
	}
	for id := range r.Answers {
		if _, ok := a.GetAnswers()[id]; !ok {
			return false
		}
	}
	for id, stored := range a.GetAnswers() {
		if !proto.Equal(stored, cmp.Or(r.Answers[id], &corev1.QuestionAnswer{})) {
			return false
		}
	}
	return true
}

func notPending(ctx context.Context, tx *eventstore.Tx, r AnswerQuestion) error {
	var asked bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT agent_id = $2 AND session_id = $3 AND type = 'session.question.asked' FROM gw_events WHERE id = $1), false)`,
		r.QuestionID, r.AgentID, r.SessionID).Scan(&asked); err != nil {
		return fmt.Errorf("control: read the questions of %s: %w", r.SessionID, err)
	}
	if asked {
		return fmt.Errorf("%w: %s", ErrNotPending, r.QuestionID)
	}
	return fmt.Errorf("%w: question %s of session %s", ErrNotFound, r.QuestionID, r.SessionID)
}

func answered(questionID, by string, answers map[string]*corev1.QuestionAnswer) *corev1.EventData {
	return &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: questionID, By: by, Answers: answers,
	}}}
}

func emptyAnswers(qs []*corev1.Question) map[string]*corev1.QuestionAnswer {
	out := map[string]*corev1.QuestionAnswer{}
	for _, q := range qs {
		out[q.GetId()] = &corev1.QuestionAnswer{OptionIds: []string{}}
	}
	return out
}

func checkAnswers(qs []*corev1.Question,
	in map[string]*corev1.QuestionAnswer) (map[string]*corev1.QuestionAnswer, error) {
	byID := map[string]*corev1.Question{}
	for _, q := range qs {
		byID[q.GetId()] = q
	}
	out := emptyAnswers(qs)
	for id, a := range in {
		q, ok := byID[id]
		if !ok {
			return nil, apierror.Invalid("answers", "%q is not a question of the request", id)
		}
		if len(a.GetOptionIds()) > 1 && !q.GetMultiSelect() {
			return nil, apierror.Invalid("answers."+id, "the question takes one option")
		}
		seen := map[string]bool{}
		for _, o := range a.GetOptionIds() {
			isIt := func(opt *corev1.QuestionOption) bool { return opt.GetId() == o }
			if seen[o] || !slices.ContainsFunc(q.GetOptions(), isIt) {
				return nil, apierror.Invalid("answers."+id, "%q is not an option of the question, or is given twice", o)
			}
			seen[o] = true
		}
		if a.Text != nil && !q.GetFreeText() {
			return nil, apierror.Invalid("answers."+id, "the question takes no text")
		}
		out[id] = &corev1.QuestionAnswer{OptionIds: append([]string{}, a.GetOptionIds()...), Text: a.Text}
	}
	return out, nil
}

type TimeoutWorker struct {
	river.WorkerDefaults[jobs.QuestionTimeoutArgs]
	Service *Service
}

func (w *TimeoutWorker) Work(ctx context.Context, job *river.Job[jobs.QuestionTimeoutArgs]) error {
	of := job.Args
	ev := &corev1.Event{SessionId: &of.SessionID, Cause: &of.QuestionID}
	err := w.Service.Store.Log(of.AgentID).Change(ctx, func(tx *eventstore.Tx) error {
		q, err := projection.PendingQuestion(ctx, tx, of.SessionID, of.QuestionID)
		if err != nil || q == nil || q.Answered || q.AgentID != of.AgentID {
			return err
		}
		ev.ThreadId, ev.TurnId, ev.Data = &q.ThreadID, &q.TurnID, answered(q.ID, "timeout", emptyAnswers(q.Questions))
		return tx.Append(ctx, ev)
	})
	switch {
	case errors.Is(err, projection.ErrRefused), errors.Is(err, eventstore.ErrDeleted):
		return nil
	case err != nil:
		return fmt.Errorf("control: time out question %s: %w", of.QuestionID, err)
	case ev.Seq > 0:
		w.Service.wake(ctx, of.AgentID, ev.Id)
	}
	return nil
}

func (s *Service) wake(ctx context.Context, agentID, cause string) {
	if s.Lifecycle != nil {
		s.Lifecycle.Wake(ctx, agentID, "message", cause)
	}
}
