// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func isInboxEvent(f *linkv1.GatewayFrame) bool { return f.GetInboxEvent() != nil }

func (e *env) commit(n int, loaded ...*linkv1.LoadedEntry) {
	e.t.Helper()
	inboxtest.Commit(e.t, e.store, e.inbox, e.clock.Now(), inboxtest.Change(e.agent, n, loaded...))
}

func (e *env) wokeFor(trigger string) {
	e.t.Helper()
	e.append(e.event("agent.sandbox.woke", nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{Trigger: trigger}}}))
}

// receive sends a request to the entry github, hangs up once it is stored, and returns the event that says so.
func (e *env) receive() string {
	e.t.Helper()
	list, err := e.inbox.Entries(e.ctx, e.db.Pool, e.agent)
	if err != nil || len(list) != 1 {
		e.t.Fatalf("the entries are %v, %v", list, err)
	}
	received := func() (id string) {
		for _, ev := range e.events(0) {
			if ev.Type == "agent.inbox.received" {
				id = ev.Id
			}
		}
		return id
	}
	before := received()
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.inbox.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodPost, list[0].GetUrl(), strings.NewReader("{}")))
	}()
	waitFor(e.t, func() bool { return received() != before })
	cancel()
	<-done
	return received()
}

func (d *daemon) inboxEvent() *linkv1.InboxEvent {
	d.t.Helper()
	return d.next(isInboxEvent).GetInboxEvent()
}

func (e *env) finish(ev *linkv1.InboxEvent, messages ...*linkv1.InboxMessage) {
	e.t.Helper()
	resp, err := e.inbox.FinishRun(e.ctx, e.agent, &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(),
		StartedAt: corejson.FormatTime(e.clock.Now()), DurationMs: 5, Messages: messages})
	if err != nil || resp.GetStale() || resp.GetError() != "" {
		e.t.Fatalf("the result of %v = %v, %v", ev.GetRef(), resp, err)
	}
}

// turn has the daemon take everything that is queued for a session, and end the turn.
func (d *daemon) turn(e *env, s, turn string) {
	d.t.Helper()
	var accepted []*linkv1.Event
	for _, ev := range e.events(0) {
		if ev.Type == "message.queued" && *ev.SessionId == s {
			accepted = append(accepted, e.daemonEvent(s, "main", turn, "message.accepted", &corev1.EventData{Data: &corev1.EventData_MessageAccepted{
				MessageAccepted: &corev1.MessageAcceptedData{MessageId: ev.GetData().GetMessageQueued().GetMessage().GetId()}}}))
		}
	}
	d.append(append([]*linkv1.Event{e.daemonEvent(s, "main", turn, "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: proto.String("external")}}})}, accepted...)...)
	d.append(e.daemonEvent(s, "main", turn, "session.turn.ended", &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{
		SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}}))
	d.acked()
}

// calls are what the runtime was asked for. Two events at once may ask for the same wake.
func (e *env) calls() []string { return slices.Compact(e.runtime.Calls()) }

func (e *env) wakes() []string {
	return slices.DeleteFunc(e.calls(), func(c string) bool { return !strings.HasPrefix(c, "wake") })
}

func TestASandboxThatWokeForTheInboxSleepsAfterThirtySeconds(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("inbox")
	e.receive()
	e.clock.Advance(20 * time.Second)
	ev := d.inboxEvent()
	e.finish(ev)
	e.clock.Advance(29 * time.Second)
	if e.sweep(t, d) || await(t, e.check()) {
		t.Fatal("slept 29 seconds after its last event")
	}
	d.none(isRequest)
	e.receive()
	e.finish(d.inboxEvent())
	e.clock.Advance(29 * time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept 29 seconds after the event that came next")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep 30 seconds after its last event")
	}
}

func TestASandboxThatWokeForTheInboxAndHadNoEventSleepsAsWell(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("inbox")
	e.clock.Advance(29 * time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept 29 seconds after its wake")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep 30 seconds after its wake")
	}
}

func TestAWakeForTheInboxThatBootsTheSandboxFromItsDiskIsNoActivityEither(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("inbox")
	e.append(e.event("agent.sandbox.rebooted", nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{
		AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "cold_boot"}}}))
	e.clock.Advance(29 * time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept 29 seconds after its wake")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep 30 seconds after its wake")
	}
}

func TestAnAgentThatNeverSleepsDoesNotSleepAfterAnEvent(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 0); err != nil {
		t.Fatal(err)
	}
	e.wokeFor("inbox")
	e.clock.Advance(time.Hour)
	if e.sweep(t, d) || await(t, e.check()) {
		t.Fatal("slept with an idle sleep of never")
	}
	d.none(isRequest)
}

func TestAMessageOfAFunctionMakesTheIdleSleepCount(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	e.commit(1, inboxtest.Webhook("github", "d1"))
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("inbox")
	e.receive()
	e.finish(d.inboxEvent(), &linkv1.InboxMessage{Session: s, Text: "Fix the CI"})
	d.turn(e, s, "trn_1")
	e.clock.Advance(9 * time.Minute)
	e.receive()
	e.finish(d.inboxEvent())
	e.clock.Advance(59 * time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept before the agent's idle sleep passed since its session worked")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("an event after the session's work kept the agent awake")
	}
}

func TestEventsDoNotKeepASandboxAwakeThatWokeForSomethingElse(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("message")
	e.clock.Advance(10*time.Minute - time.Second)
	e.receive()
	e.finish(d.inboxEvent())
	if e.sweep(t, d) {
		t.Fatal("slept before its idle sleep passed")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("an event extended the idle sleep")
	}
}

func TestNoSleepWhileTheInboxHasWork(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.wokeFor("message")
	e.receive()
	ev := d.inboxEvent()
	e.clock.Advance(time.Hour)
	if e.sweep(t, d) {
		t.Fatal("slept while a function runs")
	}
	e.finish(ev)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep after the function's run")
	}

	e = newEnv(t)
	d, _ = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	c := inboxtest.Change(e.agent, 1, inboxtest.Webhook("github", ""))
	c.Loaded = nil
	inboxtest.Commit(t, e.store, e.inbox, e.clock.Now(), c)
	e.clock.Advance(time.Hour)
	if e.sweep(t, d) {
		t.Fatal("slept while an entry has not been loaded yet")
	}
	if err := e.inbox.ReportEntries(e.ctx, e.agent, &linkv1.ReportInboxEntriesRequest{Commit: c.Commit,
		Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", "d1")}}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Hour)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep after the entry was loaded")
	}
}

func TestAnEventDuringASleepDecision(t *testing.T) {
	ready := func(t *testing.T) (*env, *daemon) {
		e := newEnv(t)
		e.commit(1, inboxtest.Webhook("github", "d1"))
		_, d := e.quietAgent(t)
		return e, d
	}
	t.Run("while the daemon is asked for its work", func(t *testing.T) {
		e, d := ready(t)
		ch := e.check()
		req := d.request()
		e.receive()
		d.work(req, &linkv1.Work{})
		if await(t, ch) || e.paused() {
			t.Fatal("slept although an event came during the check")
		}
		d.inboxEvent()
	})
	t.Run("just before the decision holds", func(t *testing.T) {
		e, d := ready(t)
		var cause chan result[string]
		e.runtime.sleeping = func() { cause = async(func() (string, error) { return e.receive(), nil }) }
		ch := e.check()
		d.work(d.request(), &linkv1.Work{})
		if !await(t, ch) {
			t.Fatal("did not sleep")
		}
		want := "wake inbox " + await(t, cause)
		waitFor(t, func() bool { return slices.Equal(e.calls(), []string{"sleep", want}) })
	})
	t.Run("once it holds", func(t *testing.T) {
		e, d := ready(t)
		ch := e.check()
		d.work(d.request(), &linkv1.Work{})
		if !await(t, ch) {
			t.Fatal("did not sleep")
		}
		cause := e.receive()
		d.none(isInboxEvent)
		waitFor(t, func() bool { return slices.Equal(e.calls(), []string{"sleep", "wake inbox " + cause}) })
	})
}

func TestAnEventWakesASandboxThatIsNotThere(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	first := e.receive()
	waitFor(t, func() bool { return slices.Equal(e.wakes(), []string{"wake inbox " + first}) })

	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.finish(d.inboxEvent())
	e.receive()
	e.finish(d.inboxEvent())
	if got := e.wakes(); len(got) != 1 {
		t.Fatalf("an event for a connected daemon asked for %v", got[1:])
	}

	d.cancel()
	waitFor(t, func() bool {
		var gone bool
		e.db.Pool.QueryRow(e.ctx, `SELECT disconnected_since IS NOT NULL FROM gw_links WHERE agent_id = $1`, e.agent).Scan(&gone)
		return gone
	})
	last := e.receive()
	waitFor(t, func() bool { return slices.Equal(e.wakes(), []string{"wake inbox " + first, "wake inbox " + last}) })
}

func TestAnEventThatRunsAgainWakesTheSandbox(t *testing.T) {
	e := newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	_, d := e.quietAgent(t)
	received := e.receive()
	ev := d.inboxEvent()
	if _, err := e.inbox.FinishRun(e.ctx, e.agent, &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(),
		StartedAt: corejson.FormatTime(e.clock.Now()), Error: &linkv1.InboxError{Message: "fetch failed"}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(11 * time.Minute)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("a failed event keeps the sandbox awake")
	}
	queued, err := e.inbox.RerunEvents(e.ctx, e.agent, "github", 1)
	if err != nil || len(queued) != 1 {
		t.Fatalf("rerun = %v, %v", queued, err)
	}
	waitFor(t, func() bool { return slices.Equal(e.calls(), []string{"sleep", "wake inbox " + received}) })
}

func TestWhatTheWakeSweepWakesFor(t *testing.T) {
	sweep := func(e *env, state string) []string {
		t.Helper()
		e.runtime.state = state
		before := len(e.runtime.Calls())
		if err := e.svc.WakeSweep(e.ctx); err != nil {
			t.Fatal(err)
		}
		return e.runtime.Calls()[before:]
	}
	e := newEnv(t)
	c := inboxtest.Change(e.agent, 1, inboxtest.Webhook("github", ""))
	c.Loaded = nil
	inboxtest.Commit(t, e.store, e.inbox, e.clock.Now(), c)
	for state, want := range map[string][]string{"": {"wake inbox"}, "sleeping": {"wake inbox"}, "awake": {}, "lost": {}} {
		if got := sweep(e, state); !slices.Equal(got, want) {
			t.Errorf("for an entry that was never loaded, a sandbox that is %q: %v, want %v", state, got, want)
		}
	}
	oldest := e.receive()
	e.clock.Advance(time.Second)
	e.receive()
	waitFor(t, func() bool { return len(e.runtime.Calls()) == 4 })
	if got := sweep(e, "sleeping"); !slices.Equal(got, []string{"wake inbox " + oldest}) {
		t.Errorf("for two events: %v, want the oldest, %s", got, oldest)
	}
	message, _ := e.queue(e.createSession())
	if got := sweep(e, "sleeping"); !slices.Equal(got, []string{"wake " + message}) {
		t.Errorf("for events and a message: %v, want the message, %s", got, message)
	}

	e = newEnv(t)
	e.commit(1, inboxtest.Webhook("github", "d1"))
	if got := sweep(e, "sleeping"); len(got) != 0 {
		t.Errorf("for an entry without an event: %v", got)
	}
}

func TestTheWakeSweepReachesEveryAgent(t *testing.T) {
	e := newEnv(t)
	const agents = 1200
	for _, sql := range []string{
		`INSERT INTO gw_agent_state SELECT (jsonb_populate_record(a, jsonb_build_object('agent_id', 'agt_' || lpad(n::text, 26, '0'), 'deleted', n % 4 = 0))).*
FROM gw_agent_state a, generate_series(1, $1) n`,
		`INSERT INTO gw_inbox_events (agent_id, name, number, kind, question, status, received_at, size, changed)
SELECT 'agt_' || lpad(n::text, 26, '0'), 'github', 1, 'request', false, 'queued', now(), 1, n FROM generate_series(1, $1) n`,
	} {
		if _, err := e.db.Pool.Exec(e.ctx, sql, agents); err != nil {
			t.Fatal(err)
		}
	}
	e.runtime.state = "sleeping"
	if err := e.svc.WakeSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(slices.Compact(slices.Sorted(slices.Values(e.runtime.woken)))); got != agents*3/4 || len(e.runtime.woken) != got {
		t.Errorf("of %d agents with an event and a quarter of them deleted, %d were woken with %d wakes", agents, got, len(e.runtime.woken))
	}
}

func TestADeliveredAnswerDoesNotKeepTheAgentAwake(t *testing.T) {
	e := newEnv(t)
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	s, q := e.waitingOnQuestion(d)
	ans := e.event("session.question.answered", &s, &corev1.EventData{Data: &corev1.EventData_SessionQuestionAnswered{SessionQuestionAnswered: &corev1.SessionQuestionAnsweredData{
		QuestionId: q, By: "user", Answers: map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{}}}}}})
	ans.ThreadId, ans.TurnId = ptr(projection.MainThread), ptr("trn_1")
	e.append(ans)
	d.append(e.daemonEvent(s, "main", "trn_1", "session.question.asked", &corev1.EventData{Data: &corev1.EventData_SessionQuestionAsked{
		SessionQuestionAsked: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{Id: "q2", Prompt: "?"}}}}}))
	d.acked()
	e.clock.Advance(11 * time.Minute)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("did not sleep while its turn waits on a second question")
	}
}
