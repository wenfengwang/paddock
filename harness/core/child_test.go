// SPDX-License-Identifier: Apache-2.0

package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/harness/core"
)

func (p run) child(spawn, via string) (run, core.Thread) {
	p.t.Helper()
	e := next(p.t, p.Events())
	start, ok := e.Data.(core.TurnStarted)
	if !ok || start.Child == nil || e.ThreadID == "" || e.ThreadID == p.thread || e.TurnID == "" || e.ThreadID != start.Child.ID ||
		e.TurnID != start.Child.TurnID || start.Via != via || start.Child.SpawnedBy != spawn || start.Child.State != "running" {
		p.t.Fatalf("expected child of %q via %q, got %+v", spawn, via, e)
	}
	return run{p.host, e.ThreadID, e.TurnID}, *start.Child
}

func follow(id string) core.Item {
	return call("follow", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":"continue"}`, id))
}

func TestChildArguments(t *testing.T) {
	h := newHost(t)
	p := h.start("parent", "delegate")
	var invalid []core.Item
	for i, args := range []string{
		`{}`, `{"prompt":" "}`, `{"prompt":"p","id":"main"}`, `{"prompt":"p","description":7}`,
		`{"prompt":"p","model":"other"}`, `{"prompt":"p","effort":""}`, `{"prompt":"p","effort":"low"}`,
		`{"prompt":"p","model":"worker","effort":"high"}`, `{"prompt":"p","read_only":null}`,
		`{"prompt":"p","read_only":"true"}`, `{"prompt":"p","read_only":true,"read_only":false}`, `{"prompt":"p","run_in_background":1}`,
	} {
		invalid = append(invalid, call(fmt.Sprintf("agent%d", i), "Agent", args))
	}
	for i, args := range []string{`{"message":"more"}`, `{"thread_id":"main","message":"more"}`, `{"thread_id":"missing","message":"more"}`} {
		invalid = append(invalid, call(fmt.Sprintf("send%d", i), "SendMessage", args))
	}
	p.respond(next(t, h.model), invalid...)
	for _, item := range invalid {
		p.result(item.Call.ID, true)
	}
	if state := h.snapshot(); len(state.Threads) != 0 {
		t.Fatalf("bad arguments started children: %+v", state.Threads)
	}
	p.finish("done")
}

func TestChildRunAndResume(t *testing.T) {
	h := newHost(t)
	var reader *memoryTools
	value := "original"
	h.tools.run = func(_ context.Context, tools *memoryTools, name string, _ json.RawMessage) (string, error) {
		switch name {
		case "Read":
			reader = tools
		case "Edit":
			if tools != reader {
				return "", errors.New("read required")
			}
			value = "edited"
		}
		return value, nil
	}
	p := h.start("parent", "parent-only")
	p.respond(next(t, h.model), call("same", "Agent", `{"prompt":"work here","description":"inspect shared data","model":"worker","effort":"low"}`))
	child, info := p.child("same", "")
	if info.Description != "inspect shared data" || info.Prompt != "work here" || info.ReadOnly || info.Background || info.Model != "worker" || info.Effort != "low" {
		t.Fatal(info)
	}
	q := next(t, h.model)
	if q.Model != "worker" || q.Effort != "low" || !strings.Contains(q.Instructions, "shared instructions") || len(q.Input) != 1 || q.Input[0].Text != info.Prompt || q.Input[0].Role != "user" {
		t.Fatalf("child request: %+v", q.Request)
	}
	child.respond(q, call("same", "Read", `{}`))
	read := child.result("same", false)
	q = next(t, h.model)
	if read.Output != "original" || reader == h.tools || len(q.Input) != 3 || q.Input[2].Result == nil || *q.Input[2].Result != read.ToolResult {
		t.Fatalf("child result: %+v, context: %+v", read, q.Input)
	}
	q.reply <- prediction{deltas: []core.Delta{{Text: "done"}}, Response: core.Response{
		Output: []core.Item{text("done")}, StopReason: "end_turn", Usage: core.Usage{InputTokens: 10, OutputTokens: 2},
	}}
	delta := event[core.ModelDelta](child)
	out := event[core.ModelOutput](child)
	end := child.end("completed")
	if delta.Text != "done" || delta.Step != out.Step || len(out.Output) != 1 || out.Output[0].Text != delta.Text || end.StopReason != "end_turn" ||
		end.RoundTrips != 2 || end.Context.WindowTokens != 100 || end.Usage.InputTokens != 14 || end.Child == nil || end.Child.State != "idle" || end.Child.ID != child.thread {
		t.Fatalf("child events: %+v, %+v, %+v", delta, out, end)
	}
	result := p.result("same", false)
	var report struct {
		ThreadID string `json:"thread_id"`
		Result   string
	}
	must(t, json.Unmarshal([]byte(result.Output), &report))
	if report.ThreadID != child.thread || report.Result != "done" {
		t.Fatal(report)
	}
	q = next(t, h.model)
	if q.Model != "model" || q.Effort != "high" || len(q.Input) != 3 || q.Input[0].Text != "parent-only" || q.Input[2].Result == nil || *q.Input[2].Result != result.ToolResult {
		t.Fatalf("child changed parent context: %+v", q.Request)
	}
	p.respond(q, call("edit", "Edit", `{}`), follow(child.thread))
	if denied := p.result("edit", true); !strings.Contains(denied.Output, "read required") || value != "original" {
		t.Fatalf("child read authorized parent edit: %+v", denied)
	}
	resumed, continued := p.child("same", "follow")
	q = next(t, h.model)
	if resumed.thread != child.thread || resumed.turn == child.turn || continued.Description != info.Description || q.Model != "worker" || q.Effort != "low" ||
		len(q.Input) != 5 || q.Input[0].Text != info.Prompt || q.Input[3].Text != "done" || q.Input[4].Text != "continue" {
		t.Fatalf("resumed child: %+v, request: %+v", continued, q.Request)
	}
	resumed.respond(q, call("edit", "Edit", `{}`))
	if edited := resumed.result("edit", false); edited.Output != "edited" || value != "edited" {
		t.Fatalf("child lost its read: %+v", edited)
	}
	resumed.finish("second")
	if result := p.result("follow", false); !strings.Contains(result.Output, "second") {
		t.Fatal(result)
	}
	if end := p.finish("done"); end.Context.WindowTokens != 200 || end.RoundTrips != 3 {
		t.Fatalf("child changed parent usage: %+v", end)
	}
}

func TestChildToolLimits(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("read_only=%t", readOnly), func(t *testing.T) {
			h := newHost(t)
			p := h.start("parent", "delegate")
			p.respond(next(t, h.model), call("spawn", "Agent", fmt.Sprintf(`{"prompt":"work","read_only":%t}`, readOnly)))
			child, info := p.child("spawn", "")
			q := next(t, h.model)
			if info.ReadOnly != readOnly || q.Model != "model" || q.Effort != "high" {
				t.Fatalf("wrong child settings: %+v, %+v", info, q.Request)
			}
			var names []string
			for _, d := range q.Tools {
				if d.Name == "Bash" && strings.Contains(string(d.Parameters), "run_in_background") {
					t.Fatal("offered background shell to a child")
				}
				names = append(names, d.Name)
			}
			slices.Sort(names)
			want := []string{"Bash", "Edit", "Glob", "Grep", "Read", "Skill", "Write", "mcp__example__act"}
			if readOnly {
				want = []string{"Glob", "Grep", "Read", "Skill"}
			}
			if !slices.Equal(names, want) {
				t.Fatalf("advertised tools %v, want %v", names, want)
			}
			items := []core.Item{
				call("read", "Read", `{}`), call("skill", "Skill", `{"name":"check"}`), call("external", "mcp__example__act", `{}`),
				call("ask", "AskUser", questionArgs), call("nested", "Agent", `{"prompt":"nested"}`), follow(child.thread),
				call("history", "History", `{}`), call("output", "TaskOutput", `{"task_id":"x"}`), call("stop", "TaskStop", `{"task_id":"x"}`),
				call("background", "Bash", `{"command":"run","run_in_background":true}`),
			}
			if readOnly {
				items = append(items, call("write", "Write", `{}`), call("edit", "Edit", `{}`), call("bash", "Bash", `{"command":"run"}`))
			}
			child.respond(q, items...)
			for _, item := range items {
				c := item.Call
				allowed := c.Name == "Read" || c.Name == "Skill" || c.Name == "mcp__example__act" && !readOnly
				res := child.result(c.ID, !allowed)
				if res.Name != c.Name || c.Name == "Skill" && res.Output != "checklist" {
					t.Fatalf("result for %+v: %+v", c, res)
				}
			}
			child.finish("ok")
			p.result("spawn", false)
			p.finish("end")
			if len(h.tools.shells) != 0 || len(h.snapshot().Threads) != 1 {
				t.Fatal("child started forbidden work")
			}
		})
	}
}

func TestChildSendMessageAfterRestart(t *testing.T) {
	h := newHost(t)
	p := h.start("first", "delegate")
	p.respond(next(t, h.model), call("spawn", "Agent", `{"prompt":"private","read_only":true}`))
	child, _ := p.child("spawn", "")
	child.finish("first reply")
	p.result("spawn", false)
	p.finish("done")
	h.restart()
	if state := h.snapshot(); len(state.Threads) != 1 || state.Threads[0].ID != child.thread || state.Threads[0].State != "idle" {
		t.Fatalf("missing idle child: %+v", state)
	}
	must(t, h.Set("worker", "low"))
	p = h.start("second", "go again")
	q := next(t, h.model)
	if q.Model != "worker" || q.Effort != "low" {
		t.Fatal(q.Request)
	}
	p.respond(q, call("blank", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":" "}`, child.thread)),
		call("permission", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":"write","read_only":false}`, child.thread)),
		call("override", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":"more","model":"worker"}`, child.thread)), follow(child.thread))
	for _, id := range []string{"blank", "permission", "override"} {
		p.result(id, true)
	}
	resumed, info := p.child("spawn", "follow")
	q = next(t, h.model)
	if !info.ReadOnly || resumed.thread != child.thread || resumed.turn == child.turn || q.Model != "model" || q.Effort != "high" ||
		len(q.Input) != 3 || q.Input[0].Text != "private" || q.Input[1].Text != "first reply" || q.Input[2].Text != "continue" {
		t.Fatalf("reopened child: %+v, %+v", info, q.Request)
	}
	resumed.respond(q, call("write", "Write", `{}`))
	resumed.result("write", true)
	resumed.finish("read only")
	p.result("follow", false)
	p.respond(next(t, h.model), call("new", "Agent", `{"prompt":"another"}`))
	fresh, info := p.child("new", "")
	if fresh.thread == child.thread || info.ReadOnly || info.Model != "worker" || info.Effort != "low" {
		t.Fatalf("fresh child did not inherit the active model: %+v", info)
	}
	fresh.finish("new")
	p.result("new", false)
	p.finish("ok")
}

func TestChildBackgroundLimitAndCompletion(t *testing.T) {
	h := newHost(t)
	p := h.start("parent", "delegate")
	var calls []core.Item
	for i := range 33 {
		calls = append(calls, call(fmt.Sprint(i), "Agent", fmt.Sprintf(`{"prompt":"job%d","run_in_background":true}`, i)))
	}
	p.respond(next(t, h.model), calls...)
	var children []run
	for i := range 32 {
		id := fmt.Sprint(i)
		child, info := p.child(id, "")
		if !info.Background || !strings.Contains(p.result(id, false).Output, child.thread) {
			t.Fatalf("background delegation: %+v", info)
		}
		children = append(children, child)
	}
	if denied := p.result("32", true); !strings.Contains(denied.Output, "limit") || len(h.snapshot().Threads) != 32 {
		t.Fatalf("expected a running child limit: %+v", denied)
	}
	var parent, first inference
	for range 33 {
		q := next(t, h.model)
		if len(q.Input) > 1 {
			parent = q
		} else if q.Input[0].Text == "job0" {
			first = q
		}
	}
	if parent.reply == nil || first.reply == nil {
		t.Fatal("missing parent or first child inference")
	}
	p.respond(parent, text("waiting"))
	p.end("completed")
	for _, child := range children[1:] {
		must(t, h.StopThread(child.thread))
		if child.end("stopped").Pending {
			t.Fatal("user stop triggered a notification")
		}
	}
	child := children[0]
	child.respond(first, text("job report"))
	if end := child.end("completed"); !end.Pending || end.Child == nil || end.Child.State != "idle" {
		t.Fatal(end)
	}
	wake := h.wake(core.Trigger{Kind: "thread", ID: child.thread, Outcome: "completed"})
	q := next(t, h.model)
	if last := q.Input[len(q.Input)-1]; !strings.Contains(last.Text, "job report") || !strings.Contains(last.Text, child.thread) {
		t.Fatal(last)
	}
	wake.respond(q, follow(child.thread))
	wake.result("follow", true)
	wake.finish("noted")
}

func TestOldestIdleChildIsForgotten(t *testing.T) {
	h := newHost(t)
	p := h.start("parent", "delegate")
	p.respond(next(t, h.model), call("busy", "Agent", `{"prompt":"wait","run_in_background":true}`))
	busy, _ := p.child("busy", "")
	p.result("busy", false)
	parent, waiting := next(t, h.model), next(t, h.model)
	if len(parent.Input) == 1 {
		parent, waiting = waiting, parent
	}
	var calls []core.Item
	for i := range 64 {
		calls = append(calls, call(fmt.Sprint(i), "Agent", `{"prompt":"job"}`))
	}
	p.respond(parent, calls...)
	var children []run
	for i := range 64 {
		child, _ := p.child(fmt.Sprint(i), "")
		child.finish("done")
		p.result(fmt.Sprint(i), false)
		children = append(children, child)
	}
	if threads := h.snapshot().Threads; len(threads) != 64 || threads[0].ID != busy.thread || threads[1].ID != children[1].thread {
		t.Fatalf("kept %d children: %+v", len(threads), threads[:2])
	}
	p.respond(next(t, h.model), follow(children[0].thread))
	p.result("follow", true)
	p.finish("done")
	busy.respond(waiting, text("done"))
	busy.end("completed")
}

func TestChildEndRequiresCheckpoint(t *testing.T) {
	h := newHost(t)
	p := h.start("parent", "go")
	p.respond(next(t, h.model), call("spawn", "Agent", `{"prompt":"work"}`))
	child, _ := p.child("spawn", "")
	q := next(t, h.model)
	h.store.failNextMainSave()
	q.send(text("done"))
	for e := range h.Events() {
		if _, ok := e.Data.(core.ModelOutput); !ok || e.ThreadID != child.thread || e.TurnID != child.turn {
			t.Fatalf("published child completion before committing its state: %+v", e)
		}
	}
	if err := h.Close(); !errors.Is(err, errSave) {
		t.Fatalf("lost checkpoint failure: %v", err)
	}
	h.open(h.conversation)
	if state := h.snapshot(); len(state.Threads) != 0 {
		t.Fatalf("resumed an uncommitted idle child: %+v", state)
	}
}

func TestChildAutomaticCompact(t *testing.T) {
	h := newHost(t)
	p := h.start("parent", "go")
	p.respond(next(t, h.model), call("spawn", "Agent", `{"prompt":"investigate","model":"worker"}`))
	child, info := p.child("spawn", "")
	if info.Effort != "" {
		t.Fatalf("inherited effort across models: %+v", info)
	}
	q := next(t, h.model)
	q.reply <- prediction{Response: core.Response{Output: []core.Item{text("details")}, Usage: core.Usage{InputTokens: 76, OutputTokens: 4}}}
	event[core.ModelOutput](child)
	child.end("completed")
	p.result("spawn", false)
	p.respond(next(t, h.model), follow(child.thread))
	resumed, _ := p.child("spawn", "follow")
	event[core.CompactionStarted](resumed)
	q = next(t, h.model)
	if len(q.Tools) != 0 || q.Model != "worker" || q.Effort != "" || len(q.Input) != 3 || q.Input[1].Text != "details" {
		t.Fatalf("compaction: %+v", q.Request)
	}
	q.send(text("summary"))
	if got := event[core.Compacted](resumed); got.Manual || got.TokensBefore == nil || *got.TokensBefore != 80 {
		t.Fatal(got)
	}
	q = next(t, h.model)
	if len(q.Input) != 2 || !strings.Contains(q.Input[0].Text, "summary") || q.Input[1].Text != "continue" {
		t.Fatalf("compacted context: %+v", q.Input)
	}
	resumed.respond(q, text("result"))
	if end := resumed.end("completed"); end.RoundTrips != 2 {
		t.Fatal(end)
	}
	p.result("follow", false)
	p.finish("ok")
}

func TestChildStopFailureAndMissingTranscript(t *testing.T) {
	for _, mode := range []string{"stop thread", "stop parent", "model failure", "missing transcript"} {
		t.Run(mode, func(t *testing.T) {
			h := newHost(t)
			p := h.start("parent", "go")
			p.respond(next(t, h.model), call("spawn", "Agent", `{"prompt":"work"}`))
			child, _ := p.child("spawn", "")
			q := next(t, h.model)
			outcome, id := "failed", "spawn"
			switch mode {
			case "stop thread":
				must(t, h.StopThread(child.thread))
				outcome = "stopped"
			case "stop parent":
				must(t, h.StopTurn(p.turn))
				outcome = "stopped"
			case "model failure":
				q.reply <- prediction{err: &core.ModelError{Kind: "rate_limited", Message: "try later"}}
			case "missing transcript":
				child.respond(q, text("done"))
				child.end("completed")
				p.result("spawn", false)
				h.store.mu.Lock()
				for key := range h.store.data {
					if key != h.store.mainKey {
						delete(h.store.data, key)
					}
				}
				h.store.mu.Unlock()
				p.respond(next(t, h.model), follow(child.thread))
				child, _ = p.child("spawn", "follow")
				id = "follow"
			}
			end := child.end(outcome)
			if end.Child == nil || end.Child.State != outcome || end.Child.ID != child.thread {
				t.Fatalf("child end: %+v", end)
			}
			var failure *core.ModelError
			if mode == "model failure" && (!errors.As(end.Err, &failure) || failure.Kind != "rate_limited") {
				t.Fatalf("lost model failure: %v", end.Err)
			}
			if mode == "stop parent" {
				p.end("stopped")
				return
			}
			p.result(id, true)
			p.respond(next(t, h.model), follow(child.thread))
			p.result("follow", true)
			p.finish("parent continued")
		})
	}
}
