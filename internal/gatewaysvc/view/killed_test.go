// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"testing"
)

func (b *logb) threadKilled(thread, turn string) {
	b.ev("session.thread.killed", thread, turn, `{"reason":"not_running"}`)
}

func (b *logb) taskKilled(thread, id string) {
	b.ev("session.task.killed", thread, "", fmt.Sprintf(`{"taskId":%q,"reason":"not_running"}`, id))
}

func TestKilledEventsKill(t *testing.T) {
	b := scene()
	b.threadKilled("sub_1", "trn_s")
	turnKill := b.events[len(b.events)-1]
	b.taskKilled("main", "bash_1")
	taskKill := b.events[len(b.events)-1]
	b.ev("session.thread.started", "sub_2", "", `{"kind":"subagent","parentThreadId":"main","background":true}`)
	b.threadKilled("sub_2", "")
	threadKill := b.events[len(b.events)-1]
	f := b.fold()

	wantTurn(t, f, "trn_s", "killed", "not_running")
	if end := turnOf(t, f, "trn_s").EndedAt; end.GetOccurredAt() != turnKill.GetOccurredAt() || end.GetRecordedAt() != turnKill.GetRecordedAt() {
		t.Errorf("the killed turn's end %v, want the event's stamp", end)
	}
	if th, _ := f.Thread("sub_1"); th.State != "killed" || th.GetReason() != "not_running" {
		t.Errorf("the thread of the killed turn: %v", th)
	}
	wantTask(t, f, "bash_1", "killed", "not_running")
	if tk, _ := f.Task("bash_1"); tk.EndedAt.GetOccurredAt() != taskKill.GetOccurredAt() || tk.EndedAt.GetRecordedAt() != taskKill.GetRecordedAt() {
		t.Errorf("the killed task's end %v", tk.EndedAt)
	}
	th, _ := f.Thread("sub_2")
	if th.State != "killed" || th.GetReason() != "not_running" || th.EndedAt.GetRecordedAt() != threadKill.GetRecordedAt() {
		t.Errorf("a thread with no turn: %v", th)
	}
	wantBg(t, f, "|")
}

func TestKilledEventsAreNoOpsOnObjectsNoLongerOpen(t *testing.T) {
	b := scene()
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	b.threadKilled("sub_1", "trn_s")
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"bash_1","outcome":"completed","exitCode":0}`)
	b.taskKilled("main", "bash_1")
	f := b.fold()
	wantTurn(t, f, "trn_s", "completed", "")
	wantTask(t, f, "bash_1", "completed", "")

	b = scene()
	b.ev("session.turn.started", "sub_1", "trn_s2", `{"triggers":[]}`)
	b.threadKilled("sub_1", "trn_s")
	f = b.fold()
	wantTurn(t, f, "trn_s", "killed", "superseded")
	wantTurn(t, f, "trn_s2", "running", "")

	b = scene()
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"interrupted","reason":"user"}`)
	b.threadKilled("sub_1", "trn_s")
	b.taskKilled("main", "bash_1")
	f = b.fold()
	wantTurn(t, f, "trn_s", "killed", "user")
	wantTask(t, f, "bash_1", "killed", "user")

	b = scene()
	b.threadKilled("sub_1", "")
	b.threadKilled("main", "trn_m")
	f = b.fold()
	wantTurn(t, f, "trn_s", "running", "")
	wantTurn(t, f, "trn_m", "running", "")
}

func TestAnEndAfterAKillWins(t *testing.T) {
	b := scene()
	b.threadKilled("sub_1", "trn_s")
	b.taskKilled("main", "bash_1")
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	end := b.events[len(b.events)-1]
	b.ev("session.task.ended", "main", "trn_m", `{"taskId":"bash_1","outcome":"failed","exitCode":1}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "completed", "")
	if got := turnOf(t, f, "trn_s").EndedAt.GetRecordedAt(); got != end.GetRecordedAt() {
		t.Errorf("the real end's stamp: %s", got)
	}
	if th, _ := f.Thread("sub_1"); th.State != "idle" || th.Reason != nil {
		t.Errorf("thread after the late end: %v", th)
	}
	wantTask(t, f, "bash_1", "failed", "")
}

func TestItemsAfterAKillLandOnTheKilledTurn(t *testing.T) {
	b := scene()
	b.threadKilled("sub_1", "trn_s")
	b.ev("message.created", "sub_1", "trn_s", `{"state":"complete","message":{"id":"msg_late","kind":"assistant.text","text":"still here","replyTo":null,"metadata":{}}}`)
	f := b.fold()
	if it := itemOf(t, f, "msg_late"); it.GetTurnId() != "trn_s" {
		t.Fatalf("an item after the kill: %+v", it)
	}
	wantTurn(t, f, "trn_s", "killed", "not_running")
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	f = b.fold()
	wantTurn(t, f, "trn_s", "completed", "")
	if it := itemOf(t, f, "msg_late"); it.GetTurnId() != "trn_s" {
		t.Errorf("the item after the real end: %+v", it)
	}
}

func TestKilledEventsAreNotActivity(t *testing.T) {
	b := scene()
	f := b.fold()
	last := f.Summary().LastActivityAt
	for _, e := range []func(){func() { b.threadKilled("sub_1", "trn_s") }, func() { b.taskKilled("main", "bash_1") }} {
		e()
		f.Apply(b.events[len(b.events)-1])
		if got := f.Summary().LastActivityAt; got != last {
			t.Errorf("%s moved lastActivityAt from %s to %s", b.events[len(b.events)-1].GetType(), last, got)
		}
	}
	wantTurn(t, f, "trn_s", "killed", "not_running")
}
