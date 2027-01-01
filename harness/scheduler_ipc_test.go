// SPDX-License-Identifier: Apache-2.0

package harness_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

func ipcFIFO(t *testing.T, dir, name string) *os.File {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func ipcReady(t *testing.T, f *os.File) {
	t.Helper()
	if err := f.SetReadDeadline(time.Now().Add(ipcTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(f, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

func (p *ipcSession) snapshot() core.Snapshot {
	p.t.Helper()
	s := p.ok(harness.Command{Op: "snapshot"}).Snapshot
	if s == nil || s.ConversationID != p.conversation {
		p.t.Fatalf("unexpected snapshot: %+v", s)
	}
	return *s
}

func ipcHasTask(tasks []core.Task, id, state string) bool {
	return slices.ContainsFunc(tasks, func(task core.Task) bool { return task.ID == id && task.State == state })
}

func (p *ipcSession) taskStart(call string) string {
	p.t.Helper()
	e := ipcMain[core.TaskChanged](p)
	id := e.Task.ID
	if id == "" || e.Task.State != "running" || e.Pending {
		p.t.Fatalf("task start: %+v", e)
	}
	if out := p.result(call, false); !strings.Contains(out, id) {
		p.t.Fatalf("missing task id %s: %s", id, out)
	}
	return id
}

func (p *ipcSession) taskEnd(id, state string, pending bool) core.Task {
	p.t.Helper()
	e := ipcFact[core.TaskChanged](p, core.MainThreadID, "")
	if e.Task.ID != id || e.Task.State != state || e.Pending != pending {
		p.t.Fatalf("task end: %+v", e)
	}
	return e.Task
}

func (p *ipcSession) wake(want ...core.Trigger) {
	p.t.Helper()
	e := p.event()
	s, ok := e.Data.(core.TurnStarted)
	if !ok || e.ThreadID != core.MainThreadID || e.TurnID == "" || e.TurnID == p.turn || s.ConversationID != p.conversation || !slices.Equal(s.Triggers, want) {
		p.t.Fatalf("a turn for background results: %+v, want %+v", e, want)
	}
	p.turn = e.TurnID
}

func TestIPCSteerBeforeShellDoesNotStartIt(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("go")
	c := requests.next(t)
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("wait")})
	p.tools(c, 8, ipcCall{"sh", "Bash", `{"command":"touch unexpected"}`})
	if out := p.result("sh", true); !strings.Contains(out, "skipped") {
		t.Fatal(out)
	}
	c = requests.next(t)
	c.checkInput(t, "go", "Bash", "skipped", "wait")
	p.finish(c, 8, "ok")
	if _, err := os.Stat(filepath.Join(cfg.Dir, "unexpected")); !os.IsNotExist(err) {
		t.Fatalf("started shell after steer: %v", err)
	}
}

func TestIPCSteerMovesShellAndSkipsRemainingCalls(t *testing.T) {
	cfg, requests := ipcModel(t)
	started, release := ipcFIFO(t, cfg.Dir, "started"), ipcFIFO(t, cfg.Dir, "release")
	p := openIPC(t, cfg)
	p.start("first")
	p.tools(requests.next(t), 10,
		ipcCall{"sh", "Bash", `{"command":"echo run >> count; printf partial; printf x > started; read x < release; printf final; exit 7"}`},
		ipcCall{"next", "Write", `{"file_path":"skip","content":"x"}`})
	ipcReady(t, started)
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("steer")})
	id := p.taskStart("sh")
	if out := p.result("next", true); !strings.Contains(out, "skipped") {
		t.Fatal(out)
	}
	c := requests.next(t)
	c.checkInput(t, "first", "Bash", "Write", id, "skipped", "steer")
	if _, err := os.Stat(filepath.Join(cfg.Dir, "skip")); !os.IsNotExist(err) {
		t.Fatalf("unexpected side effect: %v", err)
	}
	p.tools(c, 12, ipcCall{"read", "TaskOutput", fmt.Sprintf(`{"task_id":%q}`, id)})
	if out := p.result("read", false); !strings.Contains(out, "partial") || !strings.Contains(out, "running") {
		t.Fatal(out)
	}
	p.finish(requests.next(t), 9, "done")
	if tasks := p.snapshot().Tasks; len(tasks) != 1 || tasks[0].ID != id || tasks[0].Output == nil || tasks[0].Output.Text != "partial" {
		t.Fatal(tasks)
	}
	fmt.Fprintln(release, "done")
	end := p.taskEnd(id, "failed", true)
	if end.ExitCode == nil || *end.ExitCode != 7 || end.Output == nil || end.Output.Text != "partialfinal" {
		t.Fatal(end)
	}
	if b, err := os.ReadFile(filepath.Join(cfg.Dir, "count")); err != nil || string(b) != "run\n" {
		t.Fatalf("command executions: %q, %v", b, err)
	}
	known := p.turn
	p.wake(core.Trigger{Kind: "task", ID: id, Outcome: "failed"})
	p.refused(harness.Command{Op: "start", TurnID: known, Messages: ipcInput("crossed")})
	p.refused(harness.Command{Op: "start", TurnID: p.turn, Messages: ipcInput("busy")})
	c = requests.next(t)
	last := string(c.Input[len(c.Input)-1])
	if !strings.Contains(last, "partialfinal") || strings.Contains(last, `"role":"developer"`) || !strings.Contains(last, "untrusted") {
		t.Fatal(last)
	}
	p.tools(c, 9, ipcCall{"loop", "Bash", `{"command":"touch loop","run_in_background":true}`})
	p.result("loop", true)
	p.finish(requests.next(t), 10, "done")
	p.refused(harness.Command{Op: "start", TurnID: known, Messages: ipcInput("late")})
	p.start("priority")
	c = requests.next(t)
	if last := string(c.Input[len(c.Input)-1]); !strings.Contains(last, "priority") || strings.Contains(fmt.Sprintf("%s", c.Input), "crossed") {
		t.Fatalf("a refused input was kept: %s", c.Input)
	}
	p.finish(c, 12, "answer")
	if _, err := os.Stat(filepath.Join(cfg.Dir, "loop")); !os.IsNotExist(err) {
		t.Fatalf("notification spawned a task: %v", err)
	}
}

func TestIPCShellStopsAndCompletionDuringQuestion(t *testing.T) {
	cfg, requests := ipcModel(t)
	release := ipcFIFO(t, cfg.Dir, "release")
	p := openIPC(t, cfg)
	p.start("first")
	p.tools(requests.next(t), 8,
		ipcCall{"one", "Bash", `{"command":"read x < release; printf finished","run_in_background":true}`},
		ipcCall{"two", "Bash", `{"command":"sleep 60","run_in_background":true}`},
		ipcCall{"ask", "AskUser", ipcQuestion})
	one, two := p.taskStart("one"), p.taskStart("two")
	q := ipcMain[core.QuestionAsked](p)
	fmt.Fprintln(release, "done")
	p.taskEnd(one, "completed", false)
	p.ok(harness.Command{Op: "answer", TurnID: p.turn, RequestID: q.CallID})
	p.result("ask", false)
	if c := requests.next(t); strings.Contains(fmt.Sprintf("%s", c.Input), "untrusted") {
		t.Fatalf("unexpected notification in running turn: %s", c.Input)
	}
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	if !p.end("stopped").Pending {
		t.Fatal("stop lost pending completion")
	}
	p.wake(core.Trigger{Kind: "task", ID: one, Outcome: "completed"})
	if tasks := p.snapshot().Tasks; len(tasks) != 2 || !ipcHasTask(tasks, two, "running") {
		t.Fatalf("main stop affected background: %+v", tasks)
	}
	stop := harness.Command{Op: "stop_task", TaskID: two}
	p.ok(stop)
	if task := p.taskEnd(two, "stopped", false); task.ExitCode != nil {
		t.Fatal(task)
	}
	p.ok(stop)
	p.finish(requests.next(t), 10, "ack")
	p.close()
	cfg.ResumeID = p.conversation
	p = openIPC(t, cfg)
	if s := p.opened.Snapshot; !ipcHasTask(s.Tasks, one, "completed") || !ipcHasTask(s.Tasks, two, "stopped") {
		t.Fatalf("resumed tasks: %+v", s)
	}
	p.start("read")
	p.tools(requests.next(t), 8, ipcCall{"out", "TaskOutput", fmt.Sprintf(`{"task_id":%q}`, one)})
	if out := p.result("out", false); !strings.Contains(out, "finished") {
		t.Fatal(out)
	}
	p.finish(requests.next(t), 9, "done")
}

func TestIPCTaskStopAndForegroundStop(t *testing.T) {
	cfg, requests := ipcModel(t)
	started := ipcFIFO(t, cfg.Dir, "started")
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 9, ipcCall{"sh", "Bash", `{"command":"sleep 60","run_in_background":true}`})
	id := p.taskStart("sh")
	p.tools(requests.next(t), 9, ipcCall{"stop", "TaskStop", fmt.Sprintf(`{"task_id":%q}`, id)})
	p.taskEnd(id, "stopped", false)
	if out := p.result("stop", false); !strings.Contains(out, "stopped") {
		t.Fatal(out)
	}
	p.tools(requests.next(t), 9, ipcCall{"fg", "Bash", `{"command":"printf x > started; sleep 60"}`})
	ipcReady(t, started)
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	if p.end("stopped").Pending {
		t.Fatal("canceled work triggered a notification")
	}
	if tasks := p.snapshot().Tasks; len(tasks) != 1 || !ipcHasTask(tasks, id, "stopped") {
		t.Fatal(tasks)
	}
}

func (p *ipcSession) childStart(spawn, via string, background bool) core.Thread {
	p.t.Helper()
	e := p.event()
	start, ok := e.Data.(core.TurnStarted)
	if !ok || start.Child == nil || start.Via != via || e.ThreadID == "" || e.ThreadID == core.MainThreadID || e.TurnID == "" {
		p.t.Fatalf("unexpected child start: %+v", e)
	}
	child := *start.Child
	if child.ID != e.ThreadID || child.TurnID != e.TurnID || child.State != "running" || child.SpawnedBy != spawn || child.Background != background {
		p.t.Fatalf("unexpected child: %+v", child)
	}
	if background {
		if out := p.result(spawn, false); !strings.Contains(out, child.ID) {
			p.t.Fatalf("missing thread id: %s", out)
		}
	}
	return child
}

func (p *ipcSession) childEnd(child core.Thread, outcome string, pending bool) core.TurnEnded {
	p.t.Helper()
	end := ipcFact[core.TurnEnded](p, child.ID, child.TurnID)
	state := outcome
	if state == "completed" {
		state = "idle"
	}
	if end.Outcome != outcome || end.Pending != pending || (end.Err != nil) != (outcome == "failed") || end.Child == nil || end.Child.ID != child.ID || end.Child.State != state || end.Child.TurnID != "" {
		p.t.Fatalf("expected child %s to be %s, got %+v", child.ID, state, end)
	}
	return end
}

func (requests ipcRequests) concurrent(t *testing.T, children ...core.Thread) (ipcRequest, map[string]ipcRequest) {
	t.Helper()
	var main ipcRequest
	byID := make(map[string]ipcRequest)
	for range len(children) + 1 {
		c := requests.next(t)
		if len(c.Input) > 1 {
			main = c
			continue
		}
		for _, child := range children {
			if len(c.Input) == 1 && strings.Contains(string(c.Input[0]), child.Prompt) {
				byID[child.ID] = c
			}
		}
	}
	if main.reply == nil || len(byID) != len(children) {
		t.Fatalf("expected main and %d concurrent children, got %d child requests", len(children), len(byID))
	}
	return main, byID
}

func TestIPCChildRunResumeAndStop(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Models["model"] = core.ModelInfo{ContextWindow: 8192, Efforts: []string{"high"}}
	cfg.Models["new"] = core.ModelInfo{ContextWindow: 4096, Efforts: []string{"low"}}
	cfg.Effort = "high"
	cfg.Skills = []core.Skill{{Name: "check", Files: map[string][]byte{"SKILL.md": []byte("Look closely")}}}
	checkChild := func(c ipcRequest) {
		t.Helper()
		var names []string
		for _, raw := range c.Tools {
			var tool struct{ Name string }
			if err := json.Unmarshal(raw, &tool); err != nil {
				t.Fatal(err)
			}
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		if c.Model != "model" || c.Reasoning.Effort != "high" || !slices.Equal(names, []string{"Glob", "Grep", "Read", "Skill"}) {
			t.Fatalf("wrong child settings: %q, %q, %v", c.Model, c.Reasoning.Effort, names)
		}
	}
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 7, ipcCall{"spawn", "Agent", `{"prompt":"check","read_only":true}`})
	child := p.childStart("spawn", "", false)
	if !child.ReadOnly {
		t.Fatal(child)
	}
	initial := requests.next(t)
	checkChild(initial)
	initial.send(9, ipcText("child answer"))
	ipcFact[core.ModelOutput](p, child.ID, child.TurnID)
	p.childEnd(child, "completed", false)
	if out := p.result("spawn", false); !strings.Contains(out, child.ID) || !strings.Contains(out, "child answer") {
		t.Fatal(out)
	}
	p.finish(requests.next(t), 7, "ok")
	p.close()
	cfg.ResumeID, cfg.Model, cfg.Effort = p.conversation, "new", "low"
	p = openIPC(t, cfg)
	if s := p.opened.Snapshot; len(s.Threads) != 1 || s.Threads[0].State != "idle" || s.Threads[0].ID != child.ID {
		t.Fatal(s)
	}
	p.start("continue")
	parent := requests.next(t)
	if parent.Model != "new" || parent.Reasoning.Effort != "low" {
		t.Fatalf("main model after restart: %q, %q", parent.Model, parent.Reasoning.Effort)
	}
	p.tools(parent, 11, ipcCall{"resume", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":"followup"}`, child.ID)})
	second := p.childStart("spawn", "resume", false)
	if second.ID != child.ID || second.TurnID == child.TurnID || !second.ReadOnly {
		t.Fatal(second)
	}
	c := requests.next(t)
	checkChild(c)
	c.checkInput(t, "check", "child answer", "followup")
	write := ipcCall{"write", "Write", `{"file_path":"forbidden","content":"side effect"}`}
	c.send(8, write.item())
	attempt := ipcFact[core.ModelOutput](p, second.ID, second.TurnID)
	if len(attempt.Output) != 1 || attempt.Output[0].Call == nil || attempt.Output[0].Call.ID != write.id {
		t.Fatalf("unexpected child call: %+v", attempt)
	}
	if r := ipcFact[core.ToolFinished](p, second.ID, second.TurnID); r.CallID != write.id || !r.IsError || r.Name != write.name {
		t.Fatal(r)
	}
	requests.next(t)
	if _, err := os.Stat(filepath.Join(cfg.Dir, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("resumed read-only child wrote a file")
	}
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	p.childEnd(second, "stopped", false)
	p.end("stopped")
}

func TestIPCStopForegroundChildDuringShell(t *testing.T) {
	cfg, requests := ipcModel(t)
	started := ipcFIFO(t, cfg.Dir, "started")
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 6, ipcCall{"spawn", "Agent", `{"prompt":"run the check"}`})
	child := p.childStart("spawn", "", false)
	sh := ipcCall{"sh", "Bash", `{"command":"printf x > started; sleep 60"}`}
	requests.next(t).send(8, sh.item())
	ipcFact[core.ModelOutput](p, child.ID, child.TurnID)
	ipcReady(t, started)
	p.ok(harness.Command{Op: "stop_thread", ThreadID: child.ID})
	p.childEnd(child, "stopped", false)
	if out := p.result("spawn", true); !strings.Contains(out, "stopped") {
		t.Fatal(out)
	}
	p.tools(requests.next(t), 8, ipcCall{"resume", "SendMessage", fmt.Sprintf(`{"thread_id":%q,"message":"followup"}`, child.ID)})
	p.result("resume", true)
	p.finish(requests.next(t), 8, "ack")
}

func TestIPCBackgroundChildrenTargetAndWake(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 10,
		ipcCall{"one", "Agent", `{"prompt":"first child","run_in_background":true}`},
		ipcCall{"two", "Agent", `{"prompt":"second child","run_in_background":true}`})
	first, second := p.childStart("one", "", true), p.childStart("two", "", true)
	main, children := requests.concurrent(t, first, second)
	p.finish(main, 8, "working")
	p.ok(harness.Command{Op: "stop_thread", ThreadID: first.ID})
	end := p.childEnd(first, "stopped", false)
	if got := p.snapshot().Threads; !reflect.DeepEqual(got, []core.Thread{*end.Child, second}) {
		t.Fatalf("stopped wrong thread: %+v", got)
	}
	children[second.ID].send(12, ipcText("report"))
	ipcFact[core.ModelOutput](p, second.ID, second.TurnID)
	p.childEnd(second, "completed", true)
	p.wake(core.Trigger{Kind: "thread", ID: second.ID, Outcome: "completed"})
	c := requests.next(t)
	if !strings.Contains(string(c.Input[len(c.Input)-1]), "report") {
		t.Fatalf("missing report: %s", c.Input)
	}
	p.finish(c, 6, "ok")
}

func TestIPCBackgroundBatchAcrossModelChange(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Models["new"] = core.ModelInfo{ContextWindow: 8192}
	release := ipcFIFO(t, cfg.Dir, "release")
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 8,
		ipcCall{"sh", "Bash", `{"command":"read x < release; printf report","run_in_background":true}`},
		ipcCall{"spawn", "Agent", `{"prompt":"child","run_in_background":true}`})
	task := p.taskStart("sh")
	child := p.childStart("spawn", "", true)
	parent, children := requests.concurrent(t, child)
	parent.send(10, `{"type":"reasoning","encrypted_content":"private"}`, ipcText("working"))
	ipcMain[core.ModelOutput](p)
	p.end("completed")
	p.ok(harness.Command{Op: "set", Model: "new"})
	start := p.begin(harness.Command{Op: "start", Messages: ipcInput("go again")})
	if start.Context.WindowTokens != 8192 || start.Context.UsedTokens != nil {
		t.Fatal(start.Context)
	}
	parent = requests.next(t)
	data := fmt.Sprintf("%s", parent.Input)
	if strings.Contains(data, "private") || strings.Contains(data, "msg_a") || !strings.Contains(data, "working") || strings.Count(data, `"call_id":"sh"`) != 2 || strings.Count(data, `"call_id":"spawn"`) != 2 {
		t.Fatalf("wrong context after model switch: %s", data)
	}
	read := ipcCall{"child-read", "Read", `{"file_path":"missing"}`}
	children[child.ID].send(8, read.item())
	ipcFact[core.ModelOutput](p, child.ID, child.TurnID)
	if r := ipcFact[core.ToolFinished](p, child.ID, child.TurnID); r.CallID != read.id || !r.IsError {
		t.Fatal(r)
	}
	c := requests.next(t)
	if parent.Model != "new" || c.Model != "model" {
		t.Fatalf("wrong models: parent %q, child %q", parent.Model, c.Model)
	}
	c.reply <- `data: {"type":"error","code":"model_not_found","message":"not available"}` + "\n\n"
	end := p.childEnd(child, "failed", false)
	var failure *core.ModelError
	if !errors.As(end.Err, &failure) || failure.Kind != "model_unavailable" || failure.Message != "not available" {
		t.Fatal(end)
	}
	fmt.Fprintln(release, "ok")
	p.taskEnd(task, "completed", false)
	if !p.finish(parent, 7, "done").Pending {
		t.Fatal("background completions not pending")
	}
	p.wake(core.Trigger{Kind: "thread", ID: child.ID, Outcome: "failed"}, core.Trigger{Kind: "task", ID: task, Outcome: "completed"})
	c = requests.next(t)
	last := string(c.Input[len(c.Input)-1])
	if c.Model != "new" || !strings.Contains(last, "not available") || !strings.Contains(last, "report") {
		t.Fatal(c.Model, last)
	}
	p.finish(c, 8, "done")
}

func TestIPCResumeWorkDefersUnconsumedResultsWithoutReplay(t *testing.T) {
	cfg, requests := ipcModel(t)
	started := ipcFIFO(t, cfg.Dir, "started")
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 8,
		ipcCall{"shell", "Bash", `{"command":"echo run >> count; printf x > started; sleep 60","run_in_background":true}`},
		ipcCall{"a", "Agent", `{"prompt":"interrupted child","run_in_background":true}`},
		ipcCall{"b", "Agent", `{"prompt":"finishing child","run_in_background":true}`})
	task := p.taskStart("shell")
	interrupted, finished := p.childStart("a", "", true), p.childStart("b", "", true)
	ipcReady(t, started)
	main, children := requests.concurrent(t, interrupted, finished)
	prior := len(main.Input)
	children[finished.ID].send(8, ipcText("report ready"))
	ipcFact[core.ModelOutput](p, finished.ID, finished.TurnID)
	p.childEnd(finished, "completed", false)
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("unprocessed")})
	cfg.Home, cfg.ResumeID = ipcCheckpoint(t, cfg.Home), p.conversation
	p.close()

	p = openIPC(t, cfg)
	if s := p.opened.Snapshot; len(s.Tasks) != 0 || len(s.Threads) != 1 || s.Threads[0].ID != finished.ID || s.Threads[0].State != "idle" {
		t.Fatalf("resume: %+v", s)
	}
	p.start("check")
	c := requests.next(t)
	if len(c.Input) <= prior {
		t.Fatalf("missing recovered context: %s", c.Input)
	}
	data := fmt.Sprintf("%s", c.Input[prior:])
	for _, want := range []string{task, interrupted.ID, "unknown", finished.ID, "report ready", "unprocessed", "check"} {
		if strings.Count(data, want) != 1 {
			t.Fatalf("expected one %q in %s", want, data)
		}
	}
	p.finish(c, 8, "noted")
	p.close()
	p = openIPC(t, cfg)
	if s := p.opened.Snapshot; len(s.Tasks) != 0 || len(s.Threads) != 1 {
		t.Fatalf("recovered work reappeared: %+v", s)
	}
	p.start("again")
	again := requests.next(t)
	if len(again.Input) != len(c.Input)+2 || !strings.Contains(string(again.Input[len(c.Input)]), "noted") {
		t.Fatalf("replayed a recovery notification: %s", again.Input)
	}
	p.finish(again, 8, "ok")
	if b, err := os.ReadFile(filepath.Join(cfg.Dir, "count")); err != nil || string(b) != "run\n" {
		t.Fatalf("replayed shell command: %q, %v", b, err)
	}
}
