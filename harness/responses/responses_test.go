// SPDX-License-Identifier: Apache-2.0

package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/harness/core"
)

func endpoint(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(handle)
	t.Cleanup(s.Close)
	return s.URL
}

func streamBody(t *testing.T, events ...string) *Model {
	t.Helper()
	return New(endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}), "", nil, nil)
}

func unheard(core.Delta) {}

const (
	reasoning = `{"type":"reasoning","id":"rs_1","encrypted_content":"final","summary":[{"type":"summary_text","text":"First"},{"type":"summary_text","text":"Second"}]}`
	message   = `{"type":"message","id":"msg_1","status":"completed","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"A"},{"type":"output_text","text":"B"}]}`
	signature = `{"type":"reasoning","id":"rs_2","encrypted_content":"signature","summary":[]}`
	call      = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read","arguments":"{\"offset\":9007199254740993}","status":"completed"}`
	callDone  = `{"type":"response.output_item.done","output_index":0,"item":` + call + `}`
)

func TestStream(t *testing.T) {
	items := []string{reasoning, message, call, signature}
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/proxy/route/v1/responses" || r.Header.Get("X-Route") != "abc" || r.Header.Get("X-Request-Tag") != "tag" ||
			r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("wrong model route or headers")
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		for field, want := range map[string]string{
			"model": `"provider/model"`, "instructions": `"task"`,
			"input": `[{"call_id":"before","output":"file","type":"function_call_output"}]`,
			"tools": `[{"description":"Read a file","name":"Read","parameters":{"type":"object"},"strict":false,"type":"function"}]`,
			"store": `false`, "stream": `true`, "include": `["reasoning.encrypted_content"]`, "max_output_tokens": `4096`,
		} {
			if string(body[field]) != want {
				t.Errorf("%s = %s, want %s", field, body[field], want)
			}
		}
		var reasoningOptions struct{ Effort, Summary string }
		if json.Unmarshal(body["reasoning"], &reasoningOptions) != nil || reasoningOptions.Effort != "high" || reasoningOptions.Summary != "auto" || body["previous_response_id"] != nil {
			t.Error("wrong reasoning or conversation options")
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		fmt.Fprint(w, ": keepalive\r\n\r\nevent: response.created\r\ndata: {\"type\":\"response.created\",\r\ndata: \"response\":{\"id\":\"resp_1\"}}\r\n\r\n")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"provisional"}}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"First"}

data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"Second"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"A"}

data: {"type":"response.output_text.delta","output_index":1,"content_index":1,"delta":"B"}

data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{"}

`)
		for i, item := range items {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item)
		}
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[%s],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":3},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":4}}}}`+"\n\n", strings.Join(items, ","))
	})
	models := map[string]core.ModelInfo{"provider/model": {MaxOutputTokens: 4096, Efforts: []string{"high"}}}
	headers := map[string]string{"X-Route": "abc", "x-request-tag": "tag"}
	req := core.Request{Model: "provider/model", Instructions: "task", Effort: "high",
		Input: []core.Item{{Result: &core.ToolResult{CallID: "before", Output: "file"}}},
		Tools: []core.Definition{{Name: "Read", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	var model core.Model = New(ep+"/proxy/route/", "test-token", headers, models)
	for range 2 {
		var deltas []core.Delta
		result, err := model.Stream(t.Context(), req, func(d core.Delta) { deltas = append(deltas, d) })
		if err != nil {
			t.Fatal(err)
		}
		if result.Refused || result.StopReason != "" || !slices.EqualFunc(result.Output, items, func(item core.Item, want string) bool { return string(item.Raw) == want }) ||
			result.Usage != (core.Usage{InputTokens: 12, CacheReadTokens: 5, CacheWriteTokens: 3, OutputTokens: 9}) {
			t.Fatalf("wrong replay, stop or usage: %+v", result)
		}
		for i, item := range result.Output {
			if item.Index != int64(i) || (item.Call != nil) != (i == 2) || item.Reasoning != (i == 0 || i == 3) {
				t.Fatalf("wrong block %d: %+v", i, item)
			}
		}
		if got := result.Output[2].Call; got.ID != "call_1" || got.Name != "Read" || string(got.Arguments) != `{"offset":9007199254740993}` {
			t.Fatalf("call = %+v", got)
		}
		if item := result.Output[1]; item.Role != "assistant" || item.Phase == nil || *item.Phase != "commentary" || item.Text != "AB" || result.Output[0].Text != "First\n\nSecond" || result.Output[3].Text != "" {
			t.Fatalf("wrong message or reasoning: %+v", result.Output)
		}
		want := []core.Delta{{Index: 0, Reasoning: true, Text: "First"}, {Index: 0, Reasoning: true, Text: "\n\nSecond"}, {Index: 1, Text: "A"}, {Index: 1, Text: "B"}}
		if !slices.Equal(deltas, want) {
			t.Fatalf("wrong live deltas: %+v", deltas)
		}
	}
}

func TestInputAndReplay(t *testing.T) {
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/responses?version=2" || r.Header.Values("Authorization") != nil || r.Header.Get("X-API-Key") != "test-key" {
			t.Error("wrong route or authentication for a custom model endpoint")
		}
		var body struct{ Input []json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		want := []string{
			`{"content":[{"text":"notice","type":"input_text"}],"role":"developer"}`,
			`{"content":[{"text":"picture","type":"input_text"},{"image_url":"data:image/png;base64,cG5n","type":"input_image"}],"role":"user"}`,
			`{"content":"prior text","role":"assistant"}`,
			`{"arguments":"{\"n\":9007199254740993}","call_id":"before","name":"Read","type":"function_call"}`,
			`{"call_id":"before","output":"error","type":"function_call_output"}`,
			reasoning, message, call, signature,
			`{"call_id":"call_1","output":"done","type":"function_call_output"}`,
		}
		if !slices.EqualFunc(body.Input, want, func(raw json.RawMessage, expected string) bool { return string(raw) == expected }) {
			t.Errorf("wrong input: %s", body.Input)
		}
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"output":[%s]}}`+"\n\n", message)
	})
	input := []core.Item{
		{Role: "developer", Text: "notice"},
		{Role: "user", Text: "picture", Images: []core.Image{{MediaType: "image/png", Data: []byte("png")}}},
		{Role: "assistant", Text: "prior text"},
		{Call: &core.Call{ID: "before", Name: "Read", Arguments: json.RawMessage(`{"n":9007199254740993}`)}},
		{Result: &core.ToolResult{CallID: "before", Output: "error", IsError: true}},
		{Reasoning: true, Raw: json.RawMessage(reasoning)},
		{Role: "assistant", Text: "not the replay", Raw: json.RawMessage(message)},
		{Call: &core.Call{ID: "call_1"}, Raw: json.RawMessage(call)},
		{Reasoning: true, Raw: json.RawMessage(signature)},
		{Result: &core.ToolResult{CallID: "call_1", Output: "done"}},
	}
	model := New(ep+"?version=2", "", map[string]string{"X-API-Key": "test-key"}, nil)
	if _, err := model.Stream(t.Context(), core.Request{Model: "model", Input: input}, unheard); err != nil {
		t.Fatal(err)
	}
}

func TestHiddenStreamAndLargeFinalItem(t *testing.T) {
	text := strings.Repeat("word ", 20000)
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["reasoning"] != nil || body["tools"] != nil || string(body["input"]) != "[]" {
			t.Error("unexpected options for a summary by a non-reasoning model")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}],"usage":{"output_tokens":90}}}`+"\n\n", text)
	})
	res, err := New(ep, "", nil, nil).Stream(t.Context(), core.Request{Model: "plain"}, unheard)
	if err != nil || len(res.Output) != 1 || res.Output[0].Text != text || res.Usage.OutputTokens != 90 || res.Output[0].Call != nil {
		t.Fatalf("summary items = %d, usage = %+v, err = %v", len(res.Output), res.Usage, err)
	}
}

func TestExplicitStopAndParallelCalls(t *testing.T) {
	second := `{"type":"function_call","call_id":"call_2","name":"Bash","arguments":"{}"}`
	model := streamBody(t,
		`{"type":"response.output_item.done","output_index":1,"item":`+second+`}`,
		callDone,
		`{"type":"response.completed","response":{"status":"completed","stop_reason":"tool_use"}}`,
	)
	res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { t.Errorf("unexpected delta: %+v", d) })
	if err != nil || res.StopReason != "tool_use" || len(res.Output) != 2 || string(res.Output[0].Raw) != call || string(res.Output[1].Raw) != second {
		t.Fatalf("parallel tool response: %+v, err = %v", res, err)
	}
	for i, id := range []string{"call_1", "call_2"} {
		if item := res.Output[i]; item.Call == nil || item.Call.ID != id || item.Index != int64(i) {
			t.Fatalf("wrong tool order or attribution: %+v", res.Output)
		}
	}
}

func TestCallsAndMessagesKeepOutputOrder(t *testing.T) {
	model := streamBody(t, callDone,
		`{"type":"response.output_item.done","output_index":1,"item":`+message+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+call+`,`+message+`]}}`,
	)
	res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { t.Errorf("unexpected delta: %+v", d) })
	if err != nil || len(res.Output) != 2 || string(res.Output[0].Raw) != call || string(res.Output[1].Raw) != message {
		t.Fatalf("output: %+v, err = %v", res, err)
	}
	if res.Output[0].Index != 0 || res.Output[0].Call == nil || res.Output[1].Index != 1 || res.Output[1].Text != "AB" {
		t.Fatalf("wrong output order: %+v", res.Output)
	}
}

func TestFinishedOutputCountsNotTheStream(t *testing.T) {
	const opaque = `{"type":"opaque","payload":"private"}`
	write := strings.Replace(call, "Read", "Write", 1)
	model := streamBody(t, callDone,
		`{"type":"response.output_text.delta","output_index":1,"delta":"A"}`,
		`{"type":"response.output_item.done","output_index":1,"item":`+message+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+opaque+`,`+message+`,`+write+`]}}`,
	)
	var deltas []core.Delta
	res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { deltas = append(deltas, d) })
	if err != nil || len(res.Output) != 3 || string(res.Output[0].Raw) != opaque || res.Output[0].Text != "" || res.Output[1].Text != "AB" ||
		res.Output[2].Call.Name != "Write" || !slices.Equal(deltas, []core.Delta{{Index: 1, Text: "A"}}) {
		t.Fatalf("wrong final output: %+v, deltas = %+v, err = %v", res, deltas, err)
	}
}

func TestIncompleteKeepsPartialAndUsage(t *testing.T) {
	model := streamBody(t,
		`{"type":"response.output_text.delta","output_index":3,"delta":"cut"}`,
		`{"type":"response.incomplete","response":{"stop_reason":"max_tokens","incomplete_details":{"reason":"max_output_tokens"},"usage":{"output_tokens":3}}}`,
	)
	var deltas []core.Delta
	res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { deltas = append(deltas, d) })
	if err == nil || len(res.Output) != 0 || res.Usage.OutputTokens != 3 || res.StopReason != "max_tokens" || !slices.Equal(deltas, []core.Delta{{Index: 3, Text: "cut"}}) {
		t.Fatalf("incomplete response: %+v, deltas = %+v, err = %v", res, deltas, err)
	}
}

func TestNeedsSuccessfulAndCompleteCalls(t *testing.T) {
	for name, terminal := range map[string]string{
		"EOF": "", "done sentinel": "[DONE]", "bad JSON": `{`,
		"stream error":     `{"type":"error","code":"server_error","message":"gone"}`,
		"failed":           `{"type":"response.failed","response":{"error":{"code":"invalid_prompt","message":"no"}}}`,
		"incomplete":       `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`,
		"wrong status":     `{"type":"response.completed","response":{"status":"failed","output":[` + call + `]}}`,
		"unfinished item":  `{"type":"response.completed","response":{"status":"completed","output":[` + strings.Replace(call, "completed", "in_progress", 1) + `]}}`,
		"missing response": `{"type":"response.completed"}`,
		"cancelled":        `{"type":"response.cancelled"}`,
	} {
		t.Run(name, func(t *testing.T) {
			model := streamBody(t, callDone, terminal)
			res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { t.Errorf("unexpected delta: %+v", d) })
			if err == nil || len(res.Output) != 0 {
				t.Fatalf("released unfinished response: %+v, %v", res, err)
			}
		})
	}
}

func TestBatchWithPendingItem(t *testing.T) {
	for _, event := range []string{
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call"}}`,
	} {
		model := streamBody(t, callDone, event, `{"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":8}}}`)
		res, err := model.Stream(t.Context(), core.Request{Model: "model"}, unheard)
		if err == nil || len(res.Output) != 0 || res.Usage.OutputTokens != 8 {
			t.Fatalf("%s: released invalid batch or lost usage: %+v, %v", event, res, err)
		}
	}
}

func TestRefusal(t *testing.T) {
	for _, tc := range []struct{ stop, content string }{
		{"", `{"type":"refusal","refusal":"No"}`},
		{"refusal", `{"type":"output_text","text":"No"}`},
	} {
		item := `{"type":"message","role":"assistant","content":[` + tc.content + `]}`
		completed := `{"type":"response.completed","response":{"status":"completed","stop_reason":"` + tc.stop + `","output":[`
		model := streamBody(t, completed+item+`]}}`)
		req := core.Request{Model: "model"}
		res, err := model.Stream(t.Context(), req, func(d core.Delta) { t.Errorf("unexpected delta: %+v", d) })
		if err != nil || !res.Refused || len(res.Output) != 1 || res.Output[0].Role != "assistant" || res.Output[0].Text != "No" || res.Output[0].Call != nil {
			t.Fatalf("visible refusal: %+v, err = %v", res, err)
		}
		if summary, err := model.Stream(t.Context(), req, unheard); err != nil || !summary.Refused {
			t.Fatalf("unmarked refusal in summary: %+v, err = %v", summary, err)
		}
		model = streamBody(t, callDone, completed+call+`,`+item+`]}}`)
		res, err = model.Stream(t.Context(), req, unheard)
		if err != nil || !res.Refused {
			t.Fatalf("mixed refusal and call: %+v, err = %v", res, err)
		}
	}
}

func TestStreamedRefusalCounts(t *testing.T) {
	for _, event := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","content":[{"type":"refusal","refusal":"No"}]}}`,
		`{"type":"response.refusal.delta","output_index":0,"delta":"No"}`,
		`{"type":"response.refusal.done","output_index":1,"refusal":"No"}`,
		`{"type":"response.content_part.done","output_index":1,"part":{"type":"refusal","refusal":"No"}}`,
	} {
		model := streamBody(t, event, `{"type":"response.completed","response":{"status":"completed","output":[`+call+`]}}`)
		res, err := model.Stream(t.Context(), core.Request{Model: "model"}, unheard)
		if err != nil || !res.Refused {
			t.Fatalf("%s: lost the refusal: %+v, %v", event, res, err)
		}
	}
}

func TestTruncationOverridesCompleted(t *testing.T) {
	for _, reason := range []string{"max_tokens", "MAX_TOKENS", "length", "max_output_tokens", "model_context_window_exceeded", "content_filter"} {
		model := streamBody(t, callDone, `{"type":"response.completed","response":{"status":"completed","stop_reason":"`+reason+`","output":[`+call+`,`+message+`],"usage":{"output_tokens":9}}}`)
		res, err := model.Stream(t.Context(), core.Request{Model: "model"}, func(d core.Delta) { t.Errorf("unexpected delta: %+v", d) })
		if err == nil || len(res.Output) != 0 || res.Usage.OutputTokens != 9 || res.StopReason != reason {
			t.Fatalf("%s: released truncated output: %+v, err = %v", reason, res, err)
		}
	}
}

func TestFailure(t *testing.T) {
	for _, tc := range []struct {
		status          int
		code, typ, want string
		temporary       bool
	}{
		{401, "", "", "auth_failed", false},
		{403, "context_length_exceeded", "", "auth_failed", false},
		{408, "", "", "model_unavailable", true},
		{413, "", "", "context_too_long", false},
		{429, "", "", "rate_limited", true},
		{429, "insufficient_quota", "", "rate_limited", false},
		{500, "", "", "model_unavailable", true},
		{502, "context_length_exceeded", "", "model_unavailable", false},
		{529, "", "", "model_unavailable", true},
		{400, "context_length_exceeded", "", "context_too_long", false},
		{400, "bad_request", "", "harness_failed", false},
		{400, "invalid_api_key", "server_error", "auth_failed", false},
		{400, "bad_request", "overloaded_error", "model_unavailable", true},
		{404, "model_not_found", "", "model_unavailable", false},
		{0, "rate_limit_exceeded", "", "rate_limited", true},
		{0, "server_error", "", "model_unavailable", true},
		{0, "context_length_exceeded", "", "context_too_long", false},
		{0, "", "request_too_large", "context_too_long", false},
		{0, "", "permission_error", "auth_failed", false},
		{0, "", "", "harness_failed", false},
	} {
		ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
			body := `{"error":{"code":"` + tc.code + `","type":"` + tc.typ + `","message":"429 in the text"}}`
			if tc.status != 0 {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, body)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":%s}\n\n", body)
		})
		_, err := New(ep, "", nil, nil).Stream(t.Context(), core.Request{Model: "model"}, unheard)
		var failure *core.ModelError
		if !errors.As(fmt.Errorf("wrapped: %w", err), &failure) {
			t.Fatalf("missing model error: %v", err)
		}
		if failure.Message != "429 in the text" || failure.Kind != tc.want || failure.Temporary != tc.temporary || (failure.HTTPStatus == nil) != (tc.status == 0) || (failure.HTTPStatus != nil && *failure.HTTPStatus != tc.status) {
			t.Errorf("status %d code %q type %q: got %+v, want %s", tc.status, tc.code, tc.typ, *failure, tc.want)
		}
	}
}

func TestWhatTheServiceSaysAboutTryingAgain(t *testing.T) {
	for _, tc := range []struct {
		after, should string
		wait          time.Duration
		temporary     bool
	}{
		{"", "", 0, true}, {"2", "", 2 * time.Second, true}, {"Wed, 21 Oct 2015 07:28:00 GMT", "", 0, true}, {"2", "false", 2 * time.Second, false},
	} {
		ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", tc.after)
			w.Header().Set("X-Should-Retry", tc.should)
			w.WriteHeader(http.StatusBadGateway)
		})
		_, err := New(ep, "", nil, nil).Stream(t.Context(), core.Request{Model: "model"}, unheard)
		var failure *core.ModelError
		if !errors.As(err, &failure) || failure.RetryAfter != tc.wait || failure.Temporary != tc.temporary {
			t.Errorf("%+v: %+v", tc, err)
		}
	}
}

func TestCutConnection(t *testing.T) {
	cut := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"live\"}\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	for name, model := range map[string]*Model{
		"nobody there": New("http://127.0.0.1:1", "", nil, nil), "in the answer": New(cut, "", nil, nil), "before its end": streamBody(t, callDone),
	} {
		res, err := model.Stream(t.Context(), core.Request{Model: "model"}, unheard)
		var failure *core.ModelError
		if !errors.As(err, &failure) || !failure.Temporary || failure.Kind != "harness_failed" || failure.HTTPStatus != nil || len(res.Output) != 0 {
			t.Errorf("%s: %+v, %+v", name, res, err)
		}
	}
}

func TestAnAnswerThatDoesNotBegin(t *testing.T) {
	for name, says := range map[string]string{"no word": "", "no event": ": wait\n\n"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			left := make(chan struct{})
			m := New(endpoint(t, func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if says != "" {
					fmt.Fprint(w, says)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
				close(left)
			}), "", nil, nil)
			m.beginWithin = 50 * time.Millisecond
			_, err := m.Stream(ctx, core.Request{Model: "model"}, unheard)
			var failure *core.ModelError
			if !errors.As(err, &failure) || !failure.Temporary || failure.Kind != "model_unavailable" || failure.Message != "the model did not begin to answer within 50ms" {
				t.Errorf("a model that does not answer: %+v", err)
			}
			<-left
		})
	}
}

func TestAnAnswerThatHasBegunMayTakeLonger(t *testing.T) {
	// On a busy machine the answer can begin late, and then a longer limit is tried.
	for limit := 100 * time.Millisecond; limit < time.Minute; limit *= 2 {
		begun := make(chan struct{})
		m := New(endpoint(t, func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"A\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-begun:
				time.Sleep(2 * limit)
			case <-r.Context().Done():
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"output\":[%s]}}\n\n", message)
		}), "", nil, nil)
		m.beginWithin = limit
		_, err := m.Stream(t.Context(), core.Request{Model: "model"}, func(core.Delta) { close(begun) })
		select {
		case <-begun:
			if err != nil {
				t.Errorf("an answer that had begun in time was given up: %v", err)
			}
			return
		default:
		}
	}
	t.Fatal("no answer began")
}

func TestFailureKeepsStopAndLatestUsage(t *testing.T) {
	model := streamBody(t, callDone,
		`{"type":"response.in_progress","response":{"usage":{"input_tokens":8,"output_tokens":2}}}`,
		`{"type":"response.failed","response":{"stop_reason":"error","error":{"code":"server_error","message":"gone"},"usage":{"input_tokens":8,"output_tokens":4}}}`,
	)
	res, err := model.Stream(t.Context(), core.Request{Model: "model"}, unheard)
	if err == nil || len(res.Output) != 0 || res.StopReason != "error" || res.Usage != (core.Usage{InputTokens: 8, OutputTokens: 4}) {
		t.Fatalf("failed response: %+v, err = %v", res, err)
	}
}

func TestNoRedirect(t *testing.T) {
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			t.Error("followed model redirect")
			return
		}
		http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
	})
	model := New(ep, "test-token", map[string]string{"X-Route": "abc"}, nil)
	_, err := model.Stream(t.Context(), core.Request{Model: "model"}, unheard)
	var failure *core.ModelError
	if !errors.As(err, &failure) || failure.HTTPStatus == nil || *failure.HTTPStatus != http.StatusTemporaryRedirect || failure.Kind != "harness_failed" {
		t.Fatalf("expected a redirect error with its HTTP status, got %v", err)
	}
}

func TestCancelWhileStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"live\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	_, err := New(ep, "", nil, nil).Stream(ctx, core.Request{Model: "model"}, func(d core.Delta) {
		if d != (core.Delta{Index: 0, Text: "live"}) {
			t.Errorf("unexpected live event %+v", d)
		}
		cancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v", err)
	}
}
