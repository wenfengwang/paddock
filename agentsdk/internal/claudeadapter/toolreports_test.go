// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	"go.paddockai.dev/agentsdk/types"
)

// recordedReports reads the tool_use_result (or a transcript's toolUseResult)
// of each single-result user line of a recording, by tool_use id, with the
// work dir put back.
func recordedReports(t *testing.T, path, work string, traffic bool) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("@WORKDIR@"), []byte(work))
	out := map[string]string{}
	for _, l := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if traffic {
			var tl fakeharness.TrafficLine
			if json.Unmarshal(l, &tl) != nil {
				t.Fatalf("bad line %s", l)
			}
			l = tl.Line
		}
		var line struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Stream     json.RawMessage `json:"tool_use_result"`
			Transcript json.RawMessage `json:"toolUseResult"`
		}
		if json.Unmarshal(l, &line) != nil || line.Type != "user" {
			continue
		}
		report := line.Stream
		if !traffic {
			report = line.Transcript
		}
		blocks := blocksOf(line.Message.Content)
		if len(report) == 0 || len(blocks) != 1 {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, report); err != nil {
			t.Fatal(err)
		}
		out[blocks[0].ToolUseID] = compact.String()
	}
	return out
}

func resultReports(a *session, thread string) map[string]string {
	out := map[string]string{}
	for _, ev := range a.All() {
		if m, ok := ev.Data.(created); ok && ev.ThreadID == thread && m.Message.GetToolResult() != nil {
			out[m.Message.GetReplyTo().GetMessageId()] = raw(m.Message.GetToolResult().Report)
		}
	}
	return out
}

// TestFixtureToolReports replays Claude Code 2.1.352 running Grep in its
// three modes, Glob, Read, Bash, Write and Edit for real, against an endpoint
// that scripted the calls: each result's report is the line's
// tool_use_result, whole and unchanged, next to the text the model saw.
func TestFixtureToolReports(t *testing.T) {
	e := newEnv(t)
	path := fixture(t, "tool-reports")
	e.invs = append(e.invs, fakeharness.Invocation{Traffic: path})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "Find the needles, then write and edit notes.txt.")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	checkModelTrace(t, a.All(), "+main1:text[0] =main1:text[0] main1:tool_call[1] main1:tool_call[2] main1:tool_call[3] main1:tool_call[4] main1:tool_call[5] main1:tool_call[6] main1:tool_use "+
		strings.Repeat("main-:tool_result[-] ", 6)+"main2:tool_call[0] main2:tool_use main-:tool_result[-] main3:tool_call[0] main3:tool_use main-:tool_result[-] +main4:text[0] =main4:text[0] main4:end_turn run")
	want := recordedReports(t, path, e.work, true)
	if len(want) != 8 {
		t.Fatalf("the recording has %d reports, want 8", len(want))
	}
	got := resultReports(a, types.MainThreadID)
	for id, report := range want {
		if got[id] != sorted(report) {
			t.Errorf("%s: report %s\nwant %s", id, got[id], report)
		}
	}
	var files struct {
		Mode      string   `json:"mode"`
		Filenames []string `json:"filenames"`
	}
	if json.Unmarshal([]byte(got["toolu_01GrepFiles"]), &files) != nil || files.Mode != "files_with_matches" ||
		strings.Join(files.Filenames, ",") != "README.md,src/app.go" {
		t.Errorf("Grep files_with_matches report = %s", got["toolu_01GrepFiles"])
	}
	for _, m := range adaptertest.OfType[created](a.All()) {
		if m.Message.GetReplyTo().GetMessageId() == "toolu_01GrepCount" &&
			!strings.HasPrefix(m.Message.GetToolResult().GetOutput().GetStringValue(), "README.md:1\nsrc/app.go:2") {
			t.Errorf("Grep count output = %s", m.Message)
		}
	}
}

// TestWorkflowAgentToolReports reads the same calls from a transcript, as a
// workflow agent's are read: the toolUseResult of each is its report, the
// same as the stream line's.
func TestWorkflowAgentToolReports(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"wf1","tool_use_id":"toolu_W","description":"Search","task_type":"local_workflow","workflow_name":"search","prompt":"export const meta = {}"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Search: finder","usage":{"total_tokens":0,"tool_uses":0,"duration_ms":1},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Search"},` +
		`{"type":"workflow_agent","index":1,"label":"finder","phaseIndex":1,"phaseTitle":"Search","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"start","startedAt":1796535836000,"promptPreview":"find it"}]}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Search: finder","usage":{"total_tokens":0,"tool_uses":2,"duration_ms":9},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Search"},` +
		`{"type":"workflow_agent","index":1,"label":"finder","phaseIndex":1,"phaseTitle":"Search","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"done","startedAt":1796535836000,"promptPreview":"find it","durationMs":1000,"resultPreview":"found"}]}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"wf1","patch":{"status":"completed","end_time":1796535859342}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"wf1","tool_use_id":"toolu_W","status":"completed","summary":"Dynamic workflow \"Search\" completed"}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	path := fixture(t, "tool-reports-transcript")
	recorded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.home, "projects", EncodeWorkDir(resolve(e.work)), a.conversation(), "subagents", "workflows", "wf_1")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "agent-wa1.jsonl"), bytes.ReplaceAll(recorded, []byte("@WORKDIR@"), []byte(e.work)), 0o644)
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the agent's end", on[threadEnded]("wa1"))
	a.Wait("the turn's end", mainTurnEnded)
	checkModelTrace(t, a.All(), "wa11:tool_call[1] wa11:tool_use wa1-:tool_result[-] wa12:tool_call[0] wa12:tool_use wa1-:tool_result[-] run")
	want := recordedReports(t, path, e.work, false)
	got := resultReports(a, "wa1")
	if len(want) != 2 || len(got) != len(want) {
		t.Fatalf("reports %v, want %v", got, want)
	}
	for id, report := range want {
		if got[id] != sorted(report) {
			t.Errorf("%s: report %s\nwant %s", id, got[id], report)
		}
	}
}
