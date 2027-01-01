// SPDX-License-Identifier: Apache-2.0

package harness_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

const ipcTooLong = `data: {"type":"error","code":"context_length_exceeded","message":"too large"}` + "\n\n"

func TestIPCSummarizeSmallerWindow(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Models["old"] = core.ModelInfo{ContextWindow: 8192}
	cfg.Model = "old"
	const evidence = "file evidence"
	if err := os.WriteFile(filepath.Join(cfg.Dir, "report"), []byte(evidence), 0600); err != nil {
		t.Fatal(err)
	}
	p := openIPC(t, cfg)
	p.start("keep constraint")
	requests.next(t).send(10, `{"type":"reasoning","encrypted_content":"private"}`, ipcText("first reply"))
	ipcMain[core.ModelOutput](p)
	p.end("completed")
	p.start("investigate")
	c := requests.next(t)
	c.checkInput(t, "keep constraint", "private", "first reply", "investigate")
	p.tools(c, 10, ipcCall{"one", "Read", `{"file_path":"report"}`})
	p.result("one", false)
	p.finish(requests.next(t), 10, "third reply")
	p.start("finish")
	p.finish(requests.next(t), 996, "fourth reply")
	p.close()

	cfg.ResumeID, cfg.Model = p.conversation, "model"
	p = openIPC(t, cfg)
	if ctx := p.opened.Snapshot.Context; ctx.UsedTokens != nil || ctx.WindowTokens != 100 {
		t.Fatalf("switched model: %+v", ctx)
	}
	p.start("pending")
	p.compacting()
	for i, want := range []int{9, 6, 3, 4, 4} {
		c := requests.next(t)
		data := fmt.Sprintf("%s", c.Input)
		if c.Model != "model" || len(c.Tools) != 0 || len(c.Input) != want || strings.Contains(data, "pending") || strings.Contains(data, "private") || strings.Contains(data, "msg_a") || strings.Contains(data, "fc_one") {
			t.Fatalf("summary request %d (%s) = %s", i, c.Model, data)
		}
		switch i {
		case 0, 1:
			c.reply <- ipcTooLong
		case 2:
			c.checkInput(t, "keep constraint", "first reply", "Summarize")
			c.send(10, ipcText("part A"))
		case 3:
			c.checkInput(t, "investigate", "function_call", evidence, "Summarize")
			if strings.Count(data, `"call_id":"one"`) != 2 {
				t.Fatalf("split a tool group: %s", data)
			}
			c.send(10, ipcText("part B"))
		case 4:
			c.checkInput(t, "third reply", "finish", "fourth reply", "Summarize")
			c.send(10, ipcText("part C"))
		}
	}
	if e := ipcMain[core.Compacted](p); e.Manual || e.TokensBefore != nil || e.Context.UsedTokens != nil || e.Context.Compacting {
		t.Fatalf("compaction event: %+v", e)
	}
	c = requests.next(t)
	c.checkInput(t, `part A\n\npart B\n\npart C`, "pending")
	if end := p.finish(c, 12, "done"); end.RoundTrips != 6 || end.Context.UsedTokens == nil || *end.Context.UsedTokens != 16 || end.Usage.CacheReadTokens != 8 {
		t.Fatalf("turn accounting: %+v", end)
	}
	p.close()

	p = openIPC(t, cfg)
	p.start("search")
	c = requests.next(t)
	c.checkInput(t, "part C", "pending", "done", "search")
	if strings.Contains(fmt.Sprintf("%s", c.Input), evidence) {
		t.Fatalf("compacted context not durable: %s", c.Input)
	}
	p.tools(c, 10, ipcCall{"history", "History", `{"query":"file evidence"}`})
	if got := p.result("history", false); strings.Count(got, evidence) != 1 {
		t.Fatalf("archive publication: %s", got)
	}
	p.finish(requests.next(t), 10, "ok")
}

func TestIPCSummarizeSplitFailureKeepsOriginal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		steps, calls int
		outcome      string
	}{
		{"single", 1, 1, "failed"},
		{"depth", 32, 4, "failed"},
		{"untyped", 4, 1, "failed"},
		{"refusal", 2, 3, "failed"},
		{"stop", 2, 3, "stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, requests := ipcModel(t)
			p := openIPC(t, cfg)
			var original []string
			for i := range tc.steps {
				goal, reply := fmt.Sprintf("goal-%d", i), fmt.Sprintf("still here %d", i)
				original = append(original, goal, reply)
				p.start(goal)
				p.finish(requests.next(t), 10, reply)
			}
			p.begin(harness.Command{Op: "compact"})
			p.compacting()
			for i := range tc.calls {
				c := requests.next(t)
				if len(c.Tools) != 0 {
					t.Fatal("tools available during summary")
				}
				switch {
				case tc.name == "untyped":
					c.reply <- `data: {"type":"error","code":"bad_request","message":"context_length_exceeded"}` + "\n\n"
				case (tc.name == "refusal" || tc.name == "stop") && i == 1:
					c.send(10, ipcText("partial success"))
				case tc.name == "refusal" && i == 2:
					c.send(10, `{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"declined"}]}`)
				case tc.name == "stop" && i == 2:
					p.ok(harness.Command{Op: "stop", TurnID: p.turn})
				default:
					c.reply <- ipcTooLong
				}
			}
			end := p.end(tc.outcome)
			if end.RoundTrips != tc.calls || end.Context.Compacting {
				t.Fatalf("unexpected summary accounting: %+v", end)
			}
			var failure *core.ModelError
			switch tc.name {
			case "single", "depth":
				if !errors.As(end.Err, &failure) || failure.Kind != "context_too_long" {
					t.Fatalf("expected context_too_long: %v", end.Err)
				}
			case "untyped":
				if !errors.As(end.Err, &failure) || failure.Kind != "harness_failed" {
					t.Fatalf("misclassified summary failure: %v", end.Err)
				}
			case "refusal":
				if !strings.Contains(end.Err.Error(), "did not return a summary") {
					t.Fatal(end.Err)
				}
			}
			p.close()
			cfg.ResumeID = p.conversation
			p = openIPC(t, cfg)
			p.start("resume")
			c := requests.next(t)
			c.checkInput(t, append(original, "resume")...)
			if strings.Contains(fmt.Sprintf("%s", c.Input), "partial success") {
				t.Fatalf("published partial summary: %s", c.Input)
			}
			p.tools(c, 10, ipcCall{"lookup", "History", `{"query":"still here","limit":50}`})
			out := p.result("lookup", false)
			var entries []struct{ Text string }
			if json.Unmarshal([]byte(out), &entries) != nil || len(entries) != tc.steps {
				t.Fatalf("failed summary changed searchable history: %s", out)
			}
			for i, entry := range entries {
				if entry.Text != original[2*i+1] {
					t.Fatalf("history entry %d: %q", i, entry.Text)
				}
			}
			p.finish(requests.next(t), 10, "ok")
		})
	}
}
