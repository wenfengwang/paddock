// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

const (
	protoMessages  = "messages"
	protoResponses = "responses"
	protoGemini    = "gemini"
)

func (e *exchange) protocol() string {
	switch {
	case e.Vendor == "gemini":
		return protoGemini
	case strings.HasPrefix(e.Path, "/v1/responses"):
		return protoResponses
	}
	return protoMessages
}

type toolCall struct {
	id, name, args string
}

type answer struct {
	text      string
	reasoning string
	calls     []toolCall
	state     []string
	usage     tokens
	errType   string
	errMsg    string
	done      bool
}

func (e *exchange) answer() answer {
	var a answer
	if e.Status/100 != 2 {
		body := gjson.ParseBytes(e.respBody.Bytes())
		a.errMsg = body.Get("error.message").String()
		a.errType = body.Get("error.type").String()
		if e.protocol() == protoGemini {
			a.errType = body.Get("error.status").String()
		}
		a.done = true
		return a
	}
	ps := e.payloads()
	switch e.protocol() {
	case protoMessages:
		a.messages(ps)
	case protoResponses:
		a.responses(ps, e.streamed())
	default:
		a.gemini(ps)
	}
	return a
}

func (a *answer) messages(ps []gjson.Result) {
	partial := map[int64]*strings.Builder{}
	at := map[int64]int{}
	block := func(index int64, b gjson.Result) {
		switch b.Get("type").String() {
		case "text":
			a.text += b.Get("text").String()
		case "thinking":
			a.reasoning += b.Get("thinking").String()
			if s := b.Get("signature").String(); s != "" {
				a.state = append(a.state, s)
			}
		case "redacted_thinking":
			a.state = append(a.state, b.Get("data").String())
		case "tool_use":
			at[index] = len(a.calls)
			a.calls = append(a.calls, toolCall{id: b.Get("id").String(), name: b.Get("name").String(), args: b.Get("input").Raw})
		}
	}
	for _, p := range ps {
		switch p.Get("type").String() {
		case "message":
			for i, b := range p.Get("content").Array() {
				block(int64(i), b)
			}
			a.usage = messagesUsage(a.usage, p.Get("usage"))
			a.done = true
		case "message_start":
			a.usage = messagesUsage(a.usage, p.Get("message.usage"))
		case "content_block_start":
			block(p.Get("index").Int(), p.Get("content_block"))
		case "content_block_delta":
			d := p.Get("delta")
			switch d.Get("type").String() {
			case "text_delta":
				a.text += d.Get("text").String()
			case "thinking_delta":
				a.reasoning += d.Get("thinking").String()
			case "signature_delta":
				a.state = append(a.state, d.Get("signature").String())
			case "input_json_delta":
				i := p.Get("index").Int()
				if partial[i] == nil {
					partial[i] = &strings.Builder{}
				}
				partial[i].WriteString(d.Get("partial_json").String())
			}
		case "message_delta":
			a.usage = messagesUsage(a.usage, p.Get("usage"))
		case "message_stop":
			a.done = true
		case "error":
			a.errType, a.errMsg, a.done = p.Get("error.type").String(), p.Get("error.message").String(), true
		}
	}
	for i, b := range partial {
		if n, ok := at[i]; ok && b.Len() > 0 {
			a.calls[n].args = b.String()
		}
	}
}

func messagesUsage(t tokens, u gjson.Result) tokens {
	setIf(&t.Input, u.Get("input_tokens"))
	setIf(&t.Output, u.Get("output_tokens"))
	setIf(&t.CacheRead, u.Get("cache_read_input_tokens"))
	setIf(&t.CacheWrite, u.Get("cache_creation_input_tokens"))
	return t
}

func (a *answer) responses(ps []gjson.Result, streamed bool) {
	item := func(it gjson.Result) {
		name := it.Get("name").String()
		if ns := it.Get("namespace").String(); ns != "" {
			name = ns + "__" + name
		}
		switch typ := it.Get("type").String(); typ {
		case "message":
			for _, c := range it.Get("content").Array() {
				a.text += c.Get("text").String()
			}
		case "reasoning":
			for _, s := range it.Get("summary").Array() {
				a.reasoning += s.Get("text").String()
			}
			if s := it.Get("encrypted_content").String(); s != "" {
				a.state = append(a.state, s)
			}
		case "function_call":
			a.calls = append(a.calls, toolCall{id: it.Get("call_id").String(), name: name, args: it.Get("arguments").String()})
		case "custom_tool_call":
			a.calls = append(a.calls, toolCall{id: it.Get("call_id").String(), name: name, args: it.Get("input").String()})
		case "local_shell_call":
			a.calls = append(a.calls, toolCall{id: it.Get("call_id").String(), name: typ, args: it.Get("action").Raw})
		}
	}
	end := func(r gjson.Result) {
		a.usage = responsesUsage(r.Get("usage"))
		if r.Get("error").IsObject() {
			a.errType, a.errMsg = r.Get("error.code").String(), r.Get("error.message").String()
		}
		a.done = true
	}
	for _, p := range ps {
		if !streamed {
			p.Get("output").ForEach(func(_, it gjson.Result) bool { item(it); return true })
			end(p)
			continue
		}
		switch p.Get("type").String() {
		case "response.output_item.done":
			item(p.Get("item"))
		case "response.completed", "response.incomplete", "response.failed":
			end(p.Get("response"))
		case "error":
			a.errType, a.errMsg, a.done = p.Get("code").String(), p.Get("message").String(), true
		}
	}
}

func responsesUsage(u gjson.Result) tokens {
	cached := u.Get("input_tokens_details.cached_tokens").Int()
	return tokens{Input: u.Get("input_tokens").Int() - cached, Output: u.Get("output_tokens").Int(), CacheRead: cached}
}

func (a *answer) gemini(ps []gjson.Result) {
	var chunks []gjson.Result
	for _, p := range ps {
		if p.IsArray() {
			chunks = append(chunks, p.Array()...)
		} else {
			chunks = append(chunks, p)
		}
	}
	for _, c := range chunks {
		c.Get("candidates.0.content.parts").ForEach(func(_, part gjson.Result) bool {
			switch fc := part.Get("functionCall"); {
			case fc.Exists():
				a.calls = append(a.calls, toolCall{id: fc.Get("id").String(), name: fc.Get("name").String(), args: fc.Get("args").Raw})
			case part.Get("thought").Bool():
				a.reasoning += part.Get("text").String()
			default:
				a.text += part.Get("text").String()
			}
			if s := part.Get("thoughtSignature").String(); s != "" {
				a.state = append(a.state, s)
			}
			return true
		})
		if u := c.Get("usageMetadata"); u.Exists() {
			cached := u.Get("cachedContentTokenCount").Int()
			a.usage = tokens{Input: u.Get("promptTokenCount").Int() - cached, CacheRead: cached,
				Output: u.Get("candidatesTokenCount").Int() + u.Get("thoughtsTokenCount").Int()}
		}
		if c.Get("candidates.0.finishReason").String() != "" {
			a.done = true
		}
		if e := c.Get("error"); e.Exists() {
			a.errType, a.errMsg = e.Get("status").String(), e.Get("message").String()
		}
		if r := c.Get("promptFeedback.blockReason").String(); r != "" {
			a.errMsg, a.done = r, true
		}
	}
}

// judge lists how one attempt's exchanges break fidelity: every vendor call
// pairs with the harness call it served and passes on what the vendor said,
// every harness call that got an answer reached a vendor, and every call
// Gemini signed goes back to Gemini with its own signature.
func judge(exs []*exchange, harness string) []string {
	var hs, vs []*exchange
	for _, e := range exs {
		switch {
		case countsTokens(e.Path):
		case e.Leg == legHarness:
			hs = append(hs, e)
		default:
			vs = append(vs, e)
		}
	}
	bySeq := func(a, b *exchange) int { return a.Seq - b.Seq }
	slices.SortFunc(hs, bySeq)
	slices.SortFunc(vs, bySeq)
	var out []string
	if len(vs) == 0 {
		out = append(out, "the relay recorded no vendor call, so nothing was compared")
	}
	pairs, lone := pairCalls(hs, vs, harness)
	for _, p := range pairs {
		for _, d := range fidelity(p[0], p[1], harness) {
			out = append(out, fmt.Sprintf("the harness call %d, the vendor call %d (%s %s): %s", p[0].Seq, p[1].Seq, p[1].Vendor, p[1].Model, d))
		}
	}
	for _, e := range lone {
		if e.Leg == legVendor {
			out = append(out, fmt.Sprintf("the vendor call %d (%s %s) serves no harness call", e.Seq, e.Vendor, e.Model))
		} else {
			out = append(out, fmt.Sprintf("the harness call %d got %d without a vendor call: %s", e.Seq, e.Status, truncate(e.respBody.String(), 300)))
		}
	}
	_, wrong := signatureReplays(vs)
	return append(out, wrong...)
}

// pairCalls pairs each call the endpoint made to a vendor with the harness's
// call it served. The endpoint makes at most one vendor call per harness
// call, inside that call's span, for the same model.
func pairCalls(harness, vendor []*exchange, harnessName string) (pairs [][2]*exchange, lone []*exchange) {
	taken := map[*exchange]bool{}
	for _, v := range vendor {
		var best *exchange
		bestSame := false
		for _, h := range harness {
			if taken[h] || h.Model != v.Model || h.Start.After(v.Start) || v.Start.After(h.End) {
				continue
			}
			same := len(fidelity(h, v, harnessName)) == 0
			if best == nil || same && !bestSame || same == bestSame && h.Start.After(best.Start) {
				best, bestSame = h, same
			}
		}
		if best == nil {
			lone = append(lone, v)
			continue
		}
		taken[best] = true
		pairs = append(pairs, [2]*exchange{best, v})
	}
	for _, h := range harness {
		if !taken[h] && !h.Cancelled {
			lone = append(lone, h)
		}
	}
	return pairs, lone
}

func TestCrossProtocolInputOverflow(t *testing.T) {
	const rejection = `{"code":"context_length_exceeded","message":"too much input"}`
	const bad = `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: too much input"}}`
	const failed = `{"status":"failed","error":` + rejection + `}`
	const sse = `data: {"type":"response.failed","response":` + failed + `}` + "\n\n"
	const path = "/v1/messages?beta=true"
	gateway := strings.Replace(bad, "invalid_request_error", "api_error", 1)
	for _, tc := range []struct {
		name, path string
		status     int
		vendor     string
		received   int
		body       string
		retry      string
		match      bool
	}{
		{"gateway", path, 502, `{"error":` + rejection + `}`, 502, gateway, "false", true},
		{"retry", path, 502, `{"error":` + rejection + `}`, 502, gateway, "", false},
		{"failed", path, 200, failed, 400, bad, "", true},
		{"first", path, 200, sse, 400, bad, "", true},
		{"started", path, 200, `data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n" + sse, 200, `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\ndata: " + bad + "\n\n", "", true},
		{"count", "/v1/messages/count_tokens", 502, `{"error":` + rejection + `}`, 502, gateway, "false", false},
		{"missing-code", path, 502, `{"error":{"message":"too much input"}}`, 502, gateway, "false", false},
		{"output", path, 400, `{"error":{"param":"max_output_tokens","code":"context_length_exceeded","message":"too much input"}}`, 400, bad, "", false},
		{"incomplete", path, 200, strings.Replace(failed, "failed", "incomplete", 1), 400, bad, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := func(path string, status int, body string) *exchange {
				e := &exchange{Method: http.MethodPost, Path: path, Status: status, ResponseHeaders: map[string]string{}}
				e.respBody.WriteString(body)
				if strings.HasPrefix(body, "data:") {
					e.ResponseHeaders["Content-Type"] = "text/event-stream"
				}
				return e
			}
			h, v := ex(tc.path, tc.received, tc.body), ex("/v1/responses", tc.status, tc.vendor)
			v.Vendor, h.ResponseHeaders["X-Should-Retry"] = "openai", tc.retry
			if diff := fidelity(h, v, "claude-code"); (len(diff) == 0) != tc.match {
				t.Errorf("want match=%t, got differences %v", tc.match, diff)
			}
		})
	}
}

func messagesOverflow(h, v *exchange) (status int, message, partial string) {
	path, _, _ := strings.Cut(h.Path, "?")
	if h.Method != http.MethodPost || path != "/v1/messages" || v.Vendor != "openai" || v.protocol() != protoResponses ||
		v.Status != 400 && v.Status != 502 && v.Status != 200 {
		return 0, "", ""
	}
	const code = "context_length_exceeded"
	var text strings.Builder
	for _, p := range v.payloads() {
		field := p.Get("error")
		status = v.Status
		if status == 200 {
			status = 400
			if v.streamed() {
				switch p.Get("type").String() {
				case "response.failed":
					field = p.Get("response.error")
				case "error":
					if p.Get("code").String() != "" {
						field = p
					}
				case "response.output_text.delta":
					text.WriteString(p.Get("delta").String())
					continue
				default:
					continue
				}
				if h.streamed() || text.Len() > 0 {
					status = 200
				}
			} else if p.Get("status").String() != "failed" || gjson.GetBytes(h.reqBody, "stream").Bool() {
				return 0, "", ""
			}
		}
		if field.Get("code").String() != code {
			return 0, "", ""
		}
		for _, obj := range []gjson.Result{p, p.Get("error"), p.Get("response"), p.Get("response.error")} {
			switch obj.Get("param").String() {
			case "", "input", "messages", "prompt":
			default:
				return 0, "", ""
			}
			switch obj.Get("type").String() {
			case "", "error", "response.failed", "invalid_request_error", "api_error", code:
			default:
				return 0, "", ""
			}
			if c, s := obj.Get("code").String(), obj.Get("status").String(); c != "" && c != code || s != "" && s != "failed" || obj.Get("incomplete_details.reason").Exists() {
				return 0, "", ""
			}
		}
		const prefix = "prompt is too long: "
		return status, prefix + strings.TrimPrefix(field.Get("message").String(), prefix), text.String()
	}
	return 0, "", ""
}

func TestCrossProtocolRefusedPrompt(t *testing.T) {
	const blocked = `{"promptFeedback":{"blockReason":"OTHER"},"usageMetadata":{"promptTokenCount":9}}`
	const refused = `{"type":"error","error":{"type":"invalid_request_error","message":"the model refused the prompt: OTHER"}}`
	const path = "/v1/messages?beta=true"
	for _, tc := range []struct {
		name, path, request string
		received            int
		vendor, body        string
		match               bool
	}{
		{"whole", path, `{}`, 400, blocked, refused, true},
		{"another-reason", path, `{}`, 400, blocked, strings.Replace(refused, "OTHER", "SAFETY", 1), false},
		{"not-refused", path, `{}`, 400, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}]}`, refused, false},
		{"as-an-answer", path, `{}`, 200, blocked, `{"type":"message","content":[],"stop_reason":"refusal"}`, false},
		{"streamed", path, `{"stream":true}`, 400, blocked, refused, false},
		{"responses", "/v1/responses", `{}`, 400, blocked, refused, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &exchange{Method: http.MethodPost, Path: tc.path, Status: tc.received, reqBody: []byte(tc.request)}
			v := &exchange{Method: http.MethodPost, Vendor: "gemini", Status: 200}
			h.respBody.WriteString(tc.body)
			v.respBody.WriteString(tc.vendor)
			if diff := fidelity(h, v, "claude-code"); (len(diff) == 0) != tc.match {
				t.Errorf("want match=%t, got differences %v", tc.match, diff)
			}
		})
	}
}

func refusedPrompt(h, v *exchange) bool {
	return h.protocol() == protoMessages && !gjson.GetBytes(h.reqBody, "stream").Bool() && v.Status == http.StatusOK &&
		slices.ContainsFunc(v.payloads(), func(p gjson.Result) bool {
			return p.Get("promptFeedback.blockReason").String() != "" || p.Get("error.code").String() == "invalid_prompt"
		})
}

// fidelity lists how the answer the harness received differs from the
// vendor's: spec 811 sections 6 to 8. A passthrough answer is the vendor's
// bytes; a translated one carries the vendor's status, error text and
// Retry-After, text, reasoning, tool calls with their ids and arguments,
// reasoning state and usage.
func fidelity(h, v *exchange, harness string) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if v.Injected == injectedUnreachable {
		if h.Status < 500 {
			add("the vendor could not be reached, and the harness received %d", h.Status)
		}
		return out
	}
	if h.Cancelled {
		return out
	}
	status, overflow, partial := messagesOverflow(h, v)
	refused := refusedPrompt(h, v)
	switch {
	case refused:
		status = http.StatusBadRequest
	case status == 0:
		status = v.Status
	}
	if h.Status != status {
		add("the harness received %d, want %d for the vendor's %d", h.Status, status, v.Status)
		return out
	}
	if h.protocol() == v.protocol() {
		if got, want := h.ResponseHeaders["Retry-After"], v.ResponseHeaders["Retry-After"]; got != want {
			add("Retry-After %q, the vendor's %q", got, want)
		}
		if !bytes.Equal(h.respBody.Bytes(), v.respBody.Bytes()) {
			add("the harness received %d bytes that differ from the vendor's %d", h.respBody.Len(), v.respBody.Len())
		}
		return out
	}
	ha, va := h.answer(), v.answer()
	delay := retryAfter(v)
	if refused {
		va.errMsg = "the model refused the prompt: " + va.errMsg
	}
	if overflow != "" {
		va.errMsg = overflow
		if status == http.StatusBadGateway && (h.ResponseHeaders["X-Should-Retry"] != "false" || ha.errType != "api_error") {
			add("a 502 input overflow requires api_error and X-Should-Retry: false")
		}
		if status == http.StatusOK {
			delay = ""
			if partial != "" {
				va.text = partial
			}
			if !h.streamed() || ha.errType != "invalid_request_error" || ha.errMsg != overflow {
				add("the stream did not report the input overflow as an invalid_request_error")
			}
		}
	}
	if got := h.ResponseHeaders["Retry-After"]; got != delay {
		add("Retry-After %q, want %q from the vendor's answer", got, delay)
	}
	if status/100 != 2 {
		body := h.respBody.String()
		if h.protocol() == protoMessages && gjson.Get(body, "type").String() != "error" {
			add("the %d is not a Messages error: %s", h.Status, truncate(body, 300))
		}
		if ha.errMsg != va.errMsg {
			add("the %d says %q, the vendor said %q", h.Status, truncate(ha.errMsg, 300), truncate(va.errMsg, 300))
		}
		if kind, ok := errorTypes[h.Status]; ok && ha.errType != kind {
			add("the %d has type %q, want %q", h.Status, ha.errType, kind)
		}
		for _, s := range internals {
			if strings.Contains(strings.ToLower(body), s) {
				add("the %d holds %q: %s", h.Status, s, truncate(body, 300))
			}
		}
		return out
	}
	if va.text == "" && va.reasoning == "" && len(va.calls) == 0 && len(va.state) == 0 && va.usage == (tokens{}) && va.errMsg == "" {
		add("the vendor's answer of %d bytes reads as empty, so nothing was compared", v.respBody.Len())
	}
	if va.done && !ha.done {
		add("the vendor's answer is complete, the harness's is cut short")
	}
	if va.errMsg == "" && ha.errMsg != "" || !strings.Contains(ha.errMsg, va.errMsg) {
		add("the answer ends with the error %q, the vendor's %q", truncate(ha.errMsg, 300), truncate(va.errMsg, 300))
	}
	if ha.text != va.text {
		add("text %q, the vendor's %q", truncate(ha.text, 200), truncate(va.text, 200))
	}
	if ha.reasoning != va.reasoning {
		add("reasoning %q, the vendor's %q", truncate(ha.reasoning, 200), truncate(va.reasoning, 200))
	}
	if len(ha.calls) != len(va.calls) {
		add("%d tool calls, the vendor made %d", len(ha.calls), len(va.calls))
	} else {
		for i, w := range va.calls {
			g := ha.calls[i]
			if g.id != w.id && !(h.protocol() == protoMessages && strings.HasPrefix(g.id, w.id+"_")) {
				add("tool call %d has id %.80q, the vendor's %q", i, g.id, w.id)
			}
			if g.name != w.name {
				add("tool call %d is %q, the vendor's %q", i, g.name, w.name)
			}
			if canonical(g.args) != canonical(w.args) {
				add("tool call %d has arguments %s, the vendor's %s", i, truncate(g.args, 200), truncate(w.args, 200))
			}
		}
	}
	if !differs(noReasoningState, harness, v.Model) {
		var carried []string
		for _, c := range ha.calls {
			carried = append(carried, opaque(c.id))
		}
		for _, s := range ha.state {
			carried = append(carried, opaque(s))
		}
		for _, s := range va.state {
			if !slices.ContainsFunc(carried, func(c string) bool { return strings.Contains(c, opaque(s)) }) {
				add("the vendor's reasoning state %.40q never reached the harness", s)
			}
		}
	}
	if got, want := project(h.protocol(), ha.usage), project(h.protocol(), va.usage); got != want && overflow == "" {
		add("usage %+v, the vendor's %+v", got, want)
	}
	if hOff, vOff := parallelOff(h), parallelOff(v); vOff != nil && hOff != nil && *hOff != *vOff {
		add("the harness asks parallel tool calls off: %v, the vendor request: %v", *hOff, *vOff)
	}
	return out
}

var errorTypes = map[int]string{
	http.StatusBadRequest:            "invalid_request_error",
	http.StatusUnauthorized:          "authentication_error",
	http.StatusForbidden:             "permission_error",
	http.StatusNotFound:              "not_found_error",
	http.StatusRequestEntityTooLarge: "request_too_large",
	http.StatusTooManyRequests:       "rate_limit_error",
	http.StatusInternalServerError:   "api_error",
	529:                              "overloaded_error",
}

var internals = []string{"bifrost", "extra_fields", "is_bifrost_error", "dep-", "prj-", "127.0.0.1", "/vendor/", "model provider", "e2e relay"}

func retryAfter(v *exchange) string {
	if s := v.ResponseHeaders["Retry-After"]; s != "" {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return strconv.Itoa(int(math.Ceil(f)))
		}
		return s
	}
	if v.Vendor != "gemini" {
		return ""
	}
	for _, d := range gjson.GetBytes(v.respBody.Bytes(), "error.details").Array() {
		if strings.HasSuffix(d.Get(`@type`).String(), "google.rpc.RetryInfo") {
			if dur, err := time.ParseDuration(d.Get("retryDelay").String()); err == nil {
				return strconv.Itoa(int(math.Ceil(dur.Seconds())))
			}
		}
	}
	return ""
}

func canonical(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func opaque(s string) string {
	return strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(s), "=")
}

type usageSeen struct {
	Input, Output, CacheRead, CacheWrite int64
}

func project(protocol string, t tokens) usageSeen {
	if protocol == protoResponses {
		return usageSeen{Input: t.Input + t.CacheRead + t.CacheWrite, Output: t.Output, CacheRead: t.CacheRead}
	}
	return usageSeen(t)
}

func parallelOff(e *exchange) *bool {
	var off bool
	switch {
	case e.Vendor == "gemini":
		return nil
	case e.protocol() == protoResponses:
		off = gjson.GetBytes(e.reqBody, "parallel_tool_calls").Type == gjson.False
	default:
		off = gjson.GetBytes(e.reqBody, "tool_choice.disable_parallel_tool_use").Bool()
	}
	return &off
}

// signatureReplays checks that every tool call Gemini signed goes back to
// Gemini with its own thought signature, never with Gemini's placeholder.
func signatureReplays(calls []*exchange) (replayed int, wrong []string) {
	calls = slices.Clone(calls)
	slices.SortFunc(calls, func(a, b *exchange) int { return a.Seq - b.Seq })
	signed := map[string]string{}
	for _, e := range calls {
		if e.Vendor != "gemini" {
			continue
		}
		gjson.GetBytes(e.reqBody, "contents.#.parts|@flatten").ForEach(func(_, part gjson.Result) bool {
			id := part.Get("functionCall.id").String()
			sig, ok := signed[id]
			if !ok {
				return true
			}
			replayed++
			if got := part.Get("thoughtSignature").String(); got != sig {
				wrong = append(wrong, fmt.Sprintf("the vendor request %d replays Gemini's call %s with the signature %.40q, not its own", e.Seq, id, got))
			}
			return true
		})
		if e.Status != http.StatusOK {
			continue
		}
		for _, p := range e.payloads() {
			p.Get("candidates.#.content.parts|@flatten").ForEach(func(_, part gjson.Result) bool {
				if id, sig := part.Get("functionCall.id").String(), part.Get("thoughtSignature").String(); id != "" && sig != "" {
					signed[id] = sig
				}
				return true
			})
		}
	}
	return replayed, wrong
}

// TestCrossProtocolReplay judges the relay's records of an earlier run, the
// directory PADDOCK_E2E_MATRIX_REPLAY that PADDOCK_E2E_MATRIX_OUT named, as
// the matrix judges a live attempt, for fidelity and by the case's record
// checks: each directory of exchanges is one attempt of one case.
func TestCrossProtocolReplay(t *testing.T) {
	dir := os.Getenv("PADDOCK_E2E_MATRIX_REPLAY")
	if dir == "" {
		t.Skip("set PADDOCK_E2E_MATRIX_REPLAY to a matrix run's evidence")
	}
	cases, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range cases {
		files, _ := filepath.Glob(filepath.Join(dir, d.Name(), "*.json"))
		if !d.IsDir() || len(files) == 0 {
			continue
		}
		t.Run(d.Name(), func(t *testing.T) {
			var exs []*exchange
			for _, f := range files {
				e, err := loadExchange(f)
				if err != nil {
					t.Fatal(err)
				}
				exs = append(exs, e)
			}
			harness, _, _ := strings.Cut(d.Name(), "@")
			for _, f := range judge(exs, harness) {
				t.Error(f)
			}
			name := strings.TrimRight(d.Name(), "0123456789")
			name = strings.TrimSuffix(name, "_")
			if check := recordChecks[name[strings.LastIndex(name, "_")+1:]]; check != nil {
				var calls []*exchange
				for _, e := range exs {
					if e.Leg == legVendor && !countsTokens(e.Path) {
						calls = append(calls, e)
					}
				}
				for _, f := range check(calls) {
					t.Error(f)
				}
			}
		})
	}
}

func loadExchange(path string) (*exchange, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec struct {
		exchange
		RequestBody  json.RawMessage `json:"requestBody"`
		RequestText  string          `json:"requestText"`
		ResponseBody json.RawMessage `json:"responseBody"`
		ResponseText string          `json:"responseText"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	e := rec.exchange
	e.File = path
	e.reqBody = []byte(rec.RequestText)
	if rec.RequestBody != nil {
		e.reqBody = rec.RequestBody
	}
	e.respBody.WriteString(rec.ResponseText)
	if rec.ResponseBody != nil {
		var c bytes.Buffer
		if json.Compact(&c, rec.ResponseBody) == nil {
			e.respBody.Write(c.Bytes())
		}
	}
	return &e, nil
}
