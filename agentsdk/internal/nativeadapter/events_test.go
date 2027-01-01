// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

// inTurn is an adapter whose worker has begun a turn of the main thread and a child.
func inTurn(t *testing.T) *fed {
	t.Helper()
	f := feed(t, launch(t, nil), &corev1.Config{})
	f.event("main", "turn", core.TurnStarted{})
	f.event("child", "turn", core.TurnStarted{Child: &core.Thread{ID: "child"}})
	return f
}

func TestToolName(t *testing.T) {
	f := inTurn(t)
	for raw, want := range map[string]string{
		"Bash": "shell", "Read": "file_read", "Write": "file_write", "Edit": "file_edit", "Glob": "glob", "Grep": "grep",
		"Agent": "subagent", "Skill": "skill", "mcp__server__name": "mcp",
		"SendMessage": "other", "TaskStop": "other", "TaskOutput": "other", "History": "other", "AskUser": "other", "Other": "other",
	} {
		item := core.Item{Call: &core.Call{ID: "call", Name: raw, Arguments: json.RawMessage(`{"offset":9007199254740993}`)}}
		got := f.event("main", "turn", core.ModelOutput{Output: []core.Item{item}})
		if len(got) != 1 {
			t.Fatalf("unexpected reports for %q: %+v", raw, got)
		}
		call := is[created](t, got[0], "main")
		content := call.Message.GetToolCall()
		if call.Message.Id != "call" || content.GetTool() != want || content.GetRawName() != raw || content.GetInput().GetStructValue().GetFields()["offset"].GetNumberValue() != float64(9007199254740993) {
			t.Fatalf("wrong tool call for %q: %v", raw, call)
		}
		r := is[created](t, f.event("main", "turn", core.ToolFinished{Name: raw, ToolResult: core.ToolResult{CallID: "call", Output: "failed", IsError: true}})[0], "main")
		body := r.Message.GetToolResult()
		if r.Message.GetReplyTo().GetMessageId() != call.Message.Id || r.ModelMessageId != nil || r.BlockIndex != nil || body.GetTool() != want || body.GetOutput().GetStringValue() != "failed" || !body.GetIsError() {
			t.Fatalf("wrong result for %q: %v", raw, r)
		}
	}
}

func TestModelMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"First"}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"Second"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"A"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":1,"delta":"B"}

data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","stop_reason":"end_turn","output":[{"type":"reasoning","encrypted_content":"opaque","summary":[{"text":"First"},{"text":"Second"}]},{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"A"},{"type":"output_text","text":"B"}]},{"type":"reasoning","encrypted_content":"hidden"}]}}

`)
	}))
	defer srv.Close()
	s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: srv.URL, Token: "test", Session: "session"}), adapter.Options{}, runs("example"))
	var previous string
	for i, origin := range []types.Origin{types.OriginUser, types.OriginSystem} {
		msg := adaptertest.Text("input-0", "start")
		if i == 1 {
			msg = notice("input-1", "start")
		}
		check(t, s.StartTurn(msg))
		if i == 0 && is[threadStarted](t, s.next(), "main").GetHarnessSessionId() == "" {
			t.Fatal("missing conversation")
		}
		if start := is[turnStarted](t, s.next(), "main"); start.GetOrigin() != string(origin) || start.HarnessTurnId == nil {
			t.Fatalf("wrong start: %+v", start)
		}
		var id string
		keys, parts := map[int64]string{}, map[int64]string{}
		kinds := []types.Kind{types.KindAssistantReason, types.KindAssistantText}
		var finished int
		for finished < len(kinds) {
			ev := s.next()
			switch e := ev.Data.(type) {
			case partial:
				if e.GetModelMessageId() == "" || e.BlockIndex == nil || e.MessageId == "" || ev.ThreadID != "main" {
					t.Fatalf("missing block facts: %+v", e)
				}
				j := *e.BlockIndex
				if id == "" {
					id = *e.ModelMessageId
				}
				if *e.ModelMessageId != id || e.Kind != string(kinds[j]) || keys[j] != "" && keys[j] != e.MessageId {
					t.Fatalf("delta changed block: %+v", e)
				}
				keys[j] = e.MessageId
				parts[j] += e.Text
			case created:
				if e.GetModelMessageId() != id || e.BlockIndex == nil || *e.BlockIndex != int64(finished) || e.Message.Kind != string(kinds[finished]) || e.Message.Id == "" || ev.ThreadID != "main" {
					t.Fatalf("wrong message block: %+v", e)
				}
				j := *e.BlockIndex
				text := e.Message.GetText().GetText() + e.Message.GetAssistantText().GetText()
				if e.Message.Id != keys[j] || text != parts[j] || j == 1 && e.Message.GetAssistantText().GetPhase() != "commentary" {
					t.Fatalf("wrong stream end: %+v", e)
				}
				finished++
			default:
				t.Fatalf("unexpected event %T: %+v", e, e)
			}
		}
		stop := is[answerStopped](t, s.next(), "main")
		if id == previous || id == "resp_1" || parts[0] != "First\n\nSecond" || parts[1] != "AB" || keys[0] == keys[1] || stop.ModelMessageId != id || stop.StopReason != "end_turn" {
			t.Fatalf("wrong streams: %v %v %+v", keys, parts, stop)
		}
		previous = id
		if end := is[turnEnded](t, s.next(), "main"); end.Outcome != "completed" {
			t.Fatalf("unexpected turn end: %+v", end)
		}
	}
}

func TestChildCallAndStopAttribution(t *testing.T) {
	f := inTurn(t)
	got := f.event("child", "turn", core.ModelOutput{Step: 1, Output: []core.Item{
		{Index: 1, Call: &core.Call{ID: "one", Name: "Read", Arguments: json.RawMessage(`{}`)}},
		{Index: 2, Call: &core.Call{ID: "two", Name: "Bash", Arguments: json.RawMessage(`{}`)}},
	}, StopReason: "tool_use"})
	if len(got) != 3 {
		t.Fatalf("unexpected reports: %+v", got)
	}
	stop := is[answerStopped](t, got[2], "child")
	if stop.StopReason != "tool_use" {
		t.Fatalf("unexpected stop: %+v", stop)
	}
	for i, id := range []string{"one", "two"} {
		call := is[created](t, got[i], "child")
		if call.Message.Id != "child:turn:"+id || call.GetModelMessageId() != stop.ModelMessageId || call.GetBlockIndex() != int64(i+1) {
			t.Fatalf("unexpected child tool call: %+v", call)
		}
		result := is[created](t, f.event("child", "turn", core.ToolFinished{ToolResult: core.ToolResult{CallID: id}})[0], "child")
		if result.Message.GetReplyTo().GetMessageId() != call.Message.Id {
			t.Fatalf("unpaired child result: %+v", result)
		}
	}
	if got := f.event("child", "turn", core.ModelOutput{Step: 2, StopReason: "length"}); len(got) != 0 {
		t.Fatalf("reported a stop for invisible output: %+v", got)
	}
	delta := is[partial](t, f.event("child", "turn", core.ModelDelta{Step: 3, Delta: core.Delta{Text: "partial"}})[0], "child")
	if last := is[answerStopped](t, f.event("child", "turn", core.ModelOutput{Step: 3, StopReason: "length"})[0], "child"); last.ModelMessageId != delta.GetModelMessageId() || last.StopReason != "length" || last.ModelMessageId == stop.ModelMessageId {
		t.Fatalf("lost or misattributed stop after a partial response: %+v", last)
	}
}

func TestFailure(t *testing.T) {
	status := 429
	for _, tc := range []struct {
		err  error
		want types.TurnError
	}{
		{errors.New("429"), types.TurnError{Type: types.ErrorHarnessFailed, Message: "429"}},
		{fmt.Errorf("stream: %w", &core.ModelError{Kind: "rate_limited", Message: "try later", HTTPStatus: &status}), types.TurnError{Type: types.ErrorRateLimited, Message: "try later", HTTPStatus: &status}},
	} {
		f := inTurn(t)
		f.event("child", "turn", core.TurnEnded{Outcome: "completed"})
		got := f.event("main", "turn", core.TurnEnded{Outcome: "failed", Err: tc.err, Pending: true})
		if len(got) != 2 || f.Idle() {
			t.Fatalf("wrong failure, or none of the turn that comes for background results: %+v", got)
		}
		raised, failed := is[errorReport](t, got[0], "main"), is[turnEnded](t, got[1], "main")
		if !proto.Equal(raised, errorRaised(&tc.want)) || failed.Outcome != "failed" || !reflect.DeepEqual(failure(t, got[1]), tc.want) || failed.Summary == nil {
			t.Fatalf("failure mismatch: %+v, %+v", raised, got[1])
		}
	}
}

func TestRetriedRequest(t *testing.T) {
	f := inTurn(t)
	status := 529
	delta := func(step int) string {
		return is[partial](t, f.event("child", "turn", core.ModelDelta{Step: step, Delta: core.Delta{Text: "text"}})[0], "child").MessageId
	}
	cut := delta(1)
	raised := is[errorReport](t, f.event("child", "turn", core.ModelRetrying{Step: 1, Attempt: 2, Err: core.ModelError{Kind: "model_unavailable", Message: "overloaded", HTTPStatus: &status}})[0], "child")
	if raised.Type != string(types.ErrorModelUnavailable) || raised.Message != "overloaded" || !raised.Retrying || raised.GetAttempt() != 2 || raised.GetHttpStatus() != 529 {
		t.Fatalf("retry: %+v", raised)
	}
	if delta(2) == cut {
		t.Fatal("the next answer continues the text that was cut")
	}
}

func (f *fed) child(t *testing.T, now core.Thread) *corev1.LiveThread {
	t.Helper()
	f.snapshot.Threads = []core.Thread{now}
	w, err := f.Work(t.Context())
	check(t, err)
	if len(w.Threads) != 2 || w.Threads[1].Id != now.ID {
		t.Fatalf("missing child: %+v", w)
	}
	return w.Threads[1]
}

func TestChildTurnLifecycle(t *testing.T) {
	f := feed(t, launch(t, nil), &corev1.Config{})
	child := core.Thread{ID: "child", TurnID: "first", SpawnedBy: "launch", Background: true, State: "running", Prompt: "inspect", Model: "example"}
	got := f.event(child.ID, child.TurnID, core.TurnStarted{Child: &child})
	if len(got) != 2 || !f.child(t, child).Running || f.Idle() {
		t.Fatalf("wrong child snapshot: %+v", got)
	}
	thread, first := is[threadStarted](t, got[0], child.ID), is[turnStarted](t, got[1], child.ID)
	if thread.GetParentThreadId() != "main" || thread.GetSpawnedBy().GetMessageId() != child.SpawnedBy || thread.GetAgentType() != "general-purpose" || !thread.GetBackground() || first.Via != nil || first.Origin != nil {
		t.Fatalf("wrong child start: %+v, %+v", thread, first)
	}
	child.State, child.TurnID = "idle", ""
	got = f.event(child.ID, "first", core.TurnEnded{Outcome: "completed"})
	if now := f.child(t, child); len(got) != 1 || is[turnEnded](t, got[0], child.ID).Outcome != "completed" || now.Running || !f.Idle() {
		t.Fatalf("completed run did not leave an idle child: %+v, %+v", got, now)
	}
	child.State, child.TurnID = "running", "second"
	got = f.event(child.ID, child.TurnID, core.TurnStarted{Child: &child, Via: "resume"})
	if len(got) != 1 || !f.child(t, child).Running {
		t.Fatalf("unexpected child continuation: %+v", got)
	}
	if resumed := is[turnStarted](t, got[0], child.ID); resumed.GetVia().GetMessageId() != "resume" || resumed.GetHarnessTurnId() != "second" || resumed.Origin != nil {
		t.Fatalf("lost continuing call: %+v", resumed)
	}
}

func TestChildEndFollowsItsTurn(t *testing.T) {
	for _, outcome := range []string{"stopped", "failed"} {
		f := inTurn(t)
		f.event("main", "turn", core.TurnEnded{Outcome: "completed"})
		child := core.Thread{ID: "child", State: outcome, Usage: &core.Usage{InputTokens: 15, OutputTokens: 7}}
		end := core.TurnEnded{Outcome: outcome, Child: &child, Pending: true}
		if outcome == "failed" {
			end.Err = errors.New("failed")
		}
		got := f.event(child.ID, "turn", end)
		if outcome == "failed" {
			if len(got) != 3 || is[errorReport](t, got[0], child.ID).Message != "failed" || failure(t, got[1]).Message != "failed" {
				t.Fatalf("wrong failure sequence: %+v", got)
			}
			got = got[1:]
		}
		if len(got) != 2 || is[turnEnded](t, got[0], child.ID).Outcome != outcome || is[threadEnded](t, got[1], child.ID).Outcome != outcome {
			t.Fatalf("wrong sequence: %+v", got)
		}
		if now := f.child(t, child); f.Idle() || now.Running || !proto.Equal(now.Usage, &corev1.Usage{InputTokens: 15, OutputTokens: 7}) {
			t.Fatalf("wrong terminal snapshot, or no turn that comes for the child's end: %+v", now)
		}
	}
}

func TestInputs(t *testing.T) {
	got := input(
		adapter.Message{Message: &corev1.Message{Id: "notice", Kind: string(types.KindSystem),
			Content: &corev1.Message_System{System: &corev1.SystemContent{Text: "resume", Reason: "interrupted"}}}},
		adapter.Message{Message: &corev1.Message{Id: "look", Kind: string(types.KindUserText),
			Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "compare"}}}, Files: []types.Attachment{
			{Path: "/a.png", MediaType: "image/png", Data: []byte{0, 1, 255}},
			{Path: "/b.gif", MediaType: "image/gif", Data: []byte{2, 3}},
		}},
	)
	want := []core.Message{
		{ID: "notice", Role: "developer", Text: "resume"},
		{ID: "look", Role: "user", Text: "compare", Images: []core.Image{
			{MediaType: "image/png", Data: []byte{0, 1, 255}},
			{MediaType: "image/gif", Data: []byte{2, 3}},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mapped inputs: %+v", got)
	}
}

func TestMCPStatusUsesLaunchedConfig(t *testing.T) {
	l := launch(t, nil)
	l.ToolServer = &adapter.ToolServer{Name: "paddock", URL: "http://localhost/mcp", Token: "test"}
	args, env := &corev1.StringList{Values: []string{"--work"}}, &corev1.StringMap{Values: map[string]string{"DIR": "work"}}
	url, headers := "https://example.test/tools", &corev1.StringMap{Values: map[string]string{"X-Project": "project"}}
	a := &Adapter{launch: l, started: &corev1.Config{McpServers: []*corev1.MCPServerConfig{
		{Name: "local", Enabled: true, Kind: "stdio", Command: "example", Args: args, Env: env},
		{Name: "remote", Enabled: true, Kind: "http", Url: url, Headers: headers},
	}}, servers: []mcp.Status{
		{Name: "remote", Kind: "http", State: "loaded", Tools: []string{"inspect"}},
		{Name: "paddock", Kind: "http", State: "loaded"},
		{Name: "local", Kind: "stdio", State: "failed", Error: "exited"},
	}}
	want := &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{
		{Name: "remote", Kind: proto.String("http"), State: "loaded", Tools: &corev1.StringList{Values: []string{"inspect"}}, Url: &url, Headers: headers},
		{Name: "paddock", Kind: proto.String("http"), State: "loaded", Url: &l.ToolServer.URL, Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "[redacted]"}}},
		{Name: "local", Kind: proto.String("stdio"), State: "failed", Error: proto.String("exited"), Command: proto.String("example"), Args: args, Env: env},
	}}
	if got := a.mcpServers(); !proto.Equal(got, want) {
		t.Fatalf("MCP status did not match the launched configuration by name or exposed a platform credential:\n%v\n%v", got, want)
	}
}

func TestHarnessTurnAndUsage(t *testing.T) {
	f := feed(t, launch(t, nil), &corev1.Config{})
	got := f.event("main", "next", core.TurnStarted{Triggers: []core.Trigger{
		{Kind: "task", ID: "shell", Outcome: "completed"}, {Kind: "thread", ID: "child", Outcome: "failed"},
	}})
	want := &corev1.SessionTurnStartedData{Origin: proto.String("harness"), HarnessTurnId: proto.String("next"), Triggers: []*corev1.Trigger{
		{Kind: "task", Id: "shell", Outcome: "completed"}, {Kind: "thread", Id: "child", Outcome: "failed"},
	}}
	if len(got) != 1 || !proto.Equal(is[turnStarted](t, got[0], "main"), want) {
		t.Fatalf("wrong turn of the harness: %+v", got)
	}
	used, trips, ms, stop := int64(29), int64(2), int64(1234), "end_turn"
	end := f.event("main", "next", core.TurnEnded{Outcome: "completed", RoundTrips: 2, StopReason: "end_turn", Duration: 1234 * time.Millisecond,
		Usage: core.Usage{InputTokens: 12, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 1}, Context: core.Context{WindowTokens: 8192, UsedTokens: &used}})[0]
	if s := is[turnEnded](t, end, "main").Summary; !proto.Equal(s, &corev1.TurnStats{RoundTrips: &trips, StopReason: &stop, DurationMs: &ms,
		Usage:   &corev1.Usage{InputTokens: 12, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 1},
		Context: &corev1.ContextUsage{WindowTokens: 8192, UsedTokens: &used}}) {
		t.Fatalf("wrong summary: %+v", s)
	}
}

func TestContextAndCompaction(t *testing.T) {
	l := launch(t, &adapter.ModelEndpoint{Models: map[string]adapter.ModelInfo{
		"m": {ContextWindow: 8192, MaxInputTokens: 6000, MaxOutputTokens: 1000, Efforts: []types.Effort{types.EffortHigh}}}})
	f := feed(t, l, &corev1.Config{})
	if info := f.config(adapter.Options{}).Models["m"]; !reflect.DeepEqual(info, core.ModelInfo{ContextWindow: 8192, MaxInputTokens: 6000, MaxOutputTokens: 1000, Efforts: []string{"high"}}) {
		t.Fatalf("wrong model limits: %+v", info)
	}
	f.files = []string{"/work/AGENTS.md"}
	f.event("main", "turn", core.TurnStarted{})
	f.event("child", "turn", core.TurnStarted{Child: &core.Thread{ID: "child"}})
	threshold, before := int64(5000), int64(5200)
	context := func(live core.Context) *corev1.LiveContext {
		t.Helper()
		f.snapshot.Context = live
		facts, err := f.Facts(t.Context())
		check(t, err)
		return facts.Context
	}
	live := core.Context{WindowTokens: 6000, ThresholdTokens: &threshold, UsedTokens: &before, Compacting: true}
	got := f.event("main", "turn", core.CompactionStarted{Context: live})
	if c := context(live); len(got) != 0 || !c.AutoCompact.GetRunning() || !c.AutoCompact.GetEnabled() || c.AutoCompact.GetThresholdTokens() != threshold || c.GetUsedTokens() != before ||
		!proto.Equal(c.MemoryFiles, &corev1.MemoryFileList{Values: []*corev1.MemoryFile{{Path: "/work/AGENTS.md"}}}) {
		t.Fatalf("wrong compaction start: %+v, %+v", got, c)
	}
	live.Compacting, live.UsedTokens = false, nil
	for thread, trigger := range map[string]types.CompactTrigger{"child": types.CompactAuto, "main": types.CompactManual} {
		v := is[compacted](t, f.event(thread, "turn", core.Compacted{Manual: thread == "main", TokensBefore: &before, Context: live})[0], thread)
		if v.Trigger != string(trigger) || v.GetTokensBefore() != before || v.TokensAfter != nil {
			t.Fatalf("wrong compacted event: %+v", v)
		}
	}
	if c := context(live); c.UsedTokens != nil || c.AutoCompact.GetRunning() {
		t.Fatalf("wrong main context: %+v", c)
	}
}

func TestQuestionAndTaskFacts(t *testing.T) {
	f := inTurn(t)
	header, desc := "Workspace", "Working tree"
	got := f.event("main", "turn", core.QuestionAsked{CallID: "ask", Questions: []core.Question{{
		ID: "q", Header: &header, Prompt: "Where?", MultiSelect: true, FreeText: true, Options: []core.Option{{ID: "a", Label: "Here", Description: &desc}},
	}}})[0]
	if asked := is[questionAsked](t, got, "main"); got.Request != "ask" || !proto.Equal(asked, &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{{
		Id: "q", Header: &header, Prompt: "Where?", MultiSelect: true, FreeText: true, Options: []*corev1.QuestionOption{{Id: "a", Label: "Here", Description: &desc}},
	}}}) {
		t.Fatalf("lost question fields: %+v", got)
	}
	f.event("child", "turn", core.TurnEnded{Outcome: "completed"})
	f.event("main", "turn", core.TurnEnded{Outcome: "completed"})
	tasks := func(now core.Task) *corev1.LiveWork {
		t.Helper()
		f.snapshot.Tasks = []core.Task{now}
		w, err := f.Work(t.Context())
		check(t, err)
		return &corev1.LiveWork{Tasks: w.Tasks}
	}
	tail := &corev1.TaskOutput{Text: "tail", TotalBytes: 100, Truncated: true}
	shell := core.Task{ID: "shell", Command: "run", State: "running", Output: &core.TaskOutput{Text: "tail", TotalBytes: 100, Truncated: true}}
	start := f.event("main", "", core.TaskChanged{Task: shell})[0]
	if !proto.Equal(is[taskStarted](t, start, "main"), &corev1.SessionTaskStartedData{TaskId: "shell", Kind: "shell", Command: &shell.Command}) ||
		!proto.Equal(tasks(shell), &corev1.LiveWork{Tasks: []*corev1.LiveTask{{Id: "shell", Output: tail}}}) || f.Idle() {
		t.Fatalf("wrong task start: %+v", start)
	}
	code, exit := 1, int64(1)
	shell.State, shell.ExitCode = "failed", &code
	end := f.event("main", "", core.TaskChanged{Task: shell, Pending: true})[0]
	if !proto.Equal(is[taskEnded](t, end, "main"), &corev1.SessionTaskEndedData{TaskId: "shell", Outcome: "failed", ExitCode: &exit, Output: tail}) ||
		f.Idle() || len(tasks(shell).Tasks) != 0 {
		t.Fatalf("wrong task end: %+v", end)
	}
}
