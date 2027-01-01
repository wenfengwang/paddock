// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func untilEvent(t *testing.T, ch <-chan sseFrame, event string) []sseFrame {
	t.Helper()
	var out []sseFrame
	for {
		f := next(t, ch)
		out = append(out, f)
		if f.event == event {
			return out
		}
	}
}

func lastSession(t *testing.T, frames []sseFrame) map[string]any {
	t.Helper()
	var ses map[string]any
	for _, f := range frames {
		if f.event == "session" {
			ses = f.data["session"].(map[string]any)
			if cursorOf(f) == "" {
				t.Errorf("a session frame has no cursor: %v", f.data)
			}
		}
	}
	return ses
}

func TestWatchPushesTheSessionWhenMetadataOrConfigChange(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	if res.StatusCode != 200 {
		t.Fatalf("watch: %d", res.StatusCode)
	}
	synced := untilEvent(t, ch, "synced")
	if ses := lastSession(t, synced); ses != nil {
		t.Fatalf("an unchanged session was pushed: %v", ses)
	}
	before := cursorOf(synced[len(synced)-1])

	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"title":"Plan"}}`), 200, "")
	ses := lastSession(t, untilEvent(t, ch, "session"))
	if ses["id"] != s || ses["metadata"].(map[string]any)["title"] != "Plan" || ses["summary"] == nil {
		t.Fatalf("after the metadata change the watch pushed %v", ses)
	}

	e.want(e.do("PATCH", "/v1/sessions/"+s+"/config", `{"model":"claude-opus-5-5"}`), 200, "")
	ses = lastSession(t, untilEvent(t, ch, "session"))
	if ses["config"].(map[string]any)["model"] != "claude-opus-5-5" || ses["metadata"].(map[string]any)["title"] != "Plan" {
		t.Fatalf("after the config change the watch pushed %v", ses)
	}
	cancel()

	ctx2, cancel2 := context.WithCancel(e.ctx)
	defer cancel2()
	ch2, res := e.stream(ctx2, "/v1/sessions/"+s+"/watch?since="+before)
	if res.StatusCode != 200 {
		t.Fatalf("resume: %d", res.StatusCode)
	}
	caught := untilEvent(t, ch2, "synced")
	n := 0
	for _, f := range caught {
		if f.event == "session" {
			n++
		}
	}
	ses = lastSession(t, caught)
	if n != 1 || ses["metadata"].(map[string]any)["title"] != "Plan" || ses["config"].(map[string]any)["model"] != "claude-opus-5-5" {
		t.Fatalf("the catch-up pushed %d session frames, the last %v", n, ses)
	}
}

func TestWatchPushesTheSessionWhenTheAgentLayerChanges(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	pinned := e.session(`{}`)
	e.want(e.do("PATCH", "/v1/sessions/"+pinned+"/config", `{"model":"claude-haiku-5-5"}`), 200, "")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	untilEvent(t, ch, "synced")
	chPinned, _ := e.stream(ctx, "/v1/sessions/"+pinned+"/watch")
	untilEvent(t, chPinned, "synced")

	e.change(`{"model":"claude-opus-5-5"}`)
	ses := lastSession(t, untilEvent(t, ch, "session"))
	if ses["id"] != s || ses["config"].(map[string]any)["model"] != "claude-opus-5-5" {
		t.Fatalf("after the agent config change the watch pushed %v", ses)
	}

	e.want(e.do("PATCH", "/v1/sessions/"+pinned, `{"metadata":{"title":"Pinned"}}`), 200, "")
	frames := untilEvent(t, chPinned, "session")
	for _, f := range frames[:len(frames)-1] {
		if f.event == "session" {
			t.Fatalf("a session whose own layer sets the model was pushed for the agent change: %v", f.data)
		}
	}
	if ses := lastSession(t, frames); ses["config"].(map[string]any)["model"] != "claude-haiku-5-5" || ses["metadata"].(map[string]any)["title"] != "Pinned" {
		t.Fatalf("the pinned session pushed %v", ses)
	}
}

func TestReadsPushNothingToAnOpenWatch(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	msg := ids.New("msg")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	untilEvent(t, ch, "synced")
	e.partial(s, "trn_1", msg, "Hel")
	streamedText(t, ch, msg, "Hel")

	for _, path := range []string{"/v1/sessions/" + s + "/turns/trn_1", "/v1/sessions/" + s + "/history", "/v1/sessions/" + s + "/view", "/v1/sessions/" + s} {
		e.want(e.do("GET", path, ""), 200, "")
	}
	e.partial(s, "trn_1", msg, "Hello")
	f := next(t, ch)
	if f.event != "delta" || f.data["itemId"] != msg || f.data["append"] != "lo" {
		t.Fatalf("after the reads the watch pushed %s %v, want the delta", f.event, f.data)
	}
}

func TestAFreshWatchPushesStreamingItemsOutsideItsSnapshotWhole(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.started", `{"triggers":[]}`)
	msg := ids.New("msg")
	e.partialIn(s, "sub_1", "trn_s1", msg, "half")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	var whole map[string]any
	for _, f := range untilEvent(t, ch, "synced") {
		if f.event == "item" && f.data["item"].(map[string]any)["id"] == msg {
			whole = f.data["item"].(map[string]any)
			if f.data["cursor"] != nil {
				t.Errorf("a streaming item has a cursor: %v", f.data)
			}
		}
	}
	if whole == nil || textOf(whole) != "half" || whole["state"] != "streaming" {
		t.Fatalf("the child thread's streaming item: %v", whole)
	}
	e.partialIn(s, "sub_1", "trn_s1", msg, "half done")
	text := textOf(whole).(string)
	for text != "half done" {
		f := next(t, ch)
		if f.event == "delta" && f.data["itemId"] == msg {
			text += f.data["append"].(string)
		}
	}
}

func TestSessionWatchPushesNoQueueFrame(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	first := ids.New("msg")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"messageId":"`+first+`","text":"one"}}`), 200, "")

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	frames := untilEvent(t, ch, "synced")
	queue := frames[0].data["session"].(map[string]any)["queue"].([]any)
	if frames[0].event != "snapshot" || len(queue) != 1 || queue[0].(map[string]any)["id"] != first {
		t.Fatalf("the snapshot's queue: %v", frames[0].data)
	}
	second := ids.New("msg")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"messageId":"`+second+`","text":"two"}}`), 200, "")
	for {
		f := next(t, ch)
		if f.event == "queue" {
			t.Fatalf("a queue frame: %v", f.data)
		}
		if f.event == "item" {
			if it := f.data["item"].(map[string]any); it["id"] == second && it["state"] == "queued" {
				return
			}
		}
	}
}

func TestSessionGetReadsTheResource(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	r := e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	for _, k := range []string{"turns", "threads", "tasks", "queue", "items", "markers", "cursor", "nextCursor"} {
		if _, ok := r.body[k]; ok {
			t.Fatalf("the session resource carries %s: %s", k, r.raw)
		}
	}
	if r.str("id") != s || r.body["summary"] == nil {
		t.Fatalf("get %s", r.raw)
	}
	v := e.do("GET", "/v1/sessions/"+s+"/view?turns=1", "")
	e.want(v, 200, "")
	if turns, _ := v.body["turns"].([]any); len(turns) != 1 || v.str("id") != s {
		t.Fatalf("view %s", v.raw)
	}
}

func TestResumedWatchPushesStreamingItemsWholeBeforeDeltas(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	msg := ids.New("msg")
	ctx, cancel := context.WithCancel(e.ctx)
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	synced := untilEvent(t, ch, "synced")
	since := cursorOf(synced[len(synced)-1])
	e.partial(s, "trn_1", msg, "Hel")
	streamedText(t, ch, msg, "Hel")
	cancel()

	e.partial(s, "trn_1", msg, "Hello, wo")
	ctx2, cancel2 := context.WithCancel(e.ctx)
	defer cancel2()
	ch2, _ := e.stream(ctx2, "/v1/sessions/"+s+"/watch?since="+since)
	var whole map[string]any
	for _, f := range untilEvent(t, ch2, "synced") {
		if f.event == "delta" {
			t.Fatalf("the catch-up sent a delta: %v", f.data)
		}
		if f.event == "item" && f.data["item"].(map[string]any)["id"] == msg {
			whole = f.data["item"].(map[string]any)
		}
	}
	if whole == nil || textOf(whole) != "Hello, wo" {
		t.Fatalf("the catch-up pushed %v", whole)
	}
	e.partial(s, "trn_1", msg, "Hello, world")
	text := textOf(whole).(string)
	for text != "Hello, world" {
		f := next(t, ch2)
		if f.event == "delta" && f.data["itemId"] == msg {
			text += f.data["append"].(string)
		}
		if f.event == "item" && f.data["item"].(map[string]any)["id"] == msg {
			text = textOf(f.data["item"].(map[string]any)).(string)
		}
		if len(text) > len("Hello, world") {
			t.Fatalf("rebuilt %q", text)
		}
	}
}
