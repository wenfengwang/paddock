// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func (e *env) append(evs ...*corev1.Event) {
	e.t.Helper()
	storetest.Append(e.t, e.store.Log(e.agent), evs...)
}

func (e *env) replay(session, name string, from, to int) {
	e.t.Helper()
	f, err := os.Open("../view/testdata/" + name + ".jsonl")
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for i := 0; sc.Scan(); i++ {
		if i < from || (to > 0 && i >= to) {
			continue
		}
		ev := &corev1.Event{}
		if err := corejson.Unmarshal(sc.Bytes(), ev); err != nil {
			e.t.Fatal(err)
		}
		if ev.Type == "session.lifecycle.created" {
			continue
		}
		ev.Id, ev.AgentId, ev.SessionId, ev.Cause = "", e.agent, &session, nil
		e.append(ev)
	}
}

func (e *env) agentEvent(typ, data string) {
	e.t.Helper()
	e.append(&corev1.Event{Data: storetest.Data(typ, data)})
}

func (e *env) session(body string) string {
	e.t.Helper()
	r := e.do("POST", "/v1/agents/"+e.agent+"/sessions", body)
	e.want(r, 200, "")
	return r.session()
}

func idsOf(list any) []string {
	var out []string
	for _, v := range list.([]any) {
		out = append(out, v.(map[string]any)["id"].(string))
	}
	return out
}

func TestViewPagesTurnsAndMarkers(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"step":"0"}}`), 200, "")
	var turns []string
	for i := range 7 {
		turn := fmt.Sprintf("trn_%d", i)
		turns = append(turns, turn)
		e.startTurn(s, turn)
		e.want(e.do("PATCH", "/v1/sessions/"+s, fmt.Sprintf(`{"metadata":{"step":"%d"}}`, i+1)), 200, "")
		e.endTurn(s, turn)
		e.agentEvent("agent.sandbox.slept", `{}`)
		e.agentEvent("agent.sandbox.woke", `{"trigger":"message"}`)
		e.agentEvent("agent.metadata.updated", `{"changes":{}}`)
	}
	all := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
	e.want(all, 200, "")
	wantMarkers := idsOf(all.body["markers"])
	if len(wantMarkers) != 1+7*2 || all.body["nextCursor"] != nil {
		t.Fatalf("one page holds %d markers: %s", len(wantMarkers), all.raw)
	}

	r := e.do("GET", "/v1/sessions/"+s+"/view?turns=3", "")
	e.want(r, 200, "")
	gotTurns, gotMarkers := idsOf(r.body["turns"]), idsOf(r.body["markers"])
	for earlier, _ := r.body["nextCursor"].(string); earlier != ""; earlier, _ = r.body["nextCursor"].(string) {
		r = e.do("GET", "/v1/sessions/"+s+"/history?limit=3&cursor="+earlier, "")
		e.want(r, 200, "")
		gotTurns = append(idsOf(r.body["turns"]), gotTurns...)
		gotMarkers = append(idsOf(r.body["markers"]), gotMarkers...)
	}
	if !reflect.DeepEqual(gotTurns, turns) {
		t.Fatalf("pages hold turns %v, want %v", gotTurns, turns)
	}
	seen := map[string]int{}
	for _, m := range gotMarkers {
		seen[m]++
	}
	for _, m := range wantMarkers {
		if seen[m] != 1 {
			t.Errorf("marker %s is in %d pages", m, seen[m])
		}
	}
	if len(gotMarkers) != len(wantMarkers) {
		t.Errorf("pages hold %d markers, want %d", len(gotMarkers), len(wantMarkers))
	}

	e.want(e.do("GET", "/v1/sessions/"+s+"/view?turns=60", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/sessions/"+s+"/history?limit=0", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/sessions/"+s+"/history?cursor=nope", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/sessions/"+s+"/history?threadId=t9", ""), 404, "not_found")
	e.want(e.do("GET", "/v1/sessions/"+s+"/turns/trn_3", ""), 200, "")
	e.want(e.do("GET", "/v1/sessions/"+s+"/turns/trn_x", ""), 404, "not_found")
	e.want(e.do("GET", "/v1/sessions/"+s+"/threads/main", ""), 200, "")

	other := e.session(`{}`)
	narrowed := e.token(other, []string{"sessions:send"}, time.Time{})
	e.want(e.do("GET", "/v1/sessions/"+s, "", bearer(narrowed)), 404, "not_found")
	e.want(e.do("GET", "/v1/sessions/"+s+"/history", "", bearer(narrowed)), 404, "not_found")
	e.want(e.do("GET", "/v1/sessions/"+other, "", bearer(narrowed)), 200, "")

	e.want(e.do("DELETE", "/v1/sessions/"+s, ""), 204, "")
	r = e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if r.body["deleted"] != true {
		t.Fatalf("a deleted session reads %s", r.raw)
	}
}

func TestChildThreadHistorySpansGenerations(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	var got []string
	r := e.do("GET", "/v1/sessions/"+s+"/history?threadId=sub_2&limit=1", "")
	for {
		e.want(r, 200, "")
		got = append(idsOf(r.body["turns"]), got...)
		earlier, _ := r.body["nextCursor"].(string)
		if earlier == "" {
			break
		}
		r = e.do("GET", "/v1/sessions/"+s+"/history?threadId=sub_2&limit=1&cursor="+earlier, "")
	}
	if !reflect.DeepEqual(got, []string{"trn_y1", "trn_y2"}) {
		t.Fatalf("sub_2 pages: %v", got)
	}
	e.want(e.do("GET", "/v1/sessions/"+s+"/history?threadId=sub_1&cursor="+r.str("nextCursor"), ""), 200, "")
}

func (e *env) foldSummary(session string) string {
	e.t.Helper()
	f := view.New(session)
	for _, ev := range e.events() {
		if ev.SessionId != nil && *ev.SessionId != session {
			continue
		}
		f.Apply(ev)
	}
	b, err := corejson.Marshal(f.Summary())
	if err != nil {
		e.t.Fatal(err)
	}
	return normalize(e.t, b)
}

func normalize(t testing.TB, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func summaryJSON(t *testing.T, v any) string {
	b, _ := json.Marshal(v)
	return normalize(t, b)
}

func TestSessionSummaryIsOneFact(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{"metadata":{"team":"core","n":1}}`)
	e.replay(s, "threads", 0, 0)
	want := e.foldSummary(s)
	get := e.do("GET", "/v1/sessions/"+s, "")
	e.want(get, 200, "")
	list := e.do("GET", "/v1/projects/"+testProject+"/sessions", "")
	e.want(list, 200, "")
	if got := summaryJSON(t, get.body["summary"]); got != want {
		t.Errorf("get summary %s, fold %s", got, want)
	}
	if got := summaryJSON(t, list.list()[0].(map[string]any)["summary"]); got != want {
		t.Errorf("list summary %s, fold %s", got, want)
	}
	if _, ok := get.body["live"]; ok {
		t.Error("a session has live")
	}
	patched := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"x":"y"}}`)
	e.want(patched, 200, "")
	if _, ok := patched.body["live"]; ok || patched.body["summary"] == nil {
		t.Errorf("a write response %s", patched.raw)
	}
}

func TestSessionListOrder(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	a := e.session(`{"metadata":{"team":"core","n":1}}`)
	b := e.session(`{"metadata":{"team":"web","n":"1"}}`)
	c := e.session(`{"metadata":{"team":"core"}}`)
	order := func(q string) []string {
		r := e.do("GET", "/v1/projects/"+testProject+"/sessions"+q, "")
		e.want(r, 200, "")
		return idsOf(r.body["data"])
	}
	if got := order(""); !reflect.DeepEqual(got, []string{c, b, a}) {
		t.Fatalf("by creation %v", got)
	}
	e.startTurn(a, "trn_a1")
	if got := order("?order=lastActivityAt"); !reflect.DeepEqual(got, []string{a, c, b}) {
		t.Fatalf("by activity %v", got)
	}
	before := map[string]string{}
	for _, v := range e.do("GET", "/v1/projects/"+testProject+"/sessions", "").list() {
		m := v.(map[string]any)
		before[m["id"].(string)] = m["summary"].(map[string]any)["lastActivityAt"].(string)
	}
	e.clock.add(time.Second)
	e.agentEvent("agent.sandbox.slept", `{}`)
	for _, v := range e.do("GET", "/v1/projects/"+testProject+"/sessions", "").list() {
		m := v.(map[string]any)
		if got := m["summary"].(map[string]any)["lastActivityAt"].(string); got != before[m["id"].(string)] {
			t.Errorf("a sandbox marker moved %s's lastActivityAt from %s to %s", m["id"], before[m["id"].(string)], got)
		}
	}
	if got := order("?order=lastActivityAt"); !reflect.DeepEqual(got, []string{a, c, b}) {
		t.Fatalf("by activity after a sandbox marker %v", got)
	}
	e.clock.add(time.Second)
	e.want(e.do("PATCH", "/v1/sessions/"+b, `{"metadata":{"pinned":"yes"}}`), 200, "")
	if got := e.do("GET", "/v1/sessions/"+b, "").body["summary"].(map[string]any)["lastActivityAt"].(string); got != before[b] {
		t.Errorf("a metadata update moved lastActivityAt from %s to %s", before[b], got)
	}
	if got := order("?order=lastActivityAt"); !reflect.DeepEqual(got, []string{a, c, b}) {
		t.Fatalf("by activity after a metadata update %v", got)
	}
	if got := order("?order=lastActivityAt&limit=1"); !reflect.DeepEqual(got, []string{a}) {
		t.Fatalf("first page %v", got)
	}
	r := e.do("GET", "/v1/projects/"+testProject+"/sessions?order=lastActivityAt&limit=2", "")
	r = e.do("GET", "/v1/projects/"+testProject+"/sessions?order=lastActivityAt&limit=2&cursor="+r.str("nextCursor"), "")
	if got := idsOf(r.body["data"]); !reflect.DeepEqual(got, []string{b}) {
		t.Fatalf("second page %v", got)
	}
	e.want(e.do("GET", "/v1/projects/"+testProject+"/sessions?order=size", ""), 400, "invalid_request")
	e.want(e.do("DELETE", "/v1/sessions/"+c, ""), 204, "")
	if got := order(""); !reflect.DeepEqual(got, []string{b, a}) {
		t.Fatalf("a deleted session is listed: %v", got)
	}
}

type reducer struct {
	threads, turns, items, tasks, markers map[string]any
	queue, summary                        any
}

func newReducer() *reducer {
	return &reducer{threads: map[string]any{}, turns: map[string]any{}, items: map[string]any{}, tasks: map[string]any{}, markers: map[string]any{}}
}

func id(v any) string { return v.(map[string]any)["id"].(string) }

func textOf(item map[string]any) any { return item["message"].(map[string]any)["text"] }

func (r *reducer) apply(f sseFrame) {
	d := f.data
	switch f.event {
	case "snapshot":
		*r = *newReducer()
		snap := d["session"].(map[string]any)
		for _, v := range snap["threads"].([]any) {
			r.threads[id(v)] = v
		}
		for _, v := range snap["turns"].([]any) {
			t := v.(map[string]any)
			for _, it := range t["items"].([]any) {
				r.items[id(it)] = it
			}
			h := map[string]any{}
			for k, x := range t {
				if k != "items" {
					h[k] = x
				}
			}
			r.turns[id(v)] = h
		}
		for _, v := range snap["tasks"].([]any) {
			r.tasks[id(v)] = v
		}
		for _, v := range snap["markers"].([]any) {
			r.markers[id(v)] = v
		}
		r.queue, r.summary = snap["queue"], snap["summary"]
	case "thread":
		r.threads[id(d["thread"])] = d["thread"]
	case "turn":
		r.turns[id(d["turn"])] = d["turn"]
	case "item":
		r.items[id(d["item"])] = d["item"]
		it := d["item"].(map[string]any)
		if m, _ := it["message"].(map[string]any); m != nil && strings.HasPrefix(m["kind"].(string), "user.") {
			r.queue = requeue(r.queue, it)
		}
	case "delta":
		m := r.items[d["itemId"].(string)].(map[string]any)["message"].(map[string]any)
		m["text"] = m["text"].(string) + d["append"].(string)
	case "task":
		r.tasks[id(d["task"])] = d["task"]
	case "marker":
		r.markers[id(d["marker"])] = d["marker"]
	case "session":
		r.summary = d["session"].(map[string]any)["summary"]
	}
}

func requeue(queue any, in map[string]any) any {
	out := []any{}
	held, _ := queue.([]any)
	for _, q := range held {
		if id(q) != id(in) {
			out = append(out, q)
		}
	}
	if in["state"] == "queued" {
		out = append(out, in)
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].(map[string]any)["position"].(string) < out[j].(map[string]any)["position"].(string)
		})
	}
	return out
}

func (r *reducer) clone() *reducer {
	b, _ := json.Marshal(r.dump())
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	out := newReducer()
	for k, dst := range map[string]map[string]any{"threads": out.threads, "turns": out.turns, "items": out.items, "tasks": out.tasks, "markers": out.markers} {
		for id, v := range m[k].(map[string]any) {
			dst[id] = v
		}
	}
	out.queue, out.summary = m["queue"], m["summary"]
	return out
}

func (r *reducer) dump() map[string]any {
	return map[string]any{"threads": r.threads, "turns": r.turns, "items": r.items, "tasks": r.tasks, "markers": r.markers, "queue": r.queue, "summary": r.summary}
}

func (r *reducer) check(t *testing.T, snap map[string]any) {
	t.Helper()
	want := newReducer()
	want.apply(sseFrame{event: "snapshot", data: map[string]any{"session": snap}})
	for k, w := range map[string]map[string]any{"threads": want.threads, "tasks": want.tasks, "markers": want.markers} {
		got := r.dump()[k].(map[string]any)
		if summaryJSON(t, got) != summaryJSON(t, w) {
			t.Errorf("%s: watched %s, read %s", k, summaryJSON(t, got), summaryJSON(t, w))
		}
	}
	for id, w := range want.turns {
		if summaryJSON(t, r.turns[id]) != summaryJSON(t, w) {
			t.Errorf("turn %s: watched %s, read %s", id, summaryJSON(t, r.turns[id]), summaryJSON(t, w))
		}
	}
	for id, w := range want.items {
		if summaryJSON(t, r.items[id]) != summaryJSON(t, w) {
			t.Errorf("item %s: watched %s, read %s", id, summaryJSON(t, r.items[id]), summaryJSON(t, w))
		}
	}
	if summaryJSON(t, r.queue) != summaryJSON(t, want.queue) || summaryJSON(t, r.summary) != summaryJSON(t, want.summary) {
		t.Errorf("queue or summary: watched %s %s, read %s %s", summaryJSON(t, r.queue), summaryJSON(t, r.summary), summaryJSON(t, want.queue), summaryJSON(t, want.summary))
	}
}

func cursorOf(f sseFrame) string {
	c, _ := f.data["cursor"].(string)
	return c
}

func untilCursor(t *testing.T, ch <-chan sseFrame, want string) []sseFrame {
	t.Helper()
	var out []sseFrame
	for {
		f := next(t, ch)
		out = append(out, f)
		if cursorOf(f) == want {
			return out
		}
	}
}

func TestWatchResumesBetweenAnItemAndItsModelStop(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	base := "/v1/sessions/" + s
	const tr = "trn_first"
	e.startTurn(s, tr)
	e.childEvent(s, "main", ptr(tr), "message.created", `{"state":"complete","message":{"id":"msg_1","kind":"assistant.text","text":"answer"},"modelMessageId":"m1","blockIndex":0}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, base+"/watch")
	first := next(t, ch)
	if first.event != "snapshot" || next(t, ch).event != "synced" {
		t.Fatalf("first frame: %v", first)
	}
	before := newReducer()
	before.apply(first)
	text := before.items["msg_1"].(map[string]any)
	if text["modelMessageId"] != "m1" || text["blockIndex"] != float64(0) || text["stopReason"] != nil || summaryJSON(t, before.turns[tr].(map[string]any)["modelMessageStops"]) != `{}` {
		t.Fatalf("before the stop: %v", first)
	}
	since := cursorOf(first)
	e.childEvent(s, "main", ptr(tr), "session.model_message.stopped", `{"modelMessageId":"m1","stopReason":"tool_use"}`)
	head := public.Cursor(e.head(), "watch", s).GetValue()
	live := untilCursor(t, ch, head)
	cancel()
	ctx2, cancel2 := context.WithCancel(e.ctx)
	defer cancel2()
	resumed, _ := e.stream(ctx2, base+"/watch?since="+since)
	catchup := untilCursor(t, resumed, head)
	if catchup[len(catchup)-1].event != "synced" {
		t.Fatalf("resumed watch moved the cursor before synced: %v", catchup)
	}
	cancel2()
	snap := e.do("GET", base+"/view", "")
	e.want(snap, 200, "")
	for name, frames := range map[string][]sseFrame{"live": live, "resumed": catchup} {
		r := before.clone()
		turns := 0
		for _, f := range frames {
			if name == "resumed" && f.event != "synced" && cursorOf(f) != since {
				t.Errorf("catch-up frame cursor: %v", f)
			}
			switch f.event {
			case "turn":
				turns++
				h := f.data["turn"].(map[string]any)
				if _, ok := h["items"]; ok || h["id"] != tr || summaryJSON(t, h["modelMessageStops"]) != `{"m1":"tool_use"}` {
					t.Fatalf("%s turn head: %v", name, f)
				}
			case "item", "delta", "snapshot":
				t.Fatalf("%s replayed the body: %v", name, f)
			}
			r.apply(f)
		}
		if turns != 1 {
			t.Fatalf("%s sent %d turn heads: %v", name, turns, frames)
		}
		r.check(t, snap.body)
	}
}

func TestWatchResumesWithoutGapsOrRepeats(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 20)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := e.stream(ctx, "/v1/sessions/"+s+"/watch?turns=50")
	if res.StatusCode != 200 {
		t.Fatalf("watch: %d", res.StatusCode)
	}
	frames := []sseFrame{next(t, ch)}
	if frames[0].event != "snapshot" {
		t.Fatalf("first frame %v", frames[0])
	}
	if f := next(t, ch); f.event != "synced" || cursorOf(f) != cursorOf(frames[0]) {
		t.Fatalf("after the snapshot %v", f)
	}
	e.replay(s, "threads", 20, 0)
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"done":"yes"}}`), 200, "")
	head := public.Cursor(e.head(), "watch", s).GetValue()
	frames = append(frames, untilCursor(t, ch, head)...)
	cancel()

	full := newReducer()
	for _, f := range frames {
		full.apply(f)
	}
	snap := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
	e.want(snap, 200, "")
	full.check(t, snap.body)

	resumes := 0
	for mid := range frames {
		if cursorOf(frames[mid]) == "" || cursorOf(frames[mid]) == head {
			continue
		}
		resumes++
		upTo := newReducer()
		for _, f := range frames[:mid+1] {
			upTo.apply(f)
		}
		ctx2, cancel2 := context.WithCancel(e.ctx)
		ch2, res := e.stream(ctx2, "/v1/sessions/"+s+"/watch?since="+cursorOf(frames[mid]))
		if res.StatusCode != 200 {
			t.Fatalf("resume: %d", res.StatusCode)
		}
		resumed := upTo.clone()
		seen := map[string]bool{}
		for {
			f := next(t, ch2)
			if f.event == "synced" {
				if cursorOf(f) != head {
					t.Errorf("synced at %s, want the head", cursorOf(f))
				}
				break
			}
			if f.event == "snapshot" {
				t.Fatal("a short catch-up sent a snapshot")
			}
			k := f.event + ":" + objectID(f)
			if seen[k] && f.event != "delta" {
				t.Errorf("the catch-up from frame %d repeats %s", mid, k)
			}
			seen[k] = true
			resumed.apply(f)
		}
		cancel2()
		resumed.check(t, snap.body)
	}
	if resumes < 10 {
		t.Fatalf("resumed from %d cursors", resumes)
	}

	e.want(e.do("GET", "/v1/sessions/"+s+"/watch?since=garbage", ""), 400, "invalid_request")
	other := e.session(`{}`)
	e.want(e.do("GET", "/v1/sessions/"+other+"/watch?since="+head, ""), 400, "invalid_request")
}

func objectID(f sseFrame) string {
	for _, k := range []string{"thread", "turn", "item", "task", "marker"} {
		if v, ok := f.data[k].(map[string]any); ok {
			return v["id"].(string)
		}
	}
	if v, ok := f.data["itemId"].(string); ok {
		return v
	}
	return ""
}

func (e *env) partial(session, turn, msg, text string) {
	e.t.Helper()
	e.partialIn(session, "main", turn, msg, text)
}

func (e *env) partialIn(session, thread, turn, msg, text string) {
	e.t.Helper()
	e.publishFrame(session, thread, turn, msg, &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{MessageId: msg, Kind: "assistant.text", Text: text}}})
}

func streamedText(t *testing.T, ch <-chan sseFrame, msg, want string) {
	t.Helper()
	text := ""
	for text != want {
		f := next(t, ch)
		switch f.event {
		case "snapshot":
			for _, tr := range f.data["session"].(map[string]any)["turns"].([]any) {
				for _, it := range tr.(map[string]any)["items"].([]any) {
					if it := it.(map[string]any); it["id"] == msg {
						text = textOf(it).(string)
					}
				}
			}
		case "item":
			it := f.data["item"].(map[string]any)
			if it["id"] == msg {
				if f.data["cursor"] != nil {
					t.Errorf("a streaming item has a cursor: %v", f.data)
				}
				text = textOf(it).(string)
			}
		case "delta":
			if f.data["itemId"] == msg {
				if f.data["cursor"] != nil {
					t.Errorf("a delta has a cursor: %v", f.data)
				}
				text += f.data["append"].(string)
			}
		}
		if !strings.HasPrefix(want, text) {
			t.Fatalf("rebuilt %q, want a prefix of %q", text, want)
		}
	}
}

func TestWatchDeltasRebuildTheText(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	msg := ids.New("msg")
	ctx, cancel := context.WithCancel(e.ctx)
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	e.partial(s, "trn_1", msg, "Hel")
	e.partial(s, "trn_1", msg, "Hello, wo")
	e.partial(s, "trn_1", msg, "Hello, world")
	streamedText(t, ch, msg, "Hello, world")
	cancel()

	e.partial(s, "trn_1", msg, "Hello, world. Again")
	ctx2, cancel2 := context.WithCancel(e.ctx)
	defer cancel2()
	ch2, _ := e.stream(ctx2, "/v1/sessions/"+s+"/watch")
	e.partial(s, "trn_1", msg, "Hello, world. Again and again")
	streamedText(t, ch2, msg, "Hello, world. Again and again")

	e.want(e.do("DELETE", "/v1/sessions/"+s, ""), 204, "")
	for {
		f := next(t, ch2)
		if f.event == "end" {
			if f.data["reason"] != "deleted" {
				t.Fatalf("end %v", f.data)
			}
			break
		}
	}
}

func TestAgentWatch(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.sb.mu.Lock()
	e.sb.states[e.agent] = "awake"
	e.sb.mu.Unlock()
	a := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := e.stream(ctx, "/v1/agents/"+e.agent+"/watch")
	if res.StatusCode != 200 {
		t.Fatalf("watch: %d", res.StatusCode)
	}
	snap := next(t, ch)
	if snap.event != "snapshot" || snap.data["agent"].(map[string]any)["id"] != e.agent {
		t.Fatalf("snapshot %v", snap)
	}
	if _, ok := snap.data["sessions"]; ok {
		t.Fatal("the snapshot lists sessions")
	}
	if f := next(t, ch); f.event != "synced" {
		t.Fatalf("after the snapshot %v", f)
	}
	narrowed := e.token(a, []string{"sessions:send"}, time.Time{})
	nctx, ncancel := context.WithCancel(e.ctx)
	defer ncancel()
	nch, res := e.stream(nctx, "/v1/agents/"+e.agent+"/watch", bearer(narrowed))
	if res.StatusCode != 200 {
		t.Fatalf("narrowed watch: %d", res.StatusCode)
	}
	for next(t, nch).event != "synced" {
	}

	e.sb.mu.Lock()
	e.sb.states[e.agent] = "sleeping"
	e.sb.mu.Unlock()
	e.agentEvent("agent.sandbox.slept", `{}`)
	var marker, agent, last sseFrame
	for marker.event == "" || agent.event == "" {
		f := next(t, ch)
		switch f.event {
		case "marker":
			marker = f
		case "agent":
			agent = f
		}
		last = f
	}
	m := marker.data["marker"].(map[string]any)
	if m["type"] != "agent.sandbox.slept" || m["turnId"] != nil || m["position"] != nil {
		t.Errorf("marker %v", m)
	}
	if agent.data["agent"].(map[string]any)["sandbox"].(map[string]any)["state"] != "sleeping" {
		t.Errorf("agent %v", agent.data)
	}
	cursor := cursorOf(last)

	b := e.session(`{}`)
	e.want(e.do("DELETE", "/v1/sessions/"+b, ""), 204, "")
	e.startTurn(a, "trn_a1")
	e.agentEvent("agent.sandbox.slept", `{}`)
	for _, watch := range []<-chan sseFrame{ch, nch} {
		for {
			f := next(t, watch)
			if f.event == "session" {
				t.Fatalf("the agent watch pushed a session frame: %v", f.data)
			}
			if f.event == "marker" {
				break
			}
		}
	}

	rctx, rcancel := context.WithCancel(e.ctx)
	defer rcancel()
	rch, res := e.stream(rctx, "/v1/agents/"+e.agent+"/watch?since="+cursor)
	if res.StatusCode != 200 {
		t.Fatalf("resume: %d", res.StatusCode)
	}
	markers := 0
	for {
		f := next(t, rch)
		if f.event == "synced" {
			break
		}
		if f.event == "session" {
			t.Errorf("a resumed agent watch pushed a session frame: %v", f.data)
		}
		if f.event == "marker" {
			markers++
		}
	}
	if markers != 1 {
		t.Errorf("resumed with %d markers, want the one after the cursor", markers)
	}
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/watch?since=nope", ""), 400, "invalid_request")

	if _, err := e.ctl.DeleteAgent(e.ctx, e.agent, evt(), user); err != nil {
		t.Fatal(err)
	}
	for {
		f := next(t, ch)
		if f.event == "end" {
			if f.data["reason"] != "deleted" {
				t.Fatalf("end %v", f.data)
			}
			break
		}
	}
}

func (e *env) childEvent(session, thread string, turn *string, typ, data string) {
	e.t.Helper()
	e.append(e.eventOn(session, thread, turn, typ, data))
}

func (e *env) eventOn(session, thread string, turn *string, typ, data string) *corev1.Event {
	return &corev1.Event{SessionId: &session, ThreadId: &thread, TurnId: turn, Actor: &corev1.Actor{Kind: "agent"}, Data: storetest.Data(typ, data)}
}

func TestUnrecordedUnfinishedTextEndsOnlyInTheWatchThatHeldIt(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.started", `{"triggers":[]}`)
	msg := ids.New("msg")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	e.partialIn(s, "sub_1", "trn_s1", msg, "half")
	for {
		f := next(t, ch)
		if it, ok := f.data["item"].(map[string]any); ok && it["id"] == msg {
			break
		}
	}
	e.childEvent(s, "sub_1", ptr("trn_s2"), "session.turn.started", `{"triggers":[]}`)
	for {
		f := next(t, ch)
		if it, ok := f.data["item"].(map[string]any); ok && it["id"] == msg {
			if it["state"] != "unfinished" || textOf(it) != "half" {
				t.Fatalf("the watch that held the stream: %v", it)
			}
			break
		}
	}

	r := e.do("GET", "/v1/sessions/"+s+"/turns/trn_s1", "")
	e.want(r, 200, "")
	if r.body["state"] != "killed" || r.body["reason"] != "superseded" {
		t.Fatalf("rule 3: %s", r.raw)
	}
	for _, v := range r.body["items"].([]any) {
		if v.(map[string]any)["id"] == msg {
			t.Fatalf("a read holds the unrecorded item: %s", r.raw)
		}
	}

	other := viewstore.New(e.store, e.db.Pool, viewstore.Options{})
	var found bool
	if err := other.View(e.ctx, viewstore.Session{AgentID: e.agent, ID: s, CreatedSeq: 1}, false, func(f *view.Fold) error {
		_, found = f.Item("trn_s1", msg)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if found {
		t.Error("an instance whose view never held the stream sees the unrecorded item")
	}
}
