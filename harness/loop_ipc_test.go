// SPDX-License-Identifier: Apache-2.0

package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

const ipcQuestion = `{"questions":[{"id":"q","prompt":"Choose","options":[{"id":"a","label":"First"},{"id":"b","label":"Second"}]}]}`

func TestIPCToolBatchAndQuestion(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Skills = []core.Skill{{Name: "check", Description: "Check the changes", Files: map[string][]byte{
		"SKILL.md": []byte("Use the checklist"), "extra.txt": []byte("additional detail"),
	}}}
	p := openIPC(t, cfg)
	p.start("go")
	first := requests.next(t)
	if !strings.Contains(first.Instructions, cfg.Skills[0].Description) || strings.Contains(first.Instructions, "- off") || strings.Contains(first.Instructions, "checklist") {
		t.Fatal(first.Instructions)
	}
	calls := []ipcCall{
		{"one", "Skill", `{"name":"check"}`},
		{"two", "Skill", `{"name":"check","path":"extra.txt"}`},
		{"three", "Skill", `{"name":"off"}`},
		{"four", "Write", `{"file_path":"a","content":"contents"}`},
		{"five", "Bash", `{"command":"printf debug; exit 3"}`},
		{"six", "AskUser", ipcQuestion},
	}
	p.tools(first, 10, calls...)
	for i, want := range []string{"checklist", "additional detail", "no enabled skill", "Wrote 8 bytes", "debug"} {
		r := ipcMain[core.ToolFinished](p)
		if r.CallID != calls[i].id || r.Name != calls[i].name || r.IsError != (i == 2 || i == 4) || !strings.Contains(r.Output, want) {
			t.Fatalf("result for %s: %+v", calls[i].id, r)
		}
	}
	q := ipcMain[core.QuestionAsked](p)
	if q.CallID != "six" || len(q.Questions) != 1 || len(q.Questions[0].Options) != 2 || q.Questions[0].Options[1].Label != "Second" {
		t.Fatal(q)
	}
	checkpoint := ipcCheckpoint(t, cfg.Home)
	answer := harness.Command{TurnID: "old", Op: "answer", RequestID: q.CallID, Answers: map[string]core.Answer{"q": {OptionIDs: []string{"b"}}}}
	p.refused(answer)
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("steer")})
	answer.TurnID = p.turn
	p.ok(answer)
	if out := p.result(q.CallID, false); !strings.Contains(out, `"optionIds":["b"]`) {
		t.Fatalf("wrong answer: %s", out)
	}
	second := requests.next(t)
	if len(second.Input) != 14 || !strings.Contains(string(second.Input[12]), "optionIds") || !strings.Contains(string(second.Input[13]), "steer") {
		t.Fatalf("ordered results: %s", second.Input)
	}
	p.finish(second, 20, "done")
	p.close()

	cfg.Home, cfg.ResumeID = checkpoint, p.conversation
	p = openIPC(t, cfg)
	p.start("recover")
	c := requests.next(t)
	if len(c.Input) != 14 || !strings.Contains(string(c.Input[11]), "debug") || !strings.Contains(string(c.Input[12]), "unknown") {
		t.Fatalf("batch not checkpointed: %s", c.Input)
	}
	for i, call := range calls {
		for j, kind := range []string{"function_call", "function_call_output"} {
			item := c.Input[1+i+j*len(calls)]
			var pair struct {
				Type   string
				CallID string `json:"call_id"`
			}
			if json.Unmarshal(item, &pair) != nil || pair.CallID != call.id || pair.Type != kind {
				t.Fatalf("unpaired call %q: %s", call.id, item)
			}
		}
	}
	p.finish(c, 10, "ok")
}

func TestIPCStopQuestionAndResume(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("go")
	p.tools(requests.next(t), 12, ipcCall{"ask", "AskUser", ipcQuestion}, ipcCall{"write", "Write", `{"file_path":"never","content":"side effect"}`})
	q := ipcMain[core.QuestionAsked](p)
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	p.end("stopped")
	p.refused(harness.Command{Op: "answer", TurnID: p.turn, RequestID: q.CallID})
	p.close()
	cfg.ResumeID = p.conversation
	p = openIPC(t, cfg)
	p.start("continue")
	c := requests.next(t)
	c.checkInput(t, "go", "AskUser", "Write", "unknown", "unknown", "continue")
	p.finish(c, 10, "done")
	if _, err := os.Stat(filepath.Join(cfg.Dir, "never")); !os.IsNotExist(err) {
		t.Fatal("replayed a tool")
	}
}

func TestIPCLiveResponses(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("question")
	c := requests.next(t)
	c.partial <- `data: {"type":"response.created","response":{"id":"resp_shared"}}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"checking"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"part"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":1,"delta":" two"}

`
	for _, want := range []core.Delta{{Index: 0, Reasoning: true, Text: "checking"}, {Index: 1, Text: "part"}, {Index: 1, Text: " two"}} {
		if d := ipcMain[core.ModelDelta](p); d.Step != 1 || d.Delta != want {
			t.Fatalf("live delta: %+v, want %+v", d, want)
		}
	}
	c.send(9,
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"checking"}],"encrypted_content":"hidden"}`,
		`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"part"},{"type":"output_text","text":" two"}]}`)
	m := ipcMain[core.ModelOutput](p)
	if m.Step != 1 || len(m.Output) != 2 || m.StopReason != "" {
		t.Fatal(m)
	}
	reason, text := m.Output[0], m.Output[1]
	if reason.Index != 0 || !reason.Reasoning || reason.Text != "checking" || reason.Raw != nil || text.Index != 1 || text.Reasoning || text.Text != "part two" || text.Phase == nil || *text.Phase != "final_answer" || text.Raw != nil {
		t.Fatalf("wrong blocks: %+v", m.Output)
	}
	if end := p.end("completed"); end.StopReason != "" {
		t.Fatalf("completion status used as a stop reason: %q", end.StopReason)
	}
}

func TestIPCIncompleteResponseDoesNotExecuteTools(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("inspect")
	c := requests.next(t)
	c.partial <- `data: {"type":"response.output_text.delta","output_index":3,"delta":"cut"}` + "\n\n"
	delta := ipcMain[core.ModelDelta](p)
	write := ipcCall{"write", "Write", `{"file_path":"never","content":"bad"}`}
	c.reply <- `data: {"type":"response.output_item.done","output_index":4,"item":` + write.item() + `}

data: {"type":"response.incomplete","response":{"stop_reason":"max_tokens","incomplete_details":{"reason":"max_output_tokens"},"usage":{"output_tokens":3}}}

`
	m := ipcMain[core.ModelOutput](p)
	if delta.Text != "cut" || delta.Index != 3 || m.Step != delta.Step || m.StopReason != "max_tokens" || len(m.Output) != 0 {
		t.Fatalf("incomplete stream: %+v, %+v", delta, m)
	}
	if e := p.end("failed"); e.Usage.OutputTokens != 3 || e.RoundTrips != 1 || e.StopReason != m.StopReason || !strings.Contains(e.Err.Error(), "incomplete") {
		t.Fatalf("incomplete turn: %+v", e)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, "never")); !os.IsNotExist(err) {
		t.Fatal("executed a tool from an incomplete response")
	}
	p.start("retry")
	c = requests.next(t)
	c.checkInput(t, "inspect", "retry")
	p.finish(c, 9, "ok")
}

func TestIPCInvalidAnswerDoesNotExecuteTools(t *testing.T) {
	write := ipcCall{"write", "Write", `{"file_path":"never","content":"bad"}`}
	for name, items := range map[string][]string{
		"refusal":   {`{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"No"}]}`, write.item()},
		"same id":   {write.item(), write.item()},
		"arguments": {write.item(), ipcCall{"read", "Read", `{`}.item()},
		"no name":   {write.item(), ipcCall{"read", "", `{}`}.item()},
		"nothing":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, requests := ipcModel(t)
			p := openIPC(t, cfg)
			p.start("inspect")
			requests.next(t).send(9, items...)
			if e := p.end("failed"); e.Err == nil || e.Usage.OutputTokens != 4 || e.RoundTrips != 1 {
				t.Fatalf("turn: %+v", e)
			}
			if _, err := os.Stat(filepath.Join(cfg.Dir, "never")); !os.IsNotExist(err) {
				t.Fatal("executed a tool of an invalid answer")
			}
		})
	}
}

func TestIPCCutAnswerIsAskedAgain(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("question")
	requests.next(t).reply <- `data: {"type":"response.output_text.delta","output_index":0,"delta":"half an"}` + "\n\n"
	if d := ipcMain[core.ModelDelta](p); d.Step != 1 || d.Text != "half an" {
		t.Fatal(d)
	}
	if e := ipcMain[core.ModelRetrying](p); e.Step != 1 || e.Attempt != 1 || e.Err.Message == "" {
		t.Fatal(e)
	}
	c := requests.next(t)
	c.checkInput(t, "question")
	if end := p.finish(c, 10, "whole answer"); end.RoundTrips != 2 {
		t.Fatal(end)
	}
}

func TestIPCLastModelStop(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("hi")
	requests.next(t).reply <- `data: {"type":"response.completed","response":{"status":"completed","stop_reason":"end_turn","output":[` + ipcText("ok") + `]}}` + "\n\n"
	m := ipcMain[core.ModelOutput](p)
	if end := p.end("completed"); m.StopReason != "end_turn" || end.StopReason != m.StopReason || len(m.Output) != 1 || m.Output[0].Text != "ok" {
		t.Fatalf("model stop reason: %+v, %+v", m, end)
	}
}

func TestIPCStopModelAndDeduplicatePending(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("first")
	requests.next(t)
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("second")})
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	p.end("stopped")
	p.close()
	cfg.ResumeID = p.conversation
	p = openIPC(t, cfg)
	p.start("second")
	c := requests.next(t)
	c.checkInput(t, "first", "second")
	p.finish(c, 10, "done")
}

func (p *ipcSession) compacting() {
	p.t.Helper()
	if e := ipcMain[core.CompactionStarted](p); !e.Context.Compacting {
		p.t.Fatalf("expected compacting context, got %+v", e)
	}
}

func TestIPCCompact(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.begin(harness.Command{Op: "compact"})
	if e := p.end("failed"); e.RoundTrips != 0 || !strings.Contains(e.Err.Error(), "nothing to compact") {
		t.Fatal(e)
	}
	p.start("user goal")
	p.finish(requests.next(t), 17, "old reply")
	p.begin(harness.Command{Op: "compact"})
	p.compacting()
	c := requests.next(t)
	p.refused(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("late")})
	if len(c.Tools) != 0 || len(c.Input) != 3 || !strings.Contains(string(c.Input[1]), "old reply") {
		t.Fatalf("summary request: %s", c.Input)
	}
	c.send(15, ipcText("hidden summary"))
	e := ipcMain[core.Compacted](p)
	if !e.Manual || e.TokensBefore == nil || *e.TokensBefore != 21 || e.Context.UsedTokens != nil || e.Context.Compacting {
		t.Fatal(e)
	}
	if end := p.end("completed"); end.Context.UsedTokens != nil || end.Usage.InputTokens != 13 || end.RoundTrips != 1 {
		t.Fatal(end)
	}
	p.start("follow up")
	c = requests.next(t)
	c.checkInput(t, "user goal", "hidden summary", "follow up")
	p.finish(c, 12, "done")
}

func TestIPCCompactFailureAndStopKeepHistory(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	p.start("keep")
	p.finish(requests.next(t), 14, "important")
	p.begin(harness.Command{Op: "compact"})
	p.compacting()
	requests.next(t).send(15, `{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"cannot summarize"}]}`)
	if end := p.end("failed"); end.Context.UsedTokens == nil || *end.Context.UsedTokens != 18 || end.Context.Compacting {
		t.Fatal(end)
	}
	p.begin(harness.Command{Op: "compact"})
	p.compacting()
	requests.next(t)
	p.ok(harness.Command{Op: "stop", TurnID: p.turn})
	p.end("stopped")
	p.start("next")
	c := requests.next(t)
	c.checkInput(t, "keep", "important", "next")
	p.finish(c, 20, "done")
}

func TestIPCAutomaticCompact(t *testing.T) {
	cfg, requests := ipcModel(t)
	p := openIPC(t, cfg)
	if ctx := p.opened.Snapshot.Context; ctx.ThresholdTokens == nil || *ctx.ThresholdTokens != 80 {
		t.Fatal(ctx)
	}
	p.start("prior")
	p.finish(requests.next(t), 10, "reply")
	p.start("goal")
	p.tools(requests.next(t), 76, ipcCall{"read", "Read", `{"file_path":"missing"}`})
	p.result("read", true)
	p.compacting()
	c := requests.next(t)
	if len(c.Tools) != 0 || len(c.Input) != 3 || !strings.Contains(string(c.Input[0]), "prior") {
		t.Fatalf("summary split a tool batch: %s", c.Input)
	}
	p.ok(harness.Command{Op: "deliver", TurnID: p.turn, Messages: ipcInput("during")})
	c.send(10, ipcText("summary"))
	if e := ipcMain[core.Compacted](p); e.Manual || e.TokensBefore == nil || *e.TokensBefore != 80 || e.Context.UsedTokens != nil {
		t.Fatal(e)
	}
	c = requests.next(t)
	c.checkInput(t, "summary", "goal", "function_call", "function_call_output", "during")
	if end := p.finish(c, 22, "done"); end.RoundTrips != 3 || end.Usage.CacheReadTokens != 6 || end.Context.UsedTokens == nil || *end.Context.UsedTokens != 26 {
		t.Fatal(end)
	}
}
