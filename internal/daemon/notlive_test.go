// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// copyEnv is an env whose working copy has what the test says.
type copyEnv struct {
	*env
	asked int
}

func newCopyEnv(t *testing.T) *copyEnv { return &copyEnv{env: newEnv(t, fakeadapter.AllCaps)} }

func (e *copyEnv) has(n *directory.NotLive, err error) {
	e.dir.mu.Lock()
	defer e.dir.mu.Unlock()
	e.dir.look = func(context.Context) (*directory.NotLive, error) {
		e.dir.mu.Lock()
		defer e.dir.mu.Unlock()
		e.asked++
		return n, err
	}
}

// changes has the agent change a file now, and time go on.
func (e *copyEnv) changes() *directory.NotLive {
	e.clk.Advance(time.Second)
	n := &directory.NotLive{Text: "a file", Changed: e.clk.Now()}
	e.has(n, nil)
	e.clk.Advance(time.Second)
	return n
}

// ends ends a session's turn, and returns once the daemon has looked at the working copy if it does.
func (e *copyEnv) ends(a *fakeadapter.Adapter, o types.Outcome) {
	e.t.Helper()
	e.clk.Advance(time.Second)
	n := countType(e.env, "session.turn.ended", types.MainThreadID)
	a.Emit(turnEnded(o))
	e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", types.MainThreadID) > n })
	e.looked()
}

func (e *copyEnv) looked() {
	e.t.Helper()
	e.sync()
	e.gw.Wait(func() bool {
		busy := make(chan bool, 1)
		return !e.d.post(func() { busy <- e.d.looking }) || !<-busy
	})
	e.settle()
}

func (e *copyEnv) times() int {
	e.dir.mu.Lock()
	defer e.dir.mu.Unlock()
	return e.asked
}

// told is which sessions got a notice, in the log's order.
func (e *copyEnv) told() (out []string) {
	for _, l := range e.gw.Log() {
		if l.Type() == "message.queued" && l.Event.GetData().GetMessageQueued().GetMessage().GetSystem().GetReason() == "change_not_live" {
			out = append(out, l.Event.GetSessionId())
		}
	}
	return out
}

func (e *copyEnv) wantTold(want ...string) {
	e.t.Helper()
	if got := e.told(); !slices.Equal(got, want) {
		e.t.Fatalf("told %q, want %q", got, want)
	}
}

// next lets the session start its next turn with one message.
func (e *copyEnv) next(a *fakeadapter.Adapter, origin types.Origin) {
	e.t.Helper()
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" {
		e.t.Fatalf("call %s, want StartTurn", c.Method)
	}
	started := func() int { return countType(e.env, "session.turn.started", "main") }
	n := started()
	c.Return(nil)
	a.Emit(turnStarted(origin))
	e.gw.Wait(func() bool { return started() > n })
}

func TestAChangeThatIsNotLiveIsToldAtTheTurnsEnd(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	n := e.changes()
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
	ev := notices(e.env, "ses_1")[0]
	if got := ev.GetData().GetMessageQueued().GetMessage().GetSystem().GetText(); got != "a file" || ev.GetCause() != lastMainEnd(e.env).GetId() || ev.GetActor().GetKind() != "system" {
		t.Fatalf("the notice is %v", ev)
	}
	e.dir.mu.Lock()
	told := e.dir.told
	e.dir.mu.Unlock()
	if !slices.Equal(told, []*directory.NotLive{n}) {
		t.Fatalf("the directory knows that %v was told", told)
	}
	e.next(a, types.OriginSystem)
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
	if e.times() != 2 {
		t.Errorf("looked %d times at the ends of two turns", e.times())
	}
}

func TestATurnThatDoesNotEndNormallyIsNotToldYet(t *testing.T) {
	for _, o := range []types.Outcome{types.OutcomeStopped, types.OutcomeFailed} {
		t.Run(string(o), func(t *testing.T) {
			e := newCopyEnv(t)
			a, _ := e.running("ses_1")
			e.changes()
			e.ends(a, o)
			if e.wantTold(); e.times() != 0 {
				t.Fatalf("looked %d times", e.times())
			}
			e.gw.UserText("ses_1", "go on")
			e.next(a, types.OriginUser)
			e.ends(a, types.OutcomeCompleted)
			e.wantTold("ses_1")
		})
	}
}

func TestAChangeMadeOutsideTheTurnIsNotTold(t *testing.T) {
	e := newCopyEnv(t)
	e.changes()
	a, _ := e.running("ses_1")
	e.ends(a, types.OutcomeCompleted)
	if e.wantTold(); e.times() != 1 {
		t.Fatalf("looked %d times", e.times())
	}
	e.changes()
	e.clk.Advance(time.Minute)
	e.gw.UserText("ses_1", "go on")
	e.next(a, types.OriginUser)
	e.ends(a, types.OutcomeCompleted)
	e.wantTold()
}

func TestTheLastSessionToStopIsTold(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	b, _ := e.running("ses_2")
	e.changes()
	e.ends(b, types.OutcomeCompleted)
	e.wantTold()
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
}

func TestASessionThatBeganLaterHoldsNothingUp(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	e.changes()
	e.running("ses_2")
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
}

func TestTheUserStoppedTheLastSession(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	b, _ := e.running("ses_2")
	e.changes()
	e.ends(b, types.OutcomeCompleted)
	e.ends(a, types.OutcomeStopped)
	e.gw.UserText("ses_2", "something else")
	e.next(b, types.OriginUser)
	e.ends(b, types.OutcomeCompleted)
	e.wantTold()
	e.gw.UserText("ses_1", "go on")
	e.next(a, types.OriginUser)
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
}

func TestASessionStopsWithItsSubagents(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	a.Emit(on("sub", &corev1.SessionThreadStartedData{Kind: "subagent", Background: ptr(true)}), on("sub", &corev1.SessionTurnStartedData{}),
		on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "dev", Kind: "shell", Command: ptr("npm run dev")}))
	e.sync()
	e.ends(a, types.OutcomeCompleted)
	if e.changes(); e.times() != 0 {
		t.Fatalf("looked %d times while the subagent runs", e.times())
	}
	a.Emit(on("sub", &corev1.SessionTurnEndedData{Outcome: "completed"}), on("sub", &corev1.SessionThreadEndedData{Outcome: "completed"}))
	e.looked()
	e.wantTold("ses_1")
}

func TestAMessageThatWaitsGoesFirst(t *testing.T) {
	caps := fakeadapter.AllCaps
	caps.DeliverIntoRunningTurn = false
	e := &copyEnv{env: newEnv(t, caps)}
	a, _ := e.running("ses_1")
	e.changes()
	e.waitKnown("ses_1", e.gw.UserText("ses_1", "and this"))
	e.ends(a, types.OutcomeCompleted)
	e.next(a, types.OriginUser)
	e.wantTold()
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
}

func TestNothingIsToldWhileSelfChangesAreOff(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	e.changes()
	e.gw.SetSelfEdit(false)
	e.gw.Wait(func() bool { return !e.inUse().Frame.GetSelfEdit() })
	e.ends(a, types.OutcomeCompleted)
	if e.wantTold(); e.times() != 0 {
		t.Fatalf("looked %d times", e.times())
	}
}

func TestAKeptPushIsToldWhenItIsDecided(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	n := e.changes()
	e.has(nil, directory.ErrUndecided)
	e.ends(a, types.OutcomeCompleted)
	e.clk.Advance(time.Minute)
	e.settle()
	if e.wantTold(); e.times() != 1 {
		t.Fatalf("looked %d times", e.times())
	}
	e.has(n, nil)
	e.dir.host.Decided()
	e.looked()
	e.wantTold("ses_1")
}

func TestADecisionDuringTheLookIsNotLost(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	n := e.changes()
	e.dir.mu.Lock()
	decided := e.dir.host.Decided
	e.dir.look = func(context.Context) (*directory.NotLive, error) {
		e.has(n, nil)
		decided()
		return nil, directory.ErrUndecided
	}
	e.dir.mu.Unlock()
	e.ends(a, types.OutcomeCompleted)
	e.gw.Wait(func() bool { return e.times() == 1 })
	e.looked()
	e.wantTold("ses_1")
}

// late has the daemon look at the working copy at the end of a's turn, and hands out what lets the answer, n, through.
// What the daemon sees after that look is next.
func (e *copyEnv) late(a *fakeadapter.Adapter, n, next *directory.NotLive) (answer func()) {
	e.t.Helper()
	gate, asked := make(chan struct{}), make(chan struct{})
	e.dir.mu.Lock()
	e.dir.look = func(context.Context) (*directory.NotLive, error) {
		e.has(next, nil)
		close(asked)
		<-gate
		return n, nil
	}
	e.dir.mu.Unlock()
	e.emitsEnd(a)
	<-asked
	return func() {
		close(gate)
		e.looked()
	}
}

func (e *copyEnv) emitsEnd(a *fakeadapter.Adapter) {
	e.t.Helper()
	n := countType(e.env, "session.turn.ended", types.MainThreadID)
	e.clk.Advance(time.Second)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", types.MainThreadID) > n })
}

func TestAnAnswerThatATurnOvertookIsNotTold(t *testing.T) {
	for name, c := range map[string]struct {
		by   string
		runs bool
	}{
		"the same conversation goes on": {by: "ses_1"},
		"another one begins":            {by: "ses_2"},
		"another one was at it":         {by: "ses_2", runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyEnv(t)
			a, _ := e.running("ses_1")
			b, _ := e.running("ses_2")
			if !c.runs {
				e.ends(b, types.OutcomeCompleted)
			}
			answer := e.late(a, e.changes(), nil)
			commits := map[string]*fakeadapter.Adapter{"ses_1": a, "ses_2": b}[c.by]
			if !c.runs {
				e.gw.UserText(c.by, "commit it")
				e.next(commits, types.OriginUser)
			}
			e.emitsEnd(commits)
			answer()
			e.wantTold()
			if e.times() != 1 {
				t.Errorf("looked %d times after the answer that was overtaken", e.times())
			}
		})
	}
}

func TestAnAnswerThatACommitOvertookIsNotTold(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	b, _ := e.running("ses_2")
	e.ends(b, types.OutcomeCompleted)
	n := e.changes()
	e.gw.UserText("ses_2", "commit it, then go on")
	e.next(b, types.OriginUser)
	answer := e.late(a, n, nil)
	e.dir.host.Decided()
	answer()
	e.wantTold()
}

func TestAnAnswerThatWasOvertakenIsAskedForAgain(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	b, _ := e.running("ses_2")
	e.ends(b, types.OutcomeCompleted)
	n := e.changes()
	answer := e.late(a, n, n)
	e.gw.UserText("ses_2", "something else, for an hour")
	e.next(b, types.OriginUser)
	answer()
	e.wantTold("ses_1")
}

func TestRunRemindsAgainOnceAKeptPushWasReplaced(t *testing.T) {
	e := newDirectoryEnv(t)
	write := func(text string) {
		t.Helper()
		time.Sleep(50 * time.Millisecond)
		if err := os.WriteFile(filepath.Join(e.paths.PaddockHome(), "AGENTS.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
	write("One\n")
	e.git("commit", "-qam", "One")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	time.Sleep(1500 * time.Millisecond)

	e.gw.UserText("ses_1", "again")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.FailCalls(nil)
	write("Two\n")
	if out := e.git("commit", "-qam", "Two"); !strings.HasPrefix(out, "Live: ") {
		t.Fatalf("git commit printed %q", out)
	}
	write("Three\n")
	a.Emit(turnEnded(types.OutcomeCompleted))
	if c := e.op.Next(t).NextCall(t); c.Method != "StartTurn" || !strings.Contains(c.Messages[0].GetSystem().GetText(), "no effect:\n  ## main\n   M AGENTS.md\nTo put") {
		t.Fatalf("the session got %s %v", c.Method, c.Messages[0])
	}
}

func TestARestartRepeatsNothing(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	n := e.changes()
	e.has(nil, nil)
	e.ends(a, types.OutcomeCompleted)
	e.boot(linkv1.Start_START_RESTART)
	e.has(n, nil)
	e.settle()
	if e.wantTold(); e.times() != 1 {
		t.Fatalf("looked %d times", e.times())
	}
	e.dir.host.Decided()
	e.looked()
	e.wantTold("ses_1")
}

func TestAChangeOfAnInterruptedTurnIsToldAfterTheNextOne(t *testing.T) {
	e := newCopyEnv(t)
	e.running("ses_1")
	n := e.changes()
	e.boot(linkv1.Start_START_CRASH)
	e.has(n, nil)
	a := e.op.Next(t)
	e.next(a, types.OriginSystem)
	e.ends(a, types.OutcomeCompleted)
	e.wantTold("ses_1")
}

func TestTheDaemonIsNotIdleWhileItLooks(t *testing.T) {
	e := newCopyEnv(t)
	a, _ := e.running("ses_1")
	gate := make(chan struct{})
	e.dir.mu.Lock()
	e.dir.look = func(ctx context.Context) (*directory.NotLive, error) { <-gate; return nil, nil }
	e.dir.mu.Unlock()
	a.Emit(turnEnded(types.OutcomeCompleted))
	idle := func() bool {
		e.sync()
		got := make(chan bool, 1)
		e.d.post(func() { got <- e.d.idleNow() })
		return <-got
	}
	if idle() {
		t.Error("idle during the look")
	}
	close(gate)
	e.gw.Wait(idle)
}
