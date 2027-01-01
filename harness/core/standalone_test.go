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
	"time"

	"go.paddockai.dev/harness/core"
)

const questionArgs = `{"questions":[{"id":"q","prompt":"Choose","options":[{"id":"a","label":"First"},{"id":"b","label":"Second"}]}]}`

func TestStandaloneToolQuestionAndSteer(t *testing.T) {
	h := newHost(t)
	h.tools.run = func(_ context.Context, tools *memoryTools, name string, args json.RawMessage) (string, error) {
		if tools != h.tools || name != "Write" || string(args) != `{"value":42}` {
			t.Errorf("unexpected tool invocation: %s(%s)", name, args)
		}
		return "stored 42", nil
	}
	r := h.start("turn", "save it")
	q := next(t, h.model)
	if q.Model != "model" || q.Effort != "high" || !strings.Contains(q.Instructions, "shared instructions") ||
		len(q.Input) != 1 || q.Input[0].Role != "user" || q.Input[0].Text != "save it" {
		t.Fatalf("first inference: %+v", q.Request)
	}
	for _, name := range []string{"Write", "AskUser", "Agent", "SendMessage"} {
		if !slices.ContainsFunc(q.Tools, func(d core.Definition) bool { return d.Name == name }) {
			t.Fatalf("missing tool %s", name)
		}
	}
	step := r.respond(q, text("saving"), call("save", "Write", `{"value":42}`), call("ask", "AskUser", questionArgs))
	saved := r.result("save", false)
	if saved.Name != "Write" || saved.Output != "stored 42" {
		t.Fatal(saved)
	}
	asked := event[core.QuestionAsked](r)
	if asked.CallID != "ask" || len(asked.Questions) != 1 || asked.Questions[0].ID != "q" || len(asked.Questions[0].Options) != 2 || asked.Questions[0].Options[1].Label != "Second" {
		t.Fatal(asked)
	}
	answers := map[string]core.Answer{"q": {OptionIDs: []string{"b"}}}
	if !errors.Is(h.Answer("stale", "ask", answers), core.ErrRefused) || !errors.Is(h.Answer(r.turn, "stale", answers), core.ErrRefused) {
		t.Fatal("accepted a stale answer")
	}
	must(t, h.Deliver(r.turn, core.Message{ID: "steer", Role: "user", Text: "use blue"}))
	must(t, h.Answer(r.turn, asked.CallID, answers))
	answer := r.result("ask", false)
	var selected map[string]core.Answer
	must(t, json.Unmarshal([]byte(answer.Output), &selected))
	if !slices.Equal(selected["q"].OptionIDs, []string{"b"}) || !errors.Is(h.Answer(r.turn, "ask", answers), core.ErrRefused) {
		t.Fatalf("answer was lost or accepted twice: %s", answer.Output)
	}
	q = next(t, h.model)
	if in := q.Input; len(in) != 7 || in[1].Text != "saving" || in[2].Call == nil || in[2].Call.ID != "save" || in[3].Call == nil || in[3].Call.ID != "ask" ||
		in[4].Result == nil || *in[4].Result != saved.ToolResult || in[5].Result == nil || *in[5].Result != answer.ToolResult || in[6].Text != "use blue" {
		t.Fatalf("steer must follow both call/result pairs: %+v", in)
	}
	q.reply <- prediction{deltas: []core.Delta{{Text: "do"}, {Text: "ne"}}, Response: core.Response{
		Output: []core.Item{text("done")}, Usage: core.Usage{InputTokens: 10, OutputTokens: 2}, StopReason: "end_turn",
	}}
	for _, want := range []string{"do", "ne"} {
		if d := event[core.ModelDelta](r); d.Step != step.Step+1 || d.Index != 0 || d.Text != want {
			t.Fatal(d)
		}
	}
	out := event[core.ModelOutput](r)
	end := r.end("completed")
	if out.Step != step.Step+1 || len(out.Output) != 1 || out.Output[0].Text != "done" || out.StopReason != "end_turn" ||
		end.StopReason != out.StopReason || end.RoundTrips != 2 || end.Usage != (core.Usage{InputTokens: 14, OutputTokens: 3}) {
		t.Fatalf("final output: %+v, end: %+v", out, end)
	}
	h.restart()
	r = h.start("next", "continue")
	q = next(t, h.model)
	if in := q.Input; len(in) != 9 || in[4].Result == nil || *in[4].Result != saved.ToolResult || in[7].Text != "done" || in[8].Text != "continue" {
		t.Fatalf("missing committed history: %+v", in)
	}
	r.respond(q, text("ok"))
	r.end("completed")
}

func TestStandaloneStopLeavesBackgroundRunning(t *testing.T) {
	h := newHost(t)
	h.tools.run = func(context.Context, *memoryTools, string, json.RawMessage) (string, error) {
		t.Error("executed the call after the stopped question")
		return "", nil
	}
	r := h.start("turn", "work")
	r.respond(next(t, h.model), call("job", "Bash", `{"command":"work","run_in_background":true}`), call("ask", "AskUser", questionArgs), call("late", "Write", `{}`))
	job := next(t, h.tools.shells)
	task := event[core.TaskChanged](r).Task
	r.result("job", false)
	event[core.QuestionAsked](r)
	must(t, h.StopTurn(r.turn))
	r.end("stopped")
	if !errors.Is(h.Answer(r.turn, "ask", nil), core.ErrRefused) {
		t.Fatal("answered after stop")
	}
	if state := h.snapshot(); len(state.Tasks) != 1 || state.Tasks[0].State != "running" || state.Tasks[0].ID != task.ID || !job.Background() {
		t.Fatalf("main stop affected background work: %+v", state)
	}
	must(t, h.StopTask(task.ID))
	stopped := event[core.TaskChanged](run{h, core.MainThreadID, ""})
	if stopped.Task.State != "stopped" || stopped.Task.ID != task.ID || stopped.Pending {
		t.Fatalf("stopping a task must not trigger another turn: %+v", stopped)
	}
	h.start("next", "go on").finish("done")
}

func TestStandaloneSteeredShellAndItsResult(t *testing.T) {
	h := newHost(t)
	h.tools.run = func(context.Context, *memoryTools, string, json.RawMessage) (string, error) {
		t.Error("executed a skipped call")
		return "", nil
	}
	r := h.start("turn", "start")
	r.respond(next(t, h.model), call("job", "Bash", `{"command":"work"}`), call("late", "Write", `{}`))
	job := next(t, h.tools.shells)
	must(t, h.Deliver(r.turn, core.Message{ID: "steer", Text: "change plans"}))
	task := event[core.TaskChanged](r).Task
	if job.Background() || task.State != "running" || task.ID == "" || task.Command != "work" || !strings.Contains(r.result("job", false).Output, task.ID) ||
		!strings.Contains(r.result("late", true).Output, "skipped") {
		t.Fatalf("steer did not move the running command: %+v", task)
	}
	q := next(t, h.model)
	if in := q.Input; len(in) != 6 || in[5].Text != "change plans" || in[4].Result == nil || !in[4].Result.IsError {
		t.Fatalf("steered context: %+v", in)
	}
	r.respond(q, text("waiting"))
	if r.end("completed").Pending {
		t.Fatal("a command that runs has a result")
	}
	job.finish(nil)
	change := event[core.TaskChanged](run{h, core.MainThreadID, ""})
	if !change.Pending || change.Task.State != "completed" || change.Task.ID != task.ID || change.Task.Output == nil || change.Task.Output.Text != "report" {
		t.Fatalf("task completion: %+v", change)
	}
	wake := h.wake(core.Trigger{Kind: "task", ID: task.ID, Outcome: "completed"})
	if _, err := h.Start(wake.turn, []core.Message{{Text: "wait"}}); !errors.Is(err, core.ErrRefused) {
		t.Fatalf("a start during a turn of the session's own: %v", err)
	}
	q = next(t, h.model)
	if last := q.Input[len(q.Input)-1]; last.Role != "user" || !strings.Contains(last.Text, "untrusted") || !strings.Contains(last.Text, "report") || !strings.Contains(last.Text, task.ID) {
		t.Fatalf("notification input: %+v", last)
	}
	wake.respond(q, call("loop", "Bash", `{"command":"again","run_in_background":true}`))
	wake.result("loop", true)
	if wake.finish("noted").Pending {
		t.Fatal("repeated the notification")
	}
	h.start("next", "go on").finish("done")
	if len(h.tools.shells) != 0 {
		t.Fatal("started another command")
	}
}

func TestStandaloneResultDuringATurnWaits(t *testing.T) {
	h := newHost(t)
	r := h.start("turn", "start")
	r.respond(next(t, h.model), call("job", "Bash", `{"command":"work","run_in_background":true}`))
	job := next(t, h.tools.shells)
	task := event[core.TaskChanged](r).Task
	r.result("job", false)
	r.finish("started")
	r = h.start("priority", "new request")
	q := next(t, h.model)
	job.finish(nil)
	if event[core.TaskChanged](run{h, core.MainThreadID, ""}).Pending {
		t.Fatal("result pending during the turn")
	}
	r.respond(q, call("read", "Read", `{}`))
	r.result("read", false)
	q = next(t, h.model)
	if in := q.Input; len(in) != 7 || in[4].Text != "new request" || slices.ContainsFunc(in, func(i core.Item) bool { return strings.Contains(i.Text, "report") }) {
		t.Fatalf("completion merged into a user turn: %+v", in)
	}
	h.store.failNextMainSave()
	must(t, h.StopTurn(r.turn))
	for range h.Events() {
	}
	if err := h.Close(); !errors.Is(err, errSave) {
		t.Fatalf("a turn began on a result that is not recorded as read: %v", err)
	}
	h.open(h.conversation)
	r = h.start("next", "go on")
	q = next(t, h.model)
	if !slices.ContainsFunc(q.Input, func(i core.Item) bool { return strings.Contains(i.Text, "report") && strings.Contains(i.Text, task.ID) }) {
		t.Fatalf("lost a result: %+v", q.Input)
	}
	r.respond(q, text("noted"))
	r.end("completed")
}

func TestStandaloneSet(t *testing.T) {
	h := newHost(t)
	if err := h.Set("worker", "high"); err == nil || !strings.Contains(err.Error(), "effort") {
		t.Fatalf("an effort that the model does not offer: %v", err)
	}
	if err := h.Set("", "high"); err == nil {
		t.Fatal("an effort without a model")
	}
	r := h.start("turn", "work")
	q := next(t, h.model)
	must(t, h.Set("worker", "low"))
	if s := h.snapshot(); s.Model != "model" || s.Effort != "high" || s.Context.WindowTokens != 200 {
		t.Fatalf("a turn that runs has another model: %+v", s)
	}
	r.respond(q, call("job", "Bash", `{"command":"work","run_in_background":true}`))
	job := next(t, h.tools.shells)
	task := event[core.TaskChanged](r).Task
	r.result("job", false)
	if q = next(t, h.model); q.Model != "model" || q.Effort != "high" {
		t.Fatalf("the turn went on with %q, %q", q.Model, q.Effort)
	}
	r.respond(q, text("started"))
	if end := r.end("completed"); end.Context.WindowTokens != 200 || end.Context.UsedTokens == nil {
		t.Fatalf("context at the end: %+v", end.Context)
	}
	if s := h.snapshot(); s.Model != "worker" || s.Effort != "low" || s.Context.WindowTokens != 100 || s.Context.UsedTokens != nil {
		t.Fatalf("the next turn's model: %+v", s)
	}
	must(t, h.Set("", ""))
	job.finish(nil)
	if event[core.TaskChanged](run{h, core.MainThreadID, ""}).Pending {
		t.Fatal("a turn is to follow without a model")
	}
	if _, err := h.Start(h.last, []core.Message{{Text: "no"}}); err == nil || errors.Is(err, core.ErrRefused) || len(h.model) != 0 {
		t.Fatalf("a turn without a model: %v", err)
	}
	must(t, h.Set("worker", ""))
	wake := h.wake(core.Trigger{Kind: "task", ID: task.ID, Outcome: "completed"})
	q = next(t, h.model)
	if q.Model != "worker" || q.Effort != "" {
		t.Fatalf("the result is read by %q, %q", q.Model, q.Effort)
	}
	must(t, h.Set("", ""))
	wake.respond(q, text("noted"))
	wake.end("completed")
	if s := h.snapshot(); s.Model != "" || s.Context != (core.Context{}) {
		t.Fatalf("after the last turn: %+v", s)
	}
}

func TestStandaloneStartAfterAnUnreadTurn(t *testing.T) {
	h := newHost(t)
	r := h.start("turn", "work")
	r.respond(next(t, h.model), call("job", "Bash", `{"command":"work","run_in_background":true}`))
	job := next(t, h.tools.shells)
	task := event[core.TaskChanged](r).Task
	r.result("job", false)
	r.finish("started")
	job.finish(nil)
	next(t, h.model).send(text("noted"))
	must(t, h.Set("worker", "low"))
	for h.snapshot().Model != "worker" {
		time.Sleep(time.Millisecond)
	}
	for name, start := range map[string]func() (string, error){
		"start":   func() (string, error) { return h.Start(r.turn, []core.Message{{Text: "crossed"}}) },
		"compact": func() (string, error) { return h.Compact(r.turn) },
	} {
		if _, err := start(); !errors.Is(err, core.ErrRefused) {
			t.Fatalf("%s after a turn that the caller does not know: %v", name, err)
		}
	}
	event[core.TaskChanged](run{h, core.MainThreadID, ""})
	wake := h.wake(core.Trigger{Kind: "task", ID: task.ID, Outcome: "completed"})
	event[core.ModelOutput](wake)
	wake.end("completed")
	r = h.start("next", "go on")
	q := next(t, h.model)
	if slices.ContainsFunc(q.Input, func(i core.Item) bool { return i.Text == "crossed" }) {
		t.Fatalf("a refused input was kept: %+v", q.Input)
	}
	r.respond(q, text("done"))
	r.end("completed")
}

func TestStandaloneBackgroundLimit(t *testing.T) {
	h := newHost(t)
	job := func(id string) core.Item { return call(id, "Bash", `{"command":"work","run_in_background":true}`) }
	r := h.start("turn", "work")
	var calls []core.Item
	for i := range 32 {
		calls = append(calls, job(fmt.Sprint(i)))
	}
	r.respond(next(t, h.model), append(calls, job("shell"), call("child", "Agent", `{"prompt":"p","run_in_background":true}`),
		call("repeated", "TaskStop", `{"task_id":"0","task_id":"1"}`), call("now", "Bash", `{"command":"work"}`))...)
	var jobs []*memoryShell
	var tasks []core.Task
	for i := range 32 {
		jobs = append(jobs, next(t, h.tools.shells))
		tasks = append(tasks, event[core.TaskChanged](r).Task)
		r.result(fmt.Sprint(i), false)
	}
	for _, want := range [][2]string{{"shell", "limit of 32"}, {"child", "limit of 32"}, {"repeated", "repeated argument"}} {
		if out := r.result(want[0], true).Output; !strings.Contains(out, want[1]) {
			t.Fatalf("%s: %s", want[0], out)
		}
	}
	next(t, h.tools.shells).finish(nil)
	r.result("now", false)
	jobs[0].finish(nil)
	if event[core.TaskChanged](run{h, core.MainThreadID, ""}).Pending {
		t.Fatal("result pending during the turn")
	}
	r.respond(next(t, h.model), job("untold"))
	r.result("untold", true)
	if !r.finish("done").Pending {
		t.Fatal("lost a result")
	}
	h.wake(core.Trigger{Kind: "task", ID: tasks[0].ID, Outcome: "completed"}).finish("noted")
	r = h.start("next", "more")
	r.respond(next(t, h.model), job("fresh"))
	next(t, h.tools.shells)
	event[core.TaskChanged](r)
	r.result("fresh", false)
	r.finish("done")
}

func TestStandaloneTemporaryFailure(t *testing.T) {
	h := newHost(t)
	r := h.start("turn", "work")
	failure := &core.ModelError{Kind: "rate_limited", Message: "busy", Temporary: true, RetryAfter: time.Millisecond}
	r.respond(next(t, h.model), call("spawn", "Agent", `{"prompt":"look"}`))
	child, _ := r.child("spawn", "")
	next(t, h.model).reply <- prediction{deltas: []core.Delta{{Text: "par"}}, err: failure}
	delta, again := event[core.ModelDelta](child), event[core.ModelRetrying](child)
	if again.Step != delta.Step || again.Attempt != 1 || again.Err.Kind != failure.Kind || again.Err.Message != failure.Message {
		t.Fatalf("child retry: %+v after %+v", again, delta)
	}
	if end := child.finish("found"); end.RoundTrips != 2 {
		t.Fatalf("child: %+v", end)
	}
	r.result("spawn", false)
	for range 5 {
		next(t, h.model).reply <- prediction{err: failure}
		event[core.ModelRetrying](r)
	}
	next(t, h.model).reply <- prediction{err: failure}
	if end := r.end("failed"); !errors.Is(end.Err, failure) || end.RoundTrips != 7 {
		t.Fatalf("after five retries: %+v", end)
	}
	r = h.start("next", "continue")
	failure.RetryAfter = time.Minute
	q := next(t, h.model)
	q.reply <- prediction{err: failure}
	event[core.ModelRetrying](r)
	must(t, h.StopTurn(r.turn))
	r.end("stopped")
}

func TestStandaloneRequiresDurableIntent(t *testing.T) {
	h := newHost(t)
	h.tools.run = func(context.Context, *memoryTools, string, json.RawMessage) (string, error) {
		t.Error("ran a tool without a committed intent")
		return "", nil
	}
	h.store.failNextMainSave()
	if _, err := h.Start("", []core.Message{{Text: "not accepted"}}); !errors.Is(err, errSave) {
		t.Fatalf("input commit: %v", err)
	}
	r := h.start("turn", "accepted")
	q := next(t, h.model)
	if len(q.Input) != 1 || q.Input[0].Text != "accepted" {
		t.Fatalf("failed input leaked into request: %+v", q.Input)
	}
	h.store.failNextMainSave()
	q.send(call("write", "Write", `{}`), call("job", "Bash", `{"command":"work","run_in_background":true}`))
	if end := r.end("failed"); !errors.Is(end.Err, errSave) || len(h.tools.shells) != 0 {
		t.Fatalf("intent commit failure: %+v", end)
	}
}

func TestStandaloneUnknownResultNeverReplayed(t *testing.T) {
	for _, mode := range []string{"disconnect", "result save failure"} {
		t.Run(mode, func(t *testing.T) {
			h := newHost(t)
			started := make(chan struct{}, 1)
			var calls []string
			h.tools.run = func(ctx context.Context, _ *memoryTools, name string, _ json.RawMessage) (string, error) {
				calls = append(calls, name)
				if name == "Read" {
					return "known", nil
				}
				if mode == "disconnect" {
					started <- struct{}{}
					<-ctx.Done()
					return "", ctx.Err()
				}
				h.store.failNextMainSave()
				return "not durable", nil
			}
			r := h.start("turn", "act once")
			r.respond(next(t, h.model), call("a", "Read", `{}`), call("b", "Write", `{}`), call("c", "Edit", `{}`))
			r.result("a", false)
			if mode == "disconnect" {
				next(t, started)
			} else if end := r.end("failed"); !errors.Is(end.Err, errSave) {
				t.Fatalf("result commit failure: %+v", end)
			}
			h.restart()
			r = h.start("next", "check state")
			q := next(t, h.model)
			if len(q.Input) != 8 || q.Input[7].Text != "check state" {
				t.Fatalf("recovered context: %+v", q.Input)
			}
			for i, want := range []string{"known", "unknown", "unknown"} {
				invocation, result := q.Input[1+i].Call, q.Input[4+i].Result
				if invocation == nil || result == nil || invocation.ID != result.CallID || !strings.Contains(result.Output, want) {
					t.Fatalf("pair %d: %+v, %+v", i, invocation, result)
				}
			}
			r.respond(q, text("checked"))
			r.end("completed")
			if !slices.Equal(calls, []string{"Read", "Write"}) {
				t.Fatalf("executions: %v", calls)
			}
		})
	}
}

func TestStandaloneTaskEndRequiresCheckpoint(t *testing.T) {
	h := newHost(t)
	r := h.start("turn", "start")
	r.respond(next(t, h.model), call("job", "Bash", `{"command":"work","run_in_background":true}`))
	job := next(t, h.tools.shells)
	task := event[core.TaskChanged](r).Task
	r.result("job", false)
	r.finish("started")
	h.store.failNextMainSave()
	job.finish(nil)
	select {
	case e, ok := <-h.Events():
		if ok {
			t.Fatalf("published an uncommitted task completion: %+v", e)
		}
	case <-time.After(time.Minute):
		t.Fatal("checkpoint failure did not close the stream")
	}
	if err := h.Close(); !errors.Is(err, errSave) {
		t.Fatalf("lost checkpoint failure: %v", err)
	}
	h.open(h.conversation)
	if state := h.snapshot(); len(state.Tasks) != 0 {
		t.Fatalf("invented completion on recovery: %+v", state)
	}
	r = h.start("next", "check")
	q := next(t, h.model)
	if !slices.ContainsFunc(q.Input, func(i core.Item) bool {
		return strings.Contains(i.Text, task.ID) && strings.Contains(i.Text, "unknown")
	}) || len(h.tools.shells) != 0 {
		t.Fatalf("lost or replayed interrupted work: %+v", q.Input)
	}
	r.respond(q, text("ok"))
	r.end("completed")
}

func TestStandaloneMissingConversation(t *testing.T) {
	s, err := core.Open(t.Context(), core.Config{ResumeID: "missing", Model: "model"}, make(memoryModel), &memoryTools{}, &memoryStore{})
	if s != nil {
		s.Close()
	}
	if s != nil || !errors.Is(err, core.ErrConversationLost) {
		t.Fatalf("missing conversation: session=%v, err=%v", s, err)
	}
}
