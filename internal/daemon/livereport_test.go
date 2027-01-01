// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"slices"
	"sync"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) waitLiveIdle(sid string) {
	e.t.Helper()
	e.gw.Wait(func() bool {
		idle := make(chan bool, 1)
		e.d.post(func() { idle <- !e.d.sessions[sid].h.reporting })
		return <-idle
	})
}

func (e *env) lastModel() string {
	r := e.gw.LiveReports()
	if len(r) == 0 {
		return ""
	}
	return r[len(r)-1].GetFacts().GetModel()
}

func TestLiveFactsReportedAtStartApplyAndTurnEnd(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.Wait(func() bool { return e.lastModel() == "m1" })
	r := e.gw.LiveReports()[len(e.gw.LiveReports())-1]
	if r.GetSessionId() != "ses_1" || r.GetCheckedAt() == "" || r.GetFacts().GetPermissionMode() != "bypass" {
		t.Fatalf("report at start %v", r)
	}
	if env := r.GetFacts().GetEnv().GetValues(); env["PATH"].GetValue() != "/usr/bin" {
		t.Fatalf("env %v", env)
	}
	if sub := r.GetFacts().GetSubagents().GetValues(); len(sub) != 1 || sub[0].GetName() != "reviewer" {
		t.Fatalf("subagents %v", sub)
	}

	s := a.State()
	s.Model = proto.String("m-switched")
	a.SetState(s)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.gw.Wait(func() bool { return e.lastModel() == "m-switched" })

	e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	e.gw.Wait(func() bool { return e.lastModel() == "m2" })
	e.settle()

	n := len(e.gw.LiveReports())
	before := e.gw.LiveReports()[n-1]
	e.clk.Advance(minute)
	m := e.gw.UserText("ses_1", "again")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool {
		return len(slices.DeleteFunc(e.gw.SessionLog("ses_1"), func(l string) bool { return l != "session.turn.ended main completed" })) == 2
	})
	e.gw.Wait(func() bool { return len(e.gw.LiveReports()) > n })
	e.settle()
	reports := e.gw.LiveReports()
	if len(reports) != n+1 {
		t.Fatalf("a turn end with the same facts sent %d reports", len(reports)-n)
	}
	after := reports[n]
	at, _ := corejson.ParseTime(after.GetCheckedAt())
	was, _ := corejson.ParseTime(before.GetCheckedAt())
	if !proto.Equal(after.GetFacts(), before.GetFacts()) || !at.After(was) {
		t.Fatalf("the report at the turn's end has facts %v at %s, want the same facts as %s later", after.GetFacts(), after.GetCheckedAt(), before.GetCheckedAt())
	}
}

func TestLiveFailingQueryKeepsItsLastAnswer(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.Wait(func() bool { return e.lastModel() == "m1" })
	e.settle()

	a.Unread("commands", errors.New("commands timed out"))
	s := a.State()
	s.Model = proto.String("m-switched")
	a.SetState(s)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return e.lastModel() == "m-switched" })
	r := e.gw.LiveReports()[len(e.gw.LiveReports())-1]
	if cmds := r.GetFacts().GetCommands().GetValues(); len(cmds) != 1 || cmds[0].GetName() != "review" {
		t.Fatalf("commands after a failing query %v, want the last answer", cmds)
	}
	if r.GetFacts().GetPermissionMode() != "bypass" || r.GetFacts().GetContext() == nil {
		t.Fatalf("other fields changed: %v", r.GetFacts())
	}
}

func TestLiveEveryQueryFailingSendsNoReport(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.Wait(func() bool { return e.lastModel() == "m1" })
	e.settle()

	n := len(e.gw.LiveReports()) + len(e.gw.WorkReports("ses_1"))
	a.FailFacts(errors.New("harness hung"))
	a.FailWork(errors.New("harness hung"))
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.settle()
	e.waitLiveIdle("ses_1")
	e.settle()
	if got := len(e.gw.LiveReports()) + len(e.gw.WorkReports("ses_1")); got != n {
		t.Fatalf("every query failed and %d reports were sent", got-n)
	}
}

func TestLiveFactsReportedAgainAfterWelcome(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.running("ses_1")
	e.running("ses_2")
	perSession := func() map[string]int {
		n := map[string]int{}
		for _, r := range e.gw.LiveReports() {
			n[r.GetSessionId()]++
		}
		return n
	}
	e.gw.Wait(func() bool { n := perSession(); return n["ses_1"] > 0 && n["ses_2"] > 0 })
	e.settle()

	before := perSession()
	e.reconnect()
	e.gw.Wait(func() bool {
		n := perSession()
		return n["ses_1"] > before["ses_1"] && n["ses_2"] > before["ses_2"]
	})
	e.settle()
	after := perSession()
	for _, id := range []string{"ses_1", "ses_2"} {
		if after[id] != before[id]+1 {
			t.Fatalf("%s sent %d reports after the Welcome, want 1", id, after[id]-before[id])
		}
	}
}

func TestLiveReportOfAClosedAdapterRunsTheQueuedOne(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.Wait(func() bool { return e.lastModel() == "m1" })
	e.settle()

	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.settle()
	e.waitLiveIdle("ses_1")
	s := a.State()
	s.Model = proto.String("m-closed")
	a.SetState(s)
	gate := make(chan struct{})
	a.SetFactsGate(gate)
	e.d.post(func() {
		ses := e.d.sessions["ses_1"]
		e.d.reportLive(ses)
		ses.h.stale = true
	})
	e.gw.Wait(a.Closed)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-reopened")})
	e.gw.UserText("ses_1", "more")
	e.op.Next(t)
	e.gw.Wait(func() bool { return e.lastModel() == "m-reopened" })
	close(gate)
	e.settle()
	for _, r := range e.gw.LiveReports() {
		if r.GetFacts().GetModel() == "m-closed" {
			t.Fatal("the closed adapter's report was sent")
		}
	}
}

func TestLiveNoReportDuringAQueuedApply(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.Wait(func() bool { return e.lastModel() == "m1" })
	e.settle()

	first, second := make(chan struct{}), make(chan struct{})
	a.SetSetGate(first)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	e.gw.Wait(func() bool { return len(a.Sets()) == 1 })
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m3")})
	e.waitDue("ses_1")
	n := len(e.gw.LiveReports())
	release := sync.OnceFunc(func() { close(second) })
	defer release()
	a.SetSetGate(second)
	close(first)
	e.gw.Wait(func() bool { return len(a.Sets()) == 2 })
	e.settle()
	e.waitLiveIdle("ses_1")
	e.settle()
	if got := len(e.gw.LiveReports()); got != n {
		t.Fatalf("%d live reports sent while the queued apply ran", got-n)
	}

	release()
	e.gw.Wait(func() bool { return e.lastModel() == "m3" })
	for _, r := range e.gw.LiveReports()[n:] {
		if r.GetFacts().GetModel() != "m3" {
			t.Fatalf("report with model %q after the applies", r.GetFacts().GetModel())
		}
	}
}
