// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

func TestTranslatedInputOverflow(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "acme", Kind: vendors.OpenAI, BaseURL: x.openai.srv.URL,
		APIKey: "project-test", Models: []string{"gpt-5.5"}, Status: statusFailing})
	const rejection = `{"code":"context_length_exceeded","message":"Input exceeds the context window"}`
	const wantMessage = "prompt is too long: Input exceeds the context window"
	const whole = `{"object":"response","status":"failed","error":` + rejection + `,"output":[],"usage":{"input_tokens":23,"input_tokens_details":{"cached_tokens":3},"output_tokens":2,"total_tokens":25}}`
	const created = `data: {"type":"response.created","response":{"id":"resp_test","status":"in_progress","output":[]}}` + "\n\n"
	const failed = `data: {"type":"response.failed","response":` + whole + `}` + "\n\n"
	const first = `data: {"type":"error","code":"context_length_exceeded","message":"Input exceeds the context window"}` + "\n\n"
	const text = created + `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_test","role":"assistant","status":"in_progress","content":[]}}

data: {"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"msg_test","part":{"type":"output_text","text":""}}

data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_test","delta":"Already sent"}

`
	const httpError = `{"message":"other message","error":` + rejection + `,"input":"other input"}`
	for _, tc := range []struct {
		name    string
		status  int
		stream  bool
		wire    string
		started bool
	}{
		{"bad-request", 400, false, httpError, false},
		{"bad-gateway", 502, false, httpError, false},
		{"stream-bad-request", 400, true, strings.Replace(httpError, `"code":`, `"param":"input","type":"invalid_request_error","code":`, 1), false},
		{"stream-bad-gateway", 502, true, httpError, false},
		{"prefixed", 502, false, strings.Replace(httpError, "Input exceeds", "prompt is too long: Input exceeds", 1), false},
		{"failed", 200, false, whole, false},
		{"error", 200, true, first, false},
		{"nested-error", 200, true, `data: {"type":"error","error":` + rejection + `}` + "\n\n", false},
		{"first-failed", 200, true, failed, false},
		{"created-then-failed", 200, true, created + failed, false},
		{"text-then-error", 200, true, text + first + failed, true},
		{"text-then-failed", 200, true, text + failed + first, true},
	} {
		for _, model := range []string{"gpt-5.5", "acme/gpt-5.5"} {
			t.Run(tc.name+"/"+model, func(t *testing.T) {
				c := translation{Path: "/v1/messages?beta=true", Target: vendors.OpenAI, Status: tc.status, Response: tc.wire,
					Body:        fmt.Sprintf(`{"messages":[{"role":"user","content":"private input"}],"max_tokens":200,"stream":%t}`, tc.stream),
					ContentType: "application/json", VendorHeaders: map[string]string{"Retry-After": "7", shouldRetryHeader: "true"}}
				if tc.status == 200 && tc.stream {
					c.ContentType = "text/event-stream"
				}
				n := len(x.waitCalls(0))
				resp, got, sent := x.send(t, c, func(body []byte) []byte {
					b, _ := sjson.SetBytes(body, "model", model)
					return b
				})
				if sent.URI != "/v1/responses" || gjson.GetBytes(sent.Body, "stream").Bool() != tc.stream {
					t.Fatalf("wrong vendor request: %s, stream=%v", sent.URI, gjson.GetBytes(sent.Body, "stream"))
				}
				x.running.Wait()
				calls := x.waitCalls(0)
				if len(calls) != n+1 || calls[n].OK || len(x.projects.statusWrites()) != 0 {
					t.Errorf("want one failed call without resetting provider status; got %d calls, status writes %v", len(calls)-n, x.projects.statusWrites())
				}
				wantKind, wantUsage := usage.ReportMissing, usage.Tokens{}
				if strings.Contains(tc.wire, whole) && tc.name != "text-then-error" {
					wantKind, wantUsage = usage.ReportFinal, usage.Tokens{Input: 20, CacheRead: 3, Output: 2}
				}
				if len(calls) == n+1 && (calls[n].ReportKind != wantKind || calls[n].Usage != wantUsage) {
					t.Errorf("failure report: %s %+v, want %s %+v", calls[n].ReportKind, calls[n].Usage, wantKind, wantUsage)
				}
				noInternals(t, got)
				kind, status, retry, delay := "invalid_request_error", 400, "", "7"
				if tc.status == 502 {
					kind, status, retry = "api_error", 502, "false"
				}
				if tc.started {
					status, delay = 200, ""
					events := sseEvents(got)
					if len(events) == 0 || events[len(events)-1].name != "error" || strings.Count(string(got), "event: error\n") != 1 ||
						strings.Contains(string(got), "message_stop") || strings.Count(string(got), "Already sent") != 1 {
						t.Fatalf("want original text and one terminal error, got %s", got)
					}
					got = events[len(events)-1].data
				}
				want := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, kind, wantMessage)
				if resp.StatusCode != status || resp.Header.Get(shouldRetryHeader) != retry || resp.Header.Get("Retry-After") != delay || canonical(string(got)) != canonical(want) {
					t.Errorf("got %d retry=%q delay=%q %s; want %d retry=%q delay=%q %s", resp.StatusCode, resp.Header.Get(shouldRetryHeader), resp.Header.Get("Retry-After"), got, status, retry, delay, want)
				}
			})
		}
	}
}

func TestTranslatedInputOverflowEvidence(t *testing.T) {
	x := newEnv(t)
	const code = `"code":"context_length_exceeded"`
	const prefix = "prompt is too long: "
	for _, tc := range []struct {
		name, body, want string
		stream           bool
	}{
		{"missing-message", `{"message":"not the error","error":{` + code + `}}`, prefix, false},
		{"other-message", `{"type":"error","message":"not the error","error":{` + code + `,"message":"rejected"}}`, prefix + "rejected", true},
		{"missing-event-message", `{"type":"response.failed","message":"not the error","response":{"error":{` + code + `}}}`, prefix, true},
		{"nested-message", `{"type":"error",` + code + `,"error":{"message":"not the error"}}`, prefix, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := translation{Path: "/v1/messages", Target: vendors.OpenAI, Status: 502, Response: tc.body, ContentType: "application/json",
				Body: fmt.Sprintf(`{"messages":[{"role":"user","content":"private input"}],"max_tokens":200,"stream":%t}`, tc.stream)}
			if tc.stream {
				c.Status, c.ContentType, c.Response = 200, "text/event-stream", "data: "+tc.body+"\n\n"
			}
			_, got, _ := x.send(t, c, nil)
			if msg := gjson.GetBytes(got, "error.message").String(); msg != tc.want {
				t.Errorf("got %q, want %q", msg, tc.want)
			}
		})
	}
}

func TestTranslatedInputOverflowUsage(t *testing.T) {
	x := newEnv(t)
	c := translation{Path: "/v1/messages", Target: vendors.OpenAI, Status: 200, ContentType: "text/event-stream",
		Body: `{"messages":[{"role":"user","content":"test"}],"max_tokens":200,"stream":true}`,
		Response: `data: {"type":"response.created","response":{"id":"resp_test","status":"in_progress","output":[],"usage":{"input_tokens":8,"output_tokens":1}}}

data: {"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded","message":"too much input"},"usage":{}}}

`}
	x.send(t, c, nil)
	x.running.Wait()
	calls := x.waitCalls(0)
	if len(calls) != 1 || calls[0].OK || calls[0].ReportKind != usage.ReportPartial || calls[0].Usage != (usage.Tokens{Input: 8, Output: 1}) {
		t.Error("want the last reported usage on one failed call")
	}
}

func TestTranslatedInputOverflowPrivacy(t *testing.T) {
	x := newEnv(t)
	for _, stream := range []bool{false, true} {
		output := []map[string]any{{"type": "message", "id": "msg_a", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "ok"}}}}
		c := translation{Path: "/v1/messages", Target: vendors.OpenAI, Status: 200, ContentType: "application/json",
			Body:     fmt.Sprintf(`{"messages":[{"role":"user","content":"private input"}],"max_tokens":200,"stream":%t}`, stream),
			Response: strings.ReplaceAll(phaseAnswer(t, output, stream), `"object":"response"`, `"object":"response","metadata":{"note":"private response"}`)}
		if stream {
			c.ContentType = "text/event-stream"
		}
		for _, fail := range []bool{false, true} {
			if fail {
				const rejection = `{"type":"error","error":{"message":"temporary","details":"private error"}}`
				c.Status, c.Response = 502, rejection
				if stream {
					c.Status, c.Response = 200, "data: "+rejection+"\n\n"
				}
			}
			resp, got, _ := x.send(t, c, nil)
			noInternals(t, got)
			if strings.Contains(string(got), "private") || resp.Header.Get(shouldRetryHeader) != "" ||
				fail && (resp.StatusCode != 502 || gjson.GetBytes(got, "error.message").String() != "temporary") || !fail && resp.StatusCode != 200 {
				t.Fatalf("stream=%t fail=%t: unexpected translated response: %d %s", stream, fail, resp.StatusCode, got)
			}
		}
	}
}

func TestTranslatedInputOverflowScope(t *testing.T) {
	x := newEnv(t)
	const code = `"code":"context_length_exceeded"`
	const message = `"message":"Input exceeds the context window"`
	const rejection = `{"error":{` + code + `,` + message + `}}`
	for _, tc := range []struct {
		name   string
		status int
		wire   string
		retry  string
	}{
		{"same-text", 502, `{"error":{` + message + `}}`, ""},
		{"type-only", 400, `{"error":{"type":"context_length_exceeded",` + message + `}}`, ""},
		{"different-code", 400, `{"error":{"code":"invalid_prompt",` + message + `}}`, ""},
		{"embedded-json", 502, fmt.Sprintf(`{"error":{"message":%q}}`, rejection), ""},
		{"temporary", 502, `{"error":{"message":"temporarily unavailable"}}`, ""},
		{"count", 502, rejection, "false"},
		{"native", 502, rejection, ""},
		{"reverse", 502, rejection, ""},
		{"gemini", 502, rejection, ""},
		{"stream-no-code", 200, `data: {"type":"error","error":{"type":"api_error",` + message + `}}` + "\n\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := translation{Path: "/v1/messages", Target: vendors.OpenAI, Status: tc.status, ContentType: "application/json", Response: tc.wire,
				Body: `{"messages":[{"role":"user","content":"test"}],"max_tokens":200}`}
			status := tc.status
			switch tc.name {
			case "count":
				c.Path = countTokensPath + "?beta=true"
			case "native", "reverse":
				c.Path, c.Body = "/v1/responses", `{"input":"test"}`
				if tc.name == "reverse" {
					c.Target = vendors.Anthropic
				}
			case "gemini":
				c.Target = vendors.Gemini
			case "stream-no-code":
				c.Body, _ = sjson.Set(c.Body, "stream", true)
				status, c.ContentType = 502, "text/event-stream"
			}
			before := len(x.waitCalls(0))
			resp, got, _ := x.send(t, c, nil)
			if resp.StatusCode != status || strings.Contains(string(got), "prompt is too long:") || resp.Header.Get(shouldRetryHeader) != tc.retry {
				t.Errorf("unexpected status, retry or overflow signal: %d %q %s", resp.StatusCode, resp.Header.Get(shouldRetryHeader), got)
			}
			if tc.name == "native" && string(got) != rejection {
				t.Errorf("passthrough changed the error: %s", got)
			}
			x.running.Wait()
			if tc.name == "count" && len(x.waitCalls(0)) != before {
				t.Error("token counting was recorded as generation")
			}
		})
	}
}
