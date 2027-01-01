// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func isQueue(f *linkv1.GatewayFrame) bool {
	return len(f.GetSessionChanged().GetSession().GetQueued()) > 0
}
func isRequest(f *linkv1.GatewayFrame) bool { return f.GetRequest() != nil }

func (e *env) check() chan result[bool] {
	return async(func() (bool, error) { return e.svc.SleepCheck(e.ctx, e.agent) })
}

func (e *env) quietAgent(t *testing.T) (string, *daemon) {
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.clock.Advance(11 * time.Minute)
	return s, d
}

func TestSleepWhenQuietThenAMessageAfterStep5(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	req := d.request()
	if req.GetQuery() != linkv1.Query_QUERY_WORK {
		t.Fatalf("request %v, want Work", req)
	}
	d.work(req, &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("a quiet agent did not sleep")
	}
	if !e.paused() || !slices.Equal(e.runtime.Calls(), []string{"sleep"}) {
		t.Fatalf("paused %v calls %v", e.paused(), e.runtime.Calls())
	}
	// A message after step 5 is queued, not delivered, and asks for a wake,
	// which the runtime starts once the pause completes.
	q, _ := e.queue(s)
	d.none(isQueue)
	if got := e.runtime.Calls(); !slices.Equal(got, []string{"sleep", "wake " + q}) {
		t.Fatalf("calls %v", got)
	}
	// A paused agent is not checked again.
	if slept := await(t, e.check()); slept {
		t.Fatal("slept twice")
	}
}

func TestMessageBeforeTheCheck(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	e.queue(s)
	e.clock.Advance(11 * time.Minute)
	if await(t, e.check()) {
		t.Fatal("slept with a message queued")
	}
	d.none(isRequest)
	if e.paused() {
		t.Fatal("delivery paused")
	}
}

func TestAMessageMayWaitBehindATrialForAnyTime(t *testing.T) {
	e := newEnv(t)
	e.runtime.awake(e.clock.Now())
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	q, m := e.queue(s)
	d.next(isQueue)
	asked, turn, head := len(e.runtime.Calls()), ids.New("trn"), e.head().Offset
	for range 60 {
		e.clock.Advance(time.Minute)
		e.beat(d)
		for _, sweep := range []func(context.Context) error{e.svc.SleepSweep, e.svc.WakeSweep, e.svc.HangSweep} {
			if err := sweep(e.ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	if calls := e.runtime.Calls()[asked:]; len(calls) != 0 || e.head().Offset != head {
		t.Fatalf("while the message waited: calls %v, events %v", calls, types(e.events(head)))
	}
	accepted := e.daemonEvent(s, "main", turn, "message.accepted", &corev1.EventData{Data: &corev1.EventData_MessageAccepted{
		MessageAccepted: &corev1.MessageAcceptedData{MessageId: m}}})
	accepted.Cause = &q
	d.append(e.daemonEvent(s, "main", turn, "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user"), Triggers: []*corev1.Trigger{}}}}), accepted)
	d.acked()
}

func TestMessageWhileWaitingForWork(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	req := d.request()
	q, _ := e.queue(s)
	d.next(isQueue)
	d.work(req, &linkv1.Work{})
	if await(t, ch) || e.paused() {
		t.Fatal("slept although a message came while the daemon was asked")
	}
	if got := e.runtime.Calls(); !slices.Equal(got, []string{"wake " + q}) {
		t.Fatalf("calls %v", got)
	}
}

func TestMessageWhileTheSleepIsDecided(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ev, _ := e.queuedEvent(s)
	var queued chan result[int64]
	e.runtime.sleeping = func() {
		queued = async(func() (int64, error) {
			err := e.send(ev)
			return ev.Seq, err
		})
		select {
		case <-queued:
			t.Error("the message was queued while the sleep decision held the log")
		case <-time.After(300 * time.Millisecond):
		}
	}
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("did not sleep")
	}
	await(t, queued)
	if got := e.runtime.Calls(); !slices.Equal(got, []string{"sleep", "wake " + ev.Id}) {
		t.Fatalf("calls %v: want the wake after the sleep", got)
	}
	d.none(isQueue)
}

func TestDaemonFrameBeforeTheReply(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	req := d.request()
	// A child thread's event the daemon forwarded before its reply: the
	// gateway applies it before it reads the reply, and the head moved.
	d.append(&linkv1.Event{Id: ids.New("evt"), Type: "session.thread.started", SessionId: &s, ThreadId: ptr("th_1"),
		Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: corejson.FormatTime(e.clock.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent"}}}})
	d.work(req, &linkv1.Work{})
	if await(t, ch) {
		t.Fatal("slept although an event was appended during the check")
	}
	d.acked()
	if e.paused() || len(e.runtime.Calls()) != 0 {
		t.Fatalf("paused %v calls %v", e.paused(), e.runtime.Calls())
	}
	// The event reset the quiet clock.
	if await(t, e.check()) {
		t.Fatal("slept within the quiet period")
	}
	d.none(isRequest)
}

// TestALateEventStopsTheDecision: a sandbox's clock can be behind, and then the time of an event does not reset the quiet clock.
func TestALateEventStopsTheDecision(t *testing.T) {
	for due, agent := range map[string]func(e *env) (string, *daemon){
		"sleep":  func(e *env) (string, *daemon) { return e.quietAgent(e.t) },
		"update": (*env).ready,
	} {
		t.Run(due, func(t *testing.T) {
			e := newEnv(t)
			s, d := agent(e)
			e.clock.Advance(time.Hour)
			check := e.check()
			req := d.request()
			started := e.event("session.thread.started", &s, storetest.Data("session.thread.started", `{"kind":"subagent"}`))
			started.ThreadId, started.Actor = ptr("th_1"), &corev1.Actor{Kind: "agent"}
			started.OccurredAt = corejson.FormatTime(e.clock.Now().Add(-time.Hour))
			e.append(started)
			d.work(req, &linkv1.Work{})
			if await(t, check) || e.paused() {
				t.Error("slept although a child thread has started")
			}
			d.none(isUpdate)
		})
	}
}

func TestWorkResetsTheQuietClock(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	e.task(d, s, "session.task.started", `{"taskId":"bash_1","kind":"shell"}`)
	e.clock.Advance(11 * time.Minute)
	if await(t, e.check()) {
		t.Fatal("slept with a running task")
	}
	e.task(d, s, "session.task.killed", `{"taskId":"bash_1","reason":"not_running"}`)
	if await(t, e.check()) {
		t.Fatal("slept right after a check that found work")
	}
	d.none(isRequest)
	e.clock.Advance(11 * time.Minute)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{Hold: true})
	if await(t, ch) {
		t.Fatal("slept during a file operation's hold")
	}
	e.clock.Advance(11 * time.Minute)
	ch = e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("did not sleep once quiet")
	}
}

func TestNoWorkAnswerIsNotQuiet(t *testing.T) {
	e := newEnvWith(t, 2*time.Second)
	_, d := e.quietAgent(t)
	ch := e.check()
	d.request()
	if await(t, ch) {
		t.Fatal("slept without a Work answer")
	}
	if e.paused() {
		t.Fatal("delivery paused")
	}
}

func TestRuntimeRefusesTheSleep(t *testing.T) {
	e := newEnv(t)
	_, d := e.quietAgent(t)
	e.runtime.sleepErr = status.Error(codes.FailedPrecondition, "not awake")
	ch := async(func() (bool, error) {
		slept, err := e.svc.SleepCheck(e.ctx, e.agent)
		if err == nil {
			return slept, errors.New("want an error")
		}
		return slept, nil
	})
	d.work(d.request(), &linkv1.Work{})
	if await(t, ch) {
		t.Fatal("slept")
	}
	if e.paused() {
		t.Fatal("delivery_paused committed although the runtime refused the sleep")
	}
}

func TestSleepSweep(t *testing.T) {
	e := newEnv(t)
	_, d := e.quietAgent(t)
	e.runtime.state = "sleeping"
	if err := e.svc.SleepSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	d.none(isRequest)
	e.runtime.state = "awake"
	done := async(func() (bool, error) { return true, e.svc.SleepSweep(e.ctx) })
	d.work(d.request(), &linkv1.Work{})
	await(t, done)
	if !e.paused() {
		t.Fatal("the sweep did not sleep the quiet agent")
	}
}

func (e *env) sweep(t *testing.T, d *daemon) bool {
	t.Helper()
	done := async(func() (bool, error) { return true, e.svc.SleepSweep(e.ctx) })
	for {
		select {
		case f := <-d.frames:
			if r := f.GetRequest(); r != nil {
				d.work(r, &linkv1.Work{})
				await(t, done)
				return e.paused()
			}
			d.held = append(d.held, f)
		case r := <-done:
			if r.err != nil {
				t.Fatal(r.err)
			}
			return e.paused()
		}
	}
}

func (e *env) woke() {
	e.t.Helper()
	e.append(e.event("agent.sandbox.woke", nil, &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{Trigger: "message"}}}))
}

func TestIdleSleepOfTheInstance(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 1800); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(30*time.Minute - time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept before the instance's idle sleep passed")
	}
	if await(t, e.check()) {
		t.Fatal("the check slept before the instance's idle sleep passed")
	}
	d.none(isRequest)
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep once quiet for the instance's idle sleep")
	}
}

func TestIdleSleepNever(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 0); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(48 * time.Hour)
	if e.sweep(t, d) {
		t.Fatal("slept with an idle sleep of never")
	}
	if await(t, e.check()) {
		t.Fatal("the check slept with an idle sleep of never")
	}
	d.none(isRequest)
}

func TestIdleSleepNeverGivenHasNoSleepCheck(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agent_lifecycle SET idle_sleep = NULL WHERE agent_id = $1`, e.agent); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(48 * time.Hour)
	if e.sweep(t, d) {
		t.Fatal("slept with no idle sleep given")
	}
	if await(t, e.check()) {
		t.Fatal("the check slept with no idle sleep given")
	}
	d.none(isRequest)
}

func TestSetIdleSleepRefusals(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, -1); !errors.Is(err, lifecycle.ErrInvalid) {
		t.Fatalf("a negative idle sleep: %v", err)
	}
	if err := e.svc.SetInstanceIdleSleep(e.ctx, ids.New("agt"), 600); !errors.Is(err, lifecycle.ErrNotFound) {
		t.Fatalf("an unknown agent: %v", err)
	}
}

func sandboxEvent(e *env, typ string, data *corev1.EventData) *svcv1.SandboxEvent {
	return &svcv1.SandboxEvent{EventId: ids.New("evt"), Type: typ, Data: data, OccurredAt: corejson.FormatTime(e.clock.Now())}
}

func code(err error) codes.Code { return status.Code(err) }

// TestWhatRanBeforeASleepRunsAfterTheWake: while the sandbox sleeps nobody knows, and nobody asks. After the wake the log says again
// what runs, and what is gone gets its end from the daemon.
func TestWhatRanBeforeASleepRunsAfterTheWake(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.subagent(d, s, "sub_1")
	e.task(d, s, "session.task.started", `{"taskId":"bash_1","kind":"shell"}`)
	e.task(d, s, "session.task.started", `{"taskId":"bash_2","kind":"shell"}`)
	shown := func(want string) {
		t.Helper()
		f, err := projection.LoadView(e.ctx, e.db.Pool, s, math.MaxInt64, e.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		sub, _ := f.Thread("sub_1")
		one, _ := f.Task("bash_1")
		two, _ := f.Task("bash_2")
		got := fmt.Sprintf("sub_1 %s %s, bash_1 %s %s, bash_2 %s %s", sub.State, sub.GetReason(), one.State, one.GetReason(), two.State, two.GetReason())
		for _, w := range f.Summary().Background {
			got += fmt.Sprintf(", %s %d of %d", w.Kind, *w.Running, w.Total)
		}
		if got != want {
			t.Errorf("shown\n%s, want\n%s", got, want)
		}
	}
	const runs = "sub_1 running , bash_1 running , bash_2 running , subagent 1 of 1, shell 2 of 2"
	shown(runs)
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.slept", storetest.Data("agent.sandbox.slept", `{}`))); err != nil {
		t.Fatal(err)
	}
	d.none(isRequest)
	d.cancel()
	const asleep = "sub_1 unknown sandbox_asleep, bash_1 unknown sandbox_asleep, bash_2 unknown sandbox_asleep, subagent 0 of 1, shell 0 of 2"
	shown(asleep)
	e.clock.Advance(time.Hour)
	shown(asleep)
	if err := e.svc.StageWake(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.woke", storetest.Data("agent.sandbox.woke", `{"trigger":"message"}`))); err != nil {
		t.Fatal(err)
	}
	shown(asleep)
	d, _ = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	shown(runs)
	e.task(d, s, "session.task.killed", `{"taskId":"bash_2","reason":"not_running"}`)
	shown("sub_1 running , bash_1 running , bash_2 killed not_running, subagent 1 of 1, shell 1 of 2")
	d.none(isRequest)
}

func TestStagedWakeAtHello(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	await(t, ch)
	q, m := e.queue(s)

	// The runtime pauses the sandbox and appends slept; the frozen
	// daemon keeps its link.
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.slept",
		&corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}})); err != nil {
		t.Fatal(err)
	}
	// The resumed daemon, still connected, or connected again before the
	// wake finished: StageWake fences its link, and the Hello that follows
	// appends the staged event.
	head := e.head().Offset
	woke := sandboxEvent(e, "agent.sandbox.woke", &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{Trigger: "message"}}})
	woke.Cause = &q
	if err := e.svc.StageWake(e.ctx, e.agent, woke); err != nil {
		t.Fatal(err)
	}
	if e.head().Offset != head {
		t.Fatal("StageWake appended")
	}
	if err := d.ended(); code(err) != codes.Aborted {
		t.Fatalf("the resumed daemon's link ended with %v", err)
	}
	_, w := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	evs := e.events(head)
	if !slices.Equal(types(evs), []string{"agent.sandbox.woke"}) || evs[0].Id != woke.GetEventId() || *evs[0].Cause != q {
		t.Fatalf("events at Hello %v", types(evs))
	}
	if e.paused() {
		t.Fatal("Hello did not clear delivery_paused")
	}
	if got := w.GetSessions()[0].GetQueued(); len(got) != 1 || got[0].GetMessage().GetId() != m {
		t.Fatalf("Welcome queued %v", got)
	}
	// A retried StageWake of the appended event stages nothing.
	if err := e.svc.StageWake(e.ctx, e.agent, woke); err != nil {
		t.Fatal(err)
	}
	e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if got := e.events(head); len(got) != 1 {
		t.Fatalf("events %v", types(got))
	}

	// A rollback is staged the same way, with the daemon connected before
	// the stage; Welcome names it as each session's sandbox change, not
	// noticed.
	d3, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	head = e.head().Offset
	rb := sandboxEvent(e, "agent.sandbox.rolled_back", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRolledBack{AgentSandboxRolledBack: &corev1.AgentSandboxRolledBackData{SnapshotAt: corejson.FormatTime(e.clock.Now())}}})
	if err := e.svc.StageWake(e.ctx, e.agent, rb); err != nil {
		t.Fatal(err)
	}
	if err := d3.ended(); code(err) != codes.Aborted {
		t.Fatalf("the connected daemon's link ended with %v", err)
	}
	_, w = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if evs := e.events(head); !slices.Equal(types(evs), []string{"agent.sandbox.rolled_back"}) {
		t.Fatalf("events at Hello %v", types(evs))
	}
	if c := w.GetSessions()[0].GetSandboxChange(); c.GetEventId() != rb.GetEventId() || c.GetReason() != "rolled_back" || c.GetNoticed() {
		t.Fatalf("sandbox change %v", c)
	}
	if err := e.svc.StageWake(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.slept", nil)); !errors.Is(err, lifecycleErrInvalid) {
		t.Fatalf("staging slept: %v", err)
	}
}

func TestAWakeThatIsNotInTheLogYetIsNotQuiet(t *testing.T) {
	e := newEnv(t)
	_, d := e.quietAgent(t)
	head := e.head().Offset
	woke := e.event("agent.sandbox.woke", nil, storetest.Data("agent.sandbox.woke", `{"trigger":"exec"}`))
	woke.AgentId = e.agent
	if _, err := projection.StageWake(e.ctx, e.db.Pool, woke); err != nil {
		t.Fatal(err)
	}
	if await(t, e.check()) {
		t.Fatal("slept before the log had its woke")
	}
	d.none(isRequest)

	d.cancel()
	d, _ = e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if evs := types(e.events(head)); !slices.Equal(evs, []string{"agent.sandbox.woke"}) {
		t.Fatalf("events at Hello %v", evs)
	}
	e.clock.Advance(11 * time.Minute)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("did not sleep once the log had its woke")
	}
}

func TestLostEndsOpenTurns(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	q, m := e.queue(s)
	turn := ids.New("trn")
	now := corejson.FormatTime(e.clock.Now())
	d.append(
		&linkv1.Event{Id: ids.New("evt"), Type: "session.turn.started", SessionId: &s, ThreadId: ptr("main"), TurnId: &turn, Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now,
			Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user"), Triggers: []*corev1.Trigger{}}}}},
		&linkv1.Event{Id: ids.New("evt"), Type: "message.accepted", SessionId: &s, ThreadId: ptr("main"), TurnId: &turn, Actor: &corev1.Actor{Kind: "user"}, OccurredAt: now, Cause: &q,
			Data: &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: m}}}},
	)
	d.acked()
	epoch := e.head().Epoch
	head := e.head().Offset
	lost := sandboxEvent(e, "agent.sandbox.lost", &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}})
	seq, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, lost)
	if err != nil {
		t.Fatal(err)
	}
	if e.head().Epoch <= epoch {
		t.Fatal("lost did not raise the epoch")
	}
	if err := d.ended(); code(err) != codes.Aborted {
		t.Fatalf("the lost daemon's link ended with %v", err)
	}
	evs := e.events(head)
	if !slices.Equal(types(evs), []string{"agent.sandbox.lost", "session.turn.ended"}) || evs[0].Seq != seq {
		t.Fatalf("events %v", types(evs))
	}
	end := evs[1]
	if te := end.GetData().GetSessionTurnEnded(); te.GetOutcome() != "interrupted" || te.GetReason() != "sandbox_lost" || *end.Cause != lost.GetEventId() || *end.TurnId != turn {
		t.Fatalf("end %v cause %v", te, *end.Cause)
	}
	again, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, lost)
	if err != nil || again != seq || len(e.events(head)) != 2 {
		t.Fatalf("retry: %d %v, events %v", again, err, types(e.events(head)))
	}
}

func TestRebootedFencesAndRecreatedCarriesTheRequester(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	rb := sandboxEvent(e, "agent.sandbox.rebooted", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "daemon_hung"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rb); err != nil {
		t.Fatal(err)
	}
	if err := d.ended(); code(err) != codes.Aborted {
		t.Fatalf("the hung daemon's link ended with %v", err)
	}
	_, w := e.connect("inst-2", linkv1.Start_START_REBOOT)
	if w.GetReboot().GetEventId() != rb.GetEventId() {
		t.Fatalf("reboot %v", w.GetReboot())
	}
	bad := sandboxEvent(e, "agent.sandbox.rebooted", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "nap"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, bad); !errors.Is(err, lifecycleErrInvalid) {
		t.Fatalf("a bad reason: %v", err)
	}

	rc := sandboxEvent(e, "agent.sandbox.recreated", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rc); !errors.Is(err, lifecycleErrInvalid) {
		t.Fatalf("recreated with no requester: %v", err)
	}
	rc.Requester = &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rc); err != nil {
		t.Fatal(err)
	}
	evs := e.events(0)
	last := evs[len(evs)-1]
	if last.GetActor().GetKind() != "user" {
		t.Fatalf("recreated actor %v", last.GetActor())
	}
	st, err := projection.SessionState(e.ctx, e.db.Pool, s, 0)
	if err != nil || st.GetSandboxChange().GetReason() != "recreated" {
		t.Fatalf("sandbox change %v %v", st.GetSandboxChange(), err)
	}
}

func TestResumeDeliveryAfterAFailedPause(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	await(t, ch)
	_, m := e.queue(s)
	d.none(isQueue)
	if err := e.svc.ResumeDelivery(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	if e.paused() {
		t.Fatal("still paused")
	}
	if err := d.ended(); err == nil {
		t.Fatal("the link stayed open")
	}
	_, w := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if got := w.GetSessions()[0].GetQueued(); len(got) != 1 || got[0].GetMessage().GetId() != m {
		t.Fatalf("Welcome queued %v", got)
	}
}

func (e *env) beat(d *daemon) {
	e.t.Helper()
	d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
	waitFor(e.t, func() bool {
		var heard time.Time
		e.db.Pool.QueryRow(e.ctx, `SELECT last_heard FROM gw_links WHERE agent_id = $1`, e.agent).Scan(&heard)
		return heard.Equal(e.clock.Now())
	})
}

func (e *env) look() {
	e.t.Helper()
	if err := e.svc.HangSweep(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// pass lets time go by with a hang sweep at its beginning and after every minute, but none at its end.
func (e *env) pass(d time.Duration) {
	e.t.Helper()
	for e.look(); d > time.Minute; d -= time.Minute {
		e.clock.Advance(time.Minute)
		e.look()
	}
	e.clock.Advance(d)
}

func TestHangSweepAsksForAReboot(t *testing.T) {
	e := newEnv(t)
	e.runtime.awake(e.clock.Now())
	e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 0 {
		t.Fatalf("a live link: %v %v", err, e.runtime.Calls())
	}
	e.pass(3 * time.Minute)
	e.runtime.state = "sleeping"
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 0 {
		t.Fatalf("a sandbox the runtime does not hold awake: %v %v", err, e.runtime.Calls())
	}
	e.runtime.state = "awake"
	if err := e.svc.HangSweep(e.ctx); err != nil || !slices.Equal(e.runtime.Calls(), []string{"reboot daemon_hung"}) {
		t.Fatalf("silent link: %v %v", err, e.runtime.Calls())
	}
	// The runtime's reboot closes the link and starts the sandbox again; the
	// new daemon gets the disconnected threshold from then to connect.
	rb := sandboxEvent(e, "agent.sandbox.rebooted", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRebooted{AgentSandboxRebooted: &corev1.AgentSandboxRebootedData{Reason: "daemon_hung"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rb); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var n int
		e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM gw_links WHERE agent_id = $1 AND disconnected_since IS NOT NULL`, e.agent).Scan(&n)
		return n == 1
	})
	e.runtime.awake(e.clock.Now())
	e.pass(time.Minute)
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 1 {
		t.Fatalf("rebooted again within the threshold: %v %v", err, e.runtime.Calls())
	}
	e.pass(5 * time.Minute)
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 2 {
		t.Fatalf("a daemon that never came back: %v %v", err, e.runtime.Calls())
	}
}

// TestHangSweepAfterAWakeWithNoHello: a sandbox woke from a sleep the
// gateway decided, and its daemon never says Hello. The sleep decision does
// not exempt it: the daemon is hung once the disconnected threshold has
// passed since the wake.
func TestHangSweepAfterAWakeWithNoHello(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	ch := e.check()
	d.work(d.request(), &linkv1.Work{})
	if !await(t, ch) {
		t.Fatal("the agent did not sleep")
	}
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, sandboxEvent(e, "agent.sandbox.slept",
		&corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}})); err != nil {
		t.Fatal(err)
	}
	d.cancel()
	e.clock.Advance(time.Hour)
	q, _ := e.queue(s)
	woke := sandboxEvent(e, "agent.sandbox.woke", &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{Trigger: "message"}}})
	woke.Cause = &q
	if err := e.svc.StageWake(e.ctx, e.agent, woke); err != nil {
		t.Fatal(err)
	}
	e.runtime.awake(e.clock.Now())
	if !e.paused() {
		t.Fatal("delivery is not paused before the Hello")
	}
	calls := len(e.runtime.Calls())
	e.pass(5 * time.Minute)
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != calls {
		t.Fatalf("rebooted within the threshold of the wake: %v %v", err, e.runtime.Calls())
	}
	e.clock.Advance(time.Second)
	if err := e.svc.HangSweep(e.ctx); err != nil || !slices.Equal(e.runtime.Calls()[calls:], []string{"reboot daemon_hung"}) {
		t.Fatalf("a woken daemon that never said Hello: %v %v", err, e.runtime.Calls())
	}
}

// TestStopForAHungDaemon: the runtime stops a sandbox whose daemon stayed
// hung. The append ends the open main turn, pauses delivery and drops the
// staged wake; a refusal does neither.
func TestStopForAHungDaemon(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	d.append(e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
		SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
	d.acked()
	refused := sandboxEvent(e, "agent.sandbox.failed", &corev1.EventData{Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "refused", Message: "no"}}})
	head := e.head().Offset
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, refused); err != nil {
		t.Fatal(err)
	}
	if got := types(e.events(head)); !slices.Equal(got, []string{"agent.sandbox.failed"}) || e.paused() {
		t.Fatalf("a refusal appended %v, paused %v", got, e.paused())
	}
	woke := sandboxEvent(e, "agent.sandbox.woke", &corev1.EventData{Data: &corev1.EventData_AgentSandboxWoke{AgentSandboxWoke: &corev1.AgentSandboxWokeData{Trigger: "message"}}})
	if err := e.svc.StageWake(e.ctx, e.agent, woke); err != nil {
		t.Fatal(err)
	}
	bad := sandboxEvent(e, "agent.sandbox.failed", &corev1.EventData{Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "tired"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, bad); !errors.Is(err, lifecycle.ErrInvalid) {
		t.Fatalf("an unknown reason: %v", err)
	}
	stop := sandboxEvent(e, "agent.sandbox.failed", &corev1.EventData{Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "daemon_hung", Message: "the daemon stayed hung"}}})
	head = e.head().Offset
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, stop); err != nil {
		t.Fatal(err)
	}
	evs := e.events(head)
	if got := types(evs); !slices.Equal(got, []string{"agent.sandbox.failed", "session.turn.ended"}) {
		t.Fatalf("a stop appended %v", got)
	}
	if end := storetest.JSON(evs[1].Data); !strings.Contains(end, `"interrupted"`) || !strings.Contains(end, `"daemon_hung"`) || *evs[1].Cause != stop.GetEventId() {
		t.Fatalf("the turn's end %s", evs[1].Data)
	}
	if !e.paused() {
		t.Fatal("delivery not paused after the stop")
	}
	if staged, err := e.facts().Staged(); err != nil || staged != nil {
		t.Fatalf("the staged wake stayed: %v %v", staged, err)
	}
	if err := d.ended(); code(err) != codes.Aborted {
		t.Fatalf("the hung daemon's link ended with %v", err)
	}
	e.checkRebuild()
}

// TestAStopCountsWhenNoDaemonComesBack: the turn that a stop asked to end is ended as stopped by the gateway, also when
// no daemon had taken the stop yet; that one stays queued for the daemon that comes one day.
func TestAStopCountsWhenNoDaemonComesBack(t *testing.T) {
	gone := map[string]*corev1.EventData{
		"agent.sandbox.lost":   {Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}},
		"agent.sandbox.failed": {Data: &corev1.EventData_AgentSandboxFailed{AgentSandboxFailed: &corev1.AgentSandboxFailedData{Reason: "daemon_hung"}}},
	}
	for typ, data := range gone {
		for _, taken := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, taken %v", typ, taken), func(t *testing.T) {
				e := newEnv(t)
				s := e.createSession()
				d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
				d.append(e.daemonEvent(s, "main", "trn_1", "session.turn.started", &corev1.EventData{Data: &corev1.EventData_SessionTurnStarted{
					SessionTurnStarted: &corev1.SessionTurnStartedData{Origin: ptr("user")}}}))
				d.acked()
				stop := e.event("message.queued", &s, &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{
					Message: &corev1.Message{Id: "msg_stop", Kind: "user.stop", Content: &corev1.Message_Stop{Stop: &corev1.StopContent{}}}}}})
				e.append(stop)
				by := stop.Id
				if taken {
					accepted := e.daemonEvent(s, "main", "trn_1", "message.accepted", &corev1.EventData{Data: &corev1.EventData_MessageAccepted{
						MessageAccepted: &corev1.MessageAcceptedData{MessageId: "msg_stop"}}})
					accepted.Actor, accepted.Cause = &corev1.Actor{Kind: "user", Id: ptr("usr_1")}, &stop.Id
					d.append(accepted)
					d.acked()
					by = accepted.Id
				}
				head := e.head().Offset
				if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, sandboxEvent(e, typ, data)); err != nil {
					t.Fatal(err)
				}
				evs := e.events(head)
				if !slices.Equal(types(evs), []string{typ, "session.turn.ended"}) {
					t.Fatalf("events %v", types(evs))
				}
				if te := evs[1].GetData().GetSessionTurnEnded(); te.GetOutcome() != "stopped" || te.Reason != nil || *evs[1].Cause != by || evs[1].GetActor().GetId() != "usr_1" {
					t.Fatalf("the turn's end %s, caused by %s, of %s; want it stopped by %s", evs[1].Data, *evs[1].Cause, evs[1].Actor, by)
				}
				e.checkRebuild()
			})
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDaemonEventBetweenTheStep2Reads(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	thread := "th_1"
	child := func(typ string, data *corev1.EventData) *corev1.Event {
		ev := e.event(typ, &s, data)
		ev.ThreadId = &thread
		ev.Actor = &corev1.Actor{Kind: "agent"}
		return ev
	}
	e.clock.Advance(-11 * time.Minute)
	e.append(child("session.thread.started", &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "subagent"}}}))
	e.clock.Advance(11 * time.Minute)
	// The child thread ends, which will trigger a harness turn, while the
	// check reads the log's head and the projection.
	e.hookMu.Lock()
	e.headHook = func() {
		e.append(child("session.thread.ended", &corev1.EventData{Data: &corev1.EventData_SessionThreadEnded{SessionThreadEnded: &corev1.SessionThreadEndedData{Outcome: "completed"}}}))
	}
	e.hookMu.Unlock()
	ch := e.check()
	select {
	case r := <-ch:
		if r.err != nil || r.v {
			t.Fatalf("slept %v, %v: the thread's end did not reset the quiet clock", r.v, r.err)
		}
	case <-d.frames:
		t.Fatal("a Work request after the quiet clock was reset")
	case <-time.After(wait):
		t.Fatal("no result")
	}
	if e.paused() {
		t.Fatal("delivery paused")
	}
}

func TestWakeSweepAsksAgain(t *testing.T) {
	e := newEnv(t)
	s := e.createSession()
	e.runtime.state = "sleeping"
	e.runtime.mu.Lock()
	e.runtime.wakeErr = status.Error(codes.Unavailable, "the runtime is restarting")
	e.runtime.mu.Unlock()
	q, _ := e.queue(s)
	e.queue(s)
	e.runtime.mu.Lock()
	e.runtime.wakeErr = nil
	e.runtime.mu.Unlock()
	if err := e.svc.WakeSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	calls := e.runtime.Calls()
	if got := calls[len(calls)-1]; got != "wake "+q || len(calls) != 3 {
		t.Fatalf("calls %v: want a wake caused by the oldest queued message", calls)
	}
	if got := e.runtime.Retries(); len(got) != 1 || got[0] != q {
		t.Fatalf("retries %v: only the sweep's wake is a retry, which a refused sandbox ignores", got)
	}
	// An awake sandbox is not woken; one with no record yet is.
	e.runtime.state = "awake"
	if err := e.svc.WakeSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 3 {
		t.Fatalf("an awake agent: %v %v", err, e.runtime.Calls())
	}
	e.runtime.state = ""
	if err := e.svc.WakeSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 4 {
		t.Fatalf("an agent with no sandbox: %v %v", err, e.runtime.Calls())
	}
}

func TestHangSweepGivesARecreatedSandboxTime(t *testing.T) {
	e := newEnv(t)
	e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	// The sandbox is lost while awake: the link is fenced.
	lost := sandboxEvent(e, "agent.sandbox.lost", &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, lost); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var n int
		e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM gw_links WHERE agent_id = $1 AND disconnected_since IS NOT NULL`, e.agent).Scan(&n)
		return n == 1
	})
	// Recreated an hour later: the new daemon has not connected yet.
	e.clock.Advance(time.Hour)
	rc := sandboxEvent(e, "agent.sandbox.recreated", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}})
	rc.Requester = &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rc); err != nil {
		t.Fatal(err)
	}
	e.runtime.awake(e.clock.Now())
	e.pass(time.Minute)
	if err := e.svc.HangSweep(e.ctx); err != nil || len(e.runtime.Calls()) != 0 {
		t.Fatalf("rebooted a sandbox just recreated: %v %v", err, e.runtime.Calls())
	}
	e.pass(5 * time.Minute)
	if err := e.svc.HangSweep(e.ctx); err != nil || !slices.Equal(e.runtime.Calls(), []string{"reboot daemon_hung"}) {
		t.Fatalf("a recreated daemon that never connected: %v %v", err, e.runtime.Calls())
	}
}

// While the gateway cannot look or cannot hear, silence says nothing about a daemon.
func TestAGapOfTheSweepsGivesADaemonItsTimeAgain(t *testing.T) {
	fails := func(e *env) {
		e.clock.Advance(time.Minute)
		ctx, cancel := context.WithTimeout(e.ctx, 50*time.Millisecond)
		defer cancel()
		if err := e.svc.HangSweep(ctx); err == nil {
			e.t.Fatal("the sweep went through")
		}
	}
	for name, gap := range map[string]func(e *env, d *daemon){
		"the gateway was away": func(e *env, _ *daemon) { e.clock.Advance(10 * time.Minute) },
		"the machine stood still": func(e *env, _ *daemon) {
			e.pass(time.Minute)
			e.clock.Advance(3 * time.Minute)
		},
		"the database was away": func(e *env, d *daemon) {
			e.pass(time.Minute)
			err := pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(e.ctx, `LOCK TABLE gw_links`); err != nil {
					return err
				}
				d.send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}})
				waitFor(e.t, func() (waits bool) {
					tx.QueryRow(e.ctx, `SELECT count(*) > 0 FROM pg_locks WHERE relation = 'gw_links'::regclass AND NOT granted`).Scan(&waits)
					return waits
				})
				for range 3 {
					fails(e)
				}
				return nil
			})
			if err != nil {
				e.t.Fatal(err)
			}
		},
		"the runtime was away": func(e *env, _ *daemon) {
			e.pass(time.Minute)
			e.runtime.listErr = errors.New("no answer")
			for range 3 {
				fails(e)
			}
			e.runtime.listErr = nil
		},
	} {
		for comes, want := range map[bool][]string{true: nil, false: {"reboot daemon_hung"}} {
			t.Run(fmt.Sprintf("%s, the daemon comes back: %v", name, comes), func(t *testing.T) {
				e := newEnv(t)
				e.runtime.awake(e.clock.Now())
				d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
				gap(e, d)
				e.pass(2 * time.Minute)
				if comes {
					e.beat(d)
				}
				e.look()
				if calls := e.runtime.Calls(); len(calls) != 0 {
					t.Fatalf("within two minutes after the first look: %v", calls)
				}
				e.clock.Advance(time.Second)
				e.look()
				if calls := e.runtime.Calls(); !slices.Equal(calls, want) {
					t.Fatalf("after them: %v, want %v", calls, want)
				}
			})
		}
	}
}

// A daemon that does not answer holds up the sleep sweep alone.
func TestNoSweepWaitsForAnother(t *testing.T) {
	e := newEnv(t)
	s, d := e.quietAgent(t)
	svc := lifecycle.New(lifecycle.Options{Store: e.store, Pool: e.db.Pool, Link: e.link, Runtime: e.runtime, Now: e.clock.Now,
		WorkDeadline: time.Hour, Sweep: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(e.ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		svc.Run(ctx)
	}()
	d.request()
	q, _ := e.queue(s)
	e.runtime.sleeps()
	waitFor(t, func() bool { return slices.Contains(e.runtime.Retries(), q) })
	cancel()
	<-ended
}

func TestOwnIdleSleepOverridesTheInstance(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	d, _ := e.connect("inst-1", linkv1.Start_START_FIRST_BOOT)
	e.woke()
	if err := e.svc.SetInstanceIdleSleep(e.ctx, e.agent, 1800); err != nil {
		t.Fatal(err)
	}
	own := int32(400)
	if err := projection.SetOwnIdleSleep(e.ctx, e.db.Pool, e.agent, &own); err != nil {
		t.Fatal(err)
	}
	if got := e.facts().IdleSleep; got != own {
		t.Fatalf("idle sleep with the agent's own set %d", got)
	}
	e.clock.Advance(399 * time.Second)
	if e.sweep(t, d) {
		t.Fatal("slept before the agent's own idle sleep passed")
	}
	e.clock.Advance(time.Second)
	if !e.sweep(t, d) {
		t.Fatal("did not sleep once quiet for the agent's own idle sleep")
	}
	if err := projection.SetOwnIdleSleep(e.ctx, e.db.Pool, e.agent, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.facts().IdleSleep; got != 1800 {
		t.Fatalf("idle sleep after removing the agent's own %d", got)
	}
}
