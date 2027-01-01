// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// appendWith returns the events of the first Append frame that carries the
// event id.
func appendWith(e *env, id string) []*linkv1.Event {
	e.t.Helper()
	for _, f := range e.gw.Frames() {
		evs := f.GetAppend().GetEvents()
		if slices.ContainsFunc(evs, func(ev *linkv1.Event) bool { return ev.GetId() == id }) {
			return evs
		}
	}
	e.t.Fatalf("no Append carries %s", id)
	return nil
}

func noticeOf(ev *linkv1.Event) string {
	return ev.GetData().GetMessageQueued().GetMessage().GetSystem().GetText()
}

func wantWords(t *testing.T, text string, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(text, w) {
			t.Fatalf("notice %q lacks %q", text, w)
		}
	}
}

func (e *env) inherited(id string) string { return id + "-" + e.d.instance }

// after returns the session's log lines after the event with id.
func after(e *env, sid, id string) []string {
	var out []string
	seen := false
	for _, l := range e.gw.Log() {
		if seen && l.Event.GetSessionId() == sid {
			out = append(out, l.String())
		}
		if l.Event.GetId() == id {
			seen = true
		}
	}
	return out
}

// TestPlannedExitWithAcks: a planned restart ends the open main turn
// interrupted (daemon_restart) with its notice in one Append, forwards
// nothing more from that session, takes no queued message, and exits with
// ErrRestart once the frames are acknowledged. The next process continues
// the turn; a planned restart of the continuation writes no second notice.
func TestPlannedExitWithAcks(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	bg := true
	a.Emit(on("bg1", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}),
		on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "sh1", Kind: "shell"}))
	e.gw.WaitLog("ses_1", "session.task.started main")
	first := findEvent(e, "session.turn.started", "main")
	// An idle session has nothing to end.
	e.gw.OpenSession("ses_2", "")
	e.settle()

	e.gw.HoldAcks(true)
	e.d.Restart()
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_restart summary=null")
	end := findEvent(e, "session.turn.ended", "main")
	if end.GetActor().GetKind() != "system" || end.GetTurnId() != first.GetTurnId() || end.Cause != nil {
		t.Fatalf("end %v", end)
	}
	evs := appendWith(e, end.GetId())
	if len(evs) != 2 || evs[1].GetType() != "message.queued" || evs[1].GetCause() != end.GetId() {
		t.Fatalf("the end's Append %v", evs)
	}
	wantWords(t, noticeOf(evs[1]), "daemon restart", "14:02", "subagent bg1", "shell sh1", "Check the current state")

	// Exiting: nothing more from the ended session's adapter, and no queued
	// message is taken.
	a.Emit(textMessage("main", "late"), turnEnded(types.OutcomeCompleted))
	m := e.gw.UserText("ses_1", "after the exit began")
	e.noCall(a)
	if !e.runningStill() {
		t.Fatal("exited before the acks")
	}
	e.gw.HoldAcks(false)
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	if got := after(e, "ses_1", evs[1].GetId()); !slices.Equal(got, []string{"message.queued user.text after the exit began"}) {
		t.Fatalf("after the end: %v", got)
	}
	if !a.Closed() {
		t.Fatal("the adapter is open after the exit")
	}
	for _, l := range e.gw.Log() {
		if l.ByDaemon && l.Event.GetSessionId() == "ses_2" {
			t.Fatalf("the idle session got %v", l)
		}
	}

	// The next process continues the turn with the notice first.
	e.boot(linkv1.Start_START_RESTART)
	a2 := e.op.Next(t)
	if a2.Opts.Conversation == nil || *a2.Opts.Conversation != "hs_1" {
		t.Fatalf("reopened with %+v", a2.Opts)
	}
	c := a2.NextCall(t)
	if !slices.Equal(c.IDs(), []string{e.inherited(evs[1].GetData().GetMessageQueued().GetMessage().GetId()), e.inherited(m)}) {
		t.Fatalf("continuation %v", c.IDs())
	}
	if n := len(notices(e, "ses_1")); n != 1 {
		t.Fatalf("%d notices after the restart", n)
	}
	c.Return(nil)
	a2.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "session.turn.started main origin=user continues")

	// The continuation is interrupted by the same cause: no second notice.
	e.d.Restart()
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	cont := findEvent(e, "session.turn.ended", "main")
	if cont.GetData().GetSessionTurnEnded().GetReason() != "daemon_restart" || len(appendWith(e, cont.GetId())) != 1 {
		t.Fatalf("the continuation's end %v", cont)
	}
	if n := len(notices(e, "ses_1")); n != 1 {
		t.Fatalf("%d notices after a second restart", n)
	}
}

// TestPlannedExitWithoutAcks: when the link is down, the planned exit waits
// 30 s on the daemon's clock and exits as a crash; the next process then
// writes the end (daemon_crash) and queues the notice. When the end was
// appended but its ack never came, the next process finds it continued and
// queues nothing.
func TestPlannedExitWithoutAcks(t *testing.T) {
	t.Run("link down", func(t *testing.T) {
		e := newEnv(t, fakeadapter.AllCaps)
		e.running("ses_1")
		e.settle()
		e.gw.SetDown(true)
		e.gw.Wait(func() bool { return !e.gw.Connected() })
		e.d.Restart()
		e.sync()
		e.clk.Advance(PlannedExitWait - time.Second)
		if !e.runningStill() {
			t.Fatal("exited before the wait ran out")
		}
		if err := e.exited(time.Second); !errors.Is(err, ErrAckTimeout) {
			t.Fatalf("Run returned %v", err)
		}
		if findEvent(e, "session.turn.ended", "main") != nil {
			t.Fatal("an end was appended while the link was down")
		}
		e.gw.SetDown(false)
		e.boot(linkv1.Start_START_CRASH)
		e.settle()
		end := findEvent(e, "session.turn.ended", "main")
		if end.GetData().GetSessionTurnEnded().GetReason() != "daemon_crash" {
			t.Fatalf("end %v", end)
		}
		e.op.Next(t).NextCall(t)
		if ns := notices(e, "ses_1"); len(ns) != 1 || ns[0].GetCause() != end.GetId() {
			t.Fatalf("notices %v", ns)
		}
	})
	t.Run("acks withheld", func(t *testing.T) {
		e := newEnv(t, fakeadapter.AllCaps)
		e.running("ses_1")
		e.settle()
		e.gw.HoldAcks(true)
		e.d.Restart()
		e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_restart summary=null")
		if err := e.exited(10 * time.Second); !errors.Is(err, ErrAckTimeout) {
			t.Fatalf("Run returned %v", err)
		}
		e.gw.HoldAcks(false)
		e.boot(linkv1.Start_START_CRASH)
		e.op.Next(t).NextCall(t)
		if n := len(notices(e, "ses_1")); n != 1 {
			t.Fatalf("%d notices", n)
		}
		if mt := e.gw.MainTurn("ses_1"); mt.GetEnd().GetReason() != "daemon_restart" || !mt.GetContinued() {
			t.Fatalf("main turn %v", mt)
		}
	})
}

// TestRebootRecovery: after a reboot the new daemon ends each open main
// turn interrupted for the reboot's reason, caused by the rebooted event,
// with the continuation notice in the same Append when due, and continues
// it in the same conversation. With no notice due it writes the end alone
// and starts nothing. A cold boot nothing recorded is recorded by the
// daemon itself, once.
func TestRebootRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record string // the runtime's reboot reason; "" when nothing records it
		reason string
	}{
		{"daemon_hung", "daemon_hung", "daemon_hung"},
		{"cold_boot", "cold_boot", "cold_boot"},
		{"cold boot only the daemon sees", "", "cold_boot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, due := range []bool{true, false} {
				t.Run(fmt.Sprintf("continuation due %v", due), func(t *testing.T) {
					testReboot(t, tc.record, tc.reason, due)
				})
			}
		})
	}
}

func testReboot(t *testing.T, record, reason string, due bool) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.sync()
	e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	c := a.NextCall(t)
	origin := types.OriginUser
	if !due {
		// A harness-origin turn is never continued.
		origin = types.OriginHarness
	}
	a.Emit(threadStarted("hs_1"), turnStarted(origin))
	c.Return(nil)
	e.gw.WaitLog("ses_1", "session.turn.started main origin="+string(origin))
	turn := findEvent(e, "session.turn.started", "main").GetTurnId()
	e.settle()
	opened := len(e.op.Opened())

	e.stop()
	var rebooted string
	if record != "" {
		rebooted = e.gw.Reboot(record)
	}
	// The harness does not open yet: the end and its notice are written at
	// the first Welcome, without waiting for the reopened conversation.
	gate := make(chan struct{})
	e.op.SetGate(gate)
	e.boot(linkv1.Start_START_REBOOT)
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted "+reason+" summary=null")
	e.settle()
	if want := map[bool]int{true: 2, false: 1}[due]; len(appendWith(e, findEvent(e, "session.turn.ended", "main").GetId())) != want {
		t.Fatalf("the end's Append before the reopen has %d events, want %d", len(appendWith(e, findEvent(e, "session.turn.ended", "main").GetId())), want)
	}
	e.op.SetGate(nil)
	close(gate)
	var daemonReboots []string
	for _, l := range e.gw.Log() {
		if l.Type() == "agent.sandbox.rebooted" && l.ByDaemon {
			daemonReboots = append(daemonReboots, l.Event.GetId())
		}
	}
	if record == "" {
		if len(daemonReboots) != 1 {
			t.Fatalf("the daemon recorded %d reboots", len(daemonReboots))
		}
		rebooted = daemonReboots[0]
		if ev := appendWith(e, rebooted); len(ev) != 1 || ev[0].GetData().GetAgentSandboxRebooted().GetReason() != "cold_boot" || ev[0].GetActor().GetKind() != "system" {
			t.Fatalf("the cold boot %v", ev)
		}
	} else if len(daemonReboots) != 0 {
		t.Fatalf("the daemon recorded a reboot the runtime recorded")
	}
	end := findEvent(e, "session.turn.ended", "main")
	if end.GetTurnId() != turn || end.GetCause() != rebooted || end.GetActor().GetKind() != "system" {
		t.Fatalf("end %v", end)
	}
	evs := appendWith(e, end.GetId())
	if !due {
		if len(evs) != 1 || len(notices(e, "ses_1")) != 0 {
			t.Fatalf("the end's Append %v", evs)
		}
		// Nothing to continue: no harness is started.
		time.Sleep(30 * time.Millisecond)
		if n := len(e.op.Opened()); n != opened {
			t.Fatalf("%d adapters opened", n-opened)
		}
	} else {
		a2 := e.op.Next(t)
		if a2.Opts.Conversation == nil || *a2.Opts.Conversation != "hs_1" {
			t.Fatalf("reopened with %+v", a2.Opts)
		}
		c2 := a2.NextCall(t)
		evs = appendWith(e, end.GetId())
		if len(evs) != 2 || evs[1].GetType() != "message.queued" || evs[1].GetCause() != end.GetId() {
			t.Fatalf("the end's Append %v", evs)
		}
		words := map[string]string{"daemon_hung": "stopped responding", "cold_boot": "cold boot"}[reason]
		wantWords(t, noticeOf(evs[1]), words)
		if len(c2.Messages) != 1 || c2.Messages[0].GetKind() != string(types.KindSystem) {
			t.Fatalf("continuation %v", c2.IDs())
		}
		c2.Return(nil)
		a2.Emit(turnStarted(types.OriginSystem))
		e.gw.WaitLog("ses_1", "session.turn.started main origin=system continues")
		if mt := e.gw.MainTurn("ses_1"); mt.GetContinues() != turn || mt.GetContinuesReason() != reason {
			t.Fatalf("continuation %v", mt)
		}
	}

	// A reconnect recovers nothing again.
	e.reconnect()
	e.settle()
	ends := 0
	for _, l := range e.gw.SessionLog("ses_1") {
		if strings.HasPrefix(l, "session.turn.ended") {
			ends++
		}
	}
	reboots := 0
	for _, l := range e.gw.Log() {
		if l.Type() == "agent.sandbox.rebooted" {
			reboots++
		}
	}
	if ends != 1 || reboots != 1 {
		t.Fatalf("%d ends and %d reboots after a reconnect", ends, reboots)
	}
	if !due {
		return
	}

	// The continuation is cut off by the same cause: its end, and no
	// second notice (at most once per cause).
	e.stop()
	if record != "" {
		rebooted = e.gw.Reboot(record)
	}
	e.boot(linkv1.Start_START_REBOOT)
	e.settle()
	e.gw.Wait(func() bool { return e.gw.MainTurn("ses_1").GetEnd() != nil })
	e.settle()
	end = findEvent(e, "session.turn.ended", "main")
	if end.GetData().GetSessionTurnEnded().GetReason() != reason || len(appendWith(e, end.GetId())) != 1 {
		t.Fatalf("the continuation's end %v", end)
	}
	if n := len(notices(e, "ses_1")); n != 1 {
		t.Fatalf("%d notices after the same cause again", n)
	}
}

func TestAHoldLastsForItsPeriodAfterTheLatestFileOperation(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	for range 2 {
		e.d.Hold("test", holdreport.Report{TouchAge: new(time.Duration)})
		e.clk.Advance(HoldPeriod / 2)
	}
	if len(e.heldBy()) == 0 {
		t.Fatal("no hold within the period after the latest file operation")
	}
	e.clk.Advance(HoldPeriod / 2)
	if len(e.heldBy()) != 0 {
		t.Fatal("a hold past the period")
	}
}

// TestMessageDuringAFailingStartTurnIsTheNextTrigger: a message that
// arrives while StartTurn is in flight is a trigger after that StartTurn
// fails, so the daemon calls StartTurn again with every held message (262
// section 6.4).
func TestMessageDuringAFailingStartTurnIsTheNextTrigger(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	m2 := e.gw.UserText("ses_1", "second")
	e.gw.Wait(func() bool {
		var n int
		done := make(chan struct{})
		e.d.post(func() { n = len(e.d.sessions["ses_1"].held); close(done) })
		<-done
		return n == 2
	})
	c.Return(errBoom)
	c2 := a.NextCall(t)
	e.settle()
	if len(turnErrors(e, "")) != 0 {
		t.Fatal("reported blockage during immediate retry")
	}
	if c2.Method != "StartTurn" || !slices.Equal(c2.IDs(), []string{m + "-2", m2}) {
		t.Fatalf("call %s %v", c2.Method, c2.IDs())
	}
}

// TestPlannedExitWaitsForAStartingTurn: a planned restart while StartTurn is
// in flight, or has returned without TurnStarted yet, waits for the turn to
// start, then writes its start, the accepted messages and its end
// interrupted (daemon_restart) with the notice, so the harness never gets
// the messages twice. A StartTurn that fails needs no end.
func TestPlannedExitWaitsForAStartingTurn(t *testing.T) {
	for _, phase := range []string{"starting", "accepted", "failed"} {
		t.Run(phase, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a, c, m := e.open("ses_1")
			if phase == "accepted" {
				c.Return(nil)
				e.sync()
			}
			e.d.Restart()
			if !e.runningStill() {
				t.Fatal("exited before the turn started")
			}
			switch phase {
			case "starting":
				c.Return(nil)
			case "failed":
				c.Return(errBoom)
			}
			if phase != "failed" {
				e.sync()
				if !e.runningStill() {
					t.Fatal("exited before the turn started")
				}
				a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
			}
			if err := e.exited(0); !errors.Is(err, ErrRestart) {
				t.Fatalf("Run returned %v", err)
			}
			got := e.sessionLog("ses_1")
			if phase == "failed" {
				if slices.ContainsFunc(got, func(l string) bool {
					return strings.HasPrefix(l, "session.turn") || strings.HasPrefix(l, "message.accepted")
				}) {
					t.Fatalf("log %v", got)
				}
				return
			}
			want := []string{"session.turn.started main origin=user", "message.accepted main " + m,
				"session.turn.ended main interrupted daemon_restart summary=null", "message.queued system interrupted"}
			var tail []string
			for _, l := range got {
				for _, w := range want {
					if strings.HasPrefix(l, w) {
						tail = append(tail, w)
					}
				}
			}
			if !slices.Equal(tail, want) {
				t.Fatalf("log %v", got)
			}
			end := findEvent(e, "session.turn.ended", "main")
			if evs := appendWith(e, end.GetId()); len(evs) != 2 || evs[1].GetType() != "message.queued" {
				t.Fatalf("the end's Append %v", evs)
			}
		})
	}
}

// TestPlannedExitWaitsForADeliver: a planned restart while Deliver is in
// flight writes the end after the call returns, so a message the harness
// took is accepted on the open turn before its end.
func TestPlannedExitWaitsForADeliver(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m := e.gw.UserText("ses_1", "steer")
	c := a.NextCall(t)
	if c.Method != "Deliver" {
		t.Fatalf("call %s", c.Method)
	}
	e.d.Restart()
	if !e.runningStill() {
		t.Fatal("exited before the Deliver returned")
	}
	c.Return(nil)
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	acc := slices.Index(e.sessionLog("ses_1"), "message.accepted main "+m)
	end := slices.Index(e.sessionLog("ses_1"), "session.turn.ended main interrupted daemon_restart summary=null")
	if acc < 0 || end < 0 || acc > end {
		t.Fatalf("log %v", e.sessionLog("ses_1"))
	}
}

// TestPlannedExitForwardsNothingAfterTheEnds: once the ends are written,
// nothing from any adapter is forwarded, so a busy background child of an
// idle session cannot extend the wait for the acks.
func TestPlannedExitForwardsNothingAfterTheEnds(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.running("ses_1")
	a2, _ := e.running("ses_2")
	bg := true
	a2.Emit(on("bg1", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_2", "session.turn.ended main completed")
	e.settle()
	before := len(e.sessionLog("ses_2"))
	e.gw.HoldAcks(true)
	e.d.Restart()
	e.gw.WaitLog("ses_1", "session.turn.ended main interrupted daemon_restart summary=null")
	for i := range 20 {
		a2.Emit(on("bg1", &corev1.SessionTurnStartedData{Origin: proto.String("harness")}), textMessage("bg1", fmt.Sprint(i)),
			over("bg1", types.OutcomeCompleted))
	}
	e.sync()
	e.gw.HoldAcks(false)
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	if got := e.sessionLog("ses_2"); len(got) != before {
		t.Fatalf("forwarded after the ends: %v", got[before:])
	}
}
