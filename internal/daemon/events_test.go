// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// TestTheLogOfEachReport holds what the gateway gets for everything that an adapter can report, each field set and each
// one left out: the stored events first, then the live frames, then what the harness gets as answers.
func TestTheLogOfEachReport(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, _ := e.open("ses_1")
	c.Return(nil)
	a.Emit(everyReport()...)
	e.settle()

	const main = types.MainThreadID
	a.Emit(turnStarted(types.OriginHarness),
		on(main, &corev1.MessagePartialData{MessageId: "s6", Kind: "assistant.text", Text: "I was about to"}))
	e.settle()
	e.gw.UserStop("ses_1")
	e.gw.Wait(func() bool { return a.Stops() == 1 })
	a.Emit(on(main, &corev1.SessionTurnEndedData{Outcome: "stopped"}),
		turnStarted(types.OriginHarness),
		on(main, &corev1.MessagePartialData{MessageId: "s7", Kind: "assistant.reason", Text: "What if"}),
		asked(main, "request_2", &corev1.Question{Id: "q1", Prompt: "Which?", FreeText: true, Options: []*corev1.QuestionOption{{Id: "o1", Label: "One"}}}))
	e.settle()
	question := ""
	for _, l := range e.gw.Log() {
		if l.Type() == "session.question.asked" {
			question = l.Event.GetId()
		}
	}
	e.gw.Answer("ses_1", question, map[string]*corev1.QuestionAnswer{"q1": {OptionIds: []string{"o1"}, Text: ptr("two")}})
	e.gw.Wait(func() bool { return len(a.Answers()) == 1 })
	a.Emit(on(main, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "Claude Code exited with status 1."}}))
	e.settle()

	ids := map[string]string{}
	stable := func(b []byte) string {
		short := regexp.MustCompile(`x{1000,}`).ReplaceAllStringFunc(string(b), func(xs string) string { return fmt.Sprintf("<%d x>", len(xs)) })
		return regexp.MustCompile(`\b(evt|msg|trn)_[0-9a-z]{26}\b`).ReplaceAllStringFunc(short, func(id string) string {
			if ids[id] == "" {
				ids[id] = fmt.Sprintf("%s_%d", id[:3], len(ids)+1)
			}
			return ids[id]
		})
	}
	line := func(b *strings.Builder, name string, fields map[string]any, data proto.Message) {
		raw, err := corejson.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		fields["data"] = json.RawMessage(raw)
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(fields); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(b, "%s %s", name, stable(out.Bytes()))
	}
	var stored, live strings.Builder
	for _, l := range e.gw.Log() {
		if ev := l.Event; l.ByDaemon && ev.GetType() != "session.config.applied" {
			line(&stored, ev.GetType(), map[string]any{"thread": ev.ThreadId, "turn": ev.TurnId, "actor": ev.GetActor().GetKind(), "cause": ev.Cause}, ev.GetData())
		}
	}
	for _, f := range e.gw.Live() {
		if p := f.GetPartial(); p != nil {
			line(&live, "partial", map[string]any{"thread": p.GetThreadId(), "turn": p.GetTurnId()}, p.GetData())
		}
		if p := f.GetProgress(); p != nil {
			line(&live, "progress", map[string]any{"thread": p.GetThreadId(), "turn": p.GetTurnId()}, p.GetData())
		}
	}
	for _, got := range a.Answers() {
		answer := got.Answers["q1"]
		fmt.Fprintf(&live, "answer to %s: q1 %q %q\n", got.RequestID, answer.OptionIds, answer.GetText())
	}
	const file = "testdata/reports.golden"
	got := stored.String() + live.String()
	if *update {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		if i >= len(g) || i >= len(w) || g[i] != w[i] {
			t.Fatalf("line %d differs:\n got %s\nwant %s", i+1, strings.Join(g[min(i, len(g)):min(i+1, len(g))], ""), strings.Join(w[min(i, len(w)):min(i+1, len(w))], ""))
		}
	}
}

func everyReport() []adapter.Event {
	const main, child, workflow = types.MainThreadID, "agent_1", "workflow_1"
	created := func(thread, id string, kind types.Kind, content string, call ...string) adapter.Event {
		return finished(thread, message(kind, id, content, call...))
	}
	block := func(ev adapter.Event, group string, index int64) adapter.Event {
		m := ev.Data.(*corev1.MessageCreatedData)
		m.ModelMessageId, m.BlockIndex = &group, &index
		return ev
	}
	piece := func(thread, stream string, kind types.Kind, text string) adapter.Event {
		return on(thread, &corev1.MessagePartialData{MessageId: stream, Kind: string(kind), Text: text})
	}
	raw := func(event string) *structpb.Struct {
		out := &structpb.Struct{}
		if err := protojson.Unmarshal([]byte(event), out); err != nil {
			panic(err)
		}
		return out
	}
	long := strings.Repeat("x", 9<<20)
	usage := func() *corev1.Usage {
		return &corev1.Usage{InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 4}
	}
	summary := func() *corev1.TurnStats {
		return &corev1.TurnStats{Usage: usage(), CostUsd: ptr(0.25), StopReason: ptr("end_turn"), RoundTrips: ptr(int64(3)), DurationMs: ptr(int64(1500)),
			Context: &corev1.ContextUsage{UsedTokens: ptr(int64(900)), WindowTokens: 200000}}
	}
	return []adapter.Event{
		threadStarted("hs_1"),
		on(main, &corev1.SessionTurnStartedData{Origin: proto.String("user"), HarnessTurnId: ptr("ht_1")}),
		piece(main, "text_1", types.KindAssistantText, "Hel"),
		block(created(main, "text_1", types.KindAssistantText, `{"text":"Hello \u00e9\u2028","phase":"final_answer"}`), "m1", 0),
		on(main, &corev1.MessagePartialData{MessageId: "thought_1", Kind: "assistant.reason", Text: "Because", ModelMessageId: ptr("m1"), BlockIndex: ptr(int64(1))}),
		block(created(main, "thought_1", types.KindAssistantReason, `{"text":"Because."}`), "m1", 1),
		block(created(main, "call_1", types.KindAssistantToolCall, `{"tool":"shell","rawName":"Bash","input":{"command":"make <all> & co","n":7,"f":1.5,"big":12345678901234567890,"none":null,"list":[1,"2",false]}}`), "m1", 2),
		on(main, &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "tool_use"}),
		on(main, &corev1.MessageProgressData{CallId: "call_1", Text: "building"}),
		created(main, "result_1", types.KindAssistantToolResult, `{"tool":"shell","output":"ok\n","isError":false,"report":{"stdout":"ok\n","code":0,"parts":[1,null,true]}}`, "call_1"),
		on(main, &corev1.MessageProgressData{CallId: "call_1", Text: "after the result"}),
		created(main, "", types.KindAssistantToolResult, `{"tool":"other","output":[{"type":"image"}],"isError":true}`, "call_nobody_knows"),
		on(main, &corev1.MessageProgressData{CallId: "call_2", Text: "before the call"}),
		created(main, "call_2", types.KindAssistantToolCall, `{"tool":"read","rawName":"Read","input":{"path":"big"}}`),
		created(main, "", types.KindAssistantToolResult, `{"tool":"read","output":"`+long+`","isError":false}`, "call_2"),
		created(main, "", types.KindAssistantToolResult, `{"tool":"read","output":"short","isError":false,"report":{"text":"`+long+`"}}`, "call_2"),
		created(main, "plan_1", types.KindAssistantPlan, `{"items":[{"text":"look","status":"completed"},{"text":"build","status":"in_progress"},{"text":"tell","status":"pending"}]}`),
		created(main, "plan_2", types.KindAssistantPlan, `{"items":[]}`),

		on(child, &corev1.SessionThreadStartedData{Kind: "subagent", HarnessSessionId: ptr("hs_2"), ParentThreadId: ptr(main), SpawnedBy: adapter.Call(ptr("call_1")), AgentType: ptr("reviewer"), Description: ptr("read it"), Prompt: ptr("Read all of it."), Background: ptr(true)}),
		on(child, &corev1.SessionTurnStartedData{Origin: proto.String("harness"), HarnessTurnId: ptr("ht_2"), Via: adapter.Call(ptr("call_1"))}),
		piece(child, "s1", types.KindAssistantText, "I r"),
		created(child, "", types.KindAssistantText, `{"text":"I read."}`),
		on(child, &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "slow down", Retrying: true, Attempt: proto.Int64(2), HttpStatus: proto.Int64(429)}),
		on(child, &corev1.SessionTurnEndedData{Outcome: "completed", Summary: summary()}),
		on(child, &corev1.SessionThreadEndedData{Outcome: "completed"}),
		on(workflow, &corev1.SessionThreadStartedData{Kind: "workflow"}),
		on(workflow, &corev1.SessionTurnStartedData{}),
		on(workflow, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "context_too_long", Message: "too long"}}),
		on(workflow, &corev1.SessionThreadEndedData{Outcome: "failed"}),

		on(main, &corev1.SessionTaskStartedData{TaskId: "task_1", Kind: "shell", Command: ptr("sleep 9"), Description: ptr("wait")}),
		on(main, &corev1.SessionTaskStartedData{TaskId: "task_2", Kind: "monitor"}),
		on(main, &corev1.SessionTaskEndedData{TaskId: "task_1", Outcome: "completed", ExitCode: proto.Int64(0), Output: &corev1.TaskOutput{Text: "done", TotalBytes: 9000, Truncated: true}}),
		on(main, &corev1.SessionTaskEndedData{TaskId: "task_2", Outcome: "failed"}),

		on(main, &corev1.SessionRunEndedData{Subtype: "success", IsError: ptr(false), Text: ptr("Hello"), Usage: usage(), CostUsd: ptr(0.5), DurationMs: ptr(int64(20))}),
		on(main, &corev1.SessionRunEndedData{}),
		on(main, &corev1.SessionContextCompactedData{Trigger: "auto", TokensBefore: ptr(int64(190000)), TokensAfter: ptr(int64(20000))}),
		on(main, &corev1.SessionContextCompactedData{Trigger: "manual"}),
		on(main, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{Model: ptr("opus"), Effort: ptr("high"), McpServers: &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{
			{Name: "files", State: "loaded", Scope: ptr("home"), Tools: &corev1.StringList{Values: []string{"read"}}, Kind: ptr("stdio"), Command: ptr("files"), Args: &corev1.StringList{Values: []string{"-v"}}, Env: &corev1.StringMap{Values: map[string]string{"KEY": "a secret key"}}},
			{Name: "web", State: "failed", Scope: ptr("project"), Error: ptr("no route"), Kind: ptr("http"), Url: ptr("https://example.com"), Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "a secret token"}}},
			{Name: "off", State: "disabled"}}}, Skills: &corev1.LiveSkillList{Values: []*corev1.LiveSkill{{Name: "deploy", Description: ptr("ships it"), Scope: ptr("plugin"), Enabled: true},
			{Name: "other"}}}, Plugins: &corev1.LivePluginList{Values: []*corev1.LivePlugin{{Name: "tools@market", Version: ptr("1.2.0"), Enabled: true, Source: ptr("https://example.com/market")}, {Name: "bare"}}}}}),
		on(main, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: &corev1.LiveMCPServerList{}, Skills: &corev1.LiveSkillList{}, Plugins: &corev1.LivePluginList{}}}),
		on(main, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{}}),
		on(main, &corev1.SessionHarnessEmittedData{RawType: "system/status", Raw: raw(`{"type":"system","n":12345678901234567890,"nested":{"a":[1.5,"\u00e9"]},"none":null}`)}),
		on("nobody", &corev1.SessionHarnessEmittedData{RawType: "system/other", Raw: raw(`{}`)}),
		asked(main, "request_1", &corev1.Question{Id: "q1", Header: ptr("Color"), Prompt: "Which one?", MultiSelect: true, FreeText: true,
			Options: []*corev1.QuestionOption{{Id: "o1", Label: "Red", Description: ptr("warm")}, {Id: "o2", Label: "Blue"}}},
			&corev1.Question{Id: "q2", Prompt: "Why?", FreeText: true}),

		piece(main, "s3", types.KindAssistantText, "Let me"),
		on(main, &corev1.SessionErrorRaisedData{Type: "model_unavailable", Message: "overloaded", Retrying: true}),
		piece(main, "s4", types.KindAssistantText, "Let me see"),
		on(main, &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "it broke"}),
		on(main, &corev1.SessionTurnEndedData{Outcome: "completed", Summary: summary()}),

		on(main, &corev1.SessionTurnStartedData{Origin: proto.String("harness"), Triggers: []*corev1.Trigger{{Kind: "thread", Id: child, Outcome: "completed"}, {Kind: "task", Id: "task_2", Outcome: "failed"}}}),
		on(main, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "auth_failed", Message: "no access", HttpStatus: proto.Int64(403)}, Summary: &corev1.TurnStats{Usage: &corev1.Usage{}}}),
		turnStarted(types.OriginHarness),
		on(main, &corev1.SessionErrorRaisedData{Type: "auth_failed", Message: "no access", HttpStatus: proto.Int64(403)}),
		on(main, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "auth_failed", Message: "no access", HttpStatus: proto.Int64(403)}}),

		// What does not fit is kept as the harness's own event.
		on(main, &corev1.SessionTurnEndedData{Outcome: "stopped", Summary: summary()}),
		on(main, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "auth_failed", Message: "no access", HttpStatus: proto.Int64(403)}}),
		piece(main, "s5", types.KindAssistantText, "late"),
		turnStarted(types.OriginHarness),
		on(main, &corev1.SessionTurnStartedData{Origin: proto.String("harness"), HarnessTurnId: ptr("ht_9")}),
		finished(main, &corev1.Message{Id: "bad", Kind: "assistant.text"}),
		on(main, &corev1.SessionModelMessageStoppedData{ModelMessageId: "m9", StopReason: "end_turn"}),
		on(main, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "lost", Message: "who knows"}}),
	}
}
