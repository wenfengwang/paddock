// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/riverqueue/river"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
)

func (e *env) daemonEvent(session, thread, turn string, d *corev1.EventData) string {
	e.t.Helper()
	ev := &corev1.Event{SessionId: &session, ThreadId: &thread, TurnId: &turn, Actor: &corev1.Actor{Kind: "agent"}, Data: d}
	storetest.Append(e.t, e.store.Log(e.agent), ev)
	return ev.Id
}

func (e *env) startTurn(session, thread, turn string) {
	e.t.Helper()
	e.daemonEvent(session, thread, turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}})
}

func (e *env) ask(session, thread, turn string, qs ...*corev1.Question) string {
	e.t.Helper()
	return e.daemonEvent(session, thread, turn, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: qs}}})
}

func (e *env) endTurn(session, thread, turn string) {
	e.t.Helper()
	e.daemonEvent(session, thread, turn, &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{
		SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}})
}

func pick() *corev1.Question {
	return &corev1.Question{Id: "q1", Prompt: "Which database?", Options: []*corev1.QuestionOption{{Id: "pg", Label: "Postgres"}, {Id: "my", Label: "MySQL"}}}
}

func note() *corev1.Question {
	return &corev1.Question{Id: "q2", Prompt: "Anything else?", FreeText: true}
}

func answersJSON(t *testing.T, ev *corev1.Event) string {
	t.Helper()
	d := ev.GetData().GetSessionQuestionAnswered()
	b, err := corejson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var obj struct {
		Answers json.RawMessage `json:"answers"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		t.Fatal(err)
	}
	return string(obj.Answers)
}

func TestAnswerQuestion(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	e.startTurn(s, "main", "trn_1")
	q := e.ask(s, "main", "trn_1", pick(), note())

	pending, err := projection.PendingQuestion(e.ctx, e.db.Pool, s, q)
	if err != nil || pending == nil || pending.Answered || pending.ThreadID != "main" || len(pending.Questions) != 2 {
		t.Fatalf("pending question %v, %v", pending, err)
	}

	for name, bad := range map[string]control.AnswerQuestion{
		"unknown question": {Answers: map[string]*corev1.QuestionAnswer{"q9": {}}},
		"unknown option":   {Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"x"}}}},
		"two options":      {Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"pg", "my"}}}},
		"text not allowed": {Answers: map[string]*corev1.QuestionAnswer{"q1": {Text: ptr("x")}}},
	} {
		bad.AgentID, bad.SessionID, bad.QuestionID, bad.EventID, bad.MessageID, bad.Requester = e.agent, s, q, evt(), msg(), user
		if _, err := e.svc.AnswerQuestion(e.ctx, bad); !refused(err, 400) {
			t.Errorf("%s: answer = %v, want invalid", name, err)
		}
	}

	r := control.AnswerQuestion{AgentID: e.agent, SessionID: s, QuestionID: q, EventID: evt(), MessageID: msg(), Requester: user,
		Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"my"}}}}
	seq, err := e.svc.AnswerQuestion(e.ctx, r)
	if err != nil || seq == 0 {
		t.Fatalf("answer = %d, %v", seq, err)
	}
	ev := e.last()
	d := ev.GetData().GetSessionQuestionAnswered()
	if ev.Type != "session.question.answered" || d.GetBy() != "user" || d.GetQuestionId() != q || *ev.ThreadId != "main" || *ev.TurnId != "trn_1" ||
		answersJSON(t, ev) != `{"q1":{"optionIds":["my"]},"q2":{"optionIds":[]}}` {
		t.Fatalf("answered %s %s", ev.Type, storetest.JSON(ev.Data))
	}
	if again, err := e.svc.AnswerQuestion(e.ctx, r); err != nil || again != seq {
		t.Fatalf("a retried answer = %d, %v; want %d", again, err, seq)
	}
	if w := e.life.woken(); len(w) == 0 || w[0] != r.EventID {
		t.Fatalf("wakes %v, want one caused by the answer", w)
	}
	other := control.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_2")}}
	for name, reuse := range map[string]control.AnswerQuestion{
		"a dismissal":       {Dismiss: true, Requester: user},
		"other answers":     {Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"pg"}}}, Requester: user},
		"an added answer":   {Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"my"}}, "q2": {Text: ptr("x")}}, Requester: user},
		"another requester": {Answers: r.Answers, Requester: other},
	} {
		reuse.AgentID, reuse.SessionID, reuse.QuestionID, reuse.EventID, reuse.MessageID = e.agent, s, q, evt(), r.MessageID
		if _, err := e.svc.AnswerQuestion(e.ctx, reuse); !errors.Is(err, control.ErrMessageIDExists) {
			t.Errorf("%s with the answer's message id = %v, want message id exists", name, err)
		}
	}
	if e.last().Id != ev.Id {
		t.Fatal("an answer with the same message id appended")
	}
	r2 := r
	r2.EventID, r2.MessageID = evt(), msg()
	if _, err := e.svc.AnswerQuestion(e.ctx, r2); !errors.Is(err, control.ErrNotPending) {
		t.Fatalf("a second answer = %v, want not pending", err)
	}
	if pending, err := projection.PendingQuestion(e.ctx, e.db.Pool, s, q); err != nil || pending == nil || !pending.Answered {
		t.Fatalf("an answered request is still pending: %v, %v", pending, err)
	}
	st, err := projection.SessionState(e.ctx, e.db.Pool, s, 0)
	if err != nil || len(st.GetAnswers()) != 1 || st.GetAnswers()[0].GetQuestionId() != q || st.GetAnswers()[0].GetEventId() != r.EventID ||
		st.GetAnswers()[0].GetAnswers()["q1"].GetOptionIds()[0] != "my" {
		t.Fatalf("session state answers %v, %v", st.GetAnswers(), err)
	}

	e.endTurn(s, "main", "trn_1")
	if st, _ := projection.SessionState(e.ctx, e.db.Pool, s, 0); len(st.GetAnswers()) != 0 {
		t.Fatalf("the turn's end left answers %v", st.GetAnswers())
	}
	r2.EventID = evt()
	if _, err := e.svc.AnswerQuestion(e.ctx, r2); !errors.Is(err, control.ErrNotPending) {
		t.Fatalf("an answer after the turn ended = %v, want not pending", err)
	}
	r2.QuestionID = ids.New("evt")
	if _, err := e.svc.AnswerQuestion(e.ctx, r2); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("an answer to a question never asked = %v, want not found", err)
	}
}

func TestDismissAndTurnEnd(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	e.startTurn(s, "main", "trn_1")
	q := e.ask(s, "main", "trn_1", pick(), note())
	if _, err := e.svc.AnswerQuestion(e.ctx, control.AnswerQuestion{AgentID: e.agent, SessionID: s, QuestionID: q, EventID: evt(), MessageID: msg(), Dismiss: true, Requester: user}); err != nil {
		t.Fatal(err)
	}
	ev := e.last()
	if d := ev.GetData().GetSessionQuestionAnswered(); d.GetBy() != "dismissed" ||
		answersJSON(t, ev) != `{"q1":{"optionIds":[]},"q2":{"optionIds":[]}}` {
		t.Fatalf("dismissed %s", ev.Data)
	}

	q2 := e.ask(s, "main", "trn_1", pick())
	e.endTurn(s, "main", "trn_1")
	if _, err := e.svc.AnswerQuestion(e.ctx, control.AnswerQuestion{AgentID: e.agent, SessionID: s, QuestionID: q2, EventID: evt(), MessageID: msg(), Dismiss: true, Requester: user}); !errors.Is(err, control.ErrNotPending) {
		t.Fatalf("a dismissal after the turn ended = %v", err)
	}

	e.startTurn(s, "main", "trn_2")
	e.daemonEvent(s, "sub-1", "trn_2", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent"}}})
	e.daemonEvent(s, "sub-1", "trn_c1", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}})
	child := e.ask(s, "sub-1", "trn_c1", pick())
	e.daemonEvent(s, "sub-1", "trn_c2", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{}}})
	if got, err := projection.PendingQuestion(e.ctx, e.db.Pool, s, child); err != nil || got != nil {
		t.Fatalf("a replaced child turn kept its question: %v, %v", got, err)
	}
}

func TestConcurrentAnswers(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	s := e.createSession()
	e.startTurn(s, "main", "trn_1")
	q := e.ask(s, "main", "trn_1", pick())
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.svc.AnswerQuestion(e.ctx, control.AnswerQuestion{AgentID: e.agent, SessionID: s, QuestionID: q, EventID: evt(), MessageID: msg(), Dismiss: true, Requester: user})
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, control.ErrNotPending):
			t.Fatalf("a losing answer = %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d answers won, want 1", won)
	}
}

// timeoutJobs returns the scheduled question timeout jobs by question id,
// with the time each is scheduled for.
func (e *env) timeoutJobs() map[string]time.Time {
	e.t.Helper()
	rows, err := e.db.Pool.Query(e.ctx, `SELECT args->>'questionId', scheduled_at FROM river_job WHERE kind = 'question_timeout'`)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			e.t.Fatal(err)
		}
		out[id] = at
	}
	if err := rows.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *env) runTimeout(session, question string) {
	e.t.Helper()
	w := &control.TimeoutWorker{Service: e.svc}
	if err := w.Work(e.ctx, &river.Job[jobs.QuestionTimeoutArgs]{Args: jobs.QuestionTimeoutArgs{AgentID: e.agent, SessionID: session, QuestionID: question}}); err != nil {
		e.t.Fatalf("timeout job: %v", err)
	}
}

func TestQuestionTimeout(t *testing.T) {
	e := newEnv(t)
	e.createAgent()
	quick := e.createSession(func(r *control.CreateSession) { r.Config = &corev1.LayerConfig{AskUserTimeout: ptr(int64(60))} })
	slow := e.createSession()
	e.startTurn(quick, "main", "trn_1")
	e.startTurn(slow, "main", "trn_2")
	asked := e.now.Truncate(time.Millisecond)
	q1 := e.ask(quick, "main", "trn_1", pick(), note())
	q2 := e.ask(slow, "main", "trn_2", pick())

	j := e.timeoutJobs()
	if len(j) != 2 || !j[q1].Equal(asked.Add(time.Minute)) || !j[q2].Equal(asked.Add(24*time.Hour)) {
		t.Fatalf("timeout jobs %v, want q1 at +60 s and q2 at the default +24 h", j)
	}

	e.runTimeout(quick, q1)
	ev := e.last()
	d := ev.GetData().GetSessionQuestionAnswered()
	if d.GetBy() != "timeout" || d.GetQuestionId() != q1 || ev.Cause == nil || *ev.Cause != q1 || !contains(storetest.JSON(ev.Actor), `"system"`) ||
		answersJSON(t, ev) != `{"q1":{"optionIds":[]},"q2":{"optionIds":[]}}` {
		t.Fatalf("timeout answer %s %v %s", ev.Actor, ev.Cause, ev.Data)
	}
	if w := e.life.woken(); len(w) != 1 || w[0] != ev.Id {
		t.Fatalf("wakes %v, want one caused by the timeout", w)
	}
	e.runTimeout(quick, q1)
	if e.last().Id != ev.Id {
		t.Fatal("a second run of the job wrote again")
	}

	e.endTurn(slow, "main", "trn_2")
	head := e.last().Id
	e.runTimeout(slow, q2)
	if e.last().Id != head {
		t.Fatal("the job wrote for a request whose turn ended")
	}
}
