// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// asks gives what waits until the daemon has asked the harness n times from now on what runs in it. All that it made of
// the answers before is in the log then.
func (e *env) asks(a *fakeadapter.Adapter) func(n int) {
	e.t.Helper()
	e.settle()
	e.waitLiveIdle("ses_1")
	before := a.Asked()
	return func(n int) {
		e.t.Helper()
		e.gw.Wait(func() bool {
			if a.Asked() == before+n {
				return true
			}
			e.clk.Advance(time.Second)
			return false
		})
		e.settle()
	}
}

// waitWork waits, as the daemon's clock goes on, until it has told this of the harness's work.
func (e *env) waitWork(sid string, ok func(*corev1.LiveWork) bool) *linkv1.LiveReport {
	e.t.Helper()
	var last *linkv1.LiveReport
	e.gw.Wait(func() bool {
		if r := e.gw.WorkReports(sid); len(r) > 0 && ok(r[len(r)-1].Work) {
			last = r[len(r)-1]
			return true
		}
		e.clk.Advance(time.Second)
		return false
	})
	return last
}

func background(task, thread string) []adapter.Event {
	bg := true
	return []adapter.Event{on(thread, &corev1.SessionThreadStartedData{Kind: "subagent", Background: &bg}), on(thread, &corev1.SessionTurnStartedData{}),
		on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: task, Kind: "shell"})}
}

func TestWhatAHarnessLeavesOutTwiceIsOver(t *testing.T) {
	for _, tc := range []struct {
		name   string
		begins int
		end    string
		reason func(*corev1.EventData) string
	}{
		{"a thread before its first turn", 1, "session.thread.killed c1", func(d *corev1.EventData) string { return d.GetSessionThreadKilled().GetReason() }},
		{"a thread in a turn", 2, "session.thread.killed c1", func(d *corev1.EventData) string { return d.GetSessionThreadKilled().GetReason() }},
		{"a task", 3, "session.task.killed main", func(d *corev1.EventData) string { return d.GetSessionTaskKilled().GetReason() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a, _ := e.running("ses_1")
			asked := e.asks(a)
			gate := make(chan struct{})
			defer close(gate)
			a.SetWorkGate(gate)
			a.Emit(background("k1", "c1")[:tc.begins]...)
			all := e.log("ses_1")
			works := a.Works(&corev1.LiveWork{})
			for n, lost := range []bool{true, false, true, true} {
				asked(n + 1)
				if got := e.sessionLog("ses_1"); !slices.Equal(got, all) {
					t.Fatalf("after %d answers the log is %q, want it unchanged", n, got)
				}
				if a.Works(&corev1.LiveWork{}); !lost {
					a.Works(works)
				}
				gate <- struct{}{}
			}
			e.gw.WaitLog("ses_1", tc.end)
			typ, thread, _ := strings.Cut(tc.end, " ")
			ev := findEvent(e, typ, thread)
			if ev.GetActor().GetKind() != "system" || ev.Cause != nil || tc.reason(ev.GetData()) != "not_running" {
				t.Fatalf("the end is %v", ev)
			}
			if turn := findEvent(e, "session.turn.started", thread); thread == "c1" && ev.GetTurnId() != turn.GetTurnId() {
				t.Fatalf("the end names the turn %q, want %q", ev.GetTurnId(), turn.GetTurnId())
			}
		})
	}
}

// TestALateEndWins: what the harness says of its work counts, also after the daemon has ended it.
func TestALateEndWins(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(background("k1", "c1")...)
	asked := e.asks(a)
	a.Works(&corev1.LiveWork{})
	asked(2)
	e.gw.WaitLog("ses_1", "session.task.killed main")
	a.Emit(over("c1", types.OutcomeCompleted), on("c1", &corev1.SessionTurnStartedData{}), over("c1", types.OutcomeCompleted),
		on("c1", &corev1.SessionThreadEndedData{Outcome: "completed"}), on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "k1", Outcome: "completed"}))
	e.settle()
	got := e.sessionLog("ses_1")
	want := []string{"session.thread.killed c1", "session.task.killed main", "session.turn.ended c1 completed", "session.turn.started c1",
		"session.turn.ended c1 completed", "session.thread.ended c1 completed", "session.task.ended main"}
	if i := slices.Index(got, want[0]); i < 0 || !slices.Equal(got[i:], want) {
		t.Fatalf("the log is %q, want at its end %q", got, want)
	}
}

func TestAHarnessThatDoesNotAnswerLosesNothing(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(background("k1", "c1")...)
	before, asked := e.log("ses_1"), e.asks(a)
	a.Works(&corev1.LiveWork{})
	a.FailWork(errBoom)
	asked(4)
	if got := e.sessionLog("ses_1"); !slices.Equal(got, before) {
		t.Fatalf("the log is %q, want %q", got, before)
	}
}

// TestAQuietHarnessIsLeftAlone: a harness in which nothing runs is asked once after what it reported last, because it
// can have begun something that it did not tell of.
func TestAQuietHarnessIsLeftAlone(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	asked, before := e.asks(a), a.Asked()
	asked(1)
	e.clk.Advance(minute)
	e.settle()
	e.clk.Advance(minute)
	if n := a.Asked() - before; n != 1 {
		t.Fatalf("asked %d times, want once", n)
	}
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "k1", Kind: "shell"}))
	asked(3)
}

// TestWhatTheHarnessSaysOfItsWorkIsTold: with the facts, and by itself when it has changed. It names the last event that
// the harness had come to.
func TestWhatTheHarnessSaysOfItsWorkIsTold(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.waitWork("ses_1", func(w *corev1.LiveWork) bool { return len(w.Threads) == 1 && w.Threads[0].Running })
	last := func() string { l := e.gw.Log(); return l[len(l)-1].Event.GetId() }

	a.Emit(background("k1", "c1")...)
	w := a.Works(&corev1.LiveWork{})
	w.Threads[1].Model, w.Threads[1].TotalTokens = proto.String("m-small"), proto.Int64(300)
	w.Tasks[0].Output = &corev1.TaskOutput{Text: "one\n", TotalBytes: 4}
	a.Works(w)
	e.settle()
	r := e.waitWork("ses_1", func(got *corev1.LiveWork) bool { return proto.Equal(got, w) })
	if r.Facts != nil || r.CheckedAt != "" || r.GetAsOf() != last() {
		t.Fatalf("the report is %v, want only the work, as of %s", r, last())
	}

	asked, n := e.asks(a), len(e.gw.WorkReports("ses_1"))
	asked(2)
	if got := len(e.gw.WorkReports("ses_1")); got != n {
		t.Fatalf("%d reports of the same work", got-n)
	}

	now := proto.CloneOf(w)
	now.Tasks[0].Output = &corev1.TaskOutput{Text: "one\ntwo\n", TotalBytes: 8}
	a.Works(now)
	e.waitWork("ses_1", func(got *corev1.LiveWork) bool { return proto.Equal(got, now) })

	gate, was, before := make(chan struct{}), a.Asked(), last()
	a.SetWorkGate(gate)
	e.gw.Wait(func() bool { e.clk.Advance(time.Second); return a.Asked() > was })
	a.SetWorkGate(nil)
	a.Emit(on("c2", &corev1.SessionThreadStartedData{Kind: "subagent"}))
	e.gw.WaitLog("ses_1", "session.thread.started c2")
	close(gate)
	two := func(got *corev1.LiveWork) bool { return len(got.Threads) == 3 }
	if r := e.waitWork("ses_1", two); r.GetAsOf() != before {
		t.Fatalf("a thread that began while the harness was asked is told as of %s, want %s", r.GetAsOf(), before)
	}
	n = len(e.gw.WorkReports("ses_1"))
	e.gw.Wait(func() bool { e.clk.Advance(time.Second); return len(e.gw.WorkReports("ses_1")) > n })
	if r := e.waitWork("ses_1", two); r.GetAsOf() != last() {
		t.Fatalf("then it is told as of %s, want %s", r.GetAsOf(), last())
	}

	a.FailFacts(errBoom)
	n = len(e.gw.WorkReports("ses_1"))
	a.Emit(over("c1", types.OutcomeCompleted))
	e.gw.Wait(func() bool { return len(e.gw.WorkReports("ses_1")) == n+1 })
	if r := e.gw.WorkReports("ses_1")[n]; r.Facts != nil || r.GetAsOf() != last() {
		t.Fatalf("the report at a turn's end of a harness without facts is %v, want only the work, as of %s", r, last())
	}
}

// TestWorkIsToldAgainAfterEachWelcome: the gateway shows what slept as unknown until then. One that comes while the
// harness takes settings is not forgotten.
func TestWorkIsToldAgainAfterEachWelcome(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)
	a.Emit(background("k1", "c1")...)
	runs := func(w *corev1.LiveWork) bool { return len(w.Threads) == 2 && len(w.Tasks) == 1 }
	e.waitWork("ses_1", runs)
	e.asks(a)
	n := len(e.gw.WorkReports("ses_1"))
	e.reconnect()
	e.gw.Wait(func() bool { r := e.gw.WorkReports("ses_1"); return len(r) > n && runs(r[len(r)-1].Work) })

	e.asks(a)
	gate := make(chan struct{})
	a.SetSetGate(gate)
	e.gw.SetConfig(&corev1.Config{})
	e.gw.Wait(func() bool { return len(a.Sets()) > 0 })
	n = len(e.gw.WorkReports("ses_1"))
	e.reconnect()
	if got := len(e.gw.WorkReports("ses_1")); got != n {
		t.Fatalf("%d reports while the harness takes settings", got-n)
	}
	close(gate)
	e.gw.Wait(func() bool { r := e.gw.WorkReports("ses_1"); return len(r) > n && runs(r[len(r)-1].Work) })
}

// TestTheNextHarnessKnowsTheOneBefore: it has to know the children that go on in it. A new conversation has none.
func TestTheNextHarnessKnowsTheOneBefore(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	next := func(a *fakeadapter.Adapter, text string) *fakeadapter.Adapter {
		a.End()
		a.FailSet(adapter.ErrEnded)
		e.gw.UserText("ses_1", text)
		return e.op.Next(t)
	}
	b := next(a, "go on")
	if a.Opts.Before != nil || b.Opts.Before != adapter.Adapter(a) {
		t.Fatalf("the first harness knows %v, the second %v; want none and the first", a.Opts.Before, b.Opts.Before)
	}
	b.NextCall(t).Return(nil)
	b.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool {
		return strings.Count(strings.Join(e.sessionLog("ses_1"), "\n"), "session.turn.ended main completed") == 2
	})
	e.op.FailNext(types.ErrConversationLost)
	if c := next(b, "and on"); c.Opts.Conversation != nil || c.Opts.Before != nil {
		t.Fatalf("the harness of a new conversation has %v and knows %v", c.Opts.Conversation, c.Opts.Before)
	}
}

// TestWhatRanInALostHarnessIsOver: its work ends in the log before the next harness says anything.
func TestWhatRanInALostHarnessIsOver(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	a, _ := e.running("ses_1")
	a.Emit(background("k1", "c1")...)
	a.Emit(on("c2", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c2", &corev1.SessionTurnStartedData{}), over("c2", types.OutcomeCompleted),
		turnEnded(types.OutcomeCompleted))
	before := e.log("ses_1")
	a.FailSet(adapter.ErrEnded)
	e.gw.UserText("ses_1", "go on")
	b := e.op.Next(t)
	b.NextCall(t)
	got := slices.DeleteFunc(e.log("ses_1")[len(before):], func(l string) bool { return strings.HasPrefix(l, "message.") })
	if want := []string{"session.thread.killed c1", "session.task.killed main"}; !slices.Equal(got, want) {
		t.Fatalf("the log goes on with %q, want %q", got, want)
	}
}

// TestARestartNamesWhatRan: the notice after a planned restart names the background work that ran, not what had ended.
func TestARestartNamesWhatRan(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(background("k1", "c1")...)
	a.Emit(background("k2", "c2")...)
	a.Emit(over("c1", types.OutcomeCompleted), on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "k2", Outcome: "completed"}),
		on("c3", &corev1.SessionThreadStartedData{Kind: "subagent"}), on("c3", &corev1.SessionTurnStartedData{}))
	e.sync()
	e.d.Restart()
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	e.boot(linkv1.Start_START_RESTART)
	ns := notices(e, "ses_1")
	if len(ns) != 1 {
		t.Fatalf("notices %v", ns)
	}
	text := ns[0].GetData().GetMessageQueued().GetMessage().GetSystem().GetText()
	if want := " Background subagent c2 and background shell k1 are no longer running. "; !strings.Contains(text, want) {
		t.Fatalf("the notice is %q, want in it %q", text, want)
	}
}
