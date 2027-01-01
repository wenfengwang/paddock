// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

func TestTranslatedMessagePhases(t *testing.T) {
	x := newEnv(t)
	message := func(id string, texts ...string) map[string]any {
		var parts []map[string]any
		for _, text := range texts {
			parts = append(parts, map[string]any{"type": "output_text", "text": text, "annotations": []string{}})
		}
		return map[string]any{"id": id, "type": "message", "role": "assistant", "status": "completed", "content": parts}
	}
	call := func(id, args string) map[string]any {
		return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": "call_" + id, "name": "lookup", "arguments": args, "status": "completed"}
	}
	a, b := message("msg_a", "Alpha"), message("msg_b", "Beta")
	reasoning := map[string]any{"type": "reasoning", "id": "rs_1", "status": "completed", "encrypted_content": "ZGF0YQ==", "summary": []map[string]any{{"type": "summary_text", "text": "Checking"}}}
	for _, tc := range []struct {
		name   string
		output []map[string]any
		want   []string
		joined []string
	}{
		{"distinct", []map[string]any{a, b}, []string{"text Alpha", "text Beta"}, nil},
		{"identical", []map[string]any{a, message("msg_b", "Alpha")}, []string{"text Alpha", "text Alpha"}, nil},
		{"parts", []map[string]any{message("msg_a", "Alpha", " more"), b}, []string{"text Alpha", "text  more", "text Beta"}, []string{"text Alpha more", "text Beta"}},
		{"after-tool", []map[string]any{a, call("1", `{"x":1}`), b}, []string{"text Alpha", `tool_use call_1 lookup {"x":1}`, "text Beta"}, nil},
		{"tools", []map[string]any{a, call("1", `{"x":1}`), b, call("2", `{"x":2}`)}, []string{"text Alpha", `tool_use call_1 lookup {"x":1}`, "text Beta", `tool_use call_2 lookup {"x":2}`}, nil},
		{"reasoning", []map[string]any{reasoning, a, b}, []string{"thinking Checking", "redacted_thinking", "text Alpha", "text Beta"}, nil},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var unlabeled []byte
				var history string
				for _, phases := range []map[string]string{
					nil,
					{"msg_a": "commentary", "msg_b": "final_answer"},
					{"msg_a": "final_answer", "msg_b": "commentary"},
				} {
					output := make([]map[string]any, len(tc.output))
					for i, item := range tc.output {
						output[i] = maps.Clone(item)
						if phase := phases[item["id"].(string)]; phase != "" {
							output[i]["phase"] = phase
						}
					}
					c := translation{Target: vendors.OpenAI, Status: http.StatusOK, ContentType: "application/json", Response: phaseAnswer(t, output, stream)}
					if stream {
						c.ContentType = "text/event-stream"
					}
					checkNativePhases(t, x, c, stream, output)
					c.Path = "/v1/messages"
					c.Body = fmt.Sprintf(`{"stream":%t,"max_tokens":200,"messages":[{"role":"user","content":"go"}]}`, stream)
					resp, got, _ := x.send(t, c, nil)
					if resp.StatusCode != http.StatusOK || bytes.Contains(got, []byte(`"phase"`)) {
						t.Fatalf("Messages returned %d %s", resp.StatusCode, got)
					}
					id := gjson.GetBytes(got, "id")
					if stream {
						validMessagesStream(t, got)
						id = gjson.GetBytes(sseEvents(got)[0].data, "message.id")
					}
					if id.String() != "resp_demo" {
						t.Fatalf("expected the response id, got %q", id)
					}
					content := messagesContent(c.ContentType, got)
					blocks := phaseBlocks(t, content)
					if !slices.Equal(blocks, tc.want) && (tc.joined == nil || !slices.Equal(blocks, tc.joined)) {
						t.Fatalf("phases %v: blocks %q, want %q", phases, blocks, tc.want)
					}
					replay := replayPhaseBlocks(t, x, c, content)
					if phases == nil {
						t.Logf("Messages blocks: %q", blocks)
						unlabeled, history = got, replay
					} else if !bytes.Equal(got, unlabeled) || replay != history {
						t.Fatalf("phases %v changed the Messages answer or its replay: %s, %s", phases, got, replay)
					}
					if tc.name == "tools" {
						content[1], content[2] = content[2], content[1]
						replayPhaseBlocks(t, x, c, content)
					}
				}
			})
		}
	}
}

func phaseAnswer(t *testing.T, output []map[string]any, stream bool) string {
	t.Helper()
	response := map[string]any{"id": "resp_demo", "object": "response", "model": "gpt-5.5", "status": "completed", "output": output}
	if !stream {
		b, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var wire strings.Builder
	seq := 0
	emit := func(event string, fields map[string]any) {
		fields["type"], fields["sequence_number"] = "response."+event, seq
		seq++
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&wire, "event: response.%s\ndata: %s\n\n", event, b)
	}
	created := maps.Clone(response)
	created["status"], created["output"] = "in_progress", []any{}
	emit("created", map[string]any{"response": created})
	for i, item := range output {
		start := maps.Clone(item)
		start["status"] = "in_progress"
		if item["id"] == "msg_b" {
			delete(start, "phase")
		}
		part := func(event string, index int, key string, value any) {
			emit(event, map[string]any{"item_id": item["id"], "output_index": i, "content_index": index, key: value})
		}
		switch item["type"] {
		case "message":
			start["content"] = []any{}
			emit("output_item.added", map[string]any{"output_index": i, "item": start})
			for j, p := range item["content"].([]map[string]any) {
				part("content_part.added", j, "part", map[string]any{"type": "output_text", "text": "", "annotations": []string{}})
				for _, r := range p["text"].(string) {
					part("output_text.delta", j, "delta", string(r))
				}
				part("output_text.done", j, "text", p["text"])
				part("content_part.done", j, "part", p)
			}
		case "function_call":
			start["arguments"] = ""
			emit("output_item.added", map[string]any{"output_index": i, "item": start})
			emit("function_call_arguments.delta", map[string]any{"item_id": item["id"], "output_index": i, "delta": item["arguments"]})
			emit("function_call_arguments.done", map[string]any{"item_id": item["id"], "output_index": i, "arguments": item["arguments"], "name": item["name"]})
		case "reasoning":
			delete(start, "encrypted_content")
			start["summary"] = []any{}
			emit("output_item.added", map[string]any{"output_index": i, "item": start})
			summary := item["summary"].([]map[string]any)[0]
			emit("reasoning_summary_part.added", map[string]any{"item_id": item["id"], "output_index": i, "summary_index": 0, "part": map[string]string{"type": "summary_text", "text": ""}})
			emit("reasoning_summary_text.delta", map[string]any{"item_id": item["id"], "output_index": i, "summary_index": 0, "delta": summary["text"]})
			emit("reasoning_summary_text.done", map[string]any{"item_id": item["id"], "output_index": i, "summary_index": 0, "text": summary["text"]})
			emit("reasoning_summary_part.done", map[string]any{"item_id": item["id"], "output_index": i, "summary_index": 0, "part": summary})
		}
		emit("output_item.done", map[string]any{"output_index": i, "item": item})
	}
	emit("completed", map[string]any{"response": response})
	return wire.String()
}

func checkNativePhases(t *testing.T, x *env, c translation, stream bool, output []map[string]any) {
	t.Helper()
	c.Path = "/v1/responses"
	c.Body = fmt.Sprintf(`{"stream":%t,"input":[{"role":"user","content":"go"}]}`, stream)
	resp, answer, _ := x.send(t, c, nil)
	if resp.StatusCode != http.StatusOK || string(answer) != c.Response {
		t.Fatalf("native response changed: %d %s", resp.StatusCode, answer)
	}
	items := answerItems(t, c.ContentType, answer)
	if len(items) != len(output) {
		t.Fatalf("got %d native items, want %d", len(items), len(output))
	}
	for i, item := range items {
		want, _ := json.Marshal(output[i])
		if item.Raw != string(want) {
			t.Fatalf("native item %d: got %s, want %s", i, item.Raw, want)
		}
		c.Body, _ = sjson.SetRaw(c.Body, "input.-1", item.Raw)
	}
	for _, item := range items {
		if item.Get("type").String() == "function_call" {
			c.Body, _ = sjson.Set(c.Body, "input.-1", map[string]any{"type": "function_call_output", "call_id": item.Get("call_id").String(), "output": "ok"})
		}
	}
	c.Body, _ = sjson.SetRaw(c.Body, "input.-1", `{"role":"user","content":"continue"}`)
	_, _, sent := x.send(t, c, nil)
	if got := gjson.GetBytes(sent.Body, "input").Raw; got != gjson.Get(c.Body, "input").Raw {
		t.Fatalf("native input changed: %s", got)
	}
}

func phaseBlocks(t *testing.T, content []map[string]any) []string {
	t.Helper()
	var blocks []string
	for _, b := range content {
		switch b["type"] {
		case "text", "thinking":
			kind := b["type"].(string)
			blocks = append(blocks, kind+" "+b[kind].(string))
		case "redacted_thinking":
			blocks = append(blocks, "redacted_thinking")
		case "tool_use":
			input, _ := json.Marshal(b["input"])
			blocks = append(blocks, fmt.Sprintf("tool_use %s %s %s", b["id"], b["name"], input))
		default:
			t.Fatalf("unexpected block %v", b)
		}
	}
	return blocks
}

func replayPhaseBlocks(t *testing.T, x *env, c translation, content []map[string]any) string {
	t.Helper()
	var results []map[string]any
	var ids []string
	for _, b := range content {
		if b["type"] == "tool_use" {
			ids = append(ids, b["id"].(string))
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": b["id"], "content": "result " + b["id"].(string)})
		}
	}
	var followup any = "continue"
	if len(results) != 0 {
		followup = results
	}
	c.Body, _ = sjson.Set(c.Body, "messages.-1", map[string]any{"role": "assistant", "content": content})
	c.Body, _ = sjson.Set(c.Body, "messages.-1", map[string]any{"role": "user", "content": followup})
	_, _, sent := x.send(t, c, nil)
	input := gjson.GetBytes(sent.Body, "input")
	want := conversation(vendors.Anthropic, []byte(c.Body))
	n := len(want)
	if content[0]["type"] == "thinking" {
		n++
	}
	if got := conversation(vendors.OpenAI, sent.Body); !slices.Equal(got, want) || len(input.Array()) != n || bytes.Contains(sent.Body, []byte(`"phase"`)) {
		t.Fatalf("replayed %s, want %d items with %v and no phases", input.Raw, n, want)
	}
	var calls, replies, normalized []string
	seen := map[string]bool{"msg_a": true, "msg_b": true, "fc_1": true, "fc_2": true}
	for _, item := range input.Array() {
		raw := item.Raw
		kind := item.Get("type").String()
		assistant := item.Get("role").String() == "assistant"
		if assistant && (item.Get("content.#").Int() != 1 || item.Get("content.0.type").String() != "output_text") {
			t.Fatalf("expected one replayed text block per assistant item, got %s", raw)
		}
		if kind == "function_call" || assistant {
			id := checkOpenAIItem(t, item, vendors.OpenAI)
			if seen[id] {
				t.Fatalf("reused item id %q", id)
			}
			seen[id] = true
			raw, _ = sjson.Delete(raw, "id")
		}
		switch kind {
		case "function_call":
			calls = append(calls, item.Get("call_id").String())
		case "function_call_output":
			replies = append(replies, item.Get("call_id").String())
		}
		normalized = append(normalized, raw)
	}
	if !slices.Equal(calls, ids) || !slices.Equal(replies, ids) {
		t.Fatalf("calls %v and results %v, want %v", calls, replies, ids)
	}
	return canonical("[" + strings.Join(normalized, ",") + "]")
}
