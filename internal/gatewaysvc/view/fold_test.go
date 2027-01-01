// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

var update = flag.Bool("update", false, "rewrite the golden snapshots")

func load(t *testing.T, name string) []*corev1.Event {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []*corev1.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		e := &corev1.Event{}
		if err := corejson.Unmarshal(sc.Bytes(), e); err != nil {
			t.Fatalf("%s: %v", sc.Text(), err)
		}
		out = append(out, e)
	}
	return out
}

func foldAll(events []*corev1.Event, live bool) *Fold {
	f := New("ses_1")
	for _, e := range events {
		if !live && isLive(e) {
			continue
		}
		f.Apply(e)
	}
	return f
}

func snapshotJSON(t *testing.T, f *Fold) []byte {
	t.Helper()
	snap, _ := f.Snapshot(50)
	b, err := corejson.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	out, _ := json.MarshalIndent(v, "", "  ")
	return append(out, '\n')
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s: snapshot differs from %s (run with -update to see)\n%s", name, path, got)
	}
}

func turnOf(t *testing.T, f *Fold, id string) *publicv1.Turn {
	t.Helper()
	tr, ok := f.Turn(id)
	if !ok {
		t.Fatalf("no turn %s", id)
	}
	return tr
}

func findItem(f *Fold, id string) (*publicv1.Item, bool) {
	for k := range f.objects {
		if it, ok := f.Item(k.id, id); ok {
			return it, true
		}
	}
	return f.Item("", id)
}

func itemOf(t *testing.T, f *Fold, id string) *publicv1.Item {
	t.Helper()
	it, ok := findItem(f, id)
	if !ok {
		t.Fatalf("no item %s", id)
	}
	return it
}

func itemIDs(tr *publicv1.Turn) []string {
	var out []string
	for _, it := range tr.Items {
		out = append(out, it.Id)
	}
	return out
}

func textOf(it *publicv1.Item) string {
	return it.Message.GetAssistantText().GetText() + it.Message.GetText().GetText()
}

func checkOrdered(t *testing.T, tr *publicv1.Turn) {
	t.Helper()
	for i := 1; i < len(tr.Items); i++ {
		a, b := tr.Items[i-1].Position.Value, tr.Items[i].Position.Value
		if a >= b {
			t.Errorf("turn %s: item %d at %s is not after %s", tr.Id, i, b, a)
		}
	}
}

func TestGoldenSnapshots(t *testing.T) {
	for _, name := range []string{"cc", "codex", "pi", "threads"} {
		t.Run(name, func(t *testing.T) {
			events := load(t, name)
			live := snapshotJSON(t, foldAll(events, true))
			golden(t, name, live)
			if stored := snapshotJSON(t, foldAll(events, false)); !bytes.Equal(live, stored) {
				t.Errorf("a fold of the stored events alone differs from a fold that saw the live ones\n%s", stored)
			}
		})
	}
}

func TestClaudeCodeMainThread(t *testing.T) {
	f := foldAll(load(t, "cc"), true)

	u2 := itemOf(t, f, "msg_u2")
	if u2.GetQueuedDuringTurn() != "trn_c1" || u2.GetTurnId() != "trn_c1" {
		t.Errorf("steered input: %v", u2)
	}
	u3 := itemOf(t, f, "msg_u3")
	if u3.GetQueuedDuringTurn() != "trn_c1" || u3.GetTurnId() != "trn_c2" {
		t.Errorf("queued input: %v", u3)
	}
	u1 := itemOf(t, f, "msg_u1")
	if u1.QueuedDuringTurn != nil {
		t.Errorf("first input: %v", u1)
	}

	t1 := turnOf(t, f, "trn_c1")
	checkOrdered(t, t1)
	n := 0
	for _, id := range itemIDs(t1) {
		if id == "msg_a1" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("msg_a1 appears %d times in %v", n, itemIDs(t1))
	}
	a1 := itemOf(t, f, "msg_a1")
	if a1.State != "complete" || textOf(a1) != "I'll look at auth." || a1.At.RecordedAt == nil {
		t.Errorf("streamed message: %v", a1)
	}
	a2 := itemOf(t, f, "msg_a2")
	if a2.State != "superseded" || textOf(a2) != "Adding the te" {
		t.Errorf("superseded message: %v", a2)
	}
	errItem := itemOf(t, f, "evt_CL0012")
	if a2.Position.GetValue() >= errItem.Position.GetValue() {
		t.Errorf("superseded %s is not before its retry error %s", a2.Position.GetValue(), errItem.Position.GetValue())
	}
	c1 := itemOf(t, f, "msg_c1")
	if c1.State != "done" || c1.Result.GetMessage().GetId() != "msg_r1" || c1.Progress != nil {
		t.Errorf("tool call: %v", c1)
	}
	if len(t1.Results) != 1 || t1.Results[0].Data.GetSubtype() != "success" || t1.Results[0].Data.GetText() != "Fixed the login bug and added a test." {
		t.Errorf("run results: %v", t1.Results)
	}
	if t1.Stats.GetDurationMs() != 1200 || t1.State != "completed" || t1.Reason != nil {
		t.Errorf("turn end: %v", t1)
	}
	for _, it := range t1.Items {
		if it.State == "streaming" {
			t.Errorf("streaming item left: %v", it)
		}
	}
	main, _ := f.Thread("main")
	if main.State != "idle" || turnsOf(f, "main") != 2 || main.GetHarnessSessionId() != "claude-code-1" {
		t.Errorf("main thread: %v", main)
	}
}

func TestStreamingKeepsOneIdUntilComplete(t *testing.T) {
	events := load(t, "cc")
	f := New("ses_1")
	for _, e := range events {
		changes := f.Apply(e)
		if e.GetType() == "message.partial" && e.GetData().GetMessagePartial().GetMessageId() == "msg_a1" {
			it := itemOf(t, f, "msg_a1")
			if it.State != "streaming" || it.At.RecordedAt != nil {
				t.Fatalf("streaming item: %v", it)
			}
			if textOf(it) == "I'll look at auth." && (len(changes) != 1 || changes[0].Kind != ChangeDelta || changes[0].Append != " at auth.") {
				t.Fatalf("second fragment changes: %v", changes)
			}
		}
		if e.GetType() == "message.created" && e.GetData().GetMessageCreated().GetMessage().GetId() == "msg_a1" {
			if it := itemOf(t, f, "msg_a1"); it.State != "complete" || it.Position.GetValue() != encodePosition(f.head) {
				t.Fatalf("finished item: %v", it)
			}
			return
		}
	}
}

func TestModelMessageStopChangesOnlyItsTurn(t *testing.T) {
	b := scene()
	b.ev("message.created", "main", "trn_m", `{"state":"complete","message":{"id":"msg_a","kind":"assistant.text","text":"answer"},"modelMessageId":"m1","blockIndex":0}`)
	b.ev("message.created", "sub_1", "trn_s", `{"state":"complete","message":{"id":"msg_b","kind":"assistant.text","text":"answer"},"modelMessageId":"m1"}`)
	f := b.fold()
	before := turnOf(t, f, "trn_m")
	head, _ := f.TurnHead("trn_m")
	if before.ModelMessageStops == nil || head.ModelMessageStops == nil || len(before.ModelMessageStops) != 0 {
		t.Fatalf("missing empty stop maps: turn %v, head %v", before, head)
	}
	stop := func(thread, turn, id, reason string) []Change {
		e := b.ev("session.model_message.stopped", thread, turn, fmt.Sprintf(`{"modelMessageId":%q,"stopReason":%q}`, id, reason))
		if f.Refuse(e) != "" {
			return nil
		}
		return f.Apply(e)
	}
	for _, c := range [][]Change{
		stop("main", "", "m1", "orphan"), stop("", "trn_m", "m1", "orphan"), stop("sub_1", "trn_m", "m1", "wrong"),
		stop("main", "trn_m", "", "missing"), stop("main", "trn_m", "m1", ""),
	} {
		if len(c) != 0 {
			t.Fatalf("unattributed stop changed the view: %v", c)
		}
	}
	if c := stop("main", "trn_m", "m1", "tool_use"); len(c) != 1 || c[0] != (Change{Kind: ChangeTurn, ID: "trn_m"}) {
		t.Fatalf("stop changes: %v", c)
	}
	for _, reason := range []string{"tool_use", "end_turn"} {
		if c := stop("main", "trn_m", "m1", reason); len(c) != 0 {
			t.Fatalf("repeated stop %s changed the turn: %v", reason, c)
		}
	}
	stop("sub_1", "trn_s", "m1", "end_turn")
	if sub := turnOf(t, f, "trn_s"); sub.ModelMessageStops["m1"] != "end_turn" || sub.Items[0].BlockIndex != nil {
		t.Fatalf("child turn: %v", sub)
	}
	f.Apply(b.ev("session.turn.ended", "sub_1", "trn_s", `{"outcome":"completed"}`))
	f.Apply(b.ev("session.turn.started", "sub_1", "trn_s2", `{"triggers":[]}`))
	if c := stop("sub_1", "trn_s", "m2", "stale"); len(c) != 0 || len(turnOf(t, f, "trn_s2").ModelMessageStops) != 0 {
		t.Fatalf("stale child stop: %v", c)
	}
	if len(before.ModelMessageStops) != 0 || len(head.ModelMessageStops) != 0 {
		t.Fatal("stop mutated an earlier read")
	}
	before.ModelMessageStops["m1"] = "tool_use"
	snap, _ := f.Snapshot(1)
	page, _ := f.History("main", 0, 1)
	head, _ = f.TurnHead("trn_m")
	head.ModelMessageStops["m1"] = "changed"
	for _, tr := range []*publicv1.Turn{snap.Turns[0], page.Turns[0], turnOf(t, f, "trn_m")} {
		if !proto.Equal(before, tr) {
			t.Fatalf("stop changed more than the map: %v, want %v", tr, before)
		}
		delete(tr.ModelMessageStops, "m1")
	}
	if got := turnOf(t, f, "trn_m"); !proto.Equal(got, before) {
		t.Fatalf("a read mutated the stored turn: %v", got)
	}
}

func TestPartialReportsNewModelBlockFactsWithAWholeItem(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	f := b.fold()
	partial := func(text, facts string) []Change {
		return f.Apply(b.live("message.partial", "main", "trn_1", `{"messageId":"msg_a","kind":"assistant.text","text":"`+text+`"`+facts+`}`))
	}
	partial("a", "")
	for _, c := range [][]Change{partial("ab", `,"modelMessageId":"m1"`), partial("ab", `,"blockIndex":0`)} {
		if len(c) != 1 || c[0] != (Change{Kind: ChangeItem, ID: "msg_a", TurnID: "trn_1", Live: true}) {
			t.Fatalf("new block facts need an item: %v", c)
		}
	}
	if c := partial("a", ""); len(c) != 0 {
		t.Fatalf("shorter partial changed the item: %v", c)
	}
	if c := partial("abc", ""); len(c) != 1 || c[0].Kind != ChangeDelta || c[0].Append != "c" {
		t.Fatalf("text-only change: %v", c)
	}
	if x := itemOf(t, f, "msg_a"); textOf(x) != "abc" || x.GetModelMessageId() != "m1" || x.BlockIndex == nil || x.GetBlockIndex() != 0 {
		t.Fatalf("lost model block: %v", x)
	}
}

func TestModelBlocksSurviveLiveAndRecordedStreams(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_a","kind":"assistant.text","text":"go","modelMessageId":"m1","blockIndex":0}`)
	f := b.fold()
	if x := itemOf(t, f, "msg_a"); x.GetModelMessageId() != "m1" || x.BlockIndex == nil || x.GetBlockIndex() != 0 || x.State != "streaming" {
		t.Fatalf("streaming text: %v", x)
	}
	b.ev("session.model_message.stopped", "main", "trn_1", `{"modelMessageId":"m1","stopReason":"toolUse"}`)
	b.ev("message.created", "main", "trn_1", `{"state":"complete","message":{"id":"msg_a","kind":"assistant.text","text":"going"},"modelMessageId":"m1","blockIndex":0}`)
	b.ev("message.created", "main", "trn_1", `{"state":"complete","message":{"id":"msg_r","kind":"assistant.reason","text":"thinking"},"modelMessageId":"m1","blockIndex":2}`)
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_try","kind":"assistant.reason","text":"try","modelMessageId":"m2","blockIndex":3}`)
	if r := itemOf(t, b.fold(), "msg_try"); r.GetModelMessageId() != "m2" || r.GetBlockIndex() != 3 || r.State != "streaming" {
		t.Fatalf("streaming reasoning: %v", r)
	}
	b.ev("message.created", "main", "trn_1", `{"state":"superseded","message":{"id":"msg_try","kind":"assistant.reason","text":"trying"},"modelMessageId":"m2","blockIndex":3}`)
	b.ev("session.error.raised", "main", "trn_1", `{"type":"rate_limited","message":"retry","retrying":true}`)
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_last","kind":"assistant.text","text":"partial"}`)
	b.ev("message.created", "main", "trn_1", `{"state":"unfinished","message":{"id":"msg_last","kind":"assistant.text","text":"partial"},"blockIndex":0}`)
	b.ev("session.turn.ended", "main", "trn_1", `{"outcome":"stopped"}`)
	live := turnOf(t, b.fold(), "trn_1")
	stored := turnOf(t, foldAll(b.events, false), "trn_1")
	if !proto.Equal(live, stored) || !maps.Equal(stored.ModelMessageStops, map[string]string{"m1": "toolUse"}) || len(stored.Items) != 6 {
		t.Fatalf("live turn %v, replayed %v", live, stored)
	}
	if x := stored.Items[1]; x.Id != "msg_a" || x.State != "complete" || x.GetModelMessageId() != "m1" || x.BlockIndex == nil || x.GetBlockIndex() != 0 ||
		x.Message.GetAssistantText().Phase != nil {
		t.Errorf("completed text: %v", x)
	}
	if x := stored.Items[2]; x.GetModelMessageId() != "m1" || x.GetBlockIndex() != 2 || x.State != "complete" {
		t.Errorf("completed reasoning: %v", x)
	}
	if x := stored.Items[3]; x.GetModelMessageId() != "m2" || x.GetBlockIndex() != 3 || x.State != "superseded" || textOf(x) != "trying" {
		t.Errorf("superseded reasoning: %v", x)
	}
	if x := stored.Items[5]; x.ModelMessageId != nil || x.BlockIndex == nil || x.GetBlockIndex() != 0 || x.State != "unfinished" {
		t.Errorf("unfinished text: %v", x)
	}
}

func TestStreamWithNoEndIsUnfinished(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_x","kind":"assistant.text","text":"half"}`)
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_y","kind":"assistant.reason","text":"hmm"}`)
	f := b.fold()
	if _, ok := findItem(f, "msg_x"); !ok {
		t.Fatal("no streaming item")
	}
	end := b.ev("session.turn.ended", "main", "trn_1", `{"outcome":"stopped","summary":null}`)
	changes := f.Apply(end)
	x := itemOf(t, f, "msg_x")
	if x.State != "unfinished" || textOf(x) != "half" || x.GetTurnId() != "trn_1" || x.At.GetRecordedAt() != end.GetRecordedAt() {
		t.Errorf("text with no end: %v", x)
	}
	if y := itemOf(t, f, "msg_y"); y.State != "unfinished" || textOf(y) != "hmm" {
		t.Errorf("reasoning with no end: %v", y)
	}
	if !hasChange(changes, ChangeItem, "msg_x") || !hasChange(changes, ChangeItem, "msg_y") {
		t.Errorf("no item changes in %v", changes)
	}
	if x.Position.GetValue() >= encodePosition(f.head) {
		t.Errorf("unfinished %s is not before the turn's end %s", x.Position.GetValue(), encodePosition(f.head))
	}
}

func TestRecordedUnfinishedStreamIsKept(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	b.ev("message.created", "main", "trn_1", `{"state":"unfinished","message":{"id":"msg_x","kind":"assistant.text","text":"half"}}`)
	b.ev("session.turn.ended", "main", "trn_1", `{"outcome":"stopped","summary":null}`)
	f := b.fold()
	x := itemOf(t, f, "msg_x")
	if x.State != "unfinished" || textOf(x) != "half" || x.GetTurnId() != "trn_1" {
		t.Errorf("recorded text with no end: %v", x)
	}
}

func TestUnfinishedReplaysOnlyWhenRecorded(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_1", "msg_u1")
	b.live("message.partial", "main", "trn_1", `{"messageId":"msg_x","kind":"assistant.text","text":"half"}`)
	b.ev("message.created", "main", "trn_1", `{"state":"unfinished","message":{"id":"msg_x","kind":"assistant.text","text":"half"}}`)
	b.ev("session.turn.ended", "main", "trn_1", `{"outcome":"stopped","summary":null}`)
	live := b.fold()
	replayed := New("ses_1")
	for _, e := range b.events {
		if !isLive(e) {
			replayed.Apply(e)
		}
	}
	for name, f := range map[string]*Fold{"live": live, "replayed": replayed} {
		x := itemOf(t, f, "msg_x")
		if x.State != "unfinished" || textOf(x) != "half" || x.Position.GetValue() != itemOf(t, live, "msg_x").Position.GetValue() {
			t.Errorf("%s: %v", name, x)
		}
	}

	b = scene()
	b.live("message.partial", "sub_1", "trn_s", `{"messageId":"msg_s1","kind":"assistant.text","text":"child"}`)
	b.ev("session.turn.started", "sub_1", "trn_s2", `{"triggers":[]}`)
	if x := itemOf(t, b.fold(), "msg_s1"); x.State != "unfinished" || textOf(x) != "child" {
		t.Errorf("killed turn, live: %v", x)
	}
	replayed = New("ses_1")
	for _, e := range b.events {
		if !isLive(e) {
			replayed.Apply(e)
		}
	}
	if _, ok := findItem(replayed, "msg_s1"); ok {
		t.Error("a kill records no text, but the replayed view has it")
	}
}

func TestCodexPhaseAndLateReplay(t *testing.T) {
	f := foldAll(load(t, "codex"), true)
	a1 := itemOf(t, f, "msg_a1").Message.GetAssistantText()
	if a1.GetPhase() != "final_answer" {
		t.Errorf("phase: %v", a1)
	}
	if r := itemOf(t, f, "msg_r1"); r.State != "complete" || textOf(r) != "Thinking about the parser." {
		t.Errorf("reasoning: %v", r)
	}
	if u2 := itemOf(t, f, "msg_u2"); u2.QueuedDuringTurn == nil || u2.GetQueuedDuringTurn() != u2.GetTurnId() {
		t.Errorf("codex steer: %v", u2)
	}
	snap, _ := f.Snapshot(20)
	if len(snap.Turns) != 2 || snap.Turns[0].Id != "trn_x1" || snap.Turns[1].Id != "trn_x2" {
		t.Fatalf("turns: %v", snap.Turns)
	}
	x2 := snap.Turns[1]
	if x2.StartedAt.GetOccurredAt() >= x2.StartedAt.GetRecordedAt() {
		t.Errorf("replayed turn start: %v", x2.StartedAt)
	}
	u3 := itemOf(t, f, "msg_u3")
	if u3.GetTurnId() != "trn_x2" || u3.At.GetOccurredAt() >= u3.At.GetRecordedAt() {
		t.Errorf("replayed input: %v", u3)
	}
	checkOrdered(t, x2)
}

func TestPiRefusedSteer(t *testing.T) {
	f := foldAll(load(t, "pi"), true)
	u2 := itemOf(t, f, "msg_u2")
	if u2.GetQueuedDuringTurn() != "trn_p1" || u2.GetTurnId() != "trn_p2" {
		t.Errorf("pi queued input: %v", u2)
	}
	if tr := turnOf(t, f, "trn_p1"); len(tr.Results) != 0 {
		t.Errorf("pi results: %v", tr.Results)
	}
	p2 := turnOf(t, f, "trn_p2")
	if itemIDs(p2)[0] != "msg_u2" {
		t.Errorf("the input a new turn takes is not its first item: %v", itemIDs(p2))
	}
}

func hasChange(cs []Change, kind ChangeKind, id string) bool {
	for _, c := range cs {
		if c.Kind == kind && c.ID == id {
			return true
		}
	}
	return false
}

func TestProgressCutKeepsUTF8(t *testing.T) {
	b := newLog()
	b.start()
	b.mainTurn("trn_m", "msg_u1")
	b.call("trn_m", "msg_c")
	f := b.fold()
	text := "x" + strings.Repeat("é", progressLimit/2)
	f.Apply(b.live("message.progress", "main", "trn_m", fmt.Sprintf(`{"callId":"msg_c","text":%q}`, text)))
	got := itemOf(t, f, "msg_c").GetProgress()
	if !utf8.ValidString(got) || len(got) > progressLimit || !strings.HasPrefix(got, "é") {
		t.Errorf("progress: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
}

func TestSupersededPositionsAreUnique(t *testing.T) {
	b := scene()
	f := b.fold()
	f.Apply(b.live("message.partial", "sub_1", "trn_s", `{"messageId":"msg_s1","kind":"assistant.text","text":"child"}`))
	f.Apply(b.live("message.partial", "main", "trn_m", `{"messageId":"msg_m1","kind":"assistant.text","text":"main"}`))
	f.Apply(b.ev("message.created", "main", "trn_m", `{"state":"superseded","message":{"id":"msg_m1","kind":"assistant.text","text":"main"}}`))
	f.Apply(b.ev("session.error.raised", "main", "trn_m", `{"type":"rate_limited","message":"429","retrying":true,"attempt":1}`))
	seen := map[string]string{}
	for _, id := range []string{"trn_m", "trn_s"} {
		for _, it := range turnOf(t, f, id).Items {
			p := it.Position.GetValue()
			if other, ok := seen[p]; ok {
				t.Errorf("%s and %s share position %s", other, it.Id, p)
			}
			seen[p] = it.Id
		}
	}
	if itemOf(t, f, "msg_m1").GetState() != "superseded" {
		t.Errorf("not superseded: %v", itemOf(t, f, "msg_m1"))
	}
	checkOrdered(t, turnOf(t, f, "trn_m"))
}
