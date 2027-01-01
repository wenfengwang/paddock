// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

func protocolRoundTrip[T any](t *testing.T, want T, fields ...string) {
	t.Helper()
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range fields {
		if !bytes.Contains(b, []byte(field)) {
			t.Errorf("missing %s in %T", field, want)
		}
	}
	var got T
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%T changed in transit: %.1024s", want, b)
	}
}

func TestProtocolCommands(t *testing.T) {
	msg := core.Message{ID: "m", Role: "user", Text: "look", Images: []core.Image{{MediaType: "image/png", Data: bytes.Repeat([]byte{1}, 128<<10)}}}
	protocolRoundTrip(t, Command{ID: "1", Op: "start", TurnID: "t", Messages: []core.Message{msg}}, `"id":"1"`, `"op":"start"`, `"turnId":"t"`, `"messages":[`, `"mediaType":"image/png"`)
	protocolRoundTrip(t, Command{ID: "2", Op: "stop_thread", ThreadID: "child"}, `"threadId":"child"`)
	protocolRoundTrip(t, Command{ID: "3", Op: "stop_task", TaskID: "task"}, `"taskId":"task"`)
	protocolRoundTrip(t, Command{ID: "4", Op: "set", Model: "m", Effort: "high"}, `"model":"m"`, `"effort":"high"`)
	text := "other"
	protocolRoundTrip(t, Command{ID: "5", Op: "answer", TurnID: "t", RequestID: "call", Answers: map[string]core.Answer{
		"color": {OptionIDs: []string{"blue"}, Text: &text},
	}}, `"requestId":"call"`, `"answers":{`, `"optionIds":["blue"]`)
}

func TestProtocolCredentialsStayLocal(t *testing.T) {
	cmd := Command{ID: "1", Op: "open", Config: &Config{Token: "private", Env: []string{"KEY=private"}, Servers: []mcp.Server{{Name: "test", Token: "private"}}}}
	b, err := json.Marshal(cmd)
	if err != nil || bytes.Contains(b, []byte("private")) {
		t.Fatal("open encoded process credentials")
	}
	var input Command
	if err := json.Unmarshal([]byte(`{"op":"open","id":"2","config":{"token":"input","env":["A=b"],"servers":[{"Token":"input"}]}}`), &input); err != nil {
		t.Fatal(err)
	}
	if cfg := input.Config; cfg == nil || cfg.Token != "" || cfg.Env != nil || len(cfg.Servers) != 1 || cfg.Servers[0].Token != "" {
		t.Fatal("open accepted process credentials from the command stream")
	}
}

func TestProtocolFrames(t *testing.T) {
	child := core.Thread{ID: "child", State: "idle", SpawnedBy: "agent", ReadOnly: true, StartedAt: time.Unix(5, 0).UTC()}
	task := core.Task{ID: "task", State: "completed", Output: &core.TaskOutput{Text: "out", TotalBytes: 3}}
	state := core.Snapshot{ConversationID: "s", Model: "model", Threads: []core.Thread{child}, Tasks: []core.Task{task}}
	protocolRoundTrip(t, Frame{ID: "1", Snapshot: &state, Files: []string{"AGENTS.md"}, Servers: []mcp.Status{{Name: "mail", State: "loaded"}}},
		`"snapshot":{`, `"conversationId":"s"`, `"spawnedBy":"agent"`, `"totalBytes":3`, `"files":[`, `"servers":[`)
	protocolRoundTrip(t, Frame{ID: "2", Snapshot: &core.Snapshot{Threads: []core.Thread{}, Tasks: []core.Task{}}})
	protocolRoundTrip(t, Frame{ID: "3", Error: "missing", Lost: true}, `"error":"missing"`, `"lost":true`)
	protocolRoundTrip(t, Frame{ID: "4", Error: "busy", Refused: true}, `"refused":true`)
	phase, count := "commentary", int64(42)
	for name, data := range map[string]core.EventData{
		"turnStarted":   core.TurnStarted{Child: &child, Via: "send"},
		"turnEnded":     core.TurnEnded{Outcome: "completed", Duration: time.Second, RoundTrips: 1, Usage: core.Usage{InputTokens: 2}, Pending: true},
		"modelDelta":    core.ModelDelta{Step: 1, Delta: core.Delta{Index: 1, Text: "reply", Reasoning: true}},
		"modelRetrying": core.ModelRetrying{Step: 1, Attempt: 2, Err: core.ModelError{Kind: "rate_limited", Message: "slow down"}},
		"modelOutput": core.ModelOutput{Step: 2, Output: []core.Item{
			{Role: "assistant", Text: "done", Phase: &phase},
			{Index: 1, Call: &core.Call{ID: "call", Name: "Read", Arguments: json.RawMessage(`{"offset":9007199254740993}`)}},
		}},
		"toolFinished":      core.ToolFinished{Name: "Read", ToolResult: core.ToolResult{CallID: "call", Output: "result", IsError: true}},
		"questionAsked":     core.QuestionAsked{CallID: "ask", Questions: []core.Question{{ID: "q", Prompt: "Choose", Options: []core.Option{{ID: "b", Label: "Blue"}}, FreeText: true}}},
		"compactionStarted": core.CompactionStarted{Context: core.Context{Compacting: true}},
		"compacted":         core.Compacted{Manual: true, TokensBefore: &count},
		"taskChanged":       core.TaskChanged{Task: task, Pending: true},
	} {
		t.Run(name, func(t *testing.T) {
			protocolRoundTrip(t, Frame{Event: &core.Event{ThreadID: "child", TurnID: "t", Data: data}}, `"event":{`, `"threadId":"child"`, `"turnId":"t"`, `"type":"`+name+`"`, `"data":{`)
		})
	}
	protocolRoundTrip(t, Frame{Event: &core.Event{ThreadID: core.MainThreadID, TurnID: "next", Data: core.TurnStarted{
		ConversationID: "s", Triggers: []core.Trigger{{Kind: "task", ID: "task", Outcome: "completed"}},
	}}}, `"type":"turnStarted"`, `"triggers":[`, `"conversationId":"s"`)
}

func TestProtocolTurnErrors(t *testing.T) {
	status := 429
	for _, cause := range []error{errors.New("interrupted"), &core.ModelError{Message: "no kind"}, &core.ModelError{Kind: "rate_limited", Message: "slow down", HTTPStatus: &status}} {
		f := Frame{Event: &core.Event{ThreadID: "main", TurnID: "t", Data: core.TurnEnded{Outcome: "failed", Err: cause}}}
		fields := []string{`"err":{`, `"message":"` + cause.Error() + `"`}
		if e, ok := cause.(*core.ModelError); ok && e.HTTPStatus != nil {
			fields = append(fields, `"kind":"rate_limited"`, `"httpStatus":429`)
		}
		protocolRoundTrip(t, f, fields...)
	}
}

func TestProtocolInvalidEvent(t *testing.T) {
	if _, err := json.Marshal(Frame{Event: &core.Event{}}); err == nil {
		t.Fatal("accepted an empty event")
	}
	for _, data := range []string{`{"type":"unknown","data":{}}`, `{"type":"turnStarted"}`, `{"type":"turnEnded","data":null}`, `{"type":"modelDelta","data":{"step":"bad"}}`} {
		var f Frame
		if err := json.Unmarshal([]byte(`{"event":`+data+`}`), &f); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
}
