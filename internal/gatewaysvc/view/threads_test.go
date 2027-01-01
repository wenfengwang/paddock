// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"strings"
	"testing"
)

func TestSubagentContinuedTwice(t *testing.T) {
	events := load(t, "threads")
	f := New("ses_1")
	var between []string
	for _, e := range events {
		f.Apply(e)
		if e.GetType() == "session.turn.ended" && e.GetThreadId() == "sub_1" {
			th, _ := f.Thread("sub_1")
			between = append(between, th.State)
		}
	}
	th, _ := f.Thread("sub_1")
	if turnsOf(f, "sub_1") != 3 || th.Generation != 1 || th.State != "idle" || th.Kind != "subagent" {
		t.Fatalf("sub_1: %v", th)
	}
	if len(between) != 3 || between[0] != "idle" || between[1] != "idle" || between[2] != "idle" {
		t.Errorf("states after each turn: %v", between)
	}
	if th.SpawnedBy.GetMessageId() != "msg_cA" || th.SpawnedBy.GetTurnId() != "trn_m1" {
		t.Errorf("spawnedBy: %v", th.SpawnedBy)
	}
	if c := itemOf(t, f, "msg_cA"); c.GetSpawnedThreadId() != "sub_1" {
		t.Errorf("spawning call: %v", c)
	}
	page, _ := f.History("sub_1", 0, 20)
	if len(page.Turns) != 3 {
		t.Fatalf("sub_1 turns: %d", len(page.Turns))
	}
	for i, call := range []string{"", "msg_cB", "msg_cC"} {
		tr := page.Turns[i]
		if tr.Index != int64(i+1) || tr.Origin != nil {
			t.Errorf("turn %d: %v", i+1, tr)
		}
		if call != "" {
			if c := itemOf(t, f, call); c.GetContinuedThreadId() != "sub_1" {
				t.Errorf("continuing call: %v", c)
			}
		}
	}
	if m1 := turnOf(t, f, "trn_m1"); len(itemIDs(m1)) == 0 {
		t.Fatal("no items in trn_m1")
	} else {
		for _, id := range itemIDs(m1) {
			if id == "msg_s1" {
				t.Errorf("child output in the parent turn")
			}
		}
	}
}

func TestReusedThreadIDIsANewGeneration(t *testing.T) {
	f := foldAll(load(t, "threads"), true)
	th, _ := f.Thread("sub_2")
	if th.Generation != 2 || turnsOf(f, "sub_2") != 2 || th.SpawnedBy.GetMessageId() != "msg_cE" || th.State != "idle" {
		t.Fatalf("sub_2: %v", th)
	}
	page, _ := f.History("sub_2", 0, 20)
	if len(page.Turns) != 2 {
		t.Fatalf("sub_2 turns: %v", page.Turns)
	}
	if y1 := page.Turns[0]; y1.Id != "trn_y1" || y1.Generation != 1 || y1.Index != 1 || y1.State != "completed" {
		t.Errorf("old turn: %v", y1)
	}
	if y2 := page.Turns[1]; y2.Id != "trn_y2" || y2.Generation != 2 || y2.Index != 2 {
		t.Errorf("new turn: %v", y2)
	}
}

func TestBackgroundTaskOutlivesItsTurn(t *testing.T) {
	f := foldAll(load(t, "threads"), true)
	tk, _ := f.Task("bash_1")
	if tk.State != "running" || tk.StartedBy.GetTurnId() != "trn_m3" || tk.ThreadId != "main" {
		t.Errorf("task: %v", tk)
	}
	if m3 := turnOf(t, f, "trn_m3"); m3.State != "completed" {
		t.Errorf("trn_m3: %v", m3.State)
	}
	found := false
	for _, it := range turnOf(t, f, "trn_m3").Items {
		if it.Data.GetSessionTaskStarted().GetTaskId() == "bash_1" {
			found = true
		}
	}
	if !found {
		t.Error("no task item in trn_m3")
	}
	if bg := bgOf(f); !strings.HasSuffix(bg, "|shell:1") {
		t.Errorf("background: %v", bg)
	}
}

func TestWorkflowAgentIsAThreadItem(t *testing.T) {
	f := foldAll(load(t, "threads"), true)
	wa, _ := f.Thread("wfa_1")
	if wa.Kind != "workflow_agent" || wa.GetParentThreadId() != "wf_1" || wa.SpawnedBy != nil || wa.State != "running" || wa.OpenTurnId != nil {
		t.Errorf("workflow agent: %v", wa)
	}
	var ref string
	for _, it := range turnOf(t, f, "trn_w1").Items {
		if it.GetType() == "session.thread.started" {
			ref = it.GetSpawnedThreadId()
		}
	}
	if ref != "wfa_1" {
		t.Errorf("no thread item for wfa_1 in trn_w1")
	}
	snap, _ := f.Snapshot(50)
	threads := snap.Threads
	if threads[0].Id != "main" || threads[len(threads)-1].Id != "wfa_1" {
		t.Errorf("thread order: %v", threads)
	}
}

func TestQuestionInStoppedTurnIsClosed(t *testing.T) {
	f := foldAll(load(t, "threads"), true)
	m4 := turnOf(t, f, "trn_m4")
	if m4.State != "stopped" || m4.StoppedBy.GetKind() != "user" {
		t.Fatalf("trn_m4: %v", m4)
	}
	var q string
	for _, it := range m4.Items {
		if it.GetType() == "session.question.asked" {
			q = it.State
		}
	}
	if q != "closed" {
		t.Errorf("question: %q", q)
	}
	if s := f.Summary(); len(s.PendingQuestions) != 0 {
		t.Errorf("pending: %v", s.PendingQuestions)
	}
}

func TestQuestionAnswers(t *testing.T) {
	for by, want := range map[string]string{"user": "answered", "dismissed": "dismissed", "timeout": "timed_out"} {
		b := newLog()
		b.start()
		b.mainTurn("trn_1", "msg_1")
		q := b.ev("session.question.asked", "main", "trn_1", `{"questions":[{"id":"q1","prompt":"ok?","options":[{"id":"y","label":"Yes"}],"multiSelect":false,"freeText":false}]}`)
		f := b.fold()
		if s := f.Summary(); len(s.PendingQuestions) != 1 || s.PendingQuestions[0].Id != q.GetId() {
			t.Fatalf("pending: %v", s.PendingQuestions)
		}
		f.Apply(b.ev("session.question.answered", "main", "trn_1", `{"questionId":"`+q.GetId()+`","by":"`+by+`","answers":{"q1":{"optionIds":["y"]}}}`))
		it := itemOf(t, f, q.GetId())
		if it.State != want || it.Answer.GetAt() == nil || it.Answer.GetAnswers()["q1"] == nil {
			t.Errorf("%s: %v", by, it)
		}
	}
}

func TestThreadPlan(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_1")
	b.ev("message.created", "main", "trn_1", `{"state":"complete","message":{"id":"msg_p1","kind":"assistant.plan","items":[{"text":"a","status":"pending"}],"replyTo":null,"metadata":{}}}`)
	b.ev("message.created", "main", "trn_1", `{"state":"complete","message":{"id":"msg_p2","kind":"assistant.plan","items":[{"text":"a","status":"completed"}],"replyTo":null,"metadata":{}}}`)
	f := b.fold()
	th, _ := f.Thread("main")
	if len(th.Plan.GetValues()) != 1 || th.Plan.GetValues()[0].Status != "completed" {
		t.Errorf("plan: %v", th.Plan)
	}
	if p := itemOf(t, f, "msg_p1").Message.GetPlan(); p.Items[0].Status != "pending" {
		t.Errorf("plan item: %v", p)
	}
}

func TestRestartWithoutEndKeepsGeneration(t *testing.T) {
	b := scene()
	b.ev("session.thread.started", "sub_1", "", `{"kind":"subagent","parentThreadId":"main","spawnedBy":`+b.ref("msg_c")+`,"background":false}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "superseded")
	th, _ := f.Thread("sub_1")
	if th.Generation != 1 || th.State != "running" || th.OpenTurnId != nil {
		t.Errorf("restarted thread: %v", th)
	}
}

func TestReusedIDWithNoTurnYetIsRunning(t *testing.T) {
	b := scene()
	b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`)
	b.ev("session.thread.ended", "sub_1", "", `{"outcome":"completed"}`)
	b.ev("session.thread.started", "sub_1", "", `{"kind":"subagent","parentThreadId":"main","spawnedBy":`+b.ref("msg_c")+`,"background":false}`)
	f := b.fold()
	th, _ := f.Thread("sub_1")
	if th.Generation != 2 || turnsOf(f, "sub_1") != 1 || th.State != "running" {
		t.Fatalf("reused thread: %v", th)
	}
	b.threadKilled("sub_1", "")
	f.Apply(b.events[len(b.events)-1])
	if th, _ := f.Thread("sub_1"); th.State != "killed" || th.GetReason() != "not_running" {
		t.Errorf("rule 6 on a new generation with no turn: %v", th)
	}
}

func turnsOf(f *Fold, thread string) int {
	p, _ := f.History(thread, 0, maxTurns)
	return len(p.Turns)
}
