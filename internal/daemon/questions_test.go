// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func asked(thread, request string, questions ...*corev1.Question) adapter.Event {
	return adapter.Event{ThreadID: thread, Data: &corev1.SessionQuestionAskedData{Questions: questions}, Request: request}
}

func ask(e *env, a *fakeadapter.Adapter, thread, request string) *linkv1.Event {
	e.t.Helper()
	a.Emit(asked(thread, request, &corev1.Question{Id: "1", Prompt: "Which one?", FreeText: true, Options: []*corev1.QuestionOption{{Id: "a", Label: "A"}, {Id: "b", Label: "B"}}}))
	var ev *linkv1.Event
	e.gw.Wait(func() bool {
		for _, l := range e.gw.Log() {
			if l.Type() == "session.question.asked" && l.Event.GetThreadId() == thread && !proto.Equal(l.Event, ev) {
				ev = l.Event
			}
		}
		return ev != nil
	})
	return ev
}

func waitAnswers(e *env, a *fakeadapter.Adapter, n int) []fakeadapter.Answer {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(a.Answers()) >= n })
	return a.Answers()
}

func TestQuestionAskedAndAnswered(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	asked := ask(e, a, "main", "req-1")
	turn := e.gw.MainTurn("ses_1").GetTurnId()
	if asked.GetTurnId() != turn || asked.GetActor().GetKind() != "agent" {
		t.Fatalf("question %v, want on turn %s by the agent", asked, turn)
	}
	qs := asked.GetData().GetSessionQuestionAsked().GetQuestions()
	if len(qs) != 1 || qs[0].GetId() != "1" || len(qs[0].GetOptions()) != 2 || !qs[0].GetFreeText() {
		t.Fatalf("questions %v", qs)
	}
	text := "and more"
	if !e.gw.Answer("ses_1", asked.GetId(), map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"a"}, Text: &text}}) {
		t.Fatal("the gateway refused the answer")
	}
	got := waitAnswers(e, a, 1)
	if want := `{"1":{"optionIds":["a"],"text":"and more"}}`; len(got) != 1 || got[0].RequestID != "req-1" || got[0].JSON() != want {
		t.Fatalf("answers %+v, want %s to req-1", got, want)
	}
	e.gw.SendAnswer(&linkv1.Answer{SessionId: "ses_1", QuestionId: asked.GetId(), Answers: map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"b"}}}})
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.settle()
	if n := len(a.Answers()); n != 1 {
		t.Fatalf("AnswerQuestion called %d times, want once", n)
	}
}

func TestQuestionOfAnEndedTurnIsNotAnswered(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	asked := ask(e, a, "main", "req-1")
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	if e.gw.Answer("ses_1", asked.GetId(), nil) {
		t.Fatal("the gateway took an answer for an ended turn")
	}
	e.gw.SendAnswer(&linkv1.Answer{SessionId: "ses_1", QuestionId: asked.GetId(), Answers: map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"a"}}}})
	if r := e.gw.Request(linkv1.Query_QUERY_WORK, t0.Add(minute), waitReply); r.GetResult() == nil {
		t.Fatalf("work %v", r)
	}
	if got := a.Answers(); len(got) != 0 {
		t.Fatalf("a question whose turn ended was answered: %+v", got)
	}
}

func TestQuestionAnswerInWelcome(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	asked := ask(e, a, "main", "req-1")
	e.settle()
	e.gw.SetDown(true)
	e.gw.Wait(func() bool { return !e.gw.Connected() })
	if !e.gw.Answer("ses_1", asked.GetId(), map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"b"}}}) {
		t.Fatal("the gateway refused the answer")
	}
	e.gw.SetDown(false)
	e.gw.Wait(func() bool {
		if len(a.Answers()) > 0 {
			return true
		}
		e.clk.Advance(minute)
		return false
	})
	got := a.Answers()
	if got[0].RequestID != "req-1" || got[0].Answers["1"].OptionIds[0] != "b" {
		t.Fatalf("answers %+v", got)
	}
	e.reconnect()
	e.settle()
	if n := len(a.Answers()); n != 1 {
		t.Fatalf("AnswerQuestion called %d times after a second Welcome, want once", n)
	}
}

func TestSessionHarnessAndPlan(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenHarnessSession("ses_1", "pi", "")
	m := e.gw.UserText("ses_1", "plan")
	a := e.op.Next(t)
	if a.Harness != "pi" {
		t.Fatalf("opened harness %q, want the session's pi", a.Harness)
	}
	a.NextCall(t).Return(nil)
	plan := []byte(`{"items":[{"text":"Read","status":"completed"},{"text":"Write","status":"in_progress"}]}`)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser),
		finished("main", message(types.KindAssistantPlan, "call-1/plan", string(plan))),
		turnEnded(types.OutcomeCompleted))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text plan",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.created main assistant.plan",
		"session.turn.ended main completed",
	)
	for _, l := range e.gw.Log() {
		if l.Type() == "message.created" {
			items := l.Event.GetData().GetMessageCreated().GetMessage().GetPlan().GetItems()
			if len(items) != 2 || items[1].GetText() != "Write" || items[1].GetStatus() != "in_progress" {
				t.Fatalf("plan %v", items)
			}
		}
	}
}
