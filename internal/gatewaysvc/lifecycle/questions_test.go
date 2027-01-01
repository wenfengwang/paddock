// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"slices"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) daemonEvent(s, thread, turn, typ string, d *corev1.EventData) *linkv1.Event {
	return &linkv1.Event{Id: ids.New("evt"), Type: typ, SessionId: &s, ThreadId: &thread, TurnId: &turn,
		Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: corejson.FormatTime(e.clock.Now()), Data: d}
}

// subagent has the daemon start one beside the main thread.
func (e *env) subagent(d *daemon, s, id string) {
	e.t.Helper()
	d.append(e.daemonEvent(s, id, "trn_"+id, "session.thread.started", storetest.Data("session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":true}`)))
	d.append(e.daemonEvent(s, id, "trn_"+id, "session.turn.started", storetest.Data("session.turn.started", `{"origin":"agent"}`)))
	d.acked()
}

func (e *env) task(d *daemon, s, typ, data string) {
	e.t.Helper()
	ev := e.daemonEvent(s, "main", "", typ, storetest.Data(typ, data))
	ev.TurnId = nil
	d.append(ev)
	d.acked()
}

// waitingOnQuestion has the daemon open a main turn in a new session and ask
// a question on it, and returns the session and the question's id.
func (e *env) waitingOnQuestion(d *daemon) (string, string) {
	e.t.Helper()
	s := e.createSession()
	d.append(e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
	d.acked()
	ask := e.daemonEvent(s, "main", "trn_1", "session.question.asked", &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q1", Prompt: "?"}}}}})
	d.append(ask)
	d.acked()
	return s, ask.Id
}

func TestSleepWhileWaitingOnAQuestion(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	s, q := e.waitingOnQuestion(d)
	e.subagent(d, s, "sub_1")
	e.clock.Advance(11 * time.Minute)
	if await(t, e.check()) {
		t.Fatal("slept while a subagent runs beside the turn that waits on its question")
	}
	d.none(isRequest)
	d.append(e.daemonEvent(s, "sub_1", "trn_sub_1", "session.question.asked",
		storetest.Data("session.question.asked", `{"questions":[{"id":"q2","prompt":"?","options":[],"multiSelect":false,"freeText":true}]}`)))
	d.acked()
	e.clock.Advance(11 * time.Minute)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) || !e.paused() {
		t.Fatal("did not sleep while all that is open waits on a pending question")
	}

	ans := e.event("session.question.answered", &s, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: q, By: "user", Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{}}},
	}}})
	ans.ThreadId, ans.TurnId = ptr("main"), ptr("trn_1")
	e.append(ans)
	e.runtime.state = "sleeping"
	if err := e.svc.WakeSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if calls := e.runtime.Calls(); !slices.Contains(calls, "wake "+ans.Id) {
		t.Fatalf("calls %v: want a wake caused by the undelivered answer", calls)
	}
}

func TestAnswerDeliveredBeforeSleepDoesNotWake(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	s, q := e.waitingOnQuestion(d)
	ans := e.event("session.question.answered", &s, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: q, By: "user", Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{}}},
	}}})
	ans.ThreadId, ans.TurnId = ptr("main"), ptr("trn_1")
	e.append(ans)
	d.append(e.daemonEvent(s, "main", "trn_1", "session.question.asked", &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q2", Prompt: "?"}}}}}))
	d.acked()
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.slept",
		&corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}})); err != nil {
		t.Fatal(err)
	}
	e.runtime.state = "sleeping"
	if err := e.svc.WakeSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if calls := e.runtime.Calls(); slices.Contains(calls, "wake "+ans.Id) {
		t.Fatalf("calls %v: woke for an answer delivered before the sleep", calls)
	}
}

func TestOpenTurnWithoutQuestionIsNotQuiet(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	s := e.createSession()
	d.append(e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
	d.acked()
	e.clock.Advance(11 * time.Minute)
	if await(t, e.check()) {
		t.Fatal("slept with an open main turn and no pending question")
	}
	d.none(isRequest)
}

func TestWake(t *testing.T) {
	e := newEnv(t)
	e.svc.Wake(e.ctx, e.agent, "message", "evt_cause")
	if calls := e.runtime.Calls(); !slices.Contains(calls, "wake evt_cause") {
		t.Fatalf("calls %v", calls)
	}
}

func TestWakeProbesTheSandboxOfASilentDaemon(t *testing.T) {
	e := newEnv(t)
	e.svc.Wake(e.ctx, e.agent, "message", "evt_nolink")
	waitFor(t, func() bool { return slices.Contains(e.runtime.Calls(), "probe") })

	e = newEnvWith(t, 2*time.Second)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	start := time.Now()
	e.svc.Wake(e.ctx, e.agent, "message", "evt_silent")
	if q := d.request().GetQuery(); q != linkv1.Query_QUERY_WORK {
		t.Fatalf("asked %v", q)
	}
	waitFor(t, func() bool { return slices.Contains(e.runtime.Calls(), "probe") })
	if since := time.Since(start); since < 2*time.Second {
		t.Fatalf("probed %v after the wake, before the work deadline", since)
	}

	e = newEnvWith(t, 5*time.Second)
	d, _ = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.svc.Wake(e.ctx, e.agent, "message", "evt_answered")
	d.work(d.request(), &linkv1.Work{})
	time.Sleep(6 * time.Second)
	if calls := e.runtime.Calls(); slices.Contains(calls, "probe") {
		t.Fatalf("probed a daemon that answered: %v", calls)
	}
}
