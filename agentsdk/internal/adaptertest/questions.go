// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
)

func AnswerQuestions(qs []*corev1.Question) map[string]*corev1.QuestionAnswer {
	out := map[string]*corev1.QuestionAnswer{}
	for _, q := range qs {
		if len(q.Options) > 0 {
			out[q.Id] = &corev1.QuestionAnswer{OptionIds: []string{q.Options[0].Id}}
			continue
		}
		out[q.Id] = &corev1.QuestionAnswer{Text: proto.String("conformance")}
	}
	return out
}

func (s *suite) asked() string {
	t := s.t
	t.Helper()
	q := s.Next("a QuestionAsked", is[questionAsked])
	if q.ThreadID != types.MainThreadID {
		t.Errorf("QuestionAsked on thread %q, want main", q.ThreadID)
	}
	if want := (questionAsked)(&corev1.SessionQuestionAskedData{Questions: s.h.Questions}); !proto.Equal(q.Data, want) {
		t.Errorf("QuestionAsked asks\n%v\nwant\n%v", q.Data, want)
	}
	return q.Request
}

func (s *suite) question() {
	t := s.t
	s.startTurn(Text("m1", "ask me"))
	request := s.asked()
	if err := s.AnswerQuestion(s.ctx(), request, AnswerQuestions(s.h.Questions)); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	s.wantCompleted("the main turn")
	if err := s.AnswerQuestion(s.ctx(), request, AnswerQuestions(s.h.Questions)); err == nil {
		t.Error("AnswerQuestion of a request already answered returned nil")
	}
}

func (s *suite) questionStop() {
	t := s.t
	s.startTurn(Text("m1", "ask me"))
	request := s.asked()
	s.stopTurn()
	s.wantStopped("the turn stopped while a question waits")
	if err := s.AnswerQuestion(s.ctx(), request, AnswerQuestions(s.h.Questions)); err == nil {
		t.Error("AnswerQuestion of a request whose turn ended returned nil")
	}
	s.absent(300*time.Millisecond, "a second QuestionAsked after the stop", func(ev adapter.Event) bool {
		return is[questionAsked](ev) && ev.Request != request
	})
}

func (s *suite) plan() {
	t := s.t
	s.startTurn(Text("m1", "plan it"))
	s.wantCompleted("the main turn")
	var last *corev1.PlanContent
	calls := map[string]map[string]bool{}
	for i, ev := range s.All() {
		e, ok := ev.Data.(messageCreated)
		if !ok {
			continue
		}
		open, m := calls[ev.ThreadID], e.GetMessage()
		if open == nil {
			open = map[string]bool{}
			calls[ev.ThreadID] = open
		}
		switch m.GetContent().(type) {
		case *corev1.Message_ToolCall:
			open[m.GetId()] = true
		case *corev1.Message_ToolResult:
			delete(open, m.GetReplyTo().GetMessageId())
		case *corev1.Message_Plan:
			if len(open) > 0 {
				t.Errorf("event %d: assistant.plan %q comes before the result of the call that changed it", i, m.GetId())
			}
			last = m.GetPlan()
		}
	}
	switch {
	case s.h.Plan == nil && last != nil:
		t.Errorf("a harness without a plan tool reported a plan: %v", last)
	case s.h.Plan != nil && last == nil:
		t.Error("no assistant.plan after the plan changed")
	case s.h.Plan != nil && !proto.Equal(last, &corev1.PlanContent{Items: s.h.Plan}):
		t.Errorf("the last assistant.plan holds %v, want %v", last, s.h.Plan)
	}
}

func (s *suite) commands() {
	if got, want := s.Live().Commands, (&corev1.CommandList{Values: s.h.Commands}); !proto.Equal(got, want) {
		s.t.Errorf("the commands are\n%v\nwant\n%v", got, want)
	}
}
