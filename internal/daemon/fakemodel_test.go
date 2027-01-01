// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type modelCall struct {
	Model     string `json:"model"`
	Stream    bool   `json:"stream"`
	MaxTokens int    `json:"max_tokens"`

	n      int
	tools  []string
	result *string
	body   string
}

func (c modelCall) confirmation() bool { return !c.Stream && c.MaxTokens == 1 }

func (c modelCall) String() string {
	return fmt.Sprintf("{%s stream=%v max_tokens=%d}", c.Model, c.Stream, c.MaxTokens)
}

type modelAnswer struct {
	text    string
	command string
	tool    string
	input   object
	status  int
	message string
}

type fakeModel struct {
	srv    *httptest.Server
	mu     sync.Mutex
	calls  []modelCall
	fail   string
	hang   bool
	answer func(modelCall) modelAnswer
}

func newFakeModel(t *testing.T) *fakeModel {
	f := &fakeModel{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeModel) failModel(model string, hang bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail, f.hang = model, hang
}

func (f *fakeModel) script(answer func(modelCall) modelAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func (f *fakeModel) seen() []modelCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeModel) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	reply := messagesReply
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/models"):
		fmt.Fprint(w, `{"data":[],"has_more":false,"first_id":null,"last_id":null}`)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/v1/messages":
	case r.Method == http.MethodPost && r.URL.Path == "/v1/responses":
		reply = responsesReply
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"type":"error","error":{"type":"not_found_error","message":"not found"}}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	c := readModelCall(body)
	f.mu.Lock()
	c.n = len(f.calls)
	f.calls = append(f.calls, c)
	fail, hang, answer := f.fail, f.hang, f.answer
	f.mu.Unlock()
	a := modelAnswer{text: "ok"}
	switch {
	case c.Model == fail && hang:
		<-r.Context().Done()
		return
	case c.Model == fail:
		a = modelAnswer{status: http.StatusServiceUnavailable, message: "upstream unavailable"}
	case answer != nil:
		a = answer(c)
	}
	if a.status != 0 {
		w.WriteHeader(a.status)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"api_error","message":%q}}`, a.message)
		return
	}
	reply(w, c, a)
}

func readModelCall(body []byte) modelCall {
	c := modelCall{body: string(body)}
	_ = json.Unmarshal(body, &c)
	var req struct {
		Tools []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"tools"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Input json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(body, &req)
	for _, t := range req.Tools {
		if t.Name == "" {
			t.Name = t.Type
		}
		c.tools = append(c.tools, t.Name)
	}
	items := req.Input
	for _, m := range req.Messages {
		if m.Role == "user" {
			items = m.Content
		}
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
	}
	_ = json.Unmarshal(items, &blocks)
	for _, b := range slices.Backward(blocks) {
		if b.Type == "tool_result" || strings.HasSuffix(b.Type, "_call_output") {
			c.result = blockText(append(b.Content, b.Output...))
			break
		}
		if len(req.Messages) == 0 {
			break
		}
	}
	return c
}

func blockText(raw json.RawMessage) *string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return &text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	for _, p := range parts {
		text += p.Text
	}
	return &text
}

func (c modelCall) shell(command string) (name string, input any) {
	type args map[string]any
	for name, in := range map[string]args{
		"Bash":          {"command": command},
		"bash":          {"command": command},
		"exec_command":  {"cmd": command},
		"shell_command": {"command": command},
	} {
		if slices.Contains(c.tools, name) {
			return name, in
		}
	}
	return "", nil
}

func (a modelAnswer) call(c modelCall) (name string, input any) {
	if a.command != "" {
		return c.shell(a.command)
	}
	return a.tool, a.input
}

func events(w io.Writer, evs ...any) {
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		var typed struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(b, &typed)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typed.Type, b)
	}
}

type object = map[string]any

func messagesReply(w http.ResponseWriter, c modelCall, a modelAnswer) {
	block, start, delta, reason := object{"type": "text", "text": a.text}, object{"type": "text", "text": ""}, object{"type": "text_delta", "text": a.text}, "end_turn"
	if name, input := a.call(c); name != "" {
		id := fmt.Sprintf("toolu_fake%d", c.n)
		args, _ := json.Marshal(input)
		block = object{"type": "tool_use", "id": id, "name": name, "input": input}
		start, delta, reason = object{"type": "tool_use", "id": id, "name": name, "input": object{}}, object{"type": "input_json_delta", "partial_json": string(args)}, "tool_use"
	}
	message := object{"id": fmt.Sprintf("msg_fake%d", c.n), "type": "message", "role": "assistant", "model": c.Model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": object{"input_tokens": 5, "output_tokens": 1}}
	if !c.Stream {
		message["content"], message["stop_reason"] = []any{block}, reason
		_ = json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	events(w,
		object{"type": "message_start", "message": message},
		object{"type": "content_block_start", "index": 0, "content_block": start},
		object{"type": "content_block_delta", "index": 0, "delta": delta},
		object{"type": "content_block_stop", "index": 0},
		object{"type": "message_delta", "delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": object{"output_tokens": 1}},
		object{"type": "message_stop"},
	)
}

func responsesReply(w http.ResponseWriter, c modelCall, a modelAnswer) {
	item := object{"type": "message", "id": "msg_fake", "role": "assistant", "status": "completed", "content": []any{object{"type": "output_text", "text": a.text, "annotations": []any{}}}}
	if name, input := a.call(c); name != "" {
		args, _ := json.Marshal(input)
		item = object{"type": "function_call", "id": fmt.Sprintf("fc_fake%d", c.n), "call_id": fmt.Sprintf("call_fake%d", c.n), "name": name, "arguments": string(args), "status": "completed"}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	events(w,
		object{"type": "response.created", "response": object{"id": "resp_fake", "status": "in_progress"}},
		object{"type": "response.output_item.added", "output_index": 0, "item": item},
		object{"type": "response.output_item.done", "output_index": 0, "item": item},
		object{"type": "response.completed", "response": object{"id": "resp_fake", "status": "completed", "output": []any{item},
			"usage": object{"input_tokens": 5, "input_tokens_details": nil, "output_tokens": 1, "output_tokens_details": nil, "total_tokens": 6}}},
	)
}
