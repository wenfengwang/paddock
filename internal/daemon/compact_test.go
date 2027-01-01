// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"slices"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
)

func TestCompactRunsAsItsOwnTurnOnceIdle(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, m1 := e.running("ses_1")
	compact := e.gw.UserCompact("ses_1")
	e.noCall(a)
	m2 := e.gw.UserText("ses_1", "into the running turn")
	d := a.NextCall(t)
	if d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{m2}) {
		t.Fatalf("call %s %v", d.Method, d.IDs())
	}
	d.Return(nil)
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if c.Method != "Compact" || !slices.Equal(c.IDs(), []string{compact}) || c.Messages[0].GetKind() != string(types.KindUserCompact) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+compact)
	m3 := e.gw.UserText("ses_1", "after the compaction")
	e.noCall(a)
	a.Emit(on(types.MainThreadID, &corev1.SessionContextCompactedData{Trigger: "manual"}), turnEnded(types.OutcomeCompleted))
	c3 := a.NextCall(t)
	if c3.Method != "StartTurn" || !slices.Equal(c3.IDs(), []string{m3}) {
		t.Fatalf("call %s %v", c3.Method, c3.IDs())
	}
	c3.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.wantLog("ses_1",
		"session.lifecycle.created",
		"message.queued user.text hello",
		"session.thread.started main",
		"session.turn.started main origin=user",
		"message.accepted main "+m1,
		"message.queued user.compact",
		"message.queued user.text into the running turn",
		"message.accepted main "+m2,
		"session.turn.ended main completed",
		"session.turn.started main origin=user",
		"message.accepted main "+compact,
		"message.queued user.text after the compaction",
		"session.context.compacted main manual",
		"session.turn.ended main completed",
		"session.turn.started main origin=user",
		"message.accepted main "+m3,
	)
	start := findEvent(e, "session.turn.started", "main")
	if acc := acceptedOf(e, compact); acc.GetTurnId() == start.GetTurnId() || acc.GetTurnId() == "" {
		t.Fatalf("the compact is accepted by turn %q", acc.GetTurnId())
	}
}

func TestCompactWaitsForTheMessagesHeldBeforeIt(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "refused")
	d := a.NextCall(t)
	d.Return(&types.RefusedError{Reason: "busy"})
	compact := e.gw.UserCompact("ses_1")
	m3 := e.gw.UserText("ses_1", "behind the compact")
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m2 + "-2"}) {
		t.Fatalf("call %s %v, want StartTurn [%s-2]", c.Method, c.IDs(), m2)
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	m4 := e.gw.UserText("ses_1", "after the turn started")
	d = a.NextCall(t)
	if d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{m4}) {
		t.Fatalf("call %s %v, want Deliver [%s] into the running turn", d.Method, d.IDs(), m4)
	}
	d.Return(&types.RefusedError{Reason: "busy"})
	a.Emit(turnEnded(types.OutcomeCompleted))
	c2 := a.NextCall(t)
	if c2.Method != "Compact" || !slices.Equal(c2.IDs(), []string{compact}) {
		t.Fatalf("call %s %v", c2.Method, c2.IDs())
	}
	c2.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeFailed))
	c3 := a.NextCall(t)
	if c3.Method != "StartTurn" || !slices.Equal(c3.IDs(), []string{m3, m4 + "-2"}) {
		t.Fatalf("call %s %v, want StartTurn [%s %s-2]", c3.Method, c3.IDs(), m3, m4)
	}
}

func TestCompactRunsBeforeTheMessagesHeldBehindIt(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	m2 := e.gw.UserText("ses_1", "refused")
	d := a.NextCall(t)
	d.Return(&types.RefusedError{Reason: "busy"})
	compact := e.gw.UserCompact("ses_1")
	m3 := e.gw.UserText("ses_1", "behind the compact")
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m2 + "-2"}) {
		t.Fatalf("call %s %v, want StartTurn [%s-2]", c.Method, c.IDs(), m2)
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.noCall(a)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c2 := a.NextCall(t)
	if c2.Method != "Compact" || !slices.Equal(c2.IDs(), []string{compact}) {
		t.Fatalf("call %s %v, want Compact [%s]", c2.Method, c2.IDs(), compact)
	}
	c2.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	c3 := a.NextCall(t)
	if c3.Method != "StartTurn" || !slices.Equal(c3.IDs(), []string{m3}) {
		t.Fatalf("call %s %v, want StartTurn [%s]", c3.Method, c3.IDs(), m3)
	}
}

func TestFailedCompactStaysQueued(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, _ := e.open("ses_1")
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.settle()
	compact := e.gw.UserCompact("ses_1")
	c2 := a.NextCall(t)
	if c2.Method != "Compact" {
		t.Fatalf("call %s", c2.Method)
	}
	c2.Return(errBoom)
	e.waitBlocked()
	if got := turnErrors(e, ""); len(got) != 1 || got[0].GetActor().GetKind() != "system" {
		t.Fatalf("compact errors %v", got)
	}
	e.noCall(a)
	if q := e.gw.Queued("ses_1"); !slices.Equal(q, []string{compact}) {
		t.Fatalf("queued %v", q)
	}
	m := e.gw.UserText("ses_1", "next")
	c3 := a.NextCall(t)
	if c3.Method != "Compact" || !slices.Equal(c3.IDs(), []string{compact + "-2"}) {
		t.Fatalf("call %s %v", c3.Method, c3.IDs())
	}
	c3.Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	c4 := a.NextCall(t)
	if c4.Method != "StartTurn" || !slices.Equal(c4.IDs(), []string{m}) {
		t.Fatalf("call %s %v", c4.Method, c4.IDs())
	}
}

func TestStopCancelsAQueuedCompact(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	compact := e.gw.UserCompact("ses_1")
	e.noCall(a)
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	if c := findEvent(e, "message.cancelled", ""); c.GetData().GetMessageCancelled().GetMessageId() != compact || c.GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatalf("cancelled %v", c)
	}
	e.noCall(a)
}

func TestStopEndsACompactTurn(t *testing.T) {
	e := newEnv(t, types.Capabilities{})
	a, c, _ := e.open("ses_1")
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.settle()
	compact := e.gw.UserCompact("ses_1")
	c2 := a.NextCall(t)
	c2.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+compact)
	stop := e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(turnEnded(types.OutcomeStopped))
	e.gw.WaitLog("ses_1", "session.turn.ended main stopped")
	if end := findEvent(e, "session.turn.ended", "main"); end.GetCause() != acceptedOf(e, stop).GetId() {
		t.Fatalf("end %v", end)
	}
}
