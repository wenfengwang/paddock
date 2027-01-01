// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func received(t *testing.T, e *env, n int) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range e.state.Received(t, n) {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func requests(lines []map[string]any, subtype string) []map[string]any {
	var out []map[string]any
	for _, l := range lines {
		if r, ok := l["request"].(map[string]any); ok && r["subtype"] == subtype {
			out = append(out, r)
		}
	}
	return out
}

func TestStartArgsAndMessageIDs(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("msg_01")
	tr.init()
	tr.echo("msg_01")
	tr.result("success", "msg_01")
	e.process(tr, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{}, adapter.Options{SystemPrompt: "You are terse."}, &corev1.Config{})
	if err := a.SetPermissionMode(types.PermissionAuto); err != nil {
		t.Fatal(err)
	}
	if err := a.StartTurn(text("msg_01", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	args := e.state.Info(t, 1).Args
	for _, want := range []string{"--forward-subagent-text", "--replay-user-messages", "--include-partial-messages", "--session-id"} {
		if !slices.Contains(args, want) {
			t.Errorf("args %q lack %s", args, want)
		}
	}
	if i := slices.Index(args, "--permission-mode"); i < 0 || args[i+1] != "auto" {
		t.Errorf("args %q: want --permission-mode auto", args)
	}
	if i := slices.Index(args, "--permission-prompt-tool"); i < 0 || args[i+1] != "stdio" {
		t.Errorf("args %q: want --permission-prompt-tool stdio", args)
	}
	if i := slices.Index(args, "--disallowedTools"); i < 0 || args[i+1] != "EnterPlanMode,ExitPlanMode" {
		t.Errorf("args %q: want --disallowedTools EnterPlanMode,ExitPlanMode", args)
	}
	if v := e.state.Info(t, 1).Env["CLAUDE_CODE_ENABLE_TODO_TOOLS"]; v != "1" {
		t.Errorf("CLAUDE_CODE_ENABLE_TODO_TOOLS = %q, want 1 so that the task tools exist", v)
	}
	var prompt string
	for _, arg := range args {
		if p, ok := strings.CutPrefix(arg, "--system-prompt-file="); ok {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			prompt = string(data)
		}
	}
	if prompt != "You are terse." {
		t.Errorf("system prompt file holds %q", prompt)
	}
	lines := received(t, e, 1)
	if init := requests(lines, "initialize"); len(init) != 1 || init[0]["perTaskStopAffordance"] != true {
		t.Errorf("initialize = %v", init)
	}
	if !slices.ContainsFunc(lines, func(l map[string]any) bool { return l["type"] == "user" && l["uuid"] == "msg_01" }) {
		t.Error("the user line does not carry the message id as its uuid")
	}
	ended := a.Wait("", mainTurnEnded)
	s := ended.Data.(turnEnded).Summary
	if !completed(ended) || s == nil || s.Usage.InputTokens != 5 || s.CostUsd == nil || *s.CostUsd != 0.01 || s.RoundTrips == nil || *s.RoundTrips != 1 || s.DurationMs == nil || s.StopReason == nil {
		t.Errorf("summary = %+v", s)
	}
}

func TestCompactWritesTheNativeCommand(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.compactStart()
	tr.init()
	tr.recv(`{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"manual","pre_tokens":900,"post_tokens":100}}`)
	tr.compactResult()
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.Compact(adaptertest.CompactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	ended := a.Wait("the turn's end", mainTurnEnded)
	if s := ended.Data.(turnEnded).Summary; !completed(ended) || s.CostUsd == nil || *s.CostUsd != 0.003 {
		t.Errorf("the turn ended %+v, want completed", ended)
	}
	lines := received(t, e, 1)
	i := slices.IndexFunc(lines, func(l map[string]any) bool { return l["type"] == "user" && l["uuid"] == "c1" })
	if i < 0 || lines[i]["message"].(map[string]any)["content"] != "/compact" {
		t.Errorf("no user line /compact with uuid c1 in %v", lines)
	}
}

func TestCompactFailedMidRunFailsTheTurn(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.compactStart()
	tr.recv(`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"529 overloaded"}`)
	tr.compactResult()
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.Compact(adaptertest.CompactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	raised := a.Wait("ErrorRaised", on[errorRaised](types.MainThreadID)).Data.(errorRaised)
	if raised.Type != string(types.ErrorHarnessFailed) || raised.Message != "529 overloaded" || raised.HttpStatus != nil {
		t.Errorf("ErrorRaised = %+v", raised)
	}
	ended := a.Wait("the turn's end", mainTurnEnded)
	if want := (types.TurnError{Type: types.ErrorHarnessFailed, Message: "529 overloaded"}); failure(ended) != want {
		t.Errorf("the turn ended %+v, want failed with %+v", ended, want)
	}
}

func TestCompactFailedByStopStaysStopped(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.compactStart()
	tr.send(`{"type":"control_request","request_id":"i1","request":{"subtype":"interrupt"}}`)
	tr.recv(`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"Request was aborted."}`)
	tr.result("error_during_execution", "c1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.Compact(adaptertest.CompactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's start", on[turnStarted](""))
	a.StopTurn()
	if ended := a.Wait("the turn's end", mainTurnEnded); !stopped(ended) {
		t.Errorf("the turn ended %+v, want stopped", ended)
	}
	for _, ev := range a.All() {
		if r, ok := ev.Data.(errorRaised); ok {
			t.Errorf("ErrorRaised %+v for our own stop", r)
		}
	}
}

func TestSystemPromptOnReopen(t *testing.T) {
	e := newEnv(t)
	e.writeTranscript("sess-1", `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
	e.process(nil, fakeharness.Invocation{})
	sess := "sess-1"
	a := e.openWith(adapter.Launch{}, adapter.Options{SystemPrompt: "p", Conversation: &sess}, &corev1.Config{})
	a.runs()
	args := e.state.Info(t, 1).Args
	if i := slices.Index(args, "--resume"); i < 0 || args[i+1] != "sess-1" {
		t.Errorf("args %q: want --resume sess-1", args)
	}
	if !slices.ContainsFunc(args, func(s string) bool { return strings.HasPrefix(s, "--system-prompt-file=") }) {
		t.Errorf("args %q: no system prompt on resume", args)
	}
}

func TestAnOpenedConversationTakesSettingsBeforeItsFirstProcess(t *testing.T) {
	e := newEnv(t)
	e.writeTranscript("sess-1", `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
	e.process(nil, fakeharness.Invocation{ExitAtStart: &fakeharness.Exit{Code: 1, Stderr: "EACCES: mkdir '/no'"}})
	e.process(nil, fakeharness.Invocation{})
	sess := "sess-1"
	if err := os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(`{"env":{"TMPDIR":"/no/such"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: &sess}, &corev1.Config{})
	var exit *types.TurnError
	if _, err := a.Settle(); !errors.As(err, &exit) || exit.Message != "Claude Code ended: exit status 1\nEACCES: mkdir '/no'" {
		t.Fatalf("the first process: %v", err)
	}
	if err := a.SetEnv(map[string]string{"TMPDIR": ""}); err != nil {
		t.Fatal(err)
	}
	own := settingsDoc(t, e)["env"].(map[string]any)["TMPDIR"]
	if args := e.state.Info(t, 2).Args; !slices.Contains(args, "--resume") || own != "" {
		t.Fatalf("args %q, TMPDIR = %q", args, own)
	}
}

// TestModelOnEveryStart: every process starts on the session's model, a
// resume included, so Claude Code runs it from its first request and makes
// no set_model check of its own.
func TestModelOnEveryStart(t *testing.T) {
	t.Run("new", func(t *testing.T) {
		e := newEnv(t)
		e.process(nil, fakeharness.Invocation{})
		a := e.openWith(adapter.Launch{}, adapter.Options{}, &corev1.Config{Model: ptr("claude-haiku-5-5")})
		if m := a.Live().GetModel(); m != "claude-haiku-5-5" {
			t.Fatalf("the model = %q", m)
		}
		args := e.state.Info(t, 1).Args
		if flag(args, "--model") != "claude-haiku-5-5" || flag(args, "--session-id") == "" {
			t.Errorf("args %q: want --model claude-haiku-5-5 on a new conversation", args)
		}
	})
	t.Run("resume", func(t *testing.T) {
		e := newEnv(t)
		e.writeTranscript("sess-1", `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
		e.process(nil, fakeharness.Invocation{})
		sess := "sess-1"
		a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: &sess}, &corev1.Config{Model: ptr("gpt-6.3-astra")})
		a.runs()
		args := e.state.Info(t, 1).Args
		if flag(args, "--model") != "gpt-6.3-astra" || flag(args, "--resume") != "sess-1" {
			t.Errorf("args %q: want --model gpt-6.3-astra --resume sess-1", args)
		}
	})
}

// TestFixtureBackground replays a recorded Claude Code 2.1.300 session: a
// background shell, then the turn Claude Code starts by itself when it ends.
func TestFixtureBackground(t *testing.T) {
	e := newEnv(t)
	e.invs = append(e.invs, fakeharness.Invocation{Traffic: fixture(t, "background")})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "run it")); err != nil {
		t.Fatal(err)
	}
	started := a.Wait("TaskStarted", on[taskStarted](types.MainThreadID)).Data.(taskStarted)
	if started.TaskId != "bb5yyanuf" || started.Kind != string(types.TaskShell) ||
		started.Command == nil || *started.Command != "sleep 3 && echo cloudagent-background-done" {
		t.Errorf("TaskStarted = %+v", started)
	}
	harness := a.Wait("the harness turn", func(ev adapter.Event) bool {
		e, ok := ev.Data.(turnStarted)
		return ok && e.GetOrigin() == string(types.OriginHarness)
	}).Data.(turnStarted)
	if len(harness.Triggers) != 1 || !proto.Equal(harness.Triggers[0], &corev1.Trigger{Kind: string(types.TriggerTask), Id: "bb5yyanuf", Outcome: string(types.OutcomeCompleted)}) {
		t.Errorf("triggers = %+v", harness.Triggers)
	}
	var ends, results int
	deadline := time.Now().Add(time.Minute)
	for ends < 2 && time.Now().Before(deadline) {
		ends = 0
		for _, ev := range a.All() {
			if mainTurnEnded(ev) {
				ends++
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var inPieces bool
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case turnEnded:
			if !completed(ev) {
				t.Errorf("TurnEnded = %+v", ev)
			}
		case taskEnded:
			if e.TaskId != "bb5yyanuf" || e.Outcome != string(types.OutcomeCompleted) || e.ExitCode == nil || *e.ExitCode != 0 {
				t.Errorf("TaskEnded = %+v", e)
			}
		case runEnded:
			results++
			if ev.ThreadID != types.MainThreadID || e.Subtype != "success" || e.IsError == nil || *e.IsError || e.Text == nil ||
				e.Usage == nil || e.CostUsd == nil || e.DurationMs == nil {
				t.Errorf("RunEnded = %+v", e)
			}
		case created:
			if e.Message.Kind != string(types.KindAssistantText) && e.Message.Kind != string(types.KindAssistantToolCall) &&
				e.Message.Kind != string(types.KindAssistantToolResult) && e.Message.Kind != string(types.KindAssistantReason) {
				t.Errorf("message kind %s", e.Message.Kind)
			}
			if streamed(a.All(), e) {
				inPieces = true
			}
			if e.Message.Kind == string(types.KindAssistantToolCall) && e.Message.Id != "toolu_016k5EbEPYXZGfAa2QjtS4zX" {
				t.Errorf("tool call id %q", e.Message.Id)
			}
		}
	}
	if ends != 2 || results != 2 || !inPieces {
		t.Errorf("%d turn ends, %d run ends, streamed %v; want 2, 2, true", ends, results, inPieces)
	}
	if runs := a.Runs(); len(runs) != 0 {
		t.Errorf("%v run, want nothing", runs)
	}
}

func fixture(t *testing.T, name string) string {
	path, err := filepath.Abs(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// TestFixtureSubagent replays a recorded foreground subagent: the child
// thread keeps its parent, spawning call and prompt, and its lines are its
// own turn's messages.
func TestFixtureSubagent(t *testing.T) {
	e := newEnv(t)
	e.invs = append(e.invs, fakeharness.Invocation{Traffic: fixture(t, "subagent")})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "delegate")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	started := a.Wait("", func(ev adapter.Event) bool {
		_, ok := ev.Data.(threadStarted)
		return ok && ev.ThreadID != types.MainThreadID
	})
	child := started.Data.(threadStarted)
	if started.ThreadID != "ab11e40251e929dbf" || child.ParentThreadId == nil || *child.ParentThreadId != types.MainThreadID ||
		child.GetSpawnedBy().GetMessageId() != "toolu_01LiTRDMhC5YZbPPnAqZU9iE" || child.Prompt == nil ||
		child.AgentType == nil || *child.AgentType != "general-purpose" || child.Background == nil || *child.Background {
		t.Errorf("child ThreadStarted = %+v", child)
	}
	var childMsgs int
	for _, ev := range a.All() {
		if m, ok := ev.Data.(created); ok && ev.ThreadID == started.ThreadID {
			childMsgs++
			if m.BlockIndex != nil || streamed(a.All(), m) {
				t.Errorf("no stream for the child's block: %+v", m)
			}
		}
		if s, ok := ev.Data.(modelStopped); ok && ev.ThreadID == started.ThreadID {
			t.Errorf("no stop reason for the child: %+v", s)
		}
		if m, ok := ev.Data.(created); ok && m.Message.Kind == string(types.KindAssistantToolResult) && m.Message.Id == "" {
			t.Error("a tool result without an id")
		}
	}
	if childMsgs != 2 {
		t.Errorf("%d messages on the child thread, want its tool call and result", childMsgs)
	}
	// A completed run ends the child's turn; SendMessage could continue the
	// thread, so it does not end.
	ended := a.Wait("", func(ev adapter.Event) bool {
		return endOf(ev) != "" && ev.ThreadID == started.ThreadID
	})
	if !completed(ended) {
		t.Errorf("child turn end = %+v, want completed", ended)
	}
	for _, ev := range a.All() {
		if _, ok := ev.Data.(threadEnded); ok {
			t.Errorf("ThreadEnded for a completed subagent run: %+v", ev)
		}
	}
	threads := a.Works().Threads
	if len(threads) != 2 || threads[1].Id != started.ThreadID || threads[1].Running || threads[0].Model == nil {
		t.Errorf("Threads = %+v, want the child at rest", threads)
	}
	if m := threads[1].GetModel(); m != "claude-opus-5-5" {
		t.Errorf("child Model = %q, want the model of its messages", m)
	}
	// An idle subagent has no run to stop: StopThread returns nil and
	// sends nothing.
	if err := a.StopThread(ctx(t), started.ThreadID); err != nil {
		t.Errorf("StopThread on an idle child = %v, want nil", err)
	}
}

// TestSubagentModel: a subagent's Model is the model its own assistant
// lines name, shaped as Claude Code 2.1.300 sends them for an Agent call
// with model haiku; a <synthetic> line names no model and leaves it.
func TestSubagentModel(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"model":"claude-opus-5-5","id":"msg_1","content":[` +
		`{"type":"tool_use","id":"toolu_H","name":"Agent","input":{"description":"say hi","subagent_type":"general-purpose","model":"haiku","prompt":"Reply with hi.","run_in_background":false}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"sa1","tool_use_id":"toolu_H","description":"say hi","subagent_type":"general-purpose","is_backgrounded":false,"spawn_depth":1,"task_type":"local_agent","prompt":"Reply with hi."}`)
	tr.recv(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"Reply with hi."}]},"parent_tool_use_id":"toolu_H","agent_id":"sa1","uuid":"u1"}`)
	tr.recv(`{"type":"assistant","message":{"model":"claude-haiku-5-5","id":"msg_2","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":2,"cache_creation_input_tokens":31402,"cache_read_input_tokens":0,"output_tokens":1}},"parent_tool_use_id":"toolu_H","agent_id":"sa1","uuid":"a2"}`)
	tr.recv(`{"type":"assistant","message":{"model":"<synthetic>","id":"msg_3","type":"message","role":"assistant","content":[{"type":"text","text":"API Error"}],"usage":{"input_tokens":0,"output_tokens":0}},"parent_tool_use_id":"toolu_H","agent_id":"sa1","uuid":"a3"}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"sa1","patch":{"status":"completed","end_time":1796875463702}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"sa1","tool_use_id":"toolu_H","status":"completed","summary":"hi","usage":{"total_tokens":31408,"tool_uses":0,"duration_ms":864}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	if m := a.Thread("sa1").GetModel(); m != "claude-haiku-5-5" {
		t.Errorf("sa1 has the model %q, want claude-haiku-5-5", m)
	}
}

func TestEventsMapped(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"api_retry","attempt":2,"max_retries":10,"retry_delay_ms":500,"error_status":529,"error":"server_error","uuid":"r1","session_id":"s"}`)
	tr.recv(`{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":429,"error":"rate_limit","uuid":"r2","session_id":"s"}`)
	tr.recv(`{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"retry_delay_ms":500,"error_status":null,"error":"unknown","uuid":"r3","session_id":"s"}`)
	tr.recv(`{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"auto","pre_tokens":150000,"post_tokens":20000}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"message_start","message":{"id":"msg_1"}}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}}`)
	tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}}`)
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"thinking","thinking":"hmm"}]}}`)
	tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_1","name":"mcp__gh__issue","input":{"n":1}}]}}`)
	tr.recv(`{"type":"tool_progress","tool_use_id":"toolu_1","tool_name":"mcp__gh__issue","parent_tool_use_id":null,"elapsed_time_seconds":3}`)
	tr.recv(`{"type":"user","uuid":"u2","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"ok"}]}]}}`)
	tr.recv(`{"type":"system","subtype":"permission_denied","message":"no","uuid":"p1"}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	var errs []errorRaised
	var got struct{ compact, reasonDelta, reasonStream, progress, emitted bool }
	var result created
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case errorRaised:
			errs = append(errs, e)
		case compacted:
			got.compact = e.Trigger == string(types.CompactAuto) && *e.TokensBefore == 150000 && *e.TokensAfter == 20000
		case partial:
			got.reasonDelta = e.Kind == string(types.KindAssistantReason) && e.Text == "hmm"
		case created:
			if e.Message.Kind == string(types.KindAssistantReason) {
				got.reasonStream = streamed(a.All(), e)
			}
			if e.Message.Kind == string(types.KindAssistantToolResult) {
				result = e
			}
		case progress:
			got.progress = e.CallId == "toolu_1"
		case harnessEmitted:
			got.emitted = e.RawType == "system/permission_denied"
		}
	}
	if len(errs) != 3 || errs[0].Type != string(types.ErrorModelUnavailable) || errs[1].Type != string(types.ErrorRateLimited) ||
		!errs[0].Retrying || *errs[0].Attempt != 2 || *errs[1].HttpStatus != 429 ||
		errs[2].Type != string(types.ErrorHarnessFailed) || !errs[2].Retrying || errs[2].HttpStatus != nil {
		t.Errorf("ErrorRaised = %+v", errs)
	}
	if !got.compact || !got.reasonDelta || !got.reasonStream || !got.progress || !got.emitted {
		t.Errorf("mapped events: %+v", got)
	}
	content := result.Message.GetToolResult()
	if result.Message.GetReplyTo().GetMessageId() != "toolu_1" || content.GetTool() != "mcp" || content.GetOutput().GetStringValue() != "ok" {
		t.Errorf("tool result = %+v", result.Message)
	}
}

func TestTurnFailedClassified(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"error":"rate_limit","message":{"id":"m","content":[{"type":"text","text":"API Error: Rate limit reached"}]}}`)
	tr.result("error_during_execution", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	ended := a.Wait("the turn's end", mainTurnEnded)
	if want := (types.TurnError{Type: types.ErrorRateLimited, Message: "API Error: Rate limit reached"}); failure(ended) != want {
		t.Errorf("the turn ended %+v, want failed with %+v", ended, want)
	}
}

func TestEnvAndSmallModel(t *testing.T) {
	e := newEnv(t)
	os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(`{"env":{"FROM_SETTINGS":"s"},"other":1}`), 0o644)
	e.process(nil, fakeharness.Invocation{})
	t.Setenv("FROM_EXEC", "x")
	t.Setenv("REMOVED", "y")
	a := e.open(adapter.Launch{})
	if err := a.SetEnv(map[string]string{"ADDED": "1", "REMOVED": ""}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSmallModel("claude-small"); err != nil {
		t.Fatal(err)
	}
	env := a.Env()
	if env["FROM_EXEC"] != "x" || env["ADDED"] != "1" || env[haikuKey] != "claude-small" || env["PATH"] == "" {
		t.Errorf("Env has FROM_EXEC=%q, ADDED=%q, %s=%q", env["FROM_EXEC"], env["ADDED"], haikuKey, env[haikuKey])
	}
	if _, ok := env["REMOVED"]; ok {
		t.Error("a key set to nil is still in Env")
	}
	if m := a.Live().GetSmallModel(); m != "claude-small" {
		t.Errorf("the small model = %q", m)
	}
	doc := settingsDoc(t, e)
	written := doc["env"].(map[string]any)
	if doc["other"] != float64(1) || written["REMOVED"] != "" || written["FROM_SETTINGS"] != "s" {
		t.Errorf("settings.json has other=%v, REMOVED=%v, FROM_SETTINGS=%v", doc["other"], written["REMOVED"], written["FROM_SETTINGS"])
	}
}

func TestPaddocksModelCommandIsNotTheUsers(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.send(`{"type":"control_request","request_id":"c1","request":{"subtype":"set_model"}}`)
	for _, source := range []string{"sdk", "command"} {
		tr.recv(`{"type":"control_request","request_id":"` + source + `","request":{"subtype":"hook_callback","callback_id":"PostModelSwitch","input":{"hook_event_name":"PostModelSwitch","source":"` + source + `","to_model":"good"}}}`)
		tr.send(`{"type":"control_response"}`)
	}
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"c1","response":{}}}`)
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	a.runs()
	if err := a.SetModel("good"); err != nil {
		t.Fatal(err)
	}
	if init := requests(received(t, e, 1), "initialize"); len(init) != 1 || fmt.Sprint(init[0]["hooks"]) != "map[PostModelSwitch:[map[hookCallbackIds:[PostModelSwitch]]]]" {
		t.Errorf("initialize = %v, want a hook on a change of the model", init)
	}
	answers := controlResponses(t, e)
	out, _ := answers["sdk"]["hookSpecificOutput"].(map[string]any)
	if out["hookEventName"] != "PostModelSwitch" || out["additionalContext"] != setByPaddock {
		t.Errorf("the answer about SetModel's change is %v, want that Paddock made it", answers["sdk"])
	}
	if got, ok := answers["command"]; !ok || len(got) != 0 {
		t.Errorf("the answer about a /model the user sent is %v, want nothing", got)
	}
}

// Launch.Memory decides who reads the memory index, and nobody has timers.
// Env has the value the session was given, which for the memory counts at the
// next Open, and not what a repository says or what the process runs with.
func TestEnvHasTheSessionsOwnSwitches(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.work, ".claude", "settings.json"), fmt.Sprintf(`{"env":{%q:"1",%q:"0"}}`, memoryOffKey, timersOffKey))
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{Memory: t.TempDir()})
	check := func(want string) {
		t.Helper()
		for _, k := range []string{memoryOffKey, timersOffKey} {
			if got, ok := a.Env()[k]; got != want || ok != (want != "") {
				t.Errorf("Env has %s=%q (%v); want %q", k, got, ok, want)
			}
		}
	}
	check("")
	for _, v := range []string{"yes", "0"} {
		if err := a.SetEnv(map[string]string{memoryOffKey: v, timersOffKey: v}); err != nil {
			t.Fatal(err)
		}
		check(v)
	}
	if err := a.SetEnv(nil); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestSetModelRefusedIsNotKept(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.SetModel("good"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetModel("bad"); err == nil {
		t.Fatal("SetModel of a refused model succeeded")
	}
	if m := a.Live().GetModel(); m != "good" {
		t.Errorf("the model = %q", m)
	}
	a.kill()
	a.runs()
	if model := flag(e.state.Info(t, 2).Args, "--model"); model != "good" {
		t.Errorf("the next process would start on %q", model)
	}
	a.Wait("HarnessChanged with the model", func(ev adapter.Event) bool {
		h, ok := ev.Data.(harnessChanged)
		return ok && h.Sections.GetModel() == "good"
	})
}

func TestPermissionWorkspaceAndRules(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.work, ".claude", "settings.json"), `{"permissions":{"allow":["Bash(ls)"]}}`)
	var tr traffic
	tr.sendUser("m1")
	tr.recv(`{"type":"control_request","request_id":"p1","request":{"subtype":"can_use_tool","tool_name":"mcp__gh_com__issue","input":{"n":1},"decision_reason_type":"mode"}}`)
	tr.recv(`{"type":"control_request","request_id":"p2","request":{"subtype":"can_use_tool","tool_name":"mcp__gh_com__merge","input":{"n":1},"decision_reason_type":"rule"}}`)
	tr.recv(`{"type":"control_request","request_id":"p3","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"rm -rf /"},"decision_reason_type":"other"}}`)
	tr.send(`{"type":"control_response"}`)
	tr.send(`{"type":"control_response"}`)
	tr.send(`{"type":"control_response"}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	// The agent's own rules in the home stay as they are.
	own := `{"permissions":{"allow":["Bash(rm:*)"],"deny":["Read"],"defaultMode":"dontAsk"}}`
	e.write(filepath.Join(e.home, "settings.json"), own)
	a := e.open(adapter.Launch{WritableDirs: []string{"/data"}})
	a.runs()
	if err := a.SetPermissionMode(types.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRules([]string{"Bash(npm test)"}, []string{"WebFetch"}); err != nil {
		t.Fatal(err)
	}
	if got := string(mustJSON(settingsDoc(t, e))); got != sorted(own) {
		t.Errorf("settings.json = %s", got)
	}
	if m := a.Live().GetPermissionMode(); m != string(types.PermissionWorkspace) {
		t.Errorf("the permission mode = %q", m)
	}
	rules := a.Live().Rules
	if !slices.Equal(rules.Allow, []string{"Bash(npm test)", "Bash(ls)", "Bash(rm:*)"}) || !slices.Equal(rules.Deny, []string{"WebFetch", "Read"}) {
		t.Errorf("the rules = %+v", rules)
	}
	flags := requests(received(t, e, 1), "apply_flag_settings")
	last := flags[len(flags)-1]["settings"].(map[string]any)
	allow := last["permissions"].(map[string]any)["allow"].([]any)
	for _, want := range []string{"Read", "Edit(/" + e.work + "/**)", "Edit(//data/**)", "Bash(npm test)"} {
		if !slices.Contains(allow, any(want)) {
			t.Errorf("allow %v lacks %s", allow, want)
		}
	}
	if s := layerOf(t, e, 1)["sandbox"].(map[string]any); s["enabled"] != true {
		t.Errorf("sandbox = %v", s)
	}
	if err := a.SetPermissionMode("read_only"); !errors.Is(err, types.ErrPermissionModeUnsupported) {
		t.Errorf("SetPermissionMode(read_only) = %v", err)
	}
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	answers := controlResponses(t, e)
	for id, want := range map[string]string{"p1": "allow", "p2": "deny", "p3": "deny"} {
		if answers[id]["behavior"] != want {
			t.Errorf("the answer to %s is %v, want %s: only an MCP call that no rule asks about is allowed", id, answers[id], want)
		}
	}
}

const noAuto = "Cannot set permission mode to auto: auto mode unavailable for this model"

func TestTheNextProcessStartsInTheModeThatWasAskedFor(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	e.process(nil, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{}, adapter.Options{}, &corev1.Config{Model: ptr("older")})
	a.runs()
	auto := func(now *corev1.Config) { now.PermissionMode = ptr(string(types.PermissionAuto)) }
	if err := a.Set(auto)["permissionMode"]; err == nil || !strings.HasSuffix(err.Error(), noAuto) {
		t.Errorf("the permission mode auto = %v, want %s", err, noAuto)
	}
	a.kill()
	a.runs()
	if args := e.state.Info(t, 2).Args; args[slices.Index(args, "--permission-mode")+1] != "auto" {
		t.Errorf("args %q: want --permission-mode auto", args)
	}
}

// Claude Code leaves auto by itself when it takes a model that has none.
func TestAModelThatEndsAutoRefusesTheMode(t *testing.T) {
	in := func(model string) *corev1.Config {
		return &corev1.Config{Model: &model, PermissionMode: ptr(string(types.PermissionAuto))}
	}
	for _, when := range []string{"at once", "at the second try"} {
		t.Run(when, func(t *testing.T) {
			s := newSession(t, adapter.Launch{})
			s.open(in("newer"))
			if when == "at the second try" {
				refusal := filepath.Join(s.e.home, "refuse-set_model")
				s.e.write(refusal, "Overloaded")
				s.set(in("older"), "model")
				os.Remove(refusal)
			}
			for range 2 {
				if err := s.set(in("older"), "permissionMode")["permissionMode"]; !strings.HasSuffix(err.Error(), noAuto) {
					t.Errorf("auto is refused with %v, want %s", err, noAuto)
				}
			}
			s.set(in("newer"))
			if m := s.Live().GetPermissionMode(); m != string(types.PermissionAuto) {
				t.Errorf("then it runs in %q", m)
			}
		})
	}
}

func TestPermissionModeIsTheOneThatRuns(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	runs := func(want types.PermissionMode) {
		t.Helper()
		for until := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
			got := a.Live().GetPermissionMode()
			if got == string(want) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("the permission mode = %q, want %q", got, want)
			}
		}
	}
	sandboxed := func(want bool) {
		t.Helper()
		if got := layerOf(t, e, 1)["sandbox"].(map[string]any)["enabled"]; got != want {
			t.Errorf("the sandbox was %v, want %v", got, want)
		}
	}
	runs(types.PermissionBypass)
	e.write(filepath.Join(e.home, "refuse-apply_flag_settings"), "Cannot apply")
	if a.fails(func(now *corev1.Config) { now.PermissionMode = ptr(string(types.PermissionWorkspace)) }) == nil {
		t.Error("the sandbox was refused, and nobody is told")
	}
	runs("")
	os.Remove(filepath.Join(e.home, "refuse-apply_flag_settings"))
	if err := a.SetPermissionMode(types.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	runs(types.PermissionWorkspace)
	sandboxed(true)
	if err := a.SetModel("older"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetPermissionMode(types.PermissionAuto); err == nil {
		t.Error("auto was refused, and nobody is told")
	}
	if err := a.SetRules([]string{"Bash(ls)"}, nil); err != nil {
		t.Fatal(err)
	}
	runs(types.PermissionWorkspace)
	sandboxed(true)
	if err := a.SetModel("newer"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetPermissionMode(types.PermissionAuto); err != nil {
		t.Fatal(err)
	}
	runs(types.PermissionAuto)
	sandboxed(false)
	if err := a.SetModel("older"); err != nil {
		t.Fatal(err)
	}
	runs("")
}

func TestDroppedRuleChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.write(filepath.Join(e.home, "settings.json"), `{"permissions":{"deny":["Bash(git push:*"]}}`)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	refused := func(kept string) {
		t.Helper()
		err := a.SetRules([]string{"Bash(ls)"}, []string{"WebSearch", "Bash(git push:*"})
		if want := "Claude Code cannot read the deny rule `Bash(git push:*`. A rule of Claude Code is the name of a tool, alone or with what it applies to in parentheses, such as `Bash(git push:*)`"; err == nil || err.Error() != want {
			t.Errorf("SetRules = %v, want %s", err, want)
		}
		if got, want := fmt.Sprint(layerOf(t, e, 1)["permissions"]), "map[allow:[] deny:["+kept+"]]"; got != want {
			t.Errorf("permissions sent last = %q, want %q", got, want)
		}
	}
	refused("")
	if err := a.SetRules(nil, []string{"WebFetch"}); err != nil {
		t.Fatal(err)
	}
	refused("WebFetch")
}

func TestSearchTools(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	rules := a.Live().Rules
	args := e.state.Info(t, 1).Args
	if i := slices.Index(args, "--allowedTools"); i < 0 || i+1 >= len(args) || args[i+1] != "Grep,Glob" {
		t.Errorf("args %q: want --allowedTools Grep,Glob, which adds Grep and Glob to Claude Code's default tools", args)
	}
	if len(rules.Allow) != 0 || len(rules.Deny) != 0 {
		t.Errorf("the rules = %+v, want none: what the command line allows and denies are not the session's rules", rules)
	}
	if err := a.SetRules([]string{"Grep"}, []string{"Glob"}); err != nil {
		t.Fatal(err)
	}
	rules = a.Live().Rules
	if !slices.Equal(rules.Allow, []string{"Grep"}) || !slices.Equal(rules.Deny, []string{"Glob"}) {
		t.Errorf("the rules = %+v, want the session's own allow of Grep and deny of Glob", rules)
	}
}

func TestContext(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.control("get_context_usage", "c1", `{"totalTokens":1200,"maxTokens":200000,"autoCompactThreshold":180000,"isAutoCompactEnabled":true,
		"categories":[{"name":"System prompt","tokens":1000},{"name":"Messages","tokens":200}],"memoryFiles":[{"path":"/w/CLAUDE.md","type":"Project","tokens":50}]}`)
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	c := a.Live().Context
	if *c.UsedTokens != 1200 || c.WindowTokens != 200000 || *c.AutoCompact.ThresholdTokens != 180000 || !*c.AutoCompact.Enabled ||
		*c.AutoCompact.Running || len(c.Breakdown.GetValues()) != 2 || len(c.MemoryFiles.GetValues()) != 1 || *c.MemoryFiles.Values[0].Tokens != 50 {
		t.Errorf("Context = %+v", c)
	}
}

func TestContextQueryDetail(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.control("get_context_usage", "c1", `{"totalTokens":98,"maxTokens":922000,"autoCompactThreshold":880000,"isAutoCompactEnabled":false,
		"categories":[{"name":"Messages","tokens":98}],"memoryFiles":[{"path":"/project/CLAUDE.md","tokens":19},{"path":"/home/CLAUDE.md"}]}`)
	tr.control("get_context_usage", "c3", `{"maxTokens":200000,"categories":[],"memoryFiles":[]}`)
	tr.control("get_context_usage", "c4", `{"totalTokens":0,"maxTokens":400000}`)
	tr.controlError("get_context_usage", "c5", "no summary")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	a.runs()
	want := &corev1.LiveContext{UsedTokens: ptr(int64(98)), WindowTokens: 922000,
		AutoCompact: &corev1.AutoCompact{ThresholdTokens: ptr(int64(880000)), Enabled: ptr(false), Running: ptr(false)},
		Breakdown:   &corev1.ContextCategoryList{Values: []*corev1.ContextCategory{{Name: "Messages", Tokens: 98}}},
		MemoryFiles: &corev1.MemoryFileList{Values: []*corev1.MemoryFile{{Path: "/project/CLAUDE.md", Tokens: ptr(int64(19))}, {Path: "/home/CLAUDE.md"}}},
	}
	if c := a.Live().Context; !proto.Equal(c, want) {
		t.Fatalf("summary = %v; want %v", c, want)
	}
	want = &corev1.LiveContext{WindowTokens: 200000, AutoCompact: &corev1.AutoCompact{Running: ptr(false)}, Breakdown: &corev1.ContextCategoryList{}, MemoryFiles: &corev1.MemoryFileList{}}
	if c := a.Live().Context; !proto.Equal(c, want) {
		t.Fatalf("summary of an empty conversation = %v; want %v", c, want)
	}
	want = &corev1.LiveContext{UsedTokens: ptr(int64(0)), WindowTokens: 400000, AutoCompact: &corev1.AutoCompact{Running: ptr(false)}}
	if c := a.Live().Context; !proto.Equal(c, want) {
		t.Fatalf("summary without details = %v; want %v", c, want)
	}
	if f, err := a.Facts(ctx(t)); f.Context != nil || err == nil || !strings.Contains(err.Error(), "no summary") {
		t.Fatalf("summary failure = %v, %v", f.Context, err)
	}
	var details []string
	for _, req := range requests(received(t, e, 1), "get_context_usage") {
		details = append(details, fmt.Sprint(req["detail"]))
	}
	if !slices.Equal(details, []string{"summary", "summary", "summary", "summary"}) {
		t.Errorf("get_context_usage details = %v", details)
	}
}

func TestSubagentsFromInitializeAndReload(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{Answers: map[string]json.RawMessage{"control_request/reload_plugins": json.RawMessage(
		`{"plugins":[],"mcpServers":[],"agents":[{"name":"Explore","description":"Searches code","model":"inherit"},{"name":"reviewer","description":""}]}`)}})
	a := e.open(adapter.Launch{})
	got := a.Live().Subagents.GetValues()
	if len(got) != 2 || got[0].Name != "Explore" || *got[0].Description != "Searches code" || got[1].Name != "reviewer" || got[1].Description != nil {
		t.Fatalf("the subagents after initialize = %+v", got)
	}
}

func TestAServerThatDoesNotConnectIsAddedAndEnabled(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	a.runs()
	docs := func(on bool) error {
		return a.Set(func(now *corev1.Config) {
			now.McpServers = []*corev1.MCPServerConfig{{Name: "docs", Kind: string(types.MCPStdio), Command: "node", Args: &corev1.StringList{Values: []string{"/no/such.js"}}, Enabled: on}}
		})["mcpServers.docs"]
	}
	if err := docs(true); err != nil {
		t.Errorf("a new server = %v; the server is there, its state says that it failed", err)
	}
	if err := docs(false); err != nil {
		t.Fatal(err)
	}
	if err := docs(true); err != nil {
		t.Errorf("the server is enabled = %v; its state says that it failed", err)
	}
	if s := serverOf(t, a, "docs"); s.State != string(types.MCPFailed) || s.GetError() != "Connection closed" {
		t.Errorf("the server = %+v", s)
	}
	if err := docs(false); err != nil {
		t.Fatal(err)
	}
	e.write(filepath.Join(e.home, "refuse-mcp_toggle"), "The settings cannot be written")
	if err := docs(true); err == nil || !strings.Contains(err.Error(), "cannot be written") {
		t.Errorf("a server that stays disabled = %v", err)
	}
}

func TestErrorType(t *testing.T) {
	code := func(n int) *int { return &n }
	for _, c := range []struct {
		field  string
		status *int
		want   types.ErrorType
	}{
		{"", code(429), types.ErrorRateLimited},
		{"", code(401), types.ErrorAuthFailed},
		{"", code(403), types.ErrorAuthFailed},
		{"", code(529), types.ErrorModelUnavailable},
		{"unknown", code(400), types.ErrorHarnessFailed},
		{"rate_limit", nil, types.ErrorRateLimited},
		{"server_error", nil, types.ErrorModelUnavailable},
		{"overloaded", nil, types.ErrorModelUnavailable},
		{"authentication_failed", nil, types.ErrorAuthFailed},
		{"billing_error", nil, types.ErrorAuthFailed},
		{"invalid_request", nil, types.ErrorHarnessFailed},
		{"unknown", nil, types.ErrorHarnessFailed},
		{"", nil, types.ErrorHarnessFailed},
	} {
		if got := errorType(c.field, c.status); got != c.want {
			t.Errorf("errorType(%q, %v) = %s, want %s", c.field, c.status, got, c.want)
		}
	}
}

func TestSkills(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	a.runs()
	add := func(name string, on bool, files map[string][]byte) error {
		return a.Set(func(now *corev1.Config) { now.Skills = []*corev1.SkillConfig{{Name: name, Files: files, Enabled: on}} })["skills."+name]
	}
	review := map[string][]byte{"SKILL.md": []byte("---\nname: review\ndescription: Review code\n---\nbody"), "ref/a.txt": []byte("a")}
	for _, on := range []bool{true, false} {
		if err := add("review", on, review); err != nil {
			t.Fatal(err)
		}
	}
	skills := a.Live().Skills.GetValues()
	if len(skills) != 2 || skills[0].Name != "review" || skills[0].Enabled || skills[0].GetScope() != string(types.ScopeHome) ||
		skills[1].Name != "builtin-one" || !skills[1].Enabled {
		t.Errorf("the skills = %+v", skills)
	}
	if data, err := os.ReadFile(filepath.Join(e.home, "skills", "review", "ref", "a.txt")); string(data) != "a" {
		t.Errorf("the file beside its SKILL.md is %q, %v", data, err)
	}
	if err := add("../x", true, map[string][]byte{"SKILL.md": nil}); err == nil {
		t.Error("a skill name with a path was accepted")
	}
}

// TestWorkflowAgents follows a workflow as Claude Code 2.1.300 reports it:
// each task_progress lists all its phases and agents.
func TestWorkflowAgents(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"wf1","tool_use_id":"toolu_W","description":"Write the spec","task_type":"local_workflow","workflow_name":"spec","prompt":"export const meta = {}"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Draft: writer","usage":{"total_tokens":120,"tool_uses":0,"duration_ms":1},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Draft"},{"type":"workflow_phase","index":2,"title":"Review"},` +
		`{"type":"workflow_agent","index":1,"label":"writer","phaseIndex":1,"phaseTitle":"Draft","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"start","startedAt":1796535836000,"promptPreview":"write it","tokens":120}]}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"Review: critic","usage":{"total_tokens":300,"tool_uses":1,"duration_ms":9},"workflow_progress":[` +
		`{"type":"workflow_phase","index":1,"title":"Draft"},{"type":"workflow_phase","index":2,"title":"Review"},` +
		`{"type":"workflow_agent","index":1,"label":"writer","phaseIndex":1,"phaseTitle":"Draft","agentId":"wa1","agentType":"general-purpose","model":"claude-haiku-5-5","state":"done","startedAt":1796535836000,"promptPreview":"write it","tokens":200,"durationMs":6978,"resultPreview":"written"},` +
		`{"type":"workflow_agent","index":2,"label":"critic","phaseIndex":2,"phaseTitle":"Review","agentId":"wa2","model":"claude-haiku-5-5","state":"error","startedAt":1796535843000,"promptPreview":"check it","tokens":100,"durationMs":1000,"error":"API error"}]}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"wf1","patch":{"status":"completed","end_time":1796535859342}}`)
	output := filepath.Join(e.work, "wf1.output")
	os.WriteFile(output, []byte(`{"summary":"Write the spec","agentCount":2,"logs":[],"result":{"a":"written","b":null},"workflowProgress":[],"totalTokens":300,"totalToolCalls":1}`), 0o644)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"wf1","tool_use_id":"toolu_W","status":"completed","output_file":` + strconv.Quote(output) + `,"summary":"Dynamic workflow \"Write the spec\" completed","usage":{"total_tokens":300,"tool_uses":1,"duration_ms":23000}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	session := a.conversation()
	dir := filepath.Join(e.home, "projects", EncodeWorkDir(resolve(e.work)), session, "subagents", "workflows", "wf_1")
	os.MkdirAll(dir, 0o755)
	spec := filepath.Join(e.work, "spec.md")
	os.WriteFile(filepath.Join(dir, "agent-wa1.jsonl"), []byte(
		`{"type":"assistant","uuid":"w0","isSidechain":true,"agentId":"wa1","message":{"id":"msg_w0","content":[{"type":"tool_use","id":"toolu_WW","name":"Write","input":{"file_path":`+strconv.Quote(spec)+`,"content":"x"}}]}}`+"\n"+
			`{"type":"user","uuid":"w0r","isSidechain":true,"agentId":"wa1","message":{"role":"user","content":[{"tool_use_id":"toolu_WW","type":"tool_result","content":"File created successfully at: `+spec+`"}]},"toolUseResult":{"type":"create","filePath":`+strconv.Quote(spec)+`,"content":"x","structuredPatch":[],"originalFile":null,"userModified":false}}`+"\n"+
			`{"type":"assistant","uuid":"w1","message":{"id":"msg_w","content":[{"type":"text","text":"written"}]}}`+"\n"), 0o644)
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the workflow's end", on[threadEnded]("wf1"))
	started := a.Wait("", on[threadStarted]("wa1")).Data.(threadStarted)
	if started.Kind != string(types.ThreadWorkflowAgent) || *started.ParentThreadId != "wf1" || started.SpawnedBy != nil ||
		*started.AgentType != "general-purpose" || *started.Description != "writer" || *started.Prompt != "write it" {
		t.Errorf("workflow agent ThreadStarted = %+v", started)
	}
	write := a.Wait("the workflow agent's Write result", func(ev adapter.Event) bool {
		e, ok := ev.Data.(created)
		return ok && ev.ThreadID == "wa1" && e.Message.Kind == string(types.KindAssistantToolResult)
	}).Data.(created).Message.GetToolResult()
	want := `{"type":"create","filePath":` + strconv.Quote(spec) + `,"content":"x","structuredPatch":[],"originalFile":null,"userModified":false}`
	if raw(write.GetReport()) != sorted(want) || write.GetOutput().GetStringValue() != "File created successfully at: "+spec {
		t.Errorf("workflow agent Write result = %s, want report %s", write, want)
	}
	ended := map[string]types.Outcome{}
	for _, ev := range a.All() {
		if e, ok := ev.Data.(threadEnded); ok {
			ended[ev.ThreadID] = types.Outcome(e.Outcome)
		}
	}
	if ended["wa1"] != types.OutcomeCompleted || ended["wa2"] != types.OutcomeFailed || ended["wf1"] != types.OutcomeCompleted {
		t.Errorf("ThreadEnded outcomes = %v", ended)
	}
	for _, ev := range a.All() {
		if isFailed(ev) && (ev.ThreadID != "wa2" || failure(ev) != types.TurnError{Type: types.ErrorHarnessFailed, Message: "API error"}) {
			t.Errorf("TurnFailed = %+v, want wa2's with the error of its progress entry", ev)
		}
	}
	workflow := a.Wait("", on[threadStarted]("wf1")).Data.(threadStarted)
	if workflow.GetAgentType() != "spec" || workflow.GetDescription() != "Write the spec" {
		t.Errorf("workflow ThreadStarted = %+v", workflow)
	}
	if second := a.Wait("", on[threadStarted]("wa2")).Data.(threadStarted); second.AgentType != nil {
		t.Errorf("second agent's ThreadStarted = %+v, want no agent type", second)
	}
	for _, th := range []*corev1.LiveThread{
		{Id: "wf1", TotalTokens: ptr(int64(300)), Result: ptr(`{"a":"written","b":null}`),
			Phases: &corev1.WorkflowPhaseList{Values: []*corev1.WorkflowPhase{{Index: 1, Title: "Draft"}, {Index: 2, Title: "Review"}}}},
		{Id: "wa1", Model: ptr("claude-haiku-5-5"), Phase: ptr(int64(1)), TotalTokens: ptr(int64(200)), Result: ptr("written")},
		{Id: "wa2", Model: ptr("claude-haiku-5-5"), Phase: ptr(int64(2)), TotalTokens: ptr(int64(100)), Error: ptr("API error")},
	} {
		if got := a.Thread(th.Id); !proto.Equal(got, th) {
			t.Errorf("%s is %v, want %v", th.Id, got, th)
		}
	}
}

// TestWorkflowStop: stop_task stops a whole workflow, and Claude Code then
// reports no last state for its running agents; it has no request that
// stops one agent.
func TestWorkflowStop(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"wf1","tool_use_id":"toolu_W","description":"spec","task_type":"local_workflow","workflow_name":"spec"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"x","workflow_progress":[` +
		`{"type":"workflow_agent","label":"a","agentId":"wa1","state":"done","resultPreview":"ok"},{"type":"workflow_agent","label":"b","agentId":"wa2","state":"progress"}]}`)
	tr.send(`{"type":"control_request","request_id":"t1","request":{"subtype":"stop_task"}}`)
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"t1","response":{}}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"wf1","patch":{"status":"killed","end_time":1796536021362}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"wf1","tool_use_id":"toolu_W","status":"stopped","summary":"Dynamic workflow \"spec\" stopped"}`)
	tr.recv(`{"type":"system","subtype":"task_progress","task_id":"wf1","description":"x","workflow_progress":[{"type":"workflow_agent","label":"c","agentId":"wa3","state":"start"}]}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the running agent", on[threadStarted]("wa2"))
	if err := a.StopThread(ctx(t), "wa2"); !errors.Is(err, types.ErrUnsupported) {
		t.Errorf("StopThread on a workflow agent = %v, want ErrUnsupported", err)
	}
	if err := a.StopThread(ctx(t), "wf1"); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	ended := map[string]types.Outcome{}
	for _, ev := range a.All() {
		if e, ok := ev.Data.(threadEnded); ok {
			if _, seen := ended["wf1"]; seen {
				t.Errorf("%s ended after its workflow", ev.ThreadID)
			}
			ended[ev.ThreadID] = types.Outcome(e.Outcome)
		}
	}
	if ended["wa1"] != types.OutcomeCompleted || ended["wa2"] != types.OutcomeStopped || ended["wf1"] != types.OutcomeStopped {
		t.Errorf("ThreadEnded outcomes = %v", ended)
	}
	if threads := a.Works().Threads; len(threads) != 4 {
		t.Errorf("Threads = %+v, want main, the workflow and its two agents", threads)
	}
	stops := requests(received(t, e, 1), "stop_task")
	if len(stops) != 1 || stops[0]["task_id"] != "wf1" {
		t.Errorf("stop_task requests = %v", stops)
	}
}

// TestTaskOutput: a running shell or monitor carries the output
// get_task_output answers with; an ended one, the end of the file its
// task_notification names, and a shell its exit code.
func TestTaskOutput(t *testing.T) {
	e := newEnv(t)
	file := filepath.Join(t.TempDir(), "b1.output")
	if err := os.WriteFile(file, []byte("x"+strings.Repeat("é", 5000)+"z"), 0o644); err != nil {
		t.Fatal(err)
	}
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[` +
		`{"type":"tool_use","id":"toolu_B","name":"Bash","input":{"command":"./run.sh","run_in_background":true}},` +
		`{"type":"tool_use","id":"toolu_M","name":"Monitor","input":{"command":"tail -f log","description":"watch"}},` +
		`{"type":"tool_use","id":"toolu_C","name":"Bash","input":{"command":"sleep 1","run_in_background":true}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"b1","tool_use_id":"toolu_B","description":"run it","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"m1","tool_use_id":"toolu_M","description":"watch","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"b2","tool_use_id":"toolu_C","description":"nap","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.control("get_task_output", "o1", `{"output":"line 1\nerr 1\n","total_bytes":13,"truncated":false}`)
	tr.control("get_task_output", "o2", `{"output":"event-1\n","total_bytes":8,"truncated":false}`)
	tr.control("get_task_output", "o3", `{"output":"","total_bytes":0,"truncated":false}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"b1","patch":{"status":"failed","end_time":1796536015911}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"b1","tool_use_id":"toolu_B","status":"failed","output_file":"` + file + `","summary":"Background command \"run it\" failed with exit code 3"}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"m1","patch":{"status":"killed","end_time":1796536016000}}`)
	tr.recv(`{"type":"system","subtype":"task_notification","task_id":"m1","tool_use_id":"toolu_M","status":"stopped","output_file":"/no/such/file","summary":"watch"}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"b2","patch":{"status":"completed","end_time":1796536017000}}`)
	tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the last TaskStarted", func(ev adapter.Event) bool {
		e, ok := ev.Data.(taskStarted)
		return ok && e.TaskId == "b2"
	})
	kinds := map[string]string{}
	for _, d := range adaptertest.OfType[taskStarted](a.All()) {
		kinds[d.TaskId] = d.Kind
	}
	if want := map[string]string{"b1": "shell", "m1": "monitor", "b2": "shell"}; !maps.Equal(kinds, want) {
		t.Errorf("the tasks are %v, want %v", kinds, want)
	}
	tasks := a.Works().Tasks
	if len(tasks) != 3 {
		t.Fatalf("running Tasks = %+v", tasks)
	}
	var texts []string
	for _, tk := range tasks {
		if tk.Output == nil {
			t.Fatalf("running task %s without output", tk.Id)
		}
		texts = append(texts, tk.Output.Text)
	}
	if slices.Sort(texts); !slices.Equal(texts, []string{"", "event-1\n", "line 1\nerr 1\n"}) {
		t.Errorf("running outputs = %q", texts)
	}
	a.Wait("the turn's end", mainTurnEnded)
	ends := map[string]taskEnded{}
	for _, ev := range a.All() {
		if e, ok := ev.Data.(taskEnded); ok {
			ends[e.TaskId] = e
		}
	}
	want := &corev1.TaskOutput{Text: strings.Repeat("é", 4095) + "z", TotalBytes: 10002, Truncated: true}
	if b1 := ends["b1"]; b1.Outcome != string(types.OutcomeFailed) || *b1.ExitCode != 3 || !proto.Equal(b1.Output, want) {
		t.Errorf("shell TaskEnded = %+v", b1)
	}
	if m1 := ends["m1"]; m1.Outcome != string(types.OutcomeStopped) || m1.ExitCode != nil || m1.Output != nil {
		t.Errorf("monitor TaskEnded = %+v", m1)
	}
	if b2 := ends["b2"]; b2.Outcome != string(types.OutcomeCompleted) || b2.ExitCode != nil || b2.Output != nil {
		t.Errorf("TaskEnded without a notification = %+v", b2)
	}
	if tasks := a.Works().Tasks; len(tasks) != 0 {
		t.Errorf("Tasks after their ends = %+v", tasks)
	}
	var ids []string
	for _, r := range requests(received(t, e, 1), "get_task_output") {
		ids = append(ids, r["task_id"].(string))
	}
	if slices.Sort(ids); !slices.Equal(ids, []string{"b1", "b2", "m1"}) {
		t.Errorf("get_task_output requests for %v", ids)
	}
}

// TestLostAfterOpenIsFixed: once opened with a harness session id, a
// conversation whose transcript disappears keeps failing with
// ErrConversationLost; the adapter never switches to a new conversation.
func TestLostAfterOpenIsFixed(t *testing.T) {
	e := newEnv(t)
	path := e.writeTranscript("sess-1", `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
	e.process(nil, fakeharness.Invocation{})
	sess := "sess-1"
	a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: &sess}, &corev1.Config{})
	p := a.runs()
	p.Kill()
	<-p.Done()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := a.StartTurn(text(fmt.Sprint("m", i), "hi")); !errors.Is(err, types.ErrConversationLost) {
			t.Fatalf("StartTurn %d: %v, want ErrConversationLost", i, err)
		}
	}
	if got := deref(a.Options.Conversation); got != "sess-1" {
		t.Errorf("session = %q, want sess-1", got)
	}
	for _, ev := range a.All() {
		if on[threadStarted](types.MainThreadID)(ev) {
			t.Errorf("main ThreadStarted after lost: %+v", ev)
		}
	}
}

func TestATranscriptWithoutAConversation(t *testing.T) {
	var tr traffic
	tr.recv(`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"@SESSION_ID@","errors":["No conversation found with session ID: @SESSION_ID@"],"startup_failure_reason":"resume_target_not_found"}`)
	e := newEnv(t)
	e.process(tr, fakeharness.Invocation{CrashAfter: &fakeharness.Crash{Lines: 1, ExitCode: 1, Stderr: "No conversation found"}})
	e.findsNoConversation(e.launch(adapter.Launch{}))
}

// findsNoConversation opens what a Claude Code leaves that is killed right after it took the first message.
func (e *env) findsNoConversation(l adaptercore.Launch) {
	e.t.Helper()
	id := "00000000-0000-4000-8000-000000000000"
	e.writeTranscript(id, `{"type":"api-request-route","sessionId":"`+id+`"}`)
	s := sessionOf(e.t, e, l, adapter.Options{Conversation: &id}, &corev1.Config{})
	if _, err := s.Settle(); !errors.Is(err, types.ErrConversationLost) || !strings.Contains(err.Error(), "No conversation found") {
		e.t.Errorf("Open = %v, want ErrConversationLost with the words of Claude Code", err)
	}
}

func TestToolServerConfigAndReconnect(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.control("mcp_status", "c1", `{"mcpServers":[{"name":"paddock","status":"failed","error":"connection refused"}]}`)
	tr.control("mcp_reconnect", "c2", `{}`)
	tr.sendUser("msg_01")
	tr.init()
	tr.echo("msg_01")
	tr.result("success", "msg_01")
	tr.control("mcp_status", "c3", `{"mcpServers":[{"name":"paddock","status":"connected"}]}`)
	tr.sendUser("msg_02")
	tr.init()
	tr.echo("msg_02")
	tr.result("success", "msg_02")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{ToolServer: &adapter.ToolServer{Name: "paddock", URL: "http://127.0.0.1:7781/mcp/ses_1", Token: "tok"}})
	for _, id := range []string{"msg_01", "msg_02"} {
		if err := a.StartTurn(text(id, "hi")); err != nil {
			t.Fatal(err)
		}
		a.Wait("the turn's end", mainTurnEnded)
	}
	reconnects := requests(received(t, e, 1), "mcp_reconnect")
	if len(reconnects) != 1 || reconnects[0]["serverName"] != "paddock" {
		t.Fatalf("mcp_reconnect requests %v", reconnects)
	}
	args := e.state.Info(t, 1).Args
	i := slices.Index(args, "--mcp-config")
	if i < 0 {
		t.Fatalf("args %q lack --mcp-config", args)
	}
	data, err := os.ReadFile(args[i+1])
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	json.Unmarshal(data, &cfg)
	s := cfg.MCPServers["paddock"]
	if s.Type != "http" || s.URL != "http://127.0.0.1:7781/mcp/ses_1" || s.Headers["Authorization"] != "Bearer tok" {
		t.Fatalf("tool server config %s", data)
	}
}

func TestModelEndpointEnv(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "sandbox-credential",
		Models: map[string]adapter.ModelInfo{
			"claude-opus-5-5":  {Efforts: types.Efforts, Fast: true},
			"claude-haiku-5-5": {Efforts: []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh}},
		}}})
	env := a.Env()
	if _, ok := env[authTokenKey]; ok || env[baseURLKey] != "http://models.local" {
		t.Errorf("Env holds the token or lacks the base URL: token present=%v, base URL %q", ok, env[baseURLKey])
	}
	for _, k := range []string{baseURLKey, authTokenKey, capabilitiesKey, skipOrgCheckKey} {
		for _, v := range []string{"other", ""} {
			if err := a.SetEnv(map[string]string{k: v}); err == nil {
				t.Errorf("SetEnv %s = %q was accepted", k, v)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, "settings.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("settings.json: %v; the endpoint and its token are for the process alone", err)
	}
	got := e.state.Info(t, 1).Env
	if got[baseURLKey] != "http://models.local" || got[authTokenKey] != "sandbox-credential" {
		t.Error("the process does not have the endpoint")
	}
	want := "claude-haiku-5-5=effort,-xhigh_effort,-max_effort,-fast_mode;claude-opus-5-5=effort,xhigh_effort,max_effort,fast_mode"
	if got[capabilitiesKey] != want || got[skipOrgCheckKey] != "1" {
		t.Errorf("env %s = %v, %s = %v; want %s and 1", capabilitiesKey, got[capabilitiesKey], skipOrgCheckKey, got[skipOrgCheckKey], want)
	}
}

// checkLaunchLimits looks at what a process has when it is open.
func checkLaunchLimits(t *testing.T, e *env, process int, window, output string, probe bool) {
	t.Helper()
	args := e.state.Info(t, process).Args
	i := slices.Index(args, "--settings")
	if i < 0 || i+1 >= len(args) || slices.Contains(args[i+1:], "--settings") {
		t.Fatal("expected exactly one inline settings object")
	}
	got := layerOf(t, e, process)
	if want := (map[string]any{maxContextKey: window, maxOutputKey: output, memoryOffKey: "1", timersOffKey: "1"}); !reflect.DeepEqual(got["env"], want) ||
		got["disableAllHooks"] != nil != probe || slices.Contains(args, "--strict-mcp-config") != probe {
		t.Errorf("launch settings %v, want the env %v", got, want)
	}
}

func TestModelEndpointLimits(t *testing.T) {
	e := newEnv(t)
	changes := []struct{ model, window, output string }{
		{"g/gpt-large", "1048576", "32768"},
		{"small", "64000", "4096"},
		{"house", "", ""},
		{"claude-opus-5-5", "700000", "128000"},
		{"gpt-5.5", "1050000", "128000"},
		{"unlisted", "", ""},
	}
	e.process(nil, fakeharness.Invocation{})
	policy := `{"gpt-5.5":{"effortLevel":"high","autoCompactWindow":300000},"unlisted":{"autoCompactWindow":1048576}}`
	stale := `{"modelSettings":` + policy + `,"env":{"CLAUDE_CODE_MAX_CONTEXT_TOKENS":"1050000","CLAUDE_CODE_MAX_OUTPUT_TOKENS":"128000"}}`
	if err := os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	a := e.openWith(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t", Models: map[string]adapter.ModelInfo{
		"claude-opus-5-5": {Protocol: "anthropic", ContextWindow: 1_000_000, MaxInputTokens: 700_000, MaxOutputTokens: 128_000},
		"gpt-5.5":         {Protocol: "anthropic", ContextWindow: 1_050_000, MaxOutputTokens: 128_000},
		"g/gpt-large":     {Protocol: "anthropic", ContextWindow: 1_048_576, MaxOutputTokens: 32_768},
		"small":           {Protocol: "anthropic", ContextWindow: 64_000, MaxInputTokens: 90_000, MaxOutputTokens: 4_096},
		"house":           {Protocol: "anthropic"},
		"bad":             {Protocol: "anthropic", ContextWindow: 1_048_576, MaxOutputTokens: 32_768},
	}}}, adapter.Options{}, &corev1.Config{Model: ptr("unlisted")})
	a.runs()
	checkLaunchLimits(t, e, 1, "", "", false)
	for _, c := range changes {
		if err := a.SetModel(c.model); err != nil {
			t.Fatal(err)
		}
		checkLaunchLimits(t, e, 1, c.window, c.output, false)
	}
	if err := a.SetModel("bad"); err == nil {
		t.Fatal("a refused model was set")
	}
	checkLaunchLimits(t, e, 1, "", "", false)
	if env := settingsDoc(t, e)["env"].(map[string]any); env[maxContextKey] != "1050000" || env[maxOutputKey] != "128000" {
		t.Error("model limits rewrote existing settings")
	}
	var models []string
	for _, r := range requests(received(t, e, 1), "set_model") {
		models = append(models, r["model"].(string))
	}
	if want := []string{"g/gpt-large", "small", "house", "claude-opus-5-5", "gpt-5.5", "unlisted", "bad"}; !slices.Equal(models, want) {
		t.Errorf("the models set are %q, want %q", models, want)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(policy), &want); err != nil {
		t.Fatal(err)
	}
	if got := settingsDoc(t, e)["modelSettings"]; !reflect.DeepEqual(got, want) {
		t.Errorf("modelSettings = %v, want %v", got, want)
	}
	for _, k := range []string{maxContextKey, maxOutputKey} {
		if err := a.SetEnv(map[string]string{k: ""}); err == nil {
			t.Errorf("SetEnv %s was accepted", k)
		}
	}
}

func TestModelEndpointLimitsOnResumeAndRestart(t *testing.T) {
	e := newEnv(t)
	sess := "sess-1"
	e.writeTranscript(sess, `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
	e.process(nil, fakeharness.Invocation{})
	e.process(nil, fakeharness.Invocation{})
	stale := func() {
		if err := os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(`{"env":{"CLAUDE_CODE_MAX_CONTEXT_TOKENS":"1048576","CLAUDE_CODE_MAX_OUTPUT_TOKENS":"32768"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stale()
	a := e.openWith(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t", Models: map[string]adapter.ModelInfo{
		"large": {Protocol: "anthropic", ContextWindow: 1_048_576, MaxOutputTokens: 32_768},
		"small": {Protocol: "anthropic", ContextWindow: 160_000, MaxInputTokens: 128_000, MaxOutputTokens: 8_192},
	}}}, adapter.Options{Conversation: &sess}, &corev1.Config{Model: ptr("unlisted")})
	p := a.runs()
	checkLaunchLimits(t, e, 1, "", "", false)
	if err := a.SetModel("small"); err != nil {
		t.Fatal(err)
	}
	p.Kill()
	<-p.Done()
	stale()
	a.runs()
	checkLaunchLimits(t, e, 2, "128000", "8192", false)
}

func TestIndependentInputLimit(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	policy := `{"modelSettings":{"A":{"autoCompactWindow":310000}},"env":{"OTHER":"private-marker"}}`
	if err := os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	a := e.openWith(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "private-token", Models: map[string]adapter.ModelInfo{
		"A":   {Protocol: "anthropic", ContextWindow: 1_050_000, MaxInputTokens: 922_000, MaxOutputTokens: 128_000},
		"B":   {Protocol: "anthropic", MaxInputTokens: 64_000, MaxOutputTokens: 4_096},
		"bad": {Protocol: "anthropic", MaxInputTokens: 64_000, MaxOutputTokens: 4_096},
	}}}, adapter.Options{Probe: true}, &corev1.Config{Model: ptr("A")})
	a.runs()
	checkLaunchLimits(t, e, 1, "922000", "128000", true)
	set := func(ours map[string]string, want any) {
		t.Helper()
		if err := a.SetEnv(ours); err != nil {
			t.Fatal(err)
		}
		doc := settingsDoc(t, e)
		env := doc["env"].(map[string]any)
		if env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] != want || env["OTHER"] != "private-marker" || env[maxContextKey] != nil || env[maxOutputKey] != nil {
			t.Error("unexpected settings env")
		}
		if got := doc["modelSettings"].(map[string]any)["A"].(map[string]any)["autoCompactWindow"]; got != float64(310000) {
			t.Errorf("user compaction window changed to %v", got)
		}
	}
	set(map[string]string{compactKey: "230000"}, "230000")
	set(map[string]string{compactKey: "980000"}, "980000")
	checkLaunchLimits(t, e, 1, "922000", "128000", true)
	for _, m := range []struct{ name, window, output string }{{"B", "64000", "4096"}, {"A", "922000", "128000"}} {
		if err := a.SetModel(m.name); err != nil {
			t.Fatal(err)
		}
		checkLaunchLimits(t, e, 1, m.window, m.output, true)
	}
	if err := a.SetModel("bad"); err == nil {
		t.Fatal("expected a refused switch")
	}
	checkLaunchLimits(t, e, 1, "922000", "128000", true)
	set(nil, nil)
	if env := variablesOf(t, e); env[compactKey] != "" || env[maxContextKey] != "922000" {
		t.Errorf("the process has %s=%v, %s=%v; the variable that is given up goes back to the sandbox's own, which has none",
			compactKey, env[compactKey], maxContextKey, env[maxContextKey])
	}
	checkLaunchLimits(t, e, 1, "922000", "128000", true)
}

func TestModelLimitControlErrors(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t"}})
	a.runs()
	refuse := filepath.Join(e.home, "refuse-apply_flag_settings")
	e.write(refuse, "limits rejected")
	if err := a.fails(func(now *corev1.Config) { now.Model = ptr("B") }); err == nil || !strings.Contains(err.Error(), "limits rejected") {
		t.Fatalf("setting limits: %v", err)
	}
	os.Remove(refuse)
	if err := a.SetEnv(map[string]string{"EXISTING": "original"}); err != nil {
		t.Fatal(err)
	}
	before := settingsDoc(t, e)
	e.write(refuse, "refresh rejected")
	if err := a.fails(func(now *corev1.Config) { now.Env = map[string]string{compactKey: "230000", "NEW_VAR": "value"} }); err == nil ||
		!strings.Contains(err.Error(), "refresh rejected") {
		t.Fatalf("refreshing limits: %v", err)
	}
	os.Remove(refuse)
	a.runs()
	if !reflect.DeepEqual(settingsDoc(t, e), before) {
		t.Error("failed refresh left the environment patch in the settings file")
	}
	if env := a.Env(); env["NEW_VAR"] != "" || env["EXISTING"] != "original" {
		t.Errorf("NEW_VAR is %q and EXISTING %q after the failed refresh", env["NEW_VAR"], env["EXISTING"])
	}
}

func TestOpenRemovesStaleAuthTokenFromSettings(t *testing.T) {
	e := newEnv(t)
	stale := `{"model":"claude-opus-5-5","env":{"ANTHROPIC_AUTH_TOKEN":"stale-credential","ANTHROPIC_BASE_URL":"http://elsewhere","KEEP_ME":"v"}}`
	if err := os.WriteFile(filepath.Join(e.home, "settings.json"), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	e.process(nil, fakeharness.Invocation{})
	a := e.open(adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "sandbox-credential"}})
	a.runs()
	doc := settingsDoc(t, e)
	env := doc["env"].(map[string]any)
	if env[authTokenKey] != nil || env[baseURLKey] != nil {
		t.Errorf("settings.json env still holds %s or %s", authTokenKey, baseURLKey)
	}
	if env["KEEP_ME"] != "v" || doc["model"] != "claude-opus-5-5" {
		t.Errorf("settings.json has KEEP_ME=%v and model %v", env["KEEP_ME"], doc["model"])
	}
}

func TestMCPServerKinds(t *testing.T) {
	cases := map[string]string{
		`{"name":"a","status":"connected","config":{"command":"x","args":["y"]}}`:                   "stdio",
		`{"name":"a","status":"connected","config":{"type":"stdio","command":"x"}}`:                 "stdio",
		`{"name":"a","status":"connected","config":{"type":"http","url":"https://h","headers":{}}}`: "http",
		`{"name":"a","status":"connected","config":{"type":"sse","url":"https://h"}}`:               "",
		`{"name":"a","status":"connected","config":{"type":"sdk"}}`:                                 "",
		`{"name":"a","status":"connected"}`:                                                         "",
	}
	for raw, want := range cases {
		var s mcpStatus
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		got := (&Adapter{}).servers([]mcpStatus{s}).Values[0]
		switch want {
		case "stdio":
			if got.Kind == nil || *got.Kind != string(types.MCPStdio) || got.Command == nil || got.Url != nil {
				t.Fatalf("%s: %+v", raw, got)
			}
		case "http":
			if got.Kind == nil || *got.Kind != string(types.MCPHTTP) || got.Url == nil || got.Command != nil {
				t.Fatalf("%s: %+v", raw, got)
			}
		default:
			if got.Kind != nil || got.Url != nil || got.Headers != nil || got.Command != nil || got.Args != nil || got.Env != nil {
				t.Fatalf("%s: %+v", raw, got)
			}
		}
	}
}

// Effort and fast mode are checked against what paddock says of the model,
// applied with apply_flag_settings, and applied again when a new process
// starts; a model without fast mode runs at standard speed.
func TestEffortAndSpeed(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	e.process(nil, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{Model: models}, adapter.Options{}, &corev1.Config{Model: ptr("claude-opus-5-5")})
	if err := a.SetEffort(types.EffortMax); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSpeed(types.SpeedFast); err != nil {
		t.Fatal(err)
	}
	if v := a.Live().GetSpeed(); v != string(types.SpeedFast) {
		t.Errorf("the speed on opus with fast mode = %q", v)
	}
	if l := layerOf(t, e, 1); l["effortLevel"] != "max" || l["fastMode"] != true {
		t.Errorf("the process has effort %v and fast mode %v", l["effortLevel"], l["fastMode"])
	}
	if err := a.SetModel("claude-haiku-5-5"); err != nil {
		t.Fatal(err)
	}
	if v := a.Live().GetSpeed(); v != string(types.SpeedStandard) {
		t.Errorf("the speed on haiku = %q", v)
	}
	if err := a.SetSpeed(types.SpeedFast); err == nil {
		t.Error("SetSpeed(fast) on haiku = nil")
	}
	if err := a.SetEffort(types.EffortMax); err == nil {
		t.Error("SetEffort(max) on haiku = nil")
	}
	a.kill()
	a.runs()
	if got := a.Live().GetEffort(); got != string(types.EffortHigh) {
		t.Errorf("the effort = %q", got)
	}
	if l := layerOf(t, e, 2); l["effortLevel"] != "max" || l["fastMode"] != nil {
		t.Errorf("the next process has effort %v and fast mode %v", l["effortLevel"], l["fastMode"])
	}
}

// A model set after the process started, such as a name served through the
// model endpoint, has the effort and speed that paddock says of it.
func TestEffortOfAModelSetLater(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{Model: models}, adapter.Options{}, &corev1.Config{Model: ptr("claude-haiku-5-5")})
	a.runs()
	if err := a.SetModel("claude-sonnet-5-5"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEffort(types.EffortXHigh); err != nil {
		t.Fatalf("SetEffort(xhigh) on a model set later = %v", err)
	}
	if err := a.SetSpeed(types.SpeedFast); err == nil || !strings.Contains(err.Error(), "no fast mode") {
		t.Errorf("SetSpeed(fast) on a model without fast mode = %v", err)
	}
}

func TestQueryBeforeTurnStartsNoConversation(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	p := a.runs()
	a.Works()
	for _, ev := range a.All() {
		if _, ok := ev.Data.(threadStarted); ok {
			t.Errorf("ThreadStarted from a process that ran no turn: %+v", ev)
		}
	}
	p.Kill()
	<-p.Done()
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	id := flag(e.state.Info(t, 2).Args, "--session-id")
	if id == "" || flag(e.state.Info(t, 1).Args, "--session-id") == "" {
		t.Fatalf("args %q then %q: want --session-id twice", e.state.Info(t, 1).Args, e.state.Info(t, 2).Args)
	}
	var starts []threadStarted
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case threadStarted:
			starts = append(starts, e)
		case turnStarted:
			if len(starts) == 0 {
				t.Error("TurnStarted before the main ThreadStarted")
			}
		}
	}
	if len(starts) != 1 || *starts[0].HarnessSessionId != id {
		t.Errorf("ThreadStarted %+v, want one with session %s", starts, id)
	}
}

func TestLostAfterFirstTurnIsFixed(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	path := e.writeTranscript(a.conversation(), `{}`)
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	session := a.conversation()
	a.kill()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := a.StartTurn(text(fmt.Sprint("m", i+2), "hi")); !errors.Is(err, types.ErrConversationLost) {
			t.Fatalf("StartTurn %d: %v, want ErrConversationLost", i, err)
		}
	}
	if got := deref(a.Options.Conversation); got != session {
		t.Errorf("session = %q, want %q: a conversation that exists is never replaced", got, session)
	}
}

// TestMonitorExpired: a Monitor that Claude Code no longer lists ends
// stopped; a Monitor event does not end its task.
func TestMonitorExpired(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[` +
		`{"type":"tool_use","id":"toolu_M","name":"Monitor","input":{"command":"tail -f a","description":"watch a"}},` +
		`{"type":"tool_use","id":"toolu_N","name":"Monitor","input":{"command":"tail -f b","description":"watch b"}},` +
		`{"type":"tool_use","id":"toolu_O","name":"Monitor","input":{"command":"tail -f c","description":"watch c"}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"mon1","tool_use_id":"toolu_M","description":"watch a","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"mon2","tool_use_id":"toolu_N","description":"watch b","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"mon3","tool_use_id":"toolu_O","description":"watch c","is_backgrounded":true,"task_type":"local_bash"}`)
	tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"mon1","task_type":"local_bash"},{"task_id":"mon2","task_type":"local_bash"},{"task_id":"mon3","task_type":"local_bash"}]}`)
	tr.recv(`{"type":"user","uuid":"n1","isReplay":true,"parent_tool_use_id":null,"message":{"role":"user","content":[` +
		`{"type":"text","text":"<task-notification>\n<task-id>mon2</task-id>\n<summary>Monitor event: \"watch b\"</summary>\n<event>line 1</event>\n</task-notification>"},` +
		`{"type":"text","text":"<task-notification>\n<task-id>mon3</task-id>\n<summary>Monitor event: \"watch c\"</summary>\n<event>[Monitor timed out after 1h.]</event>\n</task-notification>"}]}}`)
	tr.recv(`{"type":"user","uuid":"n2","isReplay":true,"parent_tool_use_id":null,"message":{"role":"user","content":"<task-notification>\n<task-id>mon1</task-id>\n<summary>Monitor event: \"watch a\"</summary>\n<event>[Monitor expired after 30m with no events delivered. Re-arm it if you still need the watch — and widen the filter if silence was unexpected.]</event>\n</task-notification>"}}`)
	tr.recv(`{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"mon2","task_type":"local_bash"}]}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "hi")); err != nil {
		t.Fatal(err)
	}
	a.Wait("the turn's end", mainTurnEnded)
	ends := map[string]types.Outcome{}
	for _, ev := range a.All() {
		if e, ok := ev.Data.(taskEnded); ok {
			ends[e.TaskId] = types.Outcome(e.Outcome)
		}
	}
	if !maps.Equal(ends, map[string]types.Outcome{"mon1": types.OutcomeStopped, "mon3": types.OutcomeStopped}) {
		t.Errorf("TaskEnded = %v, want mon1 and mon3 stopped", ends)
	}
}

// TestChildThreadsUnlisted: a background thread that background_tasks_changed
// does not list ends stopped, with the threads under it, and with the main
// turn ends a thread under no background thread. A line from an ended thread
// changes nothing, and a thread whose parent_task_id names a thread never
// seen is kept.
func TestChildThreadsUnlisted(t *testing.T) {
	const (
		result = "result"
		listBg = `{"type":"system","subtype":"background_tasks_changed","tasks":[{"task_id":"bg1","task_type":"local_agent"}]}`
		none   = `{"type":"system","subtype":"background_tasks_changed","tasks":[]}`
		bgLine = `{"type":"assistant","uuid":"b2","parent_tool_use_id":"toolu_B","agent_id":"bg1","message":{"id":"msg_b2","content":[{"type":"text","text":"still here"}]}}`
		lost   = `{"type":"system","subtype":"task_started","task_id":"lp1","tool_use_id":"toolu_L","parent_task_id":"wf9","description":"d","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"go"}`
	)
	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"turn open", []string{none}, []string{"main", "fg1"}},
		{"turn over", []string{result, listBg}, []string{"bg1", "nb1"}},
		{"none left", []string{result, none}, nil},
		{"turn ends after the change", []string{listBg, result}, []string{"bg1", "nb1"}},
		{"line from an ended thread", []string{none, bgLine, result}, nil},
		{"parent never seen", []string{lost, result, none}, []string{"lp1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[` +
				`{"type":"tool_use","id":"toolu_B","name":"Agent","input":{"prompt":"go","run_in_background":true}},` +
				`{"type":"tool_use","id":"toolu_F","name":"Agent","input":{"prompt":"go"}}]}}`)
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"bg1","tool_use_id":"toolu_B","description":"d","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent","prompt":"go"}`)
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"nb1","tool_use_id":"toolu_X","parent_task_id":"bg1","description":"d","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"go"}`)
			tr.recv(`{"type":"assistant","uuid":"f1","parent_tool_use_id":"toolu_F","agent_id":"fg1","message":{"id":"msg_f1","content":[{"type":"text","text":"working"}]}}`)
			for _, l := range tc.lines {
				if l == result {
					tr.result("success", "m1")
				} else {
					tr.recv(l)
				}
			}
			tr.recv(`{"type":"probe"}`)
			e.process(tr, fakeharness.Invocation{})
			a := e.open(adapter.Launch{})
			if err := a.StartTurn(text("m1", "hi")); err != nil {
				t.Fatal(err)
			}
			a.Wait("the probe", func(ev adapter.Event) bool {
				h, ok := ev.Data.(harnessEmitted)
				return ok && h.RawType == "probe"
			})
			var running, stopped, ended []string
			for _, th := range a.Works().Threads {
				if th.Running {
					running = append(running, th.Id)
				} else if th.Id != types.MainThreadID {
					stopped = append(stopped, th.Id)
				}
			}
			if !slices.Equal(running, tc.want) {
				t.Errorf("%v run, want %v", running, tc.want)
			}
			for _, ev := range a.All() {
				if e, ok := ev.Data.(threadEnded); ok && e.Outcome == string(types.OutcomeStopped) {
					ended = append(ended, ev.ThreadID)
				}
			}
			slices.Sort(ended)
			slices.Sort(stopped)
			if !slices.Equal(ended, stopped) {
				t.Errorf("ThreadEnded for %v, want one for each of %v", ended, stopped)
			}
		})
	}
}

func settingsDoc(t *testing.T, e *env) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.home, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestWorkflowResultLimits(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if r := workflowResult(write("ok", `{"result": {"a": 1}}`)); r == nil || *r != `{"a":1}` {
		t.Errorf("result = %v", r)
	}
	full := strings.Repeat("x", workflowResultMax-2)
	if r := workflowResult(write("full", `{"result":"`+full+`"}`)); r == nil || len(*r) != workflowResultMax {
		t.Error("a result at the limit was dropped")
	}
	if r := workflowResult(write("big", `{"result":"`+full+`x"}`)); r != nil {
		t.Errorf("a result over the limit = %d bytes", len(*r))
	}
	if r := workflowResult(write("huge", `{"result":1,"logs":"`+strings.Repeat("x", workflowFileMax)+`"}`)); r != nil {
		t.Error("an output file over the limit was read")
	}
}

// A tool result keeps Claude Code's own report of the call, its whole
// tool_use_result, as report, read only when the line carries a single tool
// result. Every output stays the tool result itself.
func TestToolResultReports(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.reportedCall(1, "Write", `{"file_path":"/w/new.go","content":"package w"}`, "File created successfully at: /w/new.go", false,
		`{"type":"create","filePath":"/w/new.go","content":"package w","structuredPatch":[],"originalFile":null}`)
	tr.reportedCall(2, "Edit", `{"file_path":"/w/new.go","old_string":"w","new_string":"v"}`, "The file /w/new.go has been updated.", false,
		`{"filePath":"/w/new.go","oldString":"w","newString":"v","originalFile":"package w","structuredPatch":[],"userModified":false,"replaceAll":false}`)
	tr.reportedCall(3, "Write", `{"file_path":"/w/new.go","content":"package x"}`, "The file /w/new.go has been updated.", false,
		`{"type":"update","filePath":"/w/new.go","content":"package x","structuredPatch":[],"originalFile":"package v"}`)
	tr.reportedCall(4, "MultiEdit", `{"file_path":"/w/a.go","edits":[{"old_string":"a","new_string":"b"}]}`, "Applied 1 edit to /w/a.go", false,
		`{"filePath":"/w/a.go","edits":[{"old_string":"a","new_string":"b"}],"originalFileContents":"a","structuredPatch":[]}`)
	tr.reportedCall(5, "NotebookEdit", `{"notebook_path":"/w/n.ipynb","cell_id":"c1","new_source":"y=2"}`, "Updated cell c1 with y=2", false,
		`{"new_source":"y=2","cell_id":"c1","cell_type":"code","language":"python","edit_mode":"replace","notebook_path":"/w/n.ipynb"}`)
	tr.reportedCall(6, "Bash", `{"command":"sed -i s/a/b/ /w/a.go"}`, "", false,
		`{"stdout":"","stderr":"","interrupted":false,"isImage":false}`)
	tr.reportedCall(7, "Edit", `{"file_path":"/w/missing.go","old_string":"foo","new_string":"bar"}`, "File does not exist.", true,
		`"Error: File does not exist."`)
	tr.recv(`{"type":"assistant","uuid":"f8","parent_tool_use_id":null,"message":{"id":"msg_f8","content":[{"type":"tool_use","id":"toolu_F8","name":"Write","input":{"file_path":"/w/b.go","content":"package w"}},{"type":"tool_use","id":"toolu_F9","name":"Write","input":{"file_path":"/w/c.go","content":"package w"}}]}}`)
	tr.recv(`{"type":"user","uuid":"g8","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_F8","content":"File created successfully at: /w/b.go"},{"type":"tool_result","tool_use_id":"toolu_F9","content":"File created successfully at: /w/c.go"}]},"tool_use_result":{"type":"create","filePath":"/w/b.go","content":"package w","structuredPatch":[],"originalFile":null}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "edit the files")); err != nil {
		t.Fatal(err)
	}
	a.Wait("TurnEnded", func(ev adapter.Event) bool { return completed(ev) && ev.ThreadID == types.MainThreadID })
	type fact struct{ output, report string }
	want := map[string]fact{
		"toolu_F1": {`"File created successfully at: /w/new.go"`, `{"type":"create","filePath":"/w/new.go","content":"package w","structuredPatch":[],"originalFile":null}`},
		"toolu_F2": {`"The file /w/new.go has been updated."`, `{"filePath":"/w/new.go","oldString":"w","newString":"v","originalFile":"package w","structuredPatch":[],"userModified":false,"replaceAll":false}`},
		"toolu_F3": {`"The file /w/new.go has been updated."`, `{"type":"update","filePath":"/w/new.go","content":"package x","structuredPatch":[],"originalFile":"package v"}`},
		"toolu_F4": {`"Applied 1 edit to /w/a.go"`, `{"filePath":"/w/a.go","edits":[{"old_string":"a","new_string":"b"}],"originalFileContents":"a","structuredPatch":[]}`},
		"toolu_F5": {`"Updated cell c1 with y=2"`, `{"new_source":"y=2","cell_id":"c1","cell_type":"code","language":"python","edit_mode":"replace","notebook_path":"/w/n.ipynb"}`},
		"toolu_F6": {`""`, `{"stdout":"","stderr":"","interrupted":false,"isImage":false}`},
		"toolu_F7": {`"File does not exist."`, `"Error: File does not exist."`},
		"toolu_F8": {`"File created successfully at: /w/b.go"`, ``},
		"toolu_F9": {`"File created successfully at: /w/c.go"`, ``},
	}
	got := map[string]fact{}
	for _, ev := range a.All() {
		m, ok := ev.Data.(created)
		if !ok || m.Message.Kind != string(types.KindAssistantToolResult) || m.Message.ReplyTo == nil {
			continue
		}
		r := m.Message.GetToolResult()
		got[m.Message.ReplyTo.MessageId] = fact{raw(r.GetOutput()), raw(r.GetReport())}
	}
	for id, f := range want {
		want[id] = fact{f.output, sorted(f.report)}
	}
	if !maps.Equal(got, want) {
		t.Errorf("results = %v\nwant      %v", got, want)
	}
}

func TestAnEffortThatTheModelHasNotIsRefusedEachTime(t *testing.T) {
	e := newEnv(t)
	e.process(nil, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{Model: models}, adapter.Options{}, &corev1.Config{Model: ptr("claude-sonnet-5-5"), Effort: ptr("xhigh")})
	a.runs()
	for range 2 {
		refused := a.Set(func(now *corev1.Config) { now.Model = ptr("claude-haiku-5-5") })
		if len(refused) != 1 || !errors.Is(refused["effort"], adapter.ErrEffortUnsupported) || a.Had["effort"] != "high" {
			t.Fatalf("refused %v, and Claude Code had %v, want the effort, and high", refused, a.Had)
		}
	}
	if f := a.Live(); f.GetModel() != "claude-haiku-5-5" || f.GetEffort() != "high" {
		t.Fatalf("it runs with %s and %s", f.GetModel(), f.GetEffort())
	}
}
