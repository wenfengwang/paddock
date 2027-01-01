// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type pendingQuestion struct {
	thread  string
	turn    string
	request string
}

func (d *Daemon) questionAsked(s *session, ev adapter.Event, data *corev1.SessionQuestionAskedData) {
	thread := ev.ThreadID
	t := s.turns[thread]
	if t == nil {
		d.log.Error("daemon: a question on a thread with no open turn", "session", s.id, "thread", thread)
		return
	}
	asked := d.event(s, &thread, &t.id, agentActor, nil, data)
	s.questions[asked.GetId()] = &pendingQuestion{thread: thread, turn: t.id, request: ev.Request}
	d.store(asked)
}

func (s *session) forgetQuestions(turn string) {
	for id, q := range s.questions {
		if q.turn == turn {
			delete(s.questions, id)
		}
	}
}

func (d *Daemon) answered(s *session, a *linkv1.Answer) {
	q := s.questions[a.GetQuestionId()]
	if q == nil || s.h == nil {
		return
	}
	delete(s.questions, a.GetQuestionId())
	h := s.h
	d.bg.Go(func() {
		if err := h.AnswerQuestion(d.ctx, q.request, a.GetAnswers()); err != nil {
			d.log.Error("daemon: answering a question", "session", s.id, "question", a.GetQuestionId(), "err", err)
		}
	})
}

func (d *Daemon) answerAll(s *session, answers []*linkv1.Answer) {
	for _, a := range answers {
		d.answered(s, a)
	}
}
