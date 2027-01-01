// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

var t0 = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

type logb struct {
	n      int
	events []*corev1.Event
	at     time.Time
}

func newLog() *logb { return &logb{at: t0} }

func (b *logb) build(id, typ, thread, turn, session, cause, data string) *corev1.Event {
	b.at = b.at.Add(time.Second)
	null := func(s string) string {
		if s == "" {
			return "null"
		}
		return fmt.Sprintf("%q", s)
	}
	head := ""
	if id != "" {
		head = fmt.Sprintf(`"id":%q,"seq":%d,`, id, b.n)
	}
	js := fmt.Sprintf(`{%s"type":%q,"agentId":"agt_1","sessionId":%s,"threadId":%s,"turnId":%s,"actor":{"kind":"agent","id":null,"name":null},"cause":%s,"occurredAt":%q,"recordedAt":%q,"data":%s}`,
		head, typ, null(session), null(thread), null(turn), null(cause), corejson.FormatTime(b.at), corejson.FormatTime(b.at), data)
	e := &corev1.Event{}
	if err := corejson.Unmarshal([]byte(js), e); err != nil {
		panic(fmt.Sprintf("%s: %v", js, err))
	}
	b.events = append(b.events, e)
	return e
}

func (b *logb) next() string { b.n++; return fmt.Sprintf("evt_%04d", b.n) }

func (b *logb) ev(typ, thread, turn, data string) *corev1.Event {
	return b.build(b.next(), typ, thread, turn, "ses_1", "", data)
}

func (b *logb) evCause(typ, thread, turn, cause, data string) *corev1.Event {
	return b.build(b.next(), typ, thread, turn, "ses_1", cause, data)
}

func (b *logb) agent(typ, data string) *corev1.Event {
	return b.build(b.next(), typ, "", "", "", "", data)
}

func (b *logb) live(typ, thread, turn, data string) *corev1.Event {
	return b.build("", typ, thread, turn, "ses_1", "", data)
}

func (b *logb) start() {
	b.ev("session.lifecycle.created", "", "", `{"harness":"claude-code","config":{},"metadata":{}}`)
	b.ev("session.thread.started", "main", "", `{"kind":"main"}`)
}

func (b *logb) mainTurn(turn, msg string) {
	b.ev("message.queued", "main", "", fmt.Sprintf(`{"message":{"id":%q,"kind":"user.text","text":"go","replyTo":null,"metadata":{}}}`, msg))
	b.ev("session.turn.started", "main", turn, `{"origin":"user","triggers":[]}`)
	b.ev("message.accepted", "main", turn, fmt.Sprintf(`{"messageId":%q}`, msg))
}

func (b *logb) call(turn, id string) {
	b.ev("message.created", "main", turn, fmt.Sprintf(`{"state":"complete","message":{"id":%q,"kind":"assistant.tool_call","tool":"agent","rawName":"Task","input":{},"replyTo":null,"metadata":{}}}`, id))
}

func (b *logb) ref(call string) string {
	for _, e := range b.events {
		if e.GetData().GetMessageCreated().GetMessage().GetId() == call {
			return fmt.Sprintf(`{"turnId":%q,"messageId":%q}`, e.GetTurnId(), call)
		}
	}
	panic("no call " + call)
}

func (b *logb) child(thread, call, turn string, background bool) {
	b.ev("session.thread.started", thread, "", fmt.Sprintf(`{"kind":"subagent","parentThreadId":"main","spawnedBy":%s,"background":%t}`, b.ref(call), background))
	b.ev("session.turn.started", thread, turn, `{"triggers":[]}`)
}

func (b *logb) task(turn, id string) {
	b.ev("session.task.started", "main", turn, fmt.Sprintf(`{"taskId":%q,"kind":"shell","command":"sleep 100"}`, id))
}

func (b *logb) fold() *Fold {
	f := New("ses_1")
	for _, e := range b.events {
		f.Apply(e)
	}
	return f
}

func scene() *logb {
	b := newLog()
	b.start()
	b.mainTurn("trn_m", "msg_u1")
	b.call("trn_m", "msg_c")
	b.child("sub_1", "msg_c", "trn_s", false)
	b.task("trn_m", "bash_1")
	return b
}

func wantTurn(t *testing.T, f *Fold, id, state, reason string) {
	t.Helper()
	tr := turnOf(t, f, id)
	if tr.State != state || tr.GetReason() != reason {
		t.Errorf("turn %s: %s/%s, want %s/%s", id, tr.State, tr.GetReason(), state, reason)
	}
}

func wantTask(t *testing.T, f *Fold, id, state, reason string) {
	t.Helper()
	tk, _ := f.Task(id)
	if tk.State != state || tk.GetReason() != reason {
		t.Errorf("task %s: %s/%s, want %s/%s", id, tk.State, tk.GetReason(), state, reason)
	}
}

func wantKilled(t *testing.T, f *Fold, thread, reason string) {
	t.Helper()
	if th, _ := f.Thread(thread); th.State != "killed" || th.GetReason() != reason || th.EndedAt == nil {
		t.Errorf("thread %s: %v, want killed (%s)", thread, th, reason)
	}
}

func TestRule1InterruptedMainTurn(t *testing.T) {
	b := scene()
	b.thread("sub_new", "subagent", "main")
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"interrupted","reason":"daemon_crash","summary":null}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "daemon_crash")
	wantTask(t, f, "bash_1", "killed", "daemon_crash")
	wantKilled(t, f, "sub_1", "daemon_crash")
	wantKilled(t, f, "sub_new", "daemon_crash")
	wantBg(t, f, "|")
	if tr := turnOf(t, f, "trn_s"); tr.EndedAt.GetRecordedAt() != b.events[len(b.events)-1].GetRecordedAt() {
		t.Errorf("killed turn end is not its evidence: %v", tr.EndedAt)
	}
}

func TestRule2AgentLevel(t *testing.T) {
	for typ, want := range map[string]string{
		"agent.daemon.upgraded":     "daemon_update",
		"agent.sandbox.lost":        "sandbox_lost",
		"agent.sandbox.recreated":   "recreated",
		"agent.sandbox.rolled_back": "rolled_back",
	} {
		b := scene()
		b.thread("sub_new", "subagent", "main")
		b.agent(typ, `{}`)
		f := b.fold()
		wantTurn(t, f, "trn_s", "killed", want)
		wantKilled(t, f, "sub_new", want)
		wantTask(t, f, "bash_1", "killed", want)
		wantTurn(t, f, "trn_m", "running", "")
	}
	for _, reason := range []string{"daemon_hung", "cold_boot"} {
		b := scene()
		b.agent("agent.sandbox.rebooted", fmt.Sprintf(`{"reason":%q}`, reason))
		wantTurn(t, b.fold(), "trn_s", "killed", reason)
	}
}

func TestRule2BeatsRule1OnRollback(t *testing.T) {
	b := scene()
	rb := b.agent("agent.sandbox.rolled_back", `{"snapshotAt":"2026-12-08T09:00:00.000Z"}`)
	b.evCause("session.turn.ended", "main", "trn_m", rb.GetId(), `{"outcome":"interrupted","reason":"cold_boot","summary":null}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "rolled_back")
	wantTask(t, f, "bash_1", "killed", "rolled_back")
}

func TestRule3Superseded(t *testing.T) {
	b := scene()
	b.ev("session.turn.started", "sub_1", "trn_s2", `{"triggers":[]}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "superseded")
	wantTurn(t, f, "trn_s2", "running", "")

	b = scene()
	b.ev("session.thread.ended", "sub_1", "", `{"outcome":"completed"}`)
	f = b.fold()
	wantTurn(t, f, "trn_s", "killed", "superseded")
	if th, _ := f.Thread("sub_1"); th.State != "completed" || th.Reason != nil {
		t.Errorf("thread: %v", th)
	}
}

func TestRule4SessionDeleted(t *testing.T) {
	b := scene()
	b.call("trn_m", "msg_c2")
	b.child("sub_2", "msg_c2", "trn_i", false)
	b.ev("session.turn.ended", "sub_2", "trn_i", `{"outcome":"completed","summary":null}`)
	b.ev("session.question.asked", "main", "trn_m", `{"questions":[{"id":"q1","prompt":"ok?","options":[],"multiSelect":false,"freeText":true}]}`)
	b.ev("message.queued", "main", "", `{"message":{"id":"msg_q","kind":"user.text","text":"later","replyTo":null,"metadata":{}}}`)
	b.ev("message.queued", "main", "", `{"message":{"id":"msg_q2","kind":"user.text","text":"later still","replyTo":null,"metadata":{}}}`)
	f := b.fold()
	if th, _ := f.Thread("sub_2"); th.State != "idle" {
		t.Fatalf("sub_2 before delete: %v", th)
	}
	del := b.ev("session.lifecycle.deleted", "", "", `{}`)
	f.Apply(del)
	wantTurn(t, f, "trn_m", "killed", "session_deleted")
	wantTurn(t, f, "trn_s", "killed", "session_deleted")
	wantTask(t, f, "bash_1", "killed", "session_deleted")
	if th, _ := f.Thread("sub_2"); th.State != "killed" || th.GetReason() != "session_deleted" {
		t.Errorf("idle thread: %v", th)
	}
	if q := itemOf(t, f, "evt_0014"); q.State != "closed" {
		t.Errorf("question: %v", q)
	}
	in := itemOf(t, f, "msg_q")
	in2 := itemOf(t, f, "msg_q2")
	for _, x := range []*publicv1.Item{in, in2} {
		if x.State != "refused" || x.TurnId != nil || x.Position.GetValue() <= encodePosition(f.head-1) || x.Position.GetValue() >= encodePosition(f.head) {
			t.Errorf("queued input: %v", x)
		}
	}
	if in.Position.GetValue() >= in2.Position.GetValue() {
		t.Errorf("refused inputs out of order: %s, %s", in.Position.GetValue(), in2.Position.GetValue())
	}
	snap, _ := f.Snapshot(20)
	if !snap.Deleted || len(snap.Queue) != 0 {
		t.Errorf("snapshot: deleted %v, queue %v", snap.Deleted, snap.Queue)
	}
	n := len(snap.Items)
	if snap.Items[n-2].Id != "msg_q" || snap.Items[n-1].Id != "msg_q2" {
		t.Errorf("refused input items: %v", snap.Items)
	}
}

func asleepScene() (*logb, *Fold) {
	b := scene()
	b.agent("agent.sandbox.slept", `{}`)
	return b, b.fold()
}

func TestRule5AsleepIsUnknown(t *testing.T) {
	_, f := asleepScene()
	wantTurn(t, f, "trn_s", "unknown", "sandbox_asleep")
	wantTask(t, f, "bash_1", "unknown", "sandbox_asleep")
	wantTurn(t, f, "trn_m", "running", "")
	if th, _ := f.Thread("sub_1"); th.State != "unknown" || th.GetReason() != "sandbox_asleep" {
		t.Errorf("thread: %v", th)
	}
	f.Show(Beside{Away: true})
	wantTurn(t, f, "trn_s", "unknown", "sandbox_asleep")
	wantTurn(t, f, "trn_m", "running", "")
	wantBg(t, f, "|")
}

func TestRule5WaitingOnQuestionStaysRunning(t *testing.T) {
	b := scene()
	b.ev("session.question.asked", "sub_1", "trn_s", `{"questions":[{"id":"q1","prompt":"ok?","options":[],"multiSelect":false,"freeText":true}]}`)
	b.agent("agent.sandbox.slept", `{}`)
	wantTurn(t, b.fold(), "trn_s", "running", "")
}

func TestRule5WhatSleptRunsAgainAfterTheWake(t *testing.T) {
	b, f := asleepScene()
	wake := b.agent("agent.sandbox.woke", `{"trigger":"message"}`)
	changes := f.Apply(wake)
	wantTurn(t, f, "trn_s", "running", "")
	wantTask(t, f, "bash_1", "running", "")
	wantBg(t, f, "subagent/direct:1|shell:1")
	if !hasChange(changes, ChangeTurn, "trn_s") || !hasChange(changes, ChangeThread, "sub_1") || !hasChange(changes, ChangeTask, "bash_1") {
		t.Errorf("the wake changed %v", changes)
	}
	if changes := f.Apply(b.agent("agent.sandbox.woke", `{"trigger":"message"}`)); len(changes) != 0 {
		t.Errorf("a wake of what runs changed %v", changes)
	}

	b.threadKilled("sub_1", "trn_s")
	kill := b.events[len(b.events)-1]
	b.taskKilled("main", "bash_1")
	f = b.fold()
	wantTurn(t, f, "trn_s", "killed", "not_running")
	wantTask(t, f, "bash_1", "killed", "not_running")
	if end := turnOf(t, f, "trn_s").EndedAt; end.GetOccurredAt() != kill.GetOccurredAt() || end.GetRecordedAt() != kill.GetRecordedAt() {
		t.Errorf("the end of what was gone after the wake: %v, want the stamp of %v", end, kill)
	}
}

func TestAThreadWithNoTurnYetIsUnknownLikeAnOpenTurn(t *testing.T) {
	b := scene()
	b.thread("sub_new", "subagent", "main")
	f := b.fold()
	want := func(state, reason, background string) {
		t.Helper()
		if th, _ := f.Thread("sub_new"); th.State != state || th.GetReason() != reason {
			t.Errorf("the thread is %s/%s, want %s/%s", th.State, th.GetReason(), state, reason)
		}
		wantBg(t, f, background)
	}
	want("running", "", "subagent/direct:2|shell:1")
	f.Show(Beside{Away: true})
	want("unknown", "daemon_unreachable", "null|null")
	f.Show(Beside{})
	f.Apply(b.agent("agent.sandbox.slept", `{}`))
	want("unknown", "sandbox_asleep", "|")
	f = reload(t, f)
	want("unknown", "sandbox_asleep", "|")
	f.Apply(b.agent("agent.sandbox.woke", `{"trigger":"message"}`))
	want("running", "", "subagent/direct:2|shell:1")
	f.Apply(b.agent("agent.sandbox.slept", `{}`))
	f.Apply(b.agent("agent.sandbox.rebooted", `{"reason":"cold_boot"}`))
	want("killed", "cold_boot", "|")
}

func TestEndedPositionsAfterAKillAreUnique(t *testing.T) {
	b, f := asleepScene()
	f.Apply(b.agent("agent.sandbox.woke", `{"trigger":"message"}`))
	f.Apply(b.live("message.partial", "sub_1", "trn_s", `{"messageId":"msg_s1","kind":"assistant.text","text":"child"}`))
	f.Apply(b.live("message.partial", "main", "trn_m", `{"messageId":"msg_m1","kind":"assistant.text","text":"main"}`))
	b.threadKilled("sub_1", "trn_s")
	f.Apply(b.events[len(b.events)-1])
	wantTurn(t, f, "trn_s", "killed", "not_running")
	f.Apply(b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"completed","summary":null}`))
	s1, m1 := itemOf(t, f, "msg_s1"), itemOf(t, f, "msg_m1")
	if s1.State != "unfinished" || m1.State != "unfinished" {
		t.Fatalf("states: %s, %s", s1.State, m1.State)
	}
	if s1.Position.GetValue() >= m1.Position.GetValue() || m1.Position.GetValue() >= encodePosition(f.head) {
		t.Errorf("positions: killed %s, ended %s, end fact %s", s1.Position.GetValue(), m1.Position.GetValue(), encodePosition(f.head))
	}
}

func TestRule6UnfinishedEndsAtTheKill(t *testing.T) {
	b, f := asleepScene()
	f.Apply(b.agent("agent.sandbox.woke", `{"trigger":"message"}`))
	partial := b.live("message.partial", "sub_1", "trn_s", `{"messageId":"msg_s1","kind":"assistant.text","text":"child"}`)
	f.Apply(partial)
	b.threadKilled("sub_1", "trn_s")
	kill := b.events[len(b.events)-1]
	f.Apply(kill)
	wantTurn(t, f, "trn_s", "killed", "not_running")
	s1 := itemOf(t, f, "msg_s1")
	if s1.State != "unfinished" || s1.At.GetOccurredAt() != kill.GetOccurredAt() || s1.At.GetRecordedAt() != kill.GetRecordedAt() {
		t.Errorf("unfinished by rule 6: %v, partial at %s", s1.At, partial.GetOccurredAt())
	}
}

func TestRule7ForcedStop(t *testing.T) {
	b := scene()
	b.call("trn_m", "msg_bg")
	b.child("sub_bg", "msg_bg", "trn_bg", true)
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"stopped","summary":null}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "stopped")
	wantTurn(t, f, "trn_bg", "running", "")
	wantTask(t, f, "bash_1", "running", "")

	b = scene()
	b.ev("session.turn.ended", "main", "trn_m", `{"outcome":"stopped","summary":{"usage":{"inputTokens":1,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0}}}`)
	wantTurn(t, b.fold(), "trn_s", "running", "")
}

func TestLateEndBeatsKilled(t *testing.T) {
	b := scene()
	b.agent("agent.daemon.upgraded", `{"from":"0.1.6","to":"0.2.0"}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "killed", "daemon_update")
	if f.Refuse(b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed","summary":null}`)) == "" {
		t.Error("a turn takes the end that the daemon before the update gave it")
	}
	f.Apply(b.ev("session.task.ended", "main", "", `{"taskId":"bash_1","outcome":"completed","exitCode":0}`))
	wantTask(t, f, "bash_1", "completed", "")
}

func TestAgentMarkerPlacedPerSession(t *testing.T) {
	b := newLog()
	b.start()
	b.build(b.next(), "session.lifecycle.created", "", "", "ses_2", "", `{"harness":"codex","config":{},"metadata":{}}`)
	b.mainTurn("trn_1", "msg_u1")
	lost := b.agent("agent.sandbox.lost", `{"message":"gone"}`)
	one := b.fold()
	two := New("ses_2")
	for _, e := range b.events {
		two.Apply(e)
	}
	m1, ok1 := one.Marker(lost.GetId())
	m2, ok2 := two.Marker(lost.GetId())
	if !ok1 || !ok2 {
		t.Fatalf("marker missing: %v %v", ok1, ok2)
	}
	if m1.GetTurnId() != "trn_1" || m2.TurnId != nil {
		t.Errorf("turn ids: %v / %v", m1.TurnId, m2.TurnId)
	}
	if s := one.Summary(); s.LastActivityAt == lost.GetRecordedAt() {
		t.Errorf("an agent marker moved lastActivityAt")
	}
}

func TestSessionMarkers(t *testing.T) {
	b := newLog()
	b.start()
	b.ev("message.queued", "main", "", `{"message":{"id":"msg_a","kind":"user.text","text":"x","replyTo":null,"metadata":{}}}`)
	b.ev("message.cancelled", "main", "", `{"messageId":"msg_a","reason":"stopped"}`)
	b.ev("message.queued", "main", "", `{"message":{"id":"msg_stop","kind":"user.stop","taskId":"bash_9","replyTo":null,"metadata":{}}}`)
	b.ev("message.accepted", "main", "", `{"messageId":"msg_stop"}`)
	b.task("", "bash_2")
	b.ev("session.error.raised", "main", "", `{"type":"auth_failed","message":"bad key","retrying":false}`)
	b.ev("session.harness.emitted", "main", "", `{"rawType":"system/hook","raw":{"a":1}}`)
	b.ev("session.config.applied", "main", "", `{"commit":"63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34","config":{"model":"b"},"had":{"model":"a"},"refused":{}}`)
	b.ev("session.harness.changed", "main", "", `{"sections":{"model":"b"}}`)
	b.ev("session.config.updated", "main", "", `{"from":{},"to":{"model":"b"}}`)
	b.ev("session.metadata.updated", "main", "", `{"changes":{"title":{"from":null,"to":"Hi"}}}`)
	f := b.fold()
	snap, _ := f.Snapshot(20)
	var types []string
	for _, m := range snap.Markers {
		types = append(types, m.Type)
	}
	want := []string{"session.config.applied", "session.harness.changed", "session.config.updated", "session.metadata.updated"}
	if fmt.Sprint(types) != fmt.Sprint(want) {
		t.Errorf("markers %v, want %v", types, want)
	}
	var items []string
	for _, it := range snap.Items {
		if it.GetTurnId() != "" || it.ThreadId != "main" {
			t.Errorf("item %s outside a turn: turn %q, thread %q", it.Id, it.GetTurnId(), it.ThreadId)
		}
		items = append(items, it.GetType()+it.Message.GetKind())
	}
	want = []string{"user.text", "user.stop", "session.task.started", "session.error.raised", "session.harness.emitted"}
	if fmt.Sprint(items) != fmt.Sprint(want) {
		t.Errorf("items %v, want %v", items, want)
	}
	if in := snap.Items[0]; in.Id != "msg_a" || in.State != "cancelled" {
		t.Errorf("cancelled input: %v", in)
	}
	if in := snap.Items[1]; in.Id != "msg_stop" || in.State != "accepted" {
		t.Errorf("stop outside a turn: %v", in)
	}
	if ref := snap.Items[2].Data.GetSessionTaskStarted(); ref.GetTaskId() != "bash_2" {
		t.Errorf("task ref: %v", ref)
	}
	if e := snap.Items[3].Data.GetSessionErrorRaised(); e.GetType() != "auth_failed" {
		t.Errorf("error: %v", e)
	}
	if tk, _ := f.Task("bash_2"); tk.StartedBy != nil {
		t.Errorf("task started by: %v", tk.StartedBy)
	}
}

func typesOf(m proto.Message) []string {
	field := m.ProtoReflect().Descriptor().Fields().ByName("type")
	return strings.Split(proto.GetExtension(field.Options(), optionspb.E_Values).(string), "|")
}

func TestTheContractNamesEveryTypeOfAMarker(t *testing.T) {
	want := slices.AppendSeq(slices.Clone(sleeps), maps.Keys(markers))
	slices.Sort(want)
	if got := slices.Sorted(slices.Values(typesOf(&publicv1.Marker{}))); !slices.Equal(got, want) {
		t.Errorf("the contract has the markers %v, the fold %v", got, want)
	}
	for _, typ := range typesOf(&publicv1.Item{}) {
		if markers[typ] {
			t.Errorf("%s is an item and a marker", typ)
		}
	}
}

func TestHistoryPagesMarkers(t *testing.T) {
	b := newLog()
	b.start()
	b.agent("agent.commit.accepted", `{"commit":"b1","previous":"a1","message":"Use Spanish","author":{"kind":"developer","sessionId":null},"files":["AGENTS.md"]}`)
	for i := 1; i <= 5; i++ {
		turn := fmt.Sprintf("trn_%d", i)
		b.mainTurn(turn, fmt.Sprintf("msg_%d", i))
		b.ev("session.turn.ended", "main", turn, `{"outcome":"completed","summary":null}`)
		b.agent("agent.metadata.updated", `{"changes":{}}`)
	}
	f := b.fold()
	seen := map[string]int{}
	turns := 0
	var before int64
	for {
		p, _ := f.History("main", before, 2)
		turns += len(p.Turns)
		for _, m := range p.Markers {
			seen[m.Id]++
		}
		if p.Earlier == 0 {
			break
		}
		before = p.Earlier
	}
	if turns != 5 || len(seen) != 6 {
		t.Fatalf("turns %d, markers %v", turns, seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("marker %s on %d pages", id, n)
		}
	}
}

func TestBackgroundCountsQuestionWhileAsleep(t *testing.T) {
	b := scene()
	b.ev("session.question.asked", "sub_1", "trn_s", `{"questions":[{"id":"q1","prompt":"ok?","options":[],"multiSelect":false,"freeText":true}]}`)
	b.agent("agent.sandbox.slept", `{}`)
	f := b.fold()
	if th, _ := f.Thread("sub_1"); th.State != "running" {
		t.Fatalf("thread: %v", th)
	}
	wantBg(t, f, "subagent/direct:1|")
}

// A stop for a hung daemon puts the sandbox to sleep, as a sleep does; a
// refusal changes no state. Both are failed markers with their reason.
func TestSandboxFailedMarkers(t *testing.T) {
	b := scene()
	b.agent("agent.sandbox.failed", `{"reason":"refused","message":"no more sandboxes"}`)
	f := b.fold()
	wantTurn(t, f, "trn_s", "running", "")
	b.agent("agent.sandbox.failed", `{"reason":"daemon_hung","message":"the daemon stayed hung after 3 reboots within 1h0m0s"}`)
	f = b.fold()
	wantTurn(t, f, "trn_s", "unknown", "sandbox_asleep")
	wantTask(t, f, "bash_1", "unknown", "sandbox_asleep")
	snap, _ := f.Snapshot(20)
	var got []string
	for _, m := range snap.Markers {
		if failed := m.Data.GetAgentSandboxFailed(); failed != nil {
			got = append(got, failed.Reason+": "+failed.Message)
		}
	}
	if !slices.Equal(got, []string{"refused: no more sandboxes", "daemon_hung: the daemon stayed hung after 3 reboots within 1h0m0s"}) {
		t.Errorf("failed markers %v", got)
	}
}

func TestCommitMarkers(t *testing.T) {
	b := newLog()
	b.start()
	b.agent("agent.commit.accepted", `{"commit":"b1","previous":"a1","message":"Answer in Spanish","author":{"kind":"agent","sessionId":"ses_1"},"files":["AGENTS.md"]}`)
	b.agent("agent.commit.rejected", `{"commit":"c1","sessionId":"ses_1","reasons":["paddock.yaml is no YAML"]}`)
	b.agent("agent.commit.start_failed", `{"commit":"b1","sessionId":"ses_1","attempt":1,"error":{"type":"harness_failed","message":"it exits"}}`)
	b.agent("agent.commit.rolled_back", `{"commit":"d1","from":"b1","to":"a1","sessionId":"ses_1","error":{"type":"harness_failed","message":"it exits"}}`)
	b.agent("agent.template.available", `{"version":2,"commit":"e1","message":null}`)
	snap, _ := b.fold().Snapshot(20)
	var got []string
	for _, m := range snap.Markers {
		raw, err := corejson.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		_, data, _ := strings.Cut(string(raw), `"type":`)
		got = append(got, data)
	}
	want := []string{
		`"agent.commit.accepted","data":{"commit":"b1","message":"Answer in Spanish","author":{"kind":"agent","sessionId":"ses_1"},"files":["AGENTS.md"]}}`,
		`"agent.commit.rolled_back","data":{"commit":"d1","from":"b1","error":{"type":"harness_failed","message":"it exits","httpStatus":null}}}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("the markers are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
