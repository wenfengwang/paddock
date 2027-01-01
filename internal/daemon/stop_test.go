// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func findEvent(e *env, typ, thread string) *linkv1.Event {
	var out *linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == typ && (thread == "" || l.Event.GetThreadId() == thread) {
			out = l.Event
		}
	}
	return out
}

func acceptedOf(e *env, msgID string) *linkv1.Event {
	for _, l := range e.gw.Log() {
		if l.Type() == "message.accepted" && l.Event.GetData().GetMessageAccepted().GetMessageId() == msgID {
			return l.Event
		}
	}
	return nil
}

func TestStopWhileIdle(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m1 := e.open("ses_1")
	c.Return(errBoom)
	e.waitBlocked()
	stop := e.gw.UserStop("ses_1")
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.error.raised main",
		"message.queued user.stop",
		"message.accepted main "+stop,
		"message.cancelled "+m1+" stopped",
	)
	acc := acceptedOf(e, stop)
	if acc.TurnId != nil {
		t.Fatalf("stop accepted on turn %s with no turn open", acc.GetTurnId())
	}
	cancelled := findEvent(e, "message.cancelled", "")
	if cancelled.GetCause() != acc.GetId() || cancelled.GetActor().GetKind() != "user" {
		t.Fatalf("cancelled %v", cancelled)
	}
	if a.Stops() != 0 {
		t.Fatal("StopTurn with no turn")
	}
	e.noCall(a)
}

func TestStopWhileOpen(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	fg, bg := false, true
	a.Emit(on("fg", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &fg}), on("fg", &corev1.SessionTurnStartedData{}),
		on("bg", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}), on("bg", &corev1.SessionTurnStartedData{}))
	m2 := e.gw.UserText("ses_1", "held")
	e.gw.WaitLog("ses_1", "session.turn.started bg")
	e.waitRefused("ses_1", m2)
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(on("fg", &corev1.SessionTurnEndedData{Outcome: "stopped"}), on("fg", &corev1.SessionThreadEndedData{Outcome: "stopped"}), turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	acc := acceptedOf(e, stop)
	start := findEvent(e, "session.turn.started", "main")
	if acc.GetTurnId() != start.GetTurnId() {
		t.Fatal("the stop is not accepted by the running turn")
	}
	end := findEvent(e, "session.turn.ended", "main")
	for _, ev := range []*linkv1.Event{end, findEvent(e, "session.turn.ended", "fg"), findEvent(e, "session.thread.ended", "fg")} {
		if ev.GetCause() != acc.GetId() || ev.GetActor().GetId() != "usr_1" {
			t.Fatalf("%s: cause %s actor %v", ev.GetType(), ev.GetCause(), ev.GetActor())
		}
	}
	if !sameAppend(e.gw.Frames(), acc.GetId(), findEvent(e, "message.cancelled", "").GetId()) {
		t.Fatal("the stop's accepted and the cancel are not in one Append")
	}
	if c := findEvent(e, "message.cancelled", ""); c.GetData().GetMessageCancelled().GetMessageId() != m2 {
		t.Fatalf("cancelled %v", c)
	}
	// A background child is not stopped; its own stop later is the agent's.
	a.Emit(on("bg", &corev1.SessionTurnEndedData{Outcome: "stopped"}), on("bg", &corev1.SessionThreadEndedData{Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.thread.ended bg stopped")
	for _, typ := range []string{"session.turn.ended", "session.thread.ended"} {
		if end := findEvent(e, typ, "bg"); end.GetActor().GetKind() != "agent" || end.Cause != nil {
			t.Fatalf("background end %v", end)
		}
	}
	// A message queued after the stop is not cancelled.
	m3 := e.gw.UserText("ses_1", "after")
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{m3}) {
		t.Fatalf("call %v", c.IDs())
	}
}

func TestStopKilledHasNoSummary(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(on("main", &corev1.SessionTurnEndedData{Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped summary=null")
}

func TestStopWhileStartTurnInFlight(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m1 := e.open("ses_1")
	m2 := e.gw.UserText("ses_1", "held")
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeStopped))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"message.queued user.text held",
		"message.queued user.stop",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m1,
		"message.accepted main "+stop,
		"message.cancelled "+m2+" stopped",
		"session.turn.ended main stopped",
	)
	if findEvent(e, "session.turn.ended", "main").GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatal("the stopped end is not caused by the stop")
	}
}

func TestStopWhileTheStartedTurnRuns(t *testing.T) {
	for _, first := range []string{"the stop", "the turn"} {
		for _, ended := range []bool{false, true} {
			for _, cancel := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s comes first/ended before the last answer=%v/cancelQueued=%v", first, ended, cancel), func(t *testing.T) {
					e := newEnv(t, fakeadapter.AllCaps)
					gate := make(chan struct{})
					e.op.SetGate(gate)
					e.gw.OpenSession("ses_1", "")
					taken, waiting := e.gw.UserText("ses_1", "/wait"), e.gw.UserText("ses_1", "waiting")
					e.waitKnown("ses_1", waiting)
					close(gate)
					a := e.op.Next(t)
					c := a.NextCall(t)
					if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{taken, waiting}) {
						t.Fatalf("call %s %v", c.Method, c.IDs())
					}
					var stop string
					send := func() {
						stop = e.gw.UserStopTarget("ses_1", &corev1.StopContent{CancelQueued: cancel})
						e.waitKnown("ses_1", stop)
						e.gw.Wait(func() bool { return a.Stops() == 1 })
					}
					if first == "the stop" {
						send()
					}
					c.Answer(nil, taken)
					a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "working"))
					queued := []string{"message.queued user.stop"}
					if first == "the turn" {
						e.gw.WaitLog("ses_1", "message.created main assistant.text")
						send()
						queued = nil
					}
					if !ended {
						c.Answer(&types.RefusedError{Reason: "the turn is stopping"}, waiting)
						e.gw.WaitLog("ses_1", "message.accepted main "+stop)
					}
					a.Emit(turnEnded(types.OutcomeStopped))
					during := []string{"message.created main assistant.text", "message.accepted main " + stop, "message.cancelled " + waiting + " stopped"}
					if queued == nil {
						during = slices.Insert(during, 1, "message.queued user.stop")
					}
					if !cancel {
						during = slices.DeleteFunc(during, func(l string) bool { return strings.HasPrefix(l, "message.cancelled ") })
						if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{waiting + "-2"}) {
							t.Fatalf("call %s %v, want StartTurn with the message that waited", c.Method, c.IDs())
						}
					}
					e.wantLog("ses_1", slices.Concat([]string{
						"session.lifecycle.created",
						"message.queued user.text /wait",
						"message.queued user.text waiting",
					}, queued, []string{
						"session.thread.started main",
						"session.turn.started main origin=user",
						"message.accepted main " + taken,
					}, during, []string{"session.turn.ended main stopped"})...)
					if end := findEvent(e, "session.turn.ended", "main"); end.GetCause() != acceptedOf(e, stop).GetId() {
						t.Fatalf("turn end cause %s, want the stop", end.GetCause())
					}
				})
			}
		}
	}
}

func TestAStopDuringTheStartIsOneStopTurn(t *testing.T) {
	for _, ended := range []types.Outcome{types.OutcomeStopped, types.OutcomeCompleted} {
		for _, behind := range []bool{false, true} {
			t.Run(fmt.Sprintf("ended %s/a turn of the harness behind it=%v", ended, behind), func(t *testing.T) {
				e := newTrialEnv(t)
				a := e.firstTurn()
				m := e.gw.UserText("ses_1", "go on")
				c := e.wantStart(a, "m1", m)
				a.Emit(turnStarted(types.OriginUser))
				stop := e.gw.UserStop("ses_1")
				e.waitKnown("ses_1", stop)
				e.gw.Wait(func() bool { return a.Stops() == 1 })
				c.Return(nil)
				a.Emit(turnEnded(ended))
				if behind {
					a.Emit(turnStarted(types.OriginHarness), textMessage("main", "The command has ended."))
				}
				want := []string{
					"message.queued user.text go on",
					"message.queued user.stop",
					"session.turn.started main origin=user",
					"message.accepted main " + m,
					"message.accepted main " + stop,
					"session.turn.ended main " + string(ended),
				}
				if behind {
					want = append(want, "session.turn.started main origin=harness", "message.created main assistant.text")
				}
				e.wantNews(want...)
				if n := a.Stops(); n != 1 {
					t.Fatalf("one stop called StopTurn %d times", n)
				}
				if behind {
					a.Emit(turnEnded(types.OutcomeCompleted))
					e.wantNews("session.turn.ended main completed")
					if end := findEvent(e.env, "session.turn.ended", "main"); end.GetActor().GetKind() != "agent" || end.Cause != nil {
						t.Fatalf("the harness's own turn ended by %v, cause %q", end.GetActor(), end.GetCause())
					}
				}
			})
		}
	}
}

func TestEachStopDuringTheStartIsOneStopTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	var stops []string
	send := func(want int) {
		t.Helper()
		stop := e.gw.UserStop("ses_1")
		e.waitKnown("ses_1", stop)
		stops = append(stops, stop)
		e.gw.Wait(func() bool { return a.Stops() == want })
	}
	send(1)
	a.Emit(turnStarted(types.OriginUser))
	send(2)
	c.Return(nil)
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	send(2)
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"message.queued user.stop",
		"message.queued user.stop",
		"session.turn.started main origin=user",
		"message.accepted main "+m,
		"message.accepted main "+stops[0],
		"message.accepted main "+stops[1],
		"session.turn.ended main stopped",
		"message.queued user.stop",
		"message.accepted main "+stops[2],
	)
	if n := a.Stops(); n != 2 {
		t.Fatalf("%d calls of StopTurn, want one for each stop that came before the turn's end", n)
	}
	if end := findEvent(e, "session.turn.ended", "main"); end.GetCause() != acceptedOf(e, stops[0]).GetId() {
		t.Fatalf("turn end cause %s, want the first stop", end.GetCause())
	}
	if last := acceptedOf(e, stops[2]); last.TurnId != nil {
		t.Fatalf("the stop that came after the turn's end is accepted on turn %s", last.GetTurnId())
	}
}

func TestAStopDuringTheStartIsTheCauseOfAForegroundThreadsEnd(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, _ := e.open("ses_1")
	fg := false
	a.Emit(turnStarted(types.OriginUser), on("fg", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &fg}))
	stop := e.gw.UserStop("ses_1")
	e.waitKnown("ses_1", stop)
	c.Return(nil)
	a.Emit(on("fg", &corev1.SessionThreadEndedData{Outcome: "stopped"}), turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	if end := findEvent(e, "session.thread.ended", "fg"); end.GetActor().GetKind() != "user" || end.GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatalf("the thread was ended by %v, cause %q, want the stop", end.GetActor(), end.GetCause())
	}
}

func TestWhatComesBehindAStopDuringTheStartIsNotCancelled(t *testing.T) {
	notice := &corev1.Message{Id: "msg_notice", Kind: string(types.KindSystem),
		Content: &corev1.Message_System{System: &corev1.SystemContent{Reason: "template_available", Text: "Version 2 is there."}}}
	comes := map[string]func(*env) string{
		"message": func(e *env) string { return e.gw.UserText("ses_1", "do this instead") },
		"notice":  func(e *env) string { return e.gw.QueueMessage("ses_1", notice, systemActor) },
	}
	for what, send := range comes {
		for _, target := range []*string{nil, proto.String("bg1")} {
			for _, reported := range []bool{false, true} {
				t.Run(fmt.Sprintf("a %s/the stop names a task=%v/the turn has begun=%v", what, target != nil, reported), func(t *testing.T) {
					e := newEnv(t, fakeadapter.AllCaps)
					a, c, _ := e.open("ses_1")
					if reported {
						a.Emit(turnStarted(types.OriginUser))
					}
					ahead := e.gw.UserText("ses_1", "waiting")
					stop := e.gw.UserStopTarget("ses_1", &corev1.StopContent{TaskId: target, CancelQueued: true})
					behind := send(e)
					e.waitKnown("ses_1", behind)
					c.Return(nil)
					if !reported {
						a.Emit(turnStarted(types.OriginUser))
					}
					if d := a.NextCall(t); d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{behind}) {
						t.Fatalf("call %s %v, want Deliver with the %s behind the stop", d.Method, d.IDs(), what)
					} else {
						d.Return(&types.RefusedError{Reason: "the turn is stopping"})
					}
					a.Emit(turnEnded(types.OutcomeStopped))
					if next := a.NextCall(t); next.Method != "StartTurn" || !slices.Equal(next.IDs(), []string{behind + "-2"}) {
						t.Fatalf("call %s %v, want StartTurn with the %s behind the stop", next.Method, next.IDs(), what)
					}
					log := e.log("ses_1")
					at := slices.Index(log, "message.accepted main "+stop)
					if n := countType(e, "message.cancelled", ""); at < 0 || n != 1 || log[at+1] != "message.cancelled "+ahead+" stopped" {
						t.Fatalf("%d cancelled, want the message ahead of the stop:\n%s", n, strings.Join(log, "\n"))
					}
				})
			}
		}
	}
}

func TestStopTargetWhileTheStartedTurnRuns(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	stop := e.gw.UserStopTarget("ses_1", &corev1.StopContent{TaskId: proto.String("bg1"), CancelQueued: true})
	e.waitKnown("ses_1", stop)
	c.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+stop)
	if acceptedOf(e, m) == nil || a.Stops() != 0 {
		t.Fatalf("a stop of a task ended the turn: %v", e.log("ses_1"))
	}
}

func TestStopOfAStartThatTookNothing(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m := e.open("ses_1")
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.UserStopTarget("ses_1", &corev1.StopContent{})
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	c.Return(&types.RefusedError{Reason: "withdrawn"})
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeStopped))
	if next := a.NextCall(t); next.Method != "StartTurn" || !slices.Equal(next.IDs(), []string{m + "-2"}) {
		t.Fatalf("call %s %v, want StartTurn with the message that waited", next.Method, next.IDs())
	}
	if got := turnErrors(e, ""); len(got) != 0 {
		t.Fatalf("errors %v", got)
	}
}

func TestStopWhileAccepted(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m1 := e.open("ses_1")
	c.Return(nil)
	e.sync()
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeStopped))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"message.queued user.stop",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m1,
		"message.accepted main "+stop,
		"session.turn.ended main stopped",
	)
}

func TestStopWhileDeliverInFlight(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "delivered")
	d := a.NextCall(t)
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	d.Return(&types.RefusedError{Reason: "withdrawn"})
	e.gw.WaitLog("ses_1", "message.cancelled "+m2+" stopped")
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	got := e.log("ses_1")[5:]
	want := []string{"message.queued user.text delivered", "message.queued user.stop", "message.accepted main " + stop, "message.cancelled " + m2 + " stopped", "session.turn.ended main stopped"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	acc := acceptedOf(e, stop)
	if acc.GetTurnId() != findEvent(e, "session.turn.started", "main").GetTurnId() {
		t.Fatal("the stop is not accepted by the running turn")
	}
	if c := findEvent(e, "message.cancelled", ""); c.GetCause() != acc.GetId() || c.GetActor().GetId() != "usr_1" {
		t.Fatalf("cancelled %v, want caused by %s", c, acc.GetId())
	}
	if end := findEvent(e, "session.turn.ended", "main"); end.GetCause() != acc.GetId() {
		t.Fatalf("turn end cause %s, want %s", end.GetCause(), acc.GetId())
	}
	e.noCall(a)
}

func TestStopWhileDeliverTaken(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "delivered")
	d := a.NextCall(t)
	m3 := e.gw.UserText("ses_1", "held")
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	e.gw.WaitLog("ses_1", "message.cancelled "+m3+" stopped")
	d.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+m2)
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	got := e.log("ses_1")[5:]
	want := []string{"message.queued user.text delivered", "message.queued user.text held", "message.queued user.stop",
		"message.accepted main " + stop, "message.cancelled " + m3 + " stopped", "message.accepted main " + m2, "session.turn.ended main stopped"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if acceptedOf(e, m2).GetTurnId() != acceptedOf(e, stop).GetTurnId() {
		t.Fatal("the delivered message is not accepted by the stopped turn")
	}
	e.noCall(a)
}

func TestStopWithSeveralMessagesWaiting(t *testing.T) {
	for _, cancel := range []bool{true, false} {
		for _, taken := range []bool{false, true} {
			t.Run(fmt.Sprintf("cancelQueued=%v/taken=%v", cancel, taken), func(t *testing.T) {
				e := newEnv(t, fakeadapter.AllCaps)
				a, _ := e.running("ses_1")
				first := e.gw.UserText("ses_1", "first")
				d := a.NextCall(t)
				second, third := e.gw.UserText("ses_1", "second"), e.gw.UserText("ses_1", "third")
				stop := e.gw.UserStopTarget("ses_1", &corev1.StopContent{CancelQueued: cancel})
				e.gw.Wait(func() bool { return a.Stops() == 1 })
				after := e.gw.UserText("ses_1", "after the stop")
				e.waitKnown("ses_1", after)

				next := []string{second, third, after}
				if cancel {
					next = []string{after}
				}
				if taken {
					d.Return(nil)
					refused := a.NextCall(t)
					if refused.Method != "Deliver" || !slices.Equal(refused.IDs(), next[:1]) {
						t.Fatalf("call %s %v, want Deliver %v", refused.Method, refused.IDs(), next[:1])
					}
					refused.Return(&types.RefusedError{Reason: "the turn is stopping"})
					next[0] += "-2"
				} else {
					d.Return(&types.RefusedError{Reason: "withdrawn"})
					if !cancel {
						next = append([]string{first + "-2"}, next...)
					}
				}
				e.sync()
				a.Emit(turnEnded(types.OutcomeStopped))
				c := a.NextCall(t)
				if c.Method != "StartTurn" || !slices.Equal(c.IDs(), next) {
					t.Fatalf("call %s %v, want StartTurn %v", c.Method, c.IDs(), next)
				}
				c.Return(nil)
				a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
				e.gw.WaitLog("ses_1", "session.turn.ended main completed")

				accepted := func(ids ...string) []string {
					for i, id := range ids {
						ids[i] = "message.accepted main " + id
					}
					return ids
				}
				cancelled := func(ids ...string) []string {
					for i, id := range ids {
						ids[i] = "message.cancelled " + id + " stopped"
					}
					return ids
				}
				want := accepted(stop)
				switch {
				case cancel && taken:
					want = slices.Concat(want, cancelled(second, third), accepted(first))
				case cancel:
					want = slices.Concat(want, cancelled(second, third, first))
				case taken:
					want = slices.Concat(want, accepted(first))
				}
				want = append(want, "session.turn.ended main stopped", "session.turn.started main origin=user")
				switch {
				case cancel:
					want = slices.Concat(want, accepted(after))
				case taken:
					want = slices.Concat(want, accepted(second, third, after))
				default:
					want = slices.Concat(want, accepted(first, second, third, after))
				}
				want = append(want, "session.turn.ended main completed")
				var got []string
				for _, l := range e.log("ses_1")[5:] {
					if !strings.HasPrefix(l, "message.queued") {
						got = append(got, l)
					}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			})
		}
	}
}

func TestDeleteSessionMidTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.gw.DeleteSession("ses_1")
	e.gw.Wait(a.Closed)
	n := len(e.sessionLog("ses_1"))
	e.sync()
	if _, ok := e.d.sessions["ses_1"]; ok {
		t.Fatal("the session is still known")
	}
	if got := len(e.sessionLog("ses_1")); got != n {
		t.Fatalf("%d events after the delete", got-n)
	}
	if mt := e.gw.MainTurn("ses_1"); mt.GetEnd() != nil {
		t.Fatal("the open turn was ended")
	}
}

// waitKnown waits until the loop has taken the queued message id.
func (e *env) waitFor(sid string, ok func(*session) bool) {
	e.t.Helper()
	e.gw.Wait(func() bool {
		is, done := false, make(chan struct{})
		e.d.post(func() {
			s := e.d.sessions[sid]
			is = s != nil && ok(s)
			close(done)
		})
		<-done
		return is
	})
}

func (e *env) waitKnown(sid, id string) {
	e.t.Helper()
	e.waitFor(sid, func(s *session) bool { return s.known[id] })
}

// waitRefused waits until the harness has refused a message, which it gets by another id the next time.
func (e *env) waitRefused(sid, id string) {
	e.t.Helper()
	e.waitFor(sid, func(s *session) bool {
		return slices.ContainsFunc(s.held, func(h *held) bool { return h.id() == id && h.refused > 0 })
	})
}

// stopCase brings session ses_1 into one state of 262 section 6.2 with an
// adapter call in flight or none. It returns the messages held when the
// stops arrive and a function that finishes the turn after them.
type stopCase struct {
	name    string
	caps    types.Capabilities
	setup   func(e *env) (held []string, finish func())
	stopped bool
}

var stopCases = []stopCase{
	{name: "idle/none", setup: func(e *env) ([]string, func()) {
		a, c, m1 := e.open("ses_1")
		c.Return(errBoom)
		e.settle()
		return []string{m1}, func() { e.noCall(a) }
	}},
	{name: "idle/open", setup: func(e *env) ([]string, func()) {
		gate := make(chan struct{})
		e.op.SetGate(gate)
		e.gw.OpenSession("ses_1", "")
		m1 := e.gw.UserText("ses_1", "hello")
		<-e.op.Started
		return []string{m1}, func() {
			close(gate)
			a := e.op.Next(e.t)
			e.noCall(a)
		}
	}},
	{name: "idle/notice", caps: fakeadapter.AllCaps, setup: func(e *env) ([]string, func()) {
		e.running("ses_1")
		<-e.op.Started
		gate := make(chan struct{})
		e.op.SetGate(gate)
		e.boot(linkv1.Start_START_CRASH)
		<-e.op.Started
		e.settle()
		notice := notices(e, "ses_1")[0].GetData().GetMessageQueued().GetMessage().GetId()
		m := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m)
		return []string{notice, m}, func() {
			close(gate)
			a := e.op.Next(e.t)
			e.noCall(a)
		}
	}},
	{name: "starting", stopped: true, setup: func(e *env) ([]string, func()) {
		a, c, _ := e.open("ses_1")
		m2 := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m2)
		return []string{m2}, func() {
			e.gw.Wait(func() bool { return a.Stops() > 0 })
			c.Return(nil)
			a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeStopped))
		}
	}},
	{name: "accepted", stopped: true, setup: func(e *env) ([]string, func()) {
		a, c, _ := e.open("ses_1")
		c.Return(nil)
		m2 := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m2)
		return []string{m2}, func() {
			e.gw.Wait(func() bool { return a.Stops() > 0 })
			a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeStopped))
		}
	}},
	{name: "open/none", stopped: true, setup: func(e *env) ([]string, func()) {
		a, _ := e.running("ses_1")
		m2 := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m2)
		return []string{m2}, func() {
			e.gw.Wait(func() bool { return a.Stops() > 0 })
			a.Emit(turnEnded(types.OutcomeStopped))
		}
	}},
	{name: "open/deliver", caps: fakeadapter.AllCaps, stopped: true, setup: func(e *env) ([]string, func()) {
		a, _ := e.running("ses_1")
		e.gw.UserText("ses_1", "delivered")
		d := a.NextCall(e.t)
		m3 := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m3)
		return []string{m3}, func() {
			e.gw.Wait(func() bool { return a.Stops() > 0 })
			d.Return(nil)
			a.Emit(turnEnded(types.OutcomeStopped))
		}
	}},
	{name: "open/deliver refused", caps: fakeadapter.AllCaps, stopped: true, setup: func(e *env) ([]string, func()) {
		a, _ := e.running("ses_1")
		m2 := e.gw.UserText("ses_1", "withdrawn")
		d := a.NextCall(e.t)
		m3 := e.gw.UserText("ses_1", "held")
		e.waitKnown("ses_1", m3)
		return []string{m2, m3}, func() {
			e.gw.Wait(func() bool { return a.Stops() > 0 })
			d.Return(&types.RefusedError{Reason: "withdrawn"})
			a.Emit(turnEnded(types.OutcomeStopped))
		}
	}},
}

// TestStopInEveryState sends one stop and two stops in each main-thread
// state and adapter call in flight (262 section 6.5): every stop is
// accepted once, every held message is cancelled once, and the turn's
// first stop causes its stopped end.
func TestStopInEveryState(t *testing.T) {
	for _, tc := range stopCases {
		for _, n := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, n), func(t *testing.T) {
				e := newEnv(t, tc.caps)
				held, finish := tc.setup(e)
				var stops []string
				for range n {
					stops = append(stops, e.gw.UserStop("ses_1"))
					e.waitKnown("ses_1", stops[len(stops)-1])
				}
				finish()
				if tc.stopped {
					e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
				}
				e.settle()
				accepted := map[string]int{}
				cancelled := map[string]int{}
				for _, l := range e.gw.Log() {
					switch l.Type() {
					case "message.accepted":
						accepted[l.Event.GetData().GetMessageAccepted().GetMessageId()]++
					case "message.cancelled":
						c := l.Event.GetData().GetMessageCancelled()
						if c.GetReason() != "stopped" {
							t.Fatalf("cancelled %v", c)
						}
						cancelled[c.GetMessageId()]++
					}
				}
				for _, s := range stops {
					if accepted[s] != 1 {
						t.Errorf("stop %s accepted %d times", s, accepted[s])
					}
				}
				for _, h := range held {
					if cancelled[h] != 1 || accepted[h] != 0 {
						t.Errorf("held %s cancelled %d times, accepted %d times", h, cancelled[h], accepted[h])
					}
				}
				if len(cancelled) != len(held) {
					t.Errorf("cancelled %v, want %v", cancelled, held)
				}
				if q := e.gw.Queued("ses_1"); len(q) != 0 {
					t.Errorf("still queued %v", q)
				}
				end := findEvent(e, "session.turn.ended", "main")
				if tc.stopped {
					if end.GetCause() != acceptedOf(e, stops[0]).GetId() || end.GetActor().GetId() != "usr_1" {
						t.Errorf("stopped end cause %s actor %v, want the first stop", end.GetCause(), end.GetActor())
					}
				} else if end.GetData().GetSessionTurnEnded().GetOutcome() == "stopped" {
					t.Errorf("a stopped end with no turn to stop")
				}
			})
		}
	}
}

// TestAStopDuringAStartStopsTheHarnessesOwnTurn: a turn that the harness began itself instead of the one that it was
// asked for is what a stop of the main thread stops.
func TestAStopDuringAStartStopsTheHarnessesOwnTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, m1 := e.open("ses_1")
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginHarness))
	e.gw.WaitLog("ses_1", "session.turn.started main origin=harness")
	stop := e.gw.UserStop("ses_1")
	e.waitKnown("ses_1", stop)
	c.Return(adapter.ErrTurnRunning)
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(turnEnded(types.OutcomeStopped))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.thread.started main",
		"session.turn.started main origin=harness",
		"message.queued user.stop",
		"message.accepted main "+stop,
		"message.cancelled "+m1+" stopped",
		"session.turn.ended main stopped",
	)
	start := findEvent(e, "session.turn.started", "main")
	if acceptedOf(e, stop).GetTurnId() != start.GetTurnId() {
		t.Fatal("the stop is not accepted into the harness turn")
	}
	if findEvent(e, "session.turn.ended", "main").GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatal("the stopped end is not caused by the stop")
	}
}

func stopThread(id string) *corev1.StopContent { return &corev1.StopContent{ThreadId: &id} }
func stopTask(id string) *corev1.StopContent   { return &corev1.StopContent{TaskId: &id} }

func TestStopChildThread(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	bg := true
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}),
		on("c1", &corev1.SessionTurnStartedData{}))
	e.gw.WaitLog("ses_1", "session.turn.started c1")
	held := e.gw.UserText("ses_1", "held")
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+stop)
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"thread:c1"}) })
	acc := acceptedOf(e, stop)
	if acc.GetTurnId() != findEvent(e, "session.turn.started", "c1").GetTurnId() {
		t.Fatalf("the stop is accepted on turn %s, not the child's open turn", acc.GetTurnId())
	}
	a.Emit(over("c1", types.OutcomeStopped), on("c1", &corev1.SessionThreadEndedData{Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.thread.ended c1 stopped")
	for _, ev := range []*linkv1.Event{findEvent(e, "session.turn.ended", "c1"), findEvent(e, "session.thread.ended", "c1")} {
		if ev.GetCause() != acc.GetId() || ev.GetActor().GetId() != "usr_1" {
			t.Fatalf("%s: cause %s actor %v", ev.GetType(), ev.GetCause(), ev.GetActor())
		}
	}
	if a.Stops() != 0 || findEvent(e, "message.cancelled", "") != nil || findEvent(e, "session.turn.ended", "main") != nil {
		t.Fatal("a stop of a child thread stopped the main turn or cancelled a queued message")
	}
	if acceptedOf(e, held) != nil {
		t.Fatal("the held message was accepted")
	}

	again := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+again)
	unknown := e.gw.UserStopTarget("ses_1", stopThread("nope"))
	e.gw.WaitLog("ses_1", "message.accepted main "+unknown)
	e.sync()
	if acceptedOf(e, again).TurnId != nil || acceptedOf(e, unknown).TurnId != nil {
		t.Fatal("a stop of a target that is not running is accepted on a turn")
	}
	if got := a.TargetStops(); len(got) != 1 {
		t.Fatalf("adapter stops %v, want one", got)
	}
}

func TestNativeStopContinuedChildAfterReopen(t *testing.T) {
	e, a, c, _ := nativeStart(t)
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser),
		on("child", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("child", &corev1.SessionTurnStartedData{}),
		on("child", &corev1.SessionTurnEndedData{Outcome: "completed"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.boot(linkv1.Start_START_RESTART)
	e.gw.UserText("ses_1", "continue the child")
	a = e.op.Next(t)
	a.NextCall(t).Return(nil)
	call := "resume"
	a.Emit(turnStarted(types.OriginUser), on("child", &corev1.SessionTurnStartedData{HarnessTurnId: &call, Via: adapter.Call(&call)}))
	e.gw.Wait(func() bool {
		return findEvent(e, "session.turn.started", "child").GetData().GetSessionTurnStarted().GetHarnessTurnId() == call
	})
	stop := e.gw.UserStopTarget("ses_1", stopThread("child"))
	e.gw.Wait(func() bool { return acceptedOf(e, stop) != nil })
	if got := acceptedOf(e, stop); got.GetThreadId() != "child" || got.GetTurnId() != findEvent(e, "session.turn.started", "child").GetTurnId() {
		t.Fatalf("stop not linked to the resumed child turn: %v", got)
	}
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"thread:child"}) })
}

func TestStopTask(t *testing.T) {
	e := newEnv(t, types.Capabilities{Tasks: true})
	a, _ := e.running("ses_1")
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "bg1", Kind: "shell"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	stop := e.gw.UserStopTarget("ses_1", stopTask("bg1"))
	e.gw.WaitLog("ses_1", "message.accepted main "+stop)
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"task:bg1"}) })
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "bg1", Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.task.ended main")
	acc, end := acceptedOf(e, stop), findEvent(e, "session.task.ended", "main")
	if acc.TurnId != nil || end.GetCause() != acc.GetId() || end.GetActor().GetId() != "usr_1" {
		t.Fatalf("accepted on turn %v; end cause %s actor %v", acc.TurnId, end.GetCause(), end.GetActor())
	}
	gone := e.gw.UserStopTarget("ses_1", stopTask("bg1"))
	e.gw.WaitLog("ses_1", "message.accepted main "+gone)
	e.sync()
	if got := a.TargetStops(); len(got) != 1 {
		t.Fatalf("adapter stops %v, want one", got)
	}
}

func TestStopTargetRefused(t *testing.T) {
	e := newEnv(t, types.Capabilities{Tasks: true})
	a, _ := e.running("ses_1")
	a.FailStops(errBoom)
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "bg1", Kind: "shell"}))
	e.gw.WaitLog("ses_1", "session.task.started main")
	stop := e.gw.UserStopTarget("ses_1", stopTask("bg1"))
	e.gw.WaitLog("ses_1", "message.accepted main "+stop)
	e.gw.Wait(func() bool { return targetStopsKept(e, "ses_1") == 0 })
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "bg1", Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.task.ended main")
	if end := findEvent(e, "session.task.ended", "main"); end.GetActor().GetKind() != "agent" || end.Cause != nil {
		t.Fatalf("an end after a refused stop = actor %v cause %s", end.GetActor(), end.GetCause())
	}
}

func TestStopTargetWhileDeliverInFlight(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c1", &corev1.SessionTurnStartedData{}))
	e.gw.WaitLog("ses_1", "session.turn.started c1")
	m2 := e.gw.UserText("ses_1", "delivered")
	d := a.NextCall(t)
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+stop)
	e.gw.Wait(func() bool { return len(a.TargetStops()) == 1 })
	d.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+m2)
	if a.Stops() != 0 {
		t.Fatal("a stop of a child thread called StopTurn")
	}
}

func TestStopUnknownThreadWhileIdle(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, m1 := e.open("ses_1")
	c.Return(errBoom)
	e.waitBlocked()
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.error.raised main",
		"message.queued user.stop",
		"message.accepted main "+stop,
	)
	if acceptedOf(e, m1) != nil || len(a.TargetStops()) != 0 {
		t.Fatal("a stop of an unknown thread touched the queue or the adapter")
	}
}

func targetStopsKept(e *env, sessionID string) int {
	n := 0
	e.d.post(func() {
		for _, x := range e.d.sessions[sessionID].sides {
			if x.stop != nil {
				n++
			}
		}
	})
	return n
}

// TestStopIdleChildKeepsNothing: a stop of a child thread with no open
// turn calls no adapter method and keeps nothing, so a later stopped end
// of that child is caused by the stop that applies then.
func TestStopIdleChildKeepsNothing(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	fg := false
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent", Background: &fg}),
		on("c1", &corev1.SessionTurnStartedData{}), over("c1", types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended c1 completed")
	target := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+target)
	e.sync()
	if acceptedOf(e, target).TurnId != nil {
		t.Fatal("the stop of an idle child is accepted on a turn")
	}
	if got := a.TargetStops(); len(got) != 0 {
		t.Fatalf("adapter stops %v for an idle child", got)
	}
	if n := targetStopsKept(e, "ses_1"); n != 0 {
		t.Fatalf("%d target stops kept for an idle child", n)
	}

	a.Emit(on("c1", &corev1.SessionTurnStartedData{}))
	e.gw.Wait(func() bool { return countType(e, "session.turn.started", "c1") == 2 })
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(over("c1", types.OutcomeStopped),
		on("c1", &corev1.SessionThreadEndedData{Outcome: "stopped"}), turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	sessionStop := acceptedOf(e, stop).GetId()
	var childTurnEnd *linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.ended" && l.Event.GetThreadId() == "c1" && l.Event.GetData().GetSessionTurnEnded().GetOutcome() == "stopped" {
			childTurnEnd = l.Event
		}
	}
	for _, end := range []*linkv1.Event{childTurnEnd, findEvent(e, "session.thread.ended", "c1")} {
		if end.GetCause() != sessionStop || end.GetActor().GetId() != "usr_1" {
			t.Fatalf("%s of the child: cause %s actor %v, want the session stop %s", end.GetType(), end.GetCause(), end.GetActor(), sessionStop)
		}
	}
}

// TestStopChildWithClosedAdapter: with the adapter closed, a stop of a
// known child is accepted with a null turn and calls nothing.
func TestStopChildWithClosedAdapter(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c1", &corev1.SessionTurnStartedData{}))
	e.gw.WaitLog("ses_1", "session.turn.started c1")
	done := make(chan struct{})
	e.d.post(func() { e.d.sessions["ses_1"].h.stale = true; close(done) })
	<-done
	e.gw.Wait(a.Closed)
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+stop)
	e.sync()
	if acceptedOf(e, stop).TurnId != nil {
		t.Fatal("a stop with the adapter closed is accepted on a turn")
	}
	if got := a.TargetStops(); len(got) != 0 {
		t.Fatalf("adapter stops %v with the adapter closed", got)
	}
	if n := targetStopsKept(e, "ses_1"); n != 0 {
		t.Fatalf("%d target stops kept with the adapter closed", n)
	}
}

// TestStopChildEndsCompleted: a child turn that ends completed after a
// stop is the agent's, and drops what the daemon kept for the stop.
func TestStopChildEndsCompleted(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c1", &corev1.SessionTurnStartedData{}))
	e.gw.WaitLog("ses_1", "session.turn.started c1")
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+stop)
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"thread:c1"}) })
	a.Emit(over("c1", types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended c1 completed")
	if end := findEvent(e, "session.turn.ended", "c1"); end.GetActor().GetKind() != "agent" || end.Cause != nil {
		t.Fatalf("completed end actor %v cause %s", end.GetActor(), end.GetCause())
	}
	if n := targetStopsKept(e, "ses_1"); n != 0 {
		t.Fatalf("%d target stops kept after a completed end", n)
	}
}

// TestStopChildBeforeFirstTurn: a child the adapter reported started and
// that has not reported its first turn is stopped through the adapter.
func TestStopChildBeforeFirstTurn(t *testing.T) {
	e := newEnv(t, types.Capabilities{ChildThreads: true})
	a, _ := e.running("ses_1")
	a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent"}))
	e.gw.WaitLog("ses_1", "session.thread.started c1")
	stop := e.gw.UserStopTarget("ses_1", stopThread("c1"))
	e.gw.WaitLog("ses_1", "message.accepted c1 "+stop)
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"thread:c1"}) })
	a.Emit(on("c1", &corev1.SessionThreadEndedData{Outcome: "stopped"}))
	e.gw.WaitLog("ses_1", "session.thread.ended c1 stopped")
	if end := findEvent(e, "session.thread.ended", "c1"); end.GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatalf("end cause %s, want the stop", end.GetCause())
	}
}

func countType(e *env, typ, thread string) int {
	n := 0
	for _, l := range e.gw.Log() {
		if l.Type() == typ && l.Event.GetThreadId() == thread {
			n++
		}
	}
	return n
}

func TestStopTaskCancelsNoQueuedInput(t *testing.T) {
	e := newEnv(t, types.Capabilities{Tasks: true})
	a, _ := e.running("ses_1")
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "bg1", Kind: "shell"}))
	e.gw.WaitLog("ses_1", "session.task.started main")
	held := e.gw.UserText("ses_1", "held")
	e.waitRefused("ses_1", held)
	stop := e.gw.UserStopTarget("ses_1", stopTask("bg1"))
	e.gw.WaitLog("ses_1", "message.accepted main "+stop)
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"task:bg1"}) })
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "bg1", Outcome: "stopped"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if a.Stops() != 0 {
		t.Fatalf("the task stop stopped the turn %d times", a.Stops())
	}
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{held + "-2"}) {
		t.Fatalf("call %v, want the held message", c.IDs())
	}
	for _, l := range e.gw.Log() {
		if l.Event.GetType() == "message.cancelled" {
			t.Fatalf("a task stop cancelled %v", l)
		}
	}
}

func TestStopKeepsQueuedInput(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, _ := e.running("ses_1")
	held := e.gw.UserText("ses_1", "held")
	e.waitRefused("ses_1", held)
	stop := e.gw.UserStopTarget("ses_1", &corev1.StopContent{})
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	if acceptedOf(e, stop) == nil {
		t.Fatal("the stop was not accepted")
	}
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{held + "-2"}) {
		t.Fatalf("call %v, want the held message", c.IDs())
	}
	for _, l := range e.gw.Log() {
		if l.Event.GetType() == "message.cancelled" {
			t.Fatalf("a stop without cancelQueued cancelled %v", l)
		}
	}
}

func TestStopTaskCancelsQueuedInput(t *testing.T) {
	e := newEnv(t, types.Capabilities{Tasks: true})
	a, _ := e.running("ses_1")
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "bg1", Kind: "shell"}))
	e.gw.WaitLog("ses_1", "session.task.started main")
	held := e.gw.UserText("ses_1", "held")
	e.waitRefused("ses_1", held)
	target := stopTask("bg1")
	target.CancelQueued = true
	stop := e.gw.UserStopTarget("ses_1", target)
	e.gw.WaitLog("ses_1", "message.cancelled "+held+" stopped")
	acc := acceptedOf(e, stop)
	if c := findEvent(e, "message.cancelled", ""); c.GetCause() != acc.GetId() || !sameAppend(e.gw.Frames(), acc.GetId(), c.GetId()) {
		t.Fatalf("cancelled %v, want caused by %s in one Append", c, acc.GetId())
	}
	e.gw.Wait(func() bool { return slices.Equal(a.TargetStops(), []string{"task:bg1"}) })
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "bg1", Outcome: "stopped"}), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if a.Stops() != 0 {
		t.Fatalf("the task stop stopped the turn %d times", a.Stops())
	}
	e.noCall(a)
}

func TestStopTargetCancelSparesDelivery(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "delivered")
	d := a.NextCall(t)
	m3 := e.gw.UserText("ses_1", "held")
	target := stopTask("bg1")
	target.CancelQueued = true
	stop := e.gw.UserStopTarget("ses_1", target)
	e.gw.WaitLog("ses_1", "message.cancelled "+m3+" stopped")
	if acceptedOf(e, stop) == nil {
		t.Fatal("the stop was not accepted")
	}
	d.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+m2)
	for _, l := range e.gw.Log() {
		if l.Event.GetType() == "message.cancelled" && l.Event.GetData().GetMessageCancelled().GetMessageId() == m2 {
			t.Fatalf("the stop cancelled a delivered message %v", l)
		}
	}
	if a.Stops() != 0 {
		t.Fatal("a task stop called StopTurn")
	}
}

func TestEventsFlowDuringDelivery(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "follow-up")
	d := a.NextCall(t)
	a.Emit(
		finished("main", message(types.KindAssistantToolCall, "c1", `{"tool":"shell","rawName":"Bash","input":{"command":"sleep 40"}}`)),
		on("main", &corev1.MessageProgressData{CallId: "c1", Text: "tick"}),
	)
	e.gw.WaitLog("ses_1", "message.created main assistant.tool_call")
	asked := ask(e, a, "main", "req-1")
	if !e.gw.Answer("ses_1", asked.GetId(), map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"a"}}}) {
		t.Fatal("the gateway refused the answer")
	}
	if got := waitAnswers(e, a, 1); len(got) != 1 || got[0].RequestID != "req-1" {
		t.Fatalf("answers %+v", got)
	}
	if acceptedOf(e, m2) != nil {
		t.Fatal("the delivery was accepted before it returned")
	}
	d.Return(nil)
	e.gw.WaitLog("ses_1", "message.accepted main "+m2)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
}
