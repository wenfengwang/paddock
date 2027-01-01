// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// goesOn lets the daemon's time go on by the minute, and waits each time until every session has done what is due, or
// waits for its harness.
func (e *env) goesOn(d time.Duration) {
	e.t.Helper()
	for ; d > 0; d -= time.Minute {
		e.clk.Advance(time.Minute)
		e.waitDone()
	}
}

func (e *env) waitDone() {
	e.t.Helper()
	e.gw.Wait(func() bool {
		done := true
		e.d.post(func() {
			for _, s := range e.d.sessions {
				done = done && (s.h != nil && s.h.changing || !s.busy && e.d.next(s) == nil)
			}
		})
		return done
	})
}

// rests has a session's harness run a turn, after which nothing goes on in it.
func (e *env) rests(sid string) *fakeadapter.Adapter {
	e.t.Helper()
	a, _ := e.running(sid)
	e.turnEnds(sid, a)
	return a
}

// ends lets the last of the half hour pass.
func (e *env) ends(a *fakeadapter.Adapter) {
	e.t.Helper()
	e.goesOn(2 * time.Minute)
	if !a.Closed() {
		e.t.Fatal("the process did not end")
	}
}

func (e *env) statusOf(sid string) sessionStatus {
	e.t.Helper()
	var out sessionStatus
	e.d.post(func() { out = *e.d.sessionStatus(e.d.sessions[sid]) })
	return out
}

func (e *env) turnEnds(sid string, a *fakeadapter.Adapter) {
	e.t.Helper()
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return e.gw.MainTurn(sid).GetEnd() != nil })
	e.waitDone()
}

// takes has the harness run a turn with this message alone.
func (e *env) takes(sid string, a *fakeadapter.Adapter, id string) {
	e.t.Helper()
	c := a.NextCall(e.t)
	if !slices.Equal(c.IDs(), []string{id}) {
		e.t.Fatalf("call %s %v, want the message %s", c.Method, c.IDs(), id)
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog(sid, "message.accepted main "+id)
	e.turnEnds(sid, a)
	a.NoCall(e.t)
}

// toldSoFar are the frames in which the gateway was told something of the sessions. It asks what holds the sandbox: the
// answer comes after all of them.
func (e *env) toldSoFar() []*linkv1.DaemonFrame {
	e.t.Helper()
	id, told := strconv.Itoa(len(e.gw.Frames())), []*linkv1.DaemonFrame(nil)
	e.d.post(func() { e.d.request(&linkv1.Request{RequestId: id, Query: linkv1.Query_QUERY_WORK}) })
	e.gw.Wait(func() bool {
		told = e.gw.Frames()
		return slices.ContainsFunc(told, func(f *linkv1.DaemonFrame) bool { return f.GetReply().GetRequestId() == id })
	})
	return slices.DeleteFunc(told, func(f *linkv1.DaemonFrame) bool {
		return f.GetHeartbeat() != nil || f.GetReply() != nil || f.GetHarnessReport() != nil
	})
}

// TestTheProcessOfAnIdleConversationEnds: after half an hour, and nobody is told. The next message has another one, on the
// same conversation.
func TestTheProcessOfAnIdleConversationEnds(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a := e.rests("ses_1")
	e.goesOn(29 * time.Minute)
	if a.Closed() {
		t.Fatal("the process ended before its time")
	}
	e.waitLiveIdle("ses_1")
	told, lines, status := e.toldSoFar(), len(e.gw.SessionLog("ses_1")), e.statusOf("ses_1")
	e.ends(a)
	e.goesOn(time.Hour)
	if got := e.toldSoFar(); len(got) != len(told) {
		t.Fatalf("the gateway was told %v", got[len(told):])
	}
	if got := e.statusOf("ses_1"); status.Model == nil || !reflect.DeepEqual(got, status) {
		t.Fatalf("the status is %+v, and was %+v", got, status)
	}

	m := e.gw.UserText("ses_1", "still there?")
	b := e.op.Next(t)
	if got := deref(b.Opts.Conversation); got != "hs_1" {
		t.Fatalf("the next process is on the conversation %q, want hs_1", got)
	}
	e.takes("ses_1", b, m)
	want := []string{"message.queued user.text still there?", "session.turn.started main origin=user", "message.accepted main " + m, "session.turn.ended main completed"}
	if got := e.gw.SessionLog("ses_1")[lines:]; !slices.Equal(got, want) {
		t.Fatalf("the log goes on with\n%q, want\n%q", got, want)
	}
}

// TestTheNextProcessHidesWhatTheLastOneSent: the harness does not say again what its own servers are sent.
func TestTheNextProcessHidesWhatTheLastOneSent(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	own := &corev1.LiveMCPServer{Name: "own", State: "loaded", Headers: &corev1.StringMap{Values: map[string]string{"X-Key": "hunter2"}}}
	a.Emit(on(types.MainThreadID, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{own}}}}))
	e.turnEnds("ses_1", a)
	e.goesOn(29 * time.Minute)
	e.ends(a)
	e.gw.UserText("ses_1", "again")
	b := e.op.Next(t)
	b.NextCall(t).Return(nil)
	b.Emit(turnStarted(types.OriginUser), on(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "own: 401 for hunter2", Retrying: true}))
	e.gw.WaitLog("ses_1", "session.error.raised main")
	if said := findEvent(e, "session.error.raised", types.MainThreadID).GetData().GetSessionErrorRaised().GetMessage(); said != "own: 401 for [redacted]" {
		t.Fatalf("the error says %q", said)
	}
}

// TestWhatKeepsTheProcessOfAConversation: anything that goes on in it, for as long as it does.
func TestWhatKeepsTheProcessOfAConversation(t *testing.T) {
	const sid, main = "ses_1", types.MainThreadID
	turn := func(e *env, a *fakeadapter.Adapter) {
		c := a.NextCall(e.t)
		c.Return(nil)
		a.Emit(turnStarted(types.OriginUser))
		e.gw.WaitLog(sid, "message.accepted main "+c.IDs()[0])
	}
	for name, begins := range map[string]func(*env, *fakeadapter.Adapter) (ends func() *fakeadapter.Adapter){
		"a turn": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			e.gw.UserText(sid, "work")
			turn(e, a)
			return func() *fakeadapter.Adapter { e.turnEnds(sid, a); return a }
		},
		"a compaction": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			e.gw.UserCompact(sid)
			turn(e, a)
			return func() *fakeadapter.Adapter { e.turnEnds(sid, a); return a }
		},
		"a question": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			e.gw.UserText(sid, "work")
			turn(e, a)
			ask(e, a, main, "req_1")
			return func() *fakeadapter.Adapter { e.turnEnds(sid, a); return a }
		},
		"a child thread": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			a.Emit(on("c1", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c1", &corev1.SessionTurnStartedData{}))
			e.gw.WaitLog(sid, "session.turn.started c1")
			return func() *fakeadapter.Adapter { a.Emit(over("c1", types.OutcomeCompleted)); return a }
		},
		"a task": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			a.Emit(on(main, &corev1.SessionTaskStartedData{TaskId: "k1", Kind: "shell"}))
			e.gw.WaitLog(sid, "session.task.started main")
			return func() *fakeadapter.Adapter {
				a.Emit(on(main, &corev1.SessionTaskEndedData{TaskId: "k1", Outcome: "completed"}))
				return a
			}
		},
		"a message that the harness did not take": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			m := e.gw.UserText(sid, "work")
			a.NextCall(e.t).Return(&types.RefusedError{Reason: "not now"})
			e.waitRefused(sid, m)
			return func() *fakeadapter.Adapter {
				e.gw.UserStopTarget(sid, &corev1.StopContent{CancelQueued: true})
				e.gw.WaitLog(sid, "message.cancelled "+m+" stopped")
				return a
			}
		},
		"a stop that the harness has not taken": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			gate := make(chan struct{})
			a.SetStopGate(gate)
			e.gw.UserText(sid, "work")
			turn(e, a)
			e.gw.UserStop(sid)
			e.waitFor(sid, func(s *session) bool { return s.h.stopping > 0 })
			a.Emit(turnEnded(types.OutcomeStopped))
			e.gw.WaitLog(sid, "session.turn.ended main stopped")
			return func() *fakeadapter.Adapter {
				close(gate)
				e.waitFor(sid, func(s *session) bool { return s.h.stopping == 0 })
				return a
			}
		},
		"a change that takes long": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			gate := make(chan struct{})
			a.SetSetGate(gate)
			e.gw.SetSessionSettings(sid, &corev1.Config{Model: proto.String("m-new")})
			e.waitFor(sid, func(s *session) bool { return s.h.changing })
			return func() *fakeadapter.Adapter { close(gate); e.waitApplied(sid, 2); return a }
		},
		"a change that waits": func(e *env, a *fakeadapter.Adapter) func() *fakeadapter.Adapter {
			a.NeedsNew("model")
			was := a.Works(&corev1.LiveWork{Threads: []*corev1.LiveThread{{Id: "never told of", Running: true}}})
			e.gw.SetSessionSettings(sid, &corev1.Config{Model: proto.String("m-new")})
			e.waitApplied(sid, 2)
			return func() *fakeadapter.Adapter {
				a.Works(was)
				a.Emit(on(main, &corev1.MessageProgressData{CallId: "c", Text: "."}))
				return e.op.Next(e.t)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a := e.rests(sid)
			ends := begins(e, a)
			e.goesOn(3 * time.Hour)
			if a.Closed() {
				t.Fatal("the process ended under it")
			}
			a = ends()
			e.waitDone()
			e.goesOn(29 * time.Minute)
			if a.Closed() {
				t.Fatal("then the process ended before its time")
			}
			e.ends(a)
		})
	}
}

// TestAMessageWhileAnIdleProcessEnds: the next process has it, once the one before is gone.
func TestAMessageWhileAnIdleProcessEnds(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a := e.rests("ses_1")
	gate := make(chan struct{})
	a.SetCloseGate(gate)
	e.goesOn(29 * time.Minute)
	e.clk.Advance(2 * time.Minute)
	<-gate
	m := e.gw.UserText("ses_1", "still there?")
	e.waitKnown("ses_1", m)
	if n := len(e.op.Opened()); n != 1 {
		t.Fatalf("%d processes while the first ends", n)
	}
	gate <- struct{}{}
	b := e.op.Next(t)
	e.takes("ses_1", b, m)
	a.NoCall(t)
}

// TestAnIdleProcessLastsUntilTheWelcomeOfAWake: the message that wakes a sandbox finds the process that its conversation
// had. What else has rested for so long ends then.
func TestAnIdleProcessLastsUntilTheWelcomeOfAWake(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, b := e.rests("ses_1"), e.rests("ses_2")
	e.goesOn(5 * time.Minute)

	e.clk.slept.Store(int64(3 * time.Hour))
	e.goesOn(5 * time.Minute)
	e.gw.SetDown(true)
	e.goesOn(5 * time.Minute)
	if a.Closed() || b.Closed() {
		t.Fatal("a process ended before the Welcome")
	}
	m := e.gw.UserText("ses_1", "good morning")
	e.comesBack()
	e.takes("ses_1", a, m)
	e.gw.Wait(b.Closed)
	if n := len(e.op.Opened()); n != 2 {
		t.Fatalf("%d processes were opened, want the 2 from before", n)
	}
	e.goesOn(29 * time.Minute)
	if a.Closed() {
		t.Fatal("the process ended before its time")
	}
	e.ends(a)
}

// TestAChangeOpensNoProcess: one that comes after the process has ended is for the next, and the log has it then.
func TestAChangeOpensNoProcess(t *testing.T) {
	for name, change := range map[string]func(*env){
		"the session's settings, sent again": func(e *env) { e.gw.SetSessionSettings("ses_1", &corev1.Config{}) },
		"the agent's instructions": func(e *env) {
			e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Instructions = "Be brief." })
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a := e.rests("ses_1")
			e.goesOn(29 * time.Minute)
			e.ends(a)
			change(e)
			e.toldSoFar()
			e.goesOn(time.Hour)
			if n := len(e.op.Opened()); n != 1 {
				t.Fatalf("%d processes were opened, want the first only", n)
			}
			m := e.gw.UserText("ses_1", "still there?")
			e.takes("ses_1", e.op.Next(t), m)
			if n := len(e.applied("ses_1")); n != 2 {
				t.Fatalf("the log has %d settings, want those of the first process and the change", n)
			}
		})
	}
}

// TestReadingKeepsNoProcess: neither the question what holds the sandbox nor a new connection keeps one or opens one.
func TestReadingKeepsNoProcess(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a := e.rests("ses_1")
	e.goesOn(20 * time.Minute)
	e.toldSoFar()
	e.reconnect()
	e.goesOn(9 * time.Minute)
	e.ends(a)
	e.reconnect()
	e.goesOn(5 * time.Minute)
	if n := len(e.op.Opened()); n != 1 {
		t.Fatalf("%d processes were opened, want the first only", n)
	}
}
