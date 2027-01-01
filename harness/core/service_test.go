// SPDX-License-Identifier: Apache-2.0

package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"go.paddockai.dev/harness/core"
)

func TestContractJSONFields(t *testing.T) {
	for _, tc := range []struct {
		value any
		keys  string
	}{
		{core.Config{}, "resumeId model effort models instructions skills"},
		{core.Skill{}, "name description files"},
		{core.ModelInfo{}, "contextWindow maxInputTokens maxOutputTokens efforts"},
		{core.ModelError{}, "kind message httpStatus"},
		{core.Message{}, "id role text images"},
		{core.Image{}, "mediaType data"},
		{core.Context{}, "windowTokens thresholdTokens usedTokens compacting"},
		{core.Usage{}, "inputTokens outputTokens cacheReadTokens cacheWriteTokens"},
		{core.Snapshot{}, "conversationId model effort context threads tasks"},
		{core.Thread{}, "id prompt description model effort background readOnly spawnedBy state turnId startedAt endedAt usage"},
		{core.Task{}, "id command state startedAt endedAt exitCode output"},
		{core.TaskOutput{}, "text totalBytes truncated"},
		{core.Event{}, "threadId turnId data"},
		{core.TurnStarted{}, "conversationId context triggers via child"},
		{core.Trigger{}, "kind id outcome"},
		{core.TurnEnded{Err: core.ErrRefused}, "outcome context usage stopReason roundTrips duration pending child"},
		{core.ModelDelta{}, "step index text reasoning"},
		{core.ModelRetrying{}, "step attempt err"},
		{core.ModelOutput{}, "step output stopReason"},
		{core.Item{}, "role text images call result reasoning phase index"},
		{core.Call{}, "id name"},
		{core.ToolFinished{}, "name callId output isError"},
		{core.QuestionAsked{}, "callId questions"},
		{core.Question{}, "id prompt header options multiSelect freeText"},
		{core.Option{}, "id label description"},
		{core.Answer{}, "optionIds text"},
		{core.CompactionStarted{}, "context"},
		{core.Compacted{}, "manual context tokensBefore"},
		{core.TaskChanged{}, "task pending"},
	} {
		t.Run(fmt.Sprintf("%T", tc.value), func(t *testing.T) {
			data, err := json.Marshal(tc.value)
			must(t, err)
			var fields map[string]json.RawMessage
			must(t, json.Unmarshal(data, &fields))
			for _, key := range strings.Fields(tc.keys) {
				if _, ok := fields[key]; !ok {
					t.Fatalf("missing %q in %s", key, data)
				}
				delete(fields, key)
			}
			if len(fields) != 0 {
				t.Fatalf("unexpected fields in %s; want %s", data, tc.keys)
			}
		})
	}
}

func TestContractJSONRoundTrip(t *testing.T) {
	item := call("c", "Read", `{"file_path":"notes"}`)
	item.Raw = json.RawMessage(`{"private_block":true}`)
	out := core.ModelOutput{Step: 1, Output: []core.Item{item}}
	data, err := json.Marshal(out)
	must(t, err)
	var got core.ModelOutput
	must(t, json.Unmarshal(data, &got))
	if !reflect.DeepEqual(got, out) {
		t.Fatalf("changed model output: %s", data)
	}
	snapshot := core.Snapshot{Threads: []core.Thread{}, Tasks: []core.Task{}}
	data, err = json.Marshal(snapshot)
	must(t, err)
	var state core.Snapshot
	must(t, json.Unmarshal(data, &state))
	if !reflect.DeepEqual(state, snapshot) {
		t.Fatalf("changed empty collections: %s", data)
	}
}

func TestRejectInvalidToolBatchBeforeAnyExecution(t *testing.T) {
	for _, tc := range []struct {
		name    string
		invalid core.Item
		refused bool
	}{
		{"missing", core.Item{Call: &core.Call{ID: "bad", Name: "Write"}}, false},
		{"null", call("bad", "Write", "null"), false},
		{"array", call("bad", "Write", "[]"), false},
		{"malformed", call("bad", "Write", `{`), false},
		{"multiple", call("bad", "Write", `{} {}`), false},
		{"duplicate", call("first", "Write", `{}`), false},
		{"unnamed", call("bad", " ", `{}`), false},
		{"no id", call(" ", "Write", `{}`), false},
		{"refusal", text("refused"), true},
		{"nothing", core.Item{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.tools.run = func(context.Context, *memoryTools, string, json.RawMessage) (string, error) {
				t.Error("executed a tool from an invalid batch")
				return "", nil
			}
			output := []core.Item{call("first", "Write", `{}`), tc.invalid, call("last", "Write", `{}`)}
			if tc.name == "nothing" {
				output = nil
			}
			r := h.start("turn", "work")
			q := next(t, h.model)
			q.reply <- prediction{Response: core.Response{Refused: tc.refused, Output: output, StopReason: "end_turn"}}
			if e := event[core.ModelOutput](r); len(e.Output) != 0 || e.StopReason != "end_turn" {
				t.Fatalf("published an invalid answer: %+v", e)
			}
			r.end("failed")
			h.restart()
			r = h.start("again", "follow up")
			q = next(t, h.model)
			if len(q.Input) != 2 || q.Input[0].Text != "work" || q.Input[1].Text != "follow up" {
				t.Fatalf("invalid step committed: %+v", q.Input)
			}
			r.respond(q, text("done"))
			r.end("completed")
		})
	}
}

func TestControlDoesNotWaitForEventReader(t *testing.T) {
	h := newHost(t)
	turn, err := h.Start("", []core.Message{{Text: "go"}})
	must(t, err)
	r := run{h, core.MainThreadID, turn}
	q := next(t, h.model)
	deltas := make([]core.Delta, 1024)
	for i := range deltas {
		deltas[i] = core.Delta{Text: fmt.Sprint(i)}
	}
	q.reply <- prediction{deltas: deltas, Response: core.Response{Output: []core.Item{call("read", "Read", `{}`)}}}
	next(t, h.model)
	must(t, h.StopTurn(r.turn))
	h.snapshot()
	event[core.TurnStarted](r)
	for _, want := range deltas {
		if got := event[core.ModelDelta](r); got.Delta != want {
			t.Fatalf("delta out of order: got %v, want %v", got, want)
		}
	}
	event[core.ModelOutput](r)
	r.result("read", false)
	r.end("stopped")
}
