// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

type translation struct {
	Name          string            `json:"name"`
	Path          string            `json:"path"`
	Headers       map[string]string `json:"headers"`
	Body          string            `json:"body"`
	BodyOf        string            `json:"body_of"`
	Stream        *bool             `json:"stream"`
	Target        vendors.Kind      `json:"target"`
	Status        int               `json:"status"`
	ContentType   string            `json:"content_type"`
	VendorHeaders map[string]string `json:"vendor_headers"`
	Response      string            `json:"response"`
}

func loadTranslations(t *testing.T) map[string]translation {
	t.Helper()
	f, err := os.Open("testdata/translate.jsonl.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]translation{}
	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var c translation
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		if _, exists := out[c.Name]; exists || c.Name == "" {
			t.Fatalf("duplicate or unnamed recording %q", c.Name)
		}
		if c.BodyOf != "" {
			src, ok := out[c.BodyOf]
			if !ok {
				t.Fatalf("%s: no recording %s before it", c.Name, c.BodyOf)
			}
			c.Body, c.Headers = src.Body, src.Headers
		}
		if c.Stream != nil {
			body, err := sjson.Set(c.Body, "stream", *c.Stream)
			if err != nil {
				t.Fatal(err)
			}
			c.Body = body
		}
		out[c.Name] = c
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("no translation recordings")
	}
	return out
}

var targetModel = map[vendors.Kind]string{vendors.Anthropic: "claude-opus-5-5", vendors.OpenAI: "gpt-5.5", vendors.Gemini: "gemini-3.5-flash"}

func (e *env) vendor(p vendors.Kind) *upstream {
	switch p {
	case vendors.Anthropic:
		return e.anthropic
	case vendors.OpenAI:
		return e.openai
	}
	return e.gemini
}

func (e *env) send(t *testing.T, c translation, edit func([]byte) []byte) (*http.Response, []byte, upstreamRequest) {
	t.Helper()
	body, err := sjson.SetBytes([]byte(c.Body), "model", targetModel[c.Target])
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		body = edit(body)
	}
	up := e.vendor(c.Target)
	up.replyWith(c.Status, c.ContentType, c.VendorHeaders, []byte(c.Response))
	before := up.count()
	resp, got := e.do(http.MethodPost, c.Path, c.Headers, body)
	if n := up.count() - before; n != 1 {
		t.Fatalf("%s: the vendor got %d requests, want 1; the harness got %d %s", c.Name, n, resp.StatusCode, got)
	}
	return resp, got, up.last(t)
}

func (x *env) sendBothScopes(t *testing.T, c translation, model string) gjson.Result {
	t.Helper()
	var deployed string
	for _, scope := range []string{usage.ScopeDeployment, usage.ScopeProject} {
		asked, provider := model, string(c.Target)
		path, key, header, prefix := "/v1/messages", anthropicKey, "X-Api-Key", ""
		if c.Target == vendors.OpenAI {
			path, key, header, prefix = "/v1/responses", openaiKey, "Authorization", "Bearer "
		}
		if scope == usage.ScopeProject {
			asked, provider, key = "byok/"+model, "byok", "project-test-key"
		}
		n := len(x.waitCalls(0))
		resp, _, sent := x.send(t, c, func(b []byte) []byte {
			b, _ = sjson.SetBytes(b, "model", asked)
			return b
		})
		if resp.StatusCode != c.Status || sent.URI != path || sent.Headers.Get(header) != prefix+key || gjson.GetBytes(sent.Body, "model").Str != model ||
			gjson.GetBytes(sent.Body, "stream").Bool() != gjson.Get(c.Body, "stream").Bool() {
			t.Fatalf("%s: wrong status (%d), path (%s), credential, model or stream mode", asked, resp.StatusCode, sent.URI)
		}
		calls := x.waitCalls(n + 1)
		if len(calls) != n+1 || calls[n].Project != projectID || calls[n].Agent != agentID || calls[n].Scope != scope ||
			calls[n].Provider != provider || calls[n].Model != model || calls[n].OK != (c.Status == http.StatusOK) {
			t.Fatalf("%s: expected one %s call attributed to %s", asked, scope, provider)
		}
		body := canonical(string(sent.Body))
		for i, item := range gjson.Get(body, "input").Array() {
			if item.Get("type").Str == "function_call" {
				checkOpenAIItem(t, item, vendors.OpenAI)
				body, _ = sjson.Delete(body, "input."+strconv.Itoa(i)+".id")
			}
		}
		if scope == usage.ScopeDeployment {
			deployed = body
		} else if body != deployed {
			t.Fatalf("%s: project and deployment sent different requests", model)
		}
	}
	return gjson.Parse(deployed)
}

type turn struct{ kind, role, key string }

func canonical(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func texts(v gjson.Result) string {
	if v.Type == gjson.String {
		return v.String()
	}
	var b strings.Builder
	v.ForEach(func(_, part gjson.Result) bool {
		switch {
		case part.Type == gjson.String:
			b.WriteString(part.String())
		case part.IsObject() && part.Get("text").Exists():
			b.WriteString(part.Get("text").String())
		case part.IsObject():
			b.WriteString(texts(part))
		}
		return true
	})
	return b.String()
}

func role(r string) string {
	switch r {
	case "developer", "system":
		return "system"
	case "model", "assistant":
		return "assistant"
	}
	return r
}

func systemTurns(p vendors.Kind, body []byte) []turn {
	var out []turn
	add := func(text string) {
		if text != "" && !strings.HasPrefix(strings.TrimSpace(text), "x-anthropic-billing-header:") {
			out = append(out, turn{"text", "system", text})
		}
	}
	switch p {
	case vendors.Anthropic:
		sys := gjson.GetBytes(body, "system")
		if sys.Type == gjson.String {
			add(sys.String())
		}
		sys.ForEach(func(_, b gjson.Result) bool { add(b.Get("text").String()); return true })
	case vendors.OpenAI:
		add(gjson.GetBytes(body, "instructions").String())
	case vendors.Gemini:
		gjson.GetBytes(body, "systemInstruction.parts").ForEach(func(_, b gjson.Result) bool { add(b.Get("text").String()); return true })
	}
	return out
}

func conversation(p vendors.Kind, body []byte) []turn {
	out := systemTurns(p, body)
	text := func(r, t string) {
		if t != "" {
			out = append(out, turn{"text", role(r), t})
		}
	}
	switch p {
	case vendors.Anthropic:
		gjson.GetBytes(body, "messages").ForEach(func(_, m gjson.Result) bool {
			r := m.Get("role").String()
			if c := m.Get("content"); c.Type == gjson.String {
				text(r, c.String())
				return true
			}
			m.Get("content").ForEach(func(_, b gjson.Result) bool {
				switch b.Get("type").String() {
				case "text":
					text(r, b.Get("text").String())
				case "tool_use":
					out = append(out, turn{"call", "assistant", b.Get("name").String() + " " + canonical(b.Get("input").Raw)})
				case "tool_result":
					out = append(out, turn{"result", "user", texts(b.Get("content"))})
				}
				return true
			})
			return true
		})
	case vendors.OpenAI:
		input := gjson.GetBytes(body, "input")
		if input.Type == gjson.String {
			text("user", input.String())
		}
		input.ForEach(func(_, it gjson.Result) bool {
			switch it.Get("type").String() {
			case "message", "":
				if c := it.Get("content"); c.Type == gjson.String {
					text(it.Get("role").String(), c.String())
				} else {
					c.ForEach(func(_, part gjson.Result) bool { text(it.Get("role").String(), part.Get("text").String()); return true })
				}
			case "function_call":
				out = append(out, turn{"call", "assistant", it.Get("name").String() + " " + canonical(it.Get("arguments").String())})
			case "function_call_output":
				out = append(out, turn{"result", "user", texts(it.Get("output"))})
			}
			return true
		})
	case vendors.Gemini:
		gjson.GetBytes(body, "contents").ForEach(func(_, c gjson.Result) bool {
			r := c.Get("role").String()
			c.Get("parts").ForEach(func(_, part gjson.Result) bool {
				switch {
				case part.Get("thought").Bool():
				case part.Get("functionCall").Exists():
					out = append(out, turn{"call", "assistant", part.Get("functionCall.name").String() + " " + canonical(part.Get("functionCall.args").Raw)})
				case part.Get("functionResponse").Exists():
					out = append(out, turn{"result", "user", texts(part.Get("functionResponse.response"))})
				default:
					text(r, part.Get("text").String())
				}
				return true
			})
			return true
		})
	}
	return out
}

func sameConversation(t *testing.T, harness, vendor []turn) {
	t.Helper()
	if len(harness) != len(vendor) {
		t.Errorf("the harness sent %d turns, the vendor got %d", len(harness), len(vendor))
	}
	for i := range min(len(harness), len(vendor)) {
		h, v := harness[i], vendor[i]
		sameRole := h.role == v.role || (h.role == "system" && v.role == "user")
		switch {
		case h.kind != v.kind || !sameRole:
			t.Errorf("turn %d: the harness sent %s/%s, the vendor got %s/%s %.80q", i, h.kind, h.role, v.kind, v.role, v.key)
		case h.kind == "call" && h.key != v.key:
			t.Errorf("turn %d: the harness sent the call %.200s, the vendor got %.200s", i, h.key, v.key)
		case !strings.Contains(v.key, h.key):
			t.Errorf("turn %d: the harness sent %.120q, the vendor got %.120q", i, h.key, v.key)
		}
		if t.Failed() {
			return
		}
	}
}

type answer struct {
	text  string
	calls []string
}

func answerOf(p vendors.Kind, contentType string, body []byte) answer {
	var a answer
	events := [][]byte{body}
	if strings.Contains(contentType, "event-stream") {
		events = nil
		for _, ev := range sseEvents(body) {
			events = append(events, ev.data)
		}
	}
	args := map[int]*strings.Builder{}
	names := map[int]string{}
	var order []int
	stopped := map[int]bool{}
	for _, ev := range events {
		switch p {
		case vendors.Anthropic:
			switch gjson.GetBytes(ev, "type").String() {
			case "message":
				gjson.GetBytes(ev, "content").ForEach(func(_, b gjson.Result) bool {
					switch b.Get("type").String() {
					case "text":
						a.text += b.Get("text").String()
					case "tool_use":
						a.calls = append(a.calls, b.Get("name").String()+" "+canonical(b.Get("input").Raw))
					}
					return true
				})
			case "content_block_start":
				if gjson.GetBytes(ev, "content_block.type").String() == "tool_use" {
					i := int(gjson.GetBytes(ev, "index").Int())
					names[i], args[i] = gjson.GetBytes(ev, "content_block.name").String(), &strings.Builder{}
					order = append(order, i)
				}
			case "content_block_stop":
				stopped[int(gjson.GetBytes(ev, "index").Int())] = true
			case "content_block_delta":
				i := int(gjson.GetBytes(ev, "index").Int())
				switch gjson.GetBytes(ev, "delta.type").String() {
				case "text_delta":
					a.text += gjson.GetBytes(ev, "delta.text").String()
				case "input_json_delta":
					args[i].WriteString(gjson.GetBytes(ev, "delta.partial_json").String())
				}
			}
		case vendors.OpenAI:
			item := func(it gjson.Result) {
				switch it.Get("type").String() {
				case "function_call":
					a.calls = append(a.calls, it.Get("name").String()+" "+canonical(it.Get("arguments").String()))
				case "message":
					if !strings.Contains(contentType, "event-stream") {
						it.Get("content").ForEach(func(_, c gjson.Result) bool { a.text += c.Get("text").String(); return true })
					}
				}
			}
			switch gjson.GetBytes(ev, "type").String() {
			case "response.output_text.delta":
				a.text += gjson.GetBytes(ev, "delta").String()
			case "response.output_item.done":
				item(gjson.GetBytes(ev, "item"))
			case "", "response":
				gjson.GetBytes(ev, "output").ForEach(func(_, it gjson.Result) bool { item(it); return true })
			}
		case vendors.Gemini:
			gjson.GetBytes(ev, "candidates.0.content.parts").ForEach(func(_, part gjson.Result) bool {
				switch {
				case part.Get("thought").Bool():
				case part.Get("functionCall").Exists():
					a.calls = append(a.calls, part.Get("functionCall.name").String()+" "+canonical(part.Get("functionCall.args").Raw))
				default:
					a.text += part.Get("text").String()
				}
				return true
			})
		}
	}
	for _, i := range order {
		if !stopped[i] {
			continue
		}
		raw := args[i].String()
		if raw == "" {
			raw = "{}"
		}
		a.calls = append(a.calls, names[i]+" "+canonical(raw))
	}
	return a
}

type sseEvent struct {
	name string
	data []byte
}

func sseEvents(body []byte) []sseEvent {
	var out []sseEvent
	for _, block := range strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n\n") {
		var ev sseEvent
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				ev.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				ev.data = append(ev.data, strings.TrimSpace(strings.TrimPrefix(line, "data:"))...)
			}
		}
		if len(ev.data) > 0 && string(ev.data) != "[DONE]" {
			out = append(out, ev)
		}
	}
	return out
}

func validMessagesStream(t *testing.T, body []byte) []string {
	t.Helper()
	events := sseEvents(body)
	if len(events) < 2 {
		t.Fatalf("%d events", len(events))
	}
	open := map[int64]bool{}
	var blocks []string
	deltas := 0
	for i, ev := range events {
		typ := gjson.GetBytes(ev.data, "type").String()
		if ev.name != typ {
			t.Errorf("event %d: event %q carries a %q", i, ev.name, typ)
		}
		idx := gjson.GetBytes(ev.data, "index").Int()
		switch typ {
		case "message_start":
			if i != 0 {
				t.Errorf("message_start at %d", i)
			}
		case "content_block_start":
			if open[idx] || idx != int64(len(blocks)) {
				t.Errorf("event %d opens block %d after %d blocks", i, idx, len(blocks))
			}
			open[idx] = true
			blocks = append(blocks, gjson.GetBytes(ev.data, "content_block.type").String())
		case "content_block_delta":
			if !open[idx] {
				t.Errorf("event %d: a delta to block %d, which is not open", i, idx)
			}
		case "content_block_stop":
			if !open[idx] {
				t.Errorf("event %d: closes block %d, which is not open", i, idx)
			}
			delete(open, idx)
		case "message_delta":
			deltas++
			if len(open) != 0 {
				t.Errorf("message_delta with blocks %v open", open)
			}
		case "message_stop":
			if i != len(events)-1 {
				t.Errorf("message_stop at %d of %d", i, len(events))
			}
		case "ping":
		default:
			t.Errorf("event %d: %s is not a Messages event", i, typ)
		}
	}
	if gjson.GetBytes(events[0].data, "type").String() != "message_start" || gjson.GetBytes(events[len(events)-1].data, "type").String() != "message_stop" || deltas != 1 {
		t.Errorf("the stream does not run message_start ... message_delta, message_stop")
	}
	return blocks
}

func validResponsesStream(t *testing.T, body []byte, vendor vendors.Kind, truncated bool) string {
	t.Helper()
	events := sseEvents(body)
	if len(events) < 2 {
		t.Fatalf("%d events", len(events))
	}
	open := map[int64]bool{}
	ids := map[int64]string{}
	done := map[string]bool{}
	seq := int64(-1)
	for i, ev := range events {
		typ := gjson.GetBytes(ev.data, "type").String()
		if ev.name != typ {
			t.Errorf("event %d: event %q carries a %q", i, ev.name, typ)
		}
		if n := gjson.GetBytes(ev.data, "sequence_number").Int(); n != seq+1 {
			t.Errorf("event %d: sequence_number %d after %d", i, n, seq)
		}
		seq++
		idx := gjson.GetBytes(ev.data, "output_index").Int()
		switch {
		case typ == "response.output_item.added":
			if open[idx] {
				t.Errorf("event %d: output %d added twice", i, idx)
			}
			open[idx] = true
			ids[idx] = checkOpenAIItem(t, gjson.GetBytes(ev.data, "item"), vendor)
		case typ == "response.output_item.done":
			if !open[idx] {
				t.Errorf("event %d: output %d done but not open", i, idx)
			}
			delete(open, idx)
			if id := checkOpenAIItem(t, gjson.GetBytes(ev.data, "item"), vendor); id != ids[idx] {
				t.Errorf("event %d: output %d added as %s and done as %s", i, idx, ids[idx], id)
			}
			done[ids[idx]] = true
		case strings.HasSuffix(typ, ".delta") || strings.HasPrefix(typ, "response.content_part.") || strings.HasSuffix(typ, "_text.done") || strings.HasSuffix(typ, "arguments.done"):
			if !open[idx] {
				t.Errorf("event %d: %s for output %d, which is not open", i, typ, idx)
			}
			if id := gjson.GetBytes(ev.data, "item_id"); id.Exists() && id.String() != ids[idx] {
				t.Errorf("event %d: %s names item %s, output %d is %s", i, typ, id.String(), idx, ids[idx])
			}
		case typ == "response.completed" || typ == "response.incomplete":
			gjson.GetBytes(ev.data, "response.output").ForEach(func(_, it gjson.Result) bool {
				if id := checkOpenAIItem(t, it, vendor); !done[id] && !truncated {
					t.Errorf("the response lists item %s that the stream did not finish", id)
				}
				return true
			})
		}
	}
	first := gjson.GetBytes(events[0].data, "type").String()
	last := gjson.GetBytes(events[len(events)-1].data, "type").String()
	if first != "response.created" || (last != "response.completed" && last != "response.incomplete") || (len(open) != 0 && !truncated) {
		t.Errorf("the stream runs %s ... %s with outputs %v open", first, last, open)
	}
	return last
}

var openAIItemPrefixes = map[string]string{"message": "msg_", "function_call": "fc_", "custom_tool_call": "ctc_", "reasoning": "rs_", "web_search_call": "ws_"}

func checkOpenAIItem(t *testing.T, it gjson.Result, vendor vendors.Kind) string {
	t.Helper()
	typ, id := it.Get("type").String(), it.Get("id").String()
	if prefix, ok := openAIItemPrefixes[typ]; !ok || !strings.HasPrefix(id, prefix) || len(id) > 64 {
		t.Errorf("a %s item has the id %.80q (%d characters)", typ, id, len(id))
	}
	if call := it.Get("call_id").String(); len(call) > 64 {
		t.Errorf("a %s item has a call_id of %d characters, more than OpenAI's 64", typ, len(call))
	}
	if typ == "reasoning" && ((vendor != vendors.Gemini && it.Get("encrypted_content").String() != "") || len(it.Get("content").Array()) != 0) {
		t.Errorf("reasoning item %.60s from %s carries state OpenAI cannot read: %.200s", id, vendor, it.Raw)
	}
	return id
}

func noInternals(t *testing.T, body []byte) {
	t.Helper()
	for _, s := range []string{"extra_fields", "is_bifrost_error", "routing_info", "127.0.0.1", anthropicKey, openaiKey, geminiKey} {
		if strings.Contains(string(body), s) {
			t.Errorf("the harness got %q", s)
		}
	}
}

func vendorUsage(p vendors.Kind, contentType string, body []byte) usage.Tokens {
	events := [][]byte{body}
	if strings.Contains(contentType, "event-stream") {
		events = nil
		for _, ev := range sseEvents(body) {
			events = append(events, ev.data)
		}
	}
	var u usage.Tokens
	for _, ev := range events {
		switch p {
		case vendors.OpenAI:
			r := gjson.ParseBytes(ev)
			if r.Get("response.usage").Exists() {
				r = r.Get("response")
			}
			if us := r.Get("usage"); us.Get("output_tokens").Exists() {
				cached := us.Get("input_tokens_details.cached_tokens").Int()
				u = usage.Tokens{Input: us.Get("input_tokens").Int() - cached, CacheRead: cached, Output: us.Get("output_tokens").Int()}
			}
		case vendors.Gemini:
			if us := gjson.GetBytes(ev, "usageMetadata"); us.Exists() {
				cached := us.Get("cachedContentTokenCount").Int()
				u = usage.Tokens{Input: us.Get("promptTokenCount").Int() - cached, CacheRead: cached,
					Output: us.Get("candidatesTokenCount").Int() + us.Get("thoughtsTokenCount").Int()}
			}
		case vendors.Anthropic:
			us := gjson.GetBytes(ev, "usage")
			if gjson.GetBytes(ev, "type").String() == "message_start" {
				us = gjson.GetBytes(ev, "message.usage")
			}
			if us.Exists() {
				u = usage.Tokens{Input: us.Get("input_tokens").Int(), CacheRead: us.Get("cache_read_input_tokens").Int(),
					CacheWrite: us.Get("cache_creation_input_tokens").Int(), Output: us.Get("output_tokens").Int()}
			}
		}
	}
	return u
}

func inboundOf(c translation) vendors.Kind {
	if strings.HasPrefix(c.Path, "/v1/responses") {
		return vendors.OpenAI
	}
	return vendors.Anthropic
}

var harnessOnly = []string{"anthropic-beta", "x-claude-code-session-id", "x-claude-code-agent-id", "x-app", "session-id", "thread-id",
	"originator", "x-client-request-id", "x-codex-turn-metadata", "x-codex-window-id", "x-codex-beta-features", "x-stainless-package-version"}

func TestTranslatedRequests(t *testing.T) {
	x := newEnv(t)
	for name, c := range loadTranslations(t) {
		if c.Status != http.StatusOK {
			continue
		}
		t.Run(name, func(t *testing.T) {
			inbound := inboundOf(c)
			_, _, sent := x.send(t, c, nil)
			body := sent.Body
			stream := gjson.GetBytes(body, "stream").Bool()
			if c.Target == vendors.Gemini {
				stream = strings.Contains(sent.URI, ":streamGenerateContent")
			}
			if want := gjson.Get(c.Body, "stream").Bool(); stream != want {
				t.Errorf("the vendor got stream=%t, want %t", stream, want)
			}
			switch c.Target {
			case vendors.OpenAI:
				if sent.URI != "/v1/responses" || gjson.GetBytes(body, "model").String() != targetModel[c.Target] || sent.Headers.Get("Authorization") != "Bearer "+openaiKey {
					t.Errorf("the vendor got %s for %s", sent.URI, gjson.GetBytes(body, "model"))
				}
				if s := gjson.GetBytes(body, "store"); s.Type != gjson.False {
					t.Errorf("store %s, want false", s.Raw)
				}
			case vendors.Anthropic:
				if sent.URI != "/v1/messages" || gjson.GetBytes(body, "model").String() != targetModel[c.Target] || sent.Headers.Get("X-Api-Key") != anthropicKey {
					t.Errorf("the vendor got %s for %s", sent.URI, gjson.GetBytes(body, "model"))
				}
				if n := gjson.GetBytes(body, "max_tokens").Int(); n != 128_000 {
					t.Errorf("max_tokens %d, want the metadata's 128000", n)
				}
				if d := gjson.GetBytes(body, "thinking.display").String(); d != "summarized" {
					t.Errorf("thinking.display %q, want the summaries Codex asked for", d)
				}
			case vendors.Gemini:
				if !strings.HasPrefix(sent.URI, "/v1beta/models/"+targetModel[c.Target]+":") || sent.Headers.Get("X-Goog-Api-Key") != geminiKey {
					t.Errorf("the vendor got %s", sent.URI)
				}
			}
			for _, h := range harnessOnly {
				if v := c.Headers[h]; v != "" && sent.Headers.Get(h) != "" {
					t.Errorf("the harness's %s reached the vendor", h)
				}
			}
			if ua := c.Headers["user-agent"]; ua != "" && sent.Headers.Get("User-Agent") == ua {
				t.Errorf("the harness's user-agent reached the vendor")
			}
			for _, s := range []string{"client_metadata", "x-anthropic-billing-header", "safeguards", "previous_response_id", `"speed"`} {
				if strings.Contains(string(body), s) {
					t.Errorf("the vendor got %s", s)
				}
			}
			sameConversation(t, conversation(inbound, []byte(c.Body)), conversation(c.Target, body))
			sameTools(t, inbound, []byte(c.Body), c.Target, body)
			sameEffort(t, inbound, []byte(c.Body), c.Target, targetModel[c.Target], body)
			sameReasoningState(t, inbound, []byte(c.Body), c.Target, body)
		})
	}
}

type tool struct{ name, schema string }

func schemaOf(v gjson.Result) string {
	if !v.Exists() {
		return ""
	}
	s, _ := sjson.Delete(v.Raw, "$schema")
	if r := gjson.Get(s, "required"); r.IsArray() && len(r.Array()) == 0 {
		s, _ = sjson.Delete(s, "required")
	}
	return canonical(s)
}

func toolsOf(p vendors.Kind, body []byte) []tool {
	var out []tool
	gjson.GetBytes(body, "tools").ForEach(func(_, tl gjson.Result) bool {
		switch p {
		case vendors.Anthropic:
			if tl.Get("input_schema").Exists() {
				out = append(out, tool{tl.Get("name").String(), schemaOf(tl.Get("input_schema"))})
			}
		case vendors.OpenAI:
			switch tl.Get("type").String() {
			case "function":
				out = append(out, tool{tl.Get("name").String(), schemaOf(tl.Get("parameters"))})
			case "namespace":
				ns := tl.Get("name").String()
				tl.Get("tools").ForEach(func(_, f gjson.Result) bool {
					out = append(out, tool{ns + "__" + f.Get("name").String(), schemaOf(f.Get("parameters"))})
					return true
				})
			}
		case vendors.Gemini:
			tl.Get("functionDeclarations").ForEach(func(_, f gjson.Result) bool {
				schema := f.Get("parametersJsonSchema")
				if !schema.Exists() {
					schema = f.Get("parameters")
				}
				out = append(out, tool{f.Get("name").String(), schemaOf(schema)})
				return true
			})
		}
		return true
	})
	return out
}

func sameTools(t *testing.T, inbound vendors.Kind, harness []byte, target vendors.Kind, vendor []byte) {
	t.Helper()
	h, v := toolsOf(inbound, harness), toolsOf(target, vendor)
	if len(h) == 0 || len(h) != len(v) {
		t.Errorf("the harness sent %d tools, the vendor got %d", len(h), len(v))
		return
	}
	for i := range h {
		if h[i] != v[i] {
			t.Errorf("tool %d: the harness sent %s %.200s, the vendor got %s %.200s", i, h[i].name, h[i].schema, v[i].name, v[i].schema)
		}
	}
}

func effortOf(p vendors.Kind, body []byte) string {
	switch p {
	case vendors.Anthropic:
		effort := gjson.GetBytes(body, "output_config.effort").String()
		if t := gjson.GetBytes(body, "thinking"); t.Get("type").String() == "disabled" || (!t.Exists() && effort == "") {
			return "none"
		}
		return effort
	case vendors.OpenAI:
		return gjson.GetBytes(body, "reasoning.effort").String()
	}
	return strings.ToLower(gjson.GetBytes(body, "generationConfig.thinkingConfig.thinkingLevel").String())
}

var geminiEffortFallbacks = map[string]map[string]string{
	"gemini-3.5-flash":  {"xhigh": "high", "max": "high", "none": "minimal"},
	"gemini-4-carbon":   {"xhigh": "high", "max": "high", "none": "low"},
	"gemini-4-neon":     {"max": "xhigh", "none": "low"},
	"gemini-4-hydrogen": {"max": "xhigh", "none": "low"},
	"gemini-helium":     {"max": "xhigh", "none": "low"},
}

func wantGeminiEffort(model, asked string) string {
	if fallback, ok := geminiEffortFallbacks[model][asked]; ok {
		return fallback
	}
	return asked
}

func sameEffort(t *testing.T, inbound vendors.Kind, harness []byte, target vendors.Kind, model string, vendor []byte) {
	t.Helper()
	asked := effortOf(inbound, harness)
	if asked == "" {
		return
	}
	want := asked
	if target == vendors.Gemini {
		want = wantGeminiEffort(model, asked)
	} else if target == vendors.Anthropic && asked == "minimal" {
		want = "low"
	}
	if got := effortOf(target, vendor); got != want {
		t.Errorf("effort %s reached %s/%s as %q, want %q", asked, target, model, got, want)
	}
}

func sameReasoningState(t *testing.T, inbound vendors.Kind, harness []byte, target vendors.Kind, vendor []byte) {
	t.Helper()
	if inbound == vendors.Anthropic && target == vendors.OpenAI {
		var sent, got []string
		gjson.GetBytes(harness, "messages.#.content").ForEach(func(_, c gjson.Result) bool {
			c.ForEach(func(_, b gjson.Result) bool {
				if b.Get("type").String() == "redacted_thinking" {
					sent = append(sent, b.Get("data").String())
				}
				return true
			})
			return true
		})
		gjson.GetBytes(vendor, "input").ForEach(func(_, it gjson.Result) bool {
			if it.Get("type").String() == "reasoning" {
				got = append(got, it.Get("encrypted_content").String())
			}
			return true
		})
		if len(sent) == 0 || len(sent) != len(got) {
			t.Errorf("the harness sent %d encrypted reasonings, the vendor got %d", len(sent), len(got))
		}
		for i := range min(len(sent), len(got)) {
			if got[i] == "" || !strings.HasSuffix(sent[i], got[i]) {
				t.Errorf("encrypted reasoning %d did not reach the vendor as the harness sent it", i)
			}
		}
	}
	if target != vendors.Gemini {
		return
	}
	ids := map[string]bool{}
	for _, path := range []string{"messages.#.content.#.id", "input.#.call_id"} {
		gjson.GetBytes(harness, path).ForEach(func(_, v gjson.Result) bool {
			v.ForEach(func(_, id gjson.Result) bool { ids[id.String()] = true; return true })
			if v.Type == gjson.String {
				ids[v.String()] = true
			}
			return true
		})
	}
	signed := 0
	for id := range ids {
		base, sig, ok := strings.Cut(id, "_ts_")
		if !ok {
			continue
		}
		signed++
		found := false
		gjson.GetBytes(vendor, "contents.#.parts").ForEach(func(_, parts gjson.Result) bool {
			parts.ForEach(func(_, part gjson.Result) bool {
				if part.Get("functionCall.id").String() == base && part.Get("thoughtSignature").String() != "" {
					found = strings.TrimRight(strings.NewReplacer("-", "+", "_", "/").Replace(sig), "=") == strings.TrimRight(part.Get("thoughtSignature").String(), "=")
				}
				return true
			})
			return true
		})
		if !found {
			t.Errorf("the signature of call %s did not reach Gemini's thoughtSignature", base)
		}
	}
	if signed == 0 && gjson.GetBytes(vendor, "contents.#.parts.#.functionCall").Raw != "[]" && strings.Contains(string(harness), "_ts_") {
		t.Errorf("the harness sent signed calls that the test did not find")
	}
}

func TestTranslatedResponses(t *testing.T) {
	x := newEnv(t)
	for name, c := range loadTranslations(t) {
		if c.Status != http.StatusOK || strings.Contains(name, "blocked") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			inbound := inboundOf(c)
			before := len(x.waitCalls(0))
			resp, got, _ := x.send(t, c, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%d %s", resp.StatusCode, got)
			}
			noInternals(t, got)
			ctype := resp.Header.Get("Content-Type")
			if strings.Contains(c.ContentType, "event-stream") != strings.Contains(ctype, "event-stream") {
				t.Fatalf("content-type %s for a vendor %s", ctype, c.ContentType)
			}
			if strings.Contains(ctype, "event-stream") {
				if inbound == vendors.Anthropic {
					blocks := validMessagesStream(t, got)
					if c.Name == "claude-code-gemini-signature" && blocks[len(blocks)-1] != "redacted_thinking" {
						t.Errorf("blocks %v: Gemini's closing signature did not come through", blocks)
					}
				} else {
					last := validResponsesStream(t, got, c.Target, c.Name == "codex-anthropic-max-tokens")
					if want := map[bool]string{true: "response.incomplete", false: "response.completed"}[c.Name == "codex-anthropic-max-tokens"]; last != want {
						t.Errorf("the stream ends with %s, want %s", last, want)
					}
				}
			} else if !gjson.ValidBytes(got) || gjson.GetBytes(got, "type").String() != map[vendors.Kind]string{vendors.Anthropic: "message", vendors.OpenAI: "response"}[inbound] && gjson.GetBytes(got, "object").String() != "response" {
				t.Errorf("the harness got %.300s", got)
			}
			want, have := answerOf(c.Target, c.ContentType, []byte(c.Response)), answerOf(inbound, ctype, got)
			if want.text != have.text {
				t.Errorf("the vendor answered %.200q, the harness got %.200q", want.text, have.text)
			}
			if !slices.Equal(want.calls, have.calls) {
				t.Errorf("the vendor called %v, the harness got %v", want.calls, have.calls)
			}
			if c.Name != "codex-anthropic-max-tokens" && want.text == "" && len(want.calls) == 0 {
				t.Errorf("the recording answers nothing")
			}
			calls := x.waitCalls(before + 1)
			if len(calls) != before+1 {
				t.Fatalf("%d usage records, want %d", len(calls), before+1)
			}
			call := calls[before]
			wantUsage := vendorUsage(c.Target, c.ContentType, []byte(c.Response))
			if call.Usage != wantUsage || call.Usage.Output == 0 {
				t.Errorf("usage %+v, want %+v", call.Usage, wantUsage)
			}
			if call.Model != targetModel[c.Target] || call.Mode != "" || !call.OK || call.Scope != usage.ScopeDeployment {
				t.Errorf("call %+v", call)
			}
		})
	}
}

func TestTranslatedErrors(t *testing.T) {
	x := newEnv(t)
	for name, c := range loadTranslations(t) {
		if c.Status == http.StatusOK {
			continue
		}
		t.Run(name, func(t *testing.T) {
			inbound := inboundOf(c)
			resp, got, _ := x.send(t, c, nil)
			if resp.StatusCode != c.Status {
				t.Fatalf("%d %s, want %d", resp.StatusCode, got, c.Status)
			}
			noInternals(t, got)
			vendorMsg := gjson.Get(c.Response, "error.message").String()
			kind := map[int]string{400: "invalid_request_error", 429: "rate_limit_error"}[c.Status]
			doc := gjson.ParseBytes(got)
			if inbound == vendors.Anthropic {
				if doc.Get("type").String() != "error" || doc.Get("error.type").String() != kind || doc.Get("error.message").String() != vendorMsg {
					t.Errorf("the harness got %s, want an Anthropic %s with the vendor's message", got, kind)
				}
			} else if !doc.Get("error.code").Exists() || doc.Get("error.type").String() != kind || doc.Get("error.message").String() != vendorMsg || doc.Get("type").Exists() {
				t.Errorf("the harness got %s, want an OpenAI %s with the vendor's message", got, kind)
			}
			retry := ""
			if c.VendorHeaders["Retry-After"] != "" || strings.Contains(c.Response, "RetryInfo") {
				retry = "2"
			}
			if got := resp.Header.Get("Retry-After"); got != retry {
				t.Errorf("Retry-After %q, want %q", got, retry)
			}
			if resp.Header.Get("Request-Id") != "" {
				t.Errorf("a vendor header reached the harness")
			}
		})
	}
}

func TestTranslatedEffort(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	for _, tc := range []struct {
		recording, effort, want string
	}{
		{"claude-code-openai-text", "medium", "medium"},
		{"codex-anthropic", "minimal", "low"},
		{"codex-anthropic", "none", "none"},
		{"codex-anthropic", "xhigh", "xhigh"},
	} {
		c := cs[tc.recording]
		path := "reasoning.effort"
		if inboundOf(c) == vendors.Anthropic {
			path = "output_config.effort"
		}
		_, _, sent := x.send(t, c, func(b []byte) []byte {
			out, _ := sjson.SetBytes(b, path, tc.effort)
			return out
		})
		if got := effortOf(c.Target, sent.Body); got != tc.want {
			t.Errorf("%s: effort %s reached %s as %q, want %q", tc.recording, tc.effort, c.Target, got, tc.want)
		}
	}
}

func TestTranslatedNamespaceRoundTrip(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	c := cs["claude-code-openai-namespace"]
	_, got, _ := x.send(t, c, nil)
	type use struct{ id, name, input string }
	var uses []use
	inputs := map[int64]*strings.Builder{}
	for _, ev := range sseEvents(got) {
		i := gjson.GetBytes(ev.data, "index").Int()
		switch gjson.GetBytes(ev.data, "type").String() {
		case "content_block_start":
			if gjson.GetBytes(ev.data, "content_block.type").String() == "tool_use" {
				uses = append(uses, use{id: gjson.GetBytes(ev.data, "content_block.id").String(), name: gjson.GetBytes(ev.data, "content_block.name").String()})
				inputs[i] = &strings.Builder{}
			}
		case "content_block_delta":
			if b := inputs[i]; b != nil {
				b.WriteString(gjson.GetBytes(ev.data, "delta.partial_json").String())
			}
		case "content_block_stop":
			if b := inputs[i]; b != nil {
				uses[len(uses)-1].input = b.String()
			}
		}
	}
	type call struct{ id, namespace string }
	var calls []call
	for _, ev := range sseEvents([]byte(c.Response)) {
		if gjson.GetBytes(ev.data, "type").String() == "response.output_item.done" && gjson.GetBytes(ev.data, "item.type").String() == "function_call" {
			calls = append(calls, call{gjson.GetBytes(ev.data, "item.call_id").String(), gjson.GetBytes(ev.data, "item.namespace").String()})
		}
	}
	if len(calls) == 0 || len(uses) != len(calls) {
		t.Fatalf("GPT made %d calls, the harness got %d", len(calls), len(uses))
	}
	replay := []byte(c.Body)
	for i, u := range uses {
		if calls[i].namespace == "" || u.id != calls[i].id {
			t.Fatalf("call %d: namespace %q, tool_use id %q", i, calls[i].namespace, u.id)
		}
		var err error
		replay, err = sjson.SetRawBytes(replay, "messages.-1", []byte(`{"role":"assistant","content":[{"type":"tool_use","id":`+strconv.Quote(u.id)+`,"name":`+strconv.Quote(u.name)+`,"input":`+u.input+`}]}`))
		if err != nil {
			t.Fatal(err)
		}
		replay, _ = sjson.SetRawBytes(replay, "messages.-1", []byte(`{"role":"user","content":[{"type":"tool_result","tool_use_id":`+strconv.Quote(u.id)+`,"content":"Task created"}]}`))
	}
	next := cs["claude-code-openai-text"]
	for _, searched := range []bool{true, false} {
		next.Body = string(replay)
		for i, tl := range gjson.GetBytes(replay, "tools").Array() {
			if searched && tl.Get("name").Str == uses[0].name {
				next.Body, _ = sjson.Set(next.Body, fmt.Sprintf("tools.%d.defer_loading", i), true)
			}
		}
		_, _, sent := x.send(t, next, nil)
		if got := gjson.GetBytes(sent.Body, "tools.#(type==tool_search)").Exists(); got != searched {
			t.Fatalf("the vendor got a tool search: %t, want %t", got, searched)
		}
		for _, cl := range calls {
			fc := gjson.GetBytes(sent.Body, `input.#(call_id=="`+cl.id+`")`)
			out := gjson.GetBytes(sent.Body, `input.#(type=="function_call_output")#.call_id`)
			want := cl.namespace
			if !searched {
				want = ""
			}
			if fc.Get("type").String() != "function_call" || fc.Get("namespace").String() != want {
				t.Errorf("call %s replayed as %s, want namespace %q", cl.id, fc.Raw, want)
			}
			if !strings.Contains(out.Raw, `"`+cl.id+`"`) {
				t.Errorf("the output of %s replayed under another call id: %s", cl.id, out.Raw)
			}
		}
		for _, item := range gjson.GetBytes(sent.Body, "input").Array() {
			if ns := item.Get("namespace"); ns.Exists() && (item.Get("type").Str != "function_call" || item.Get("name").Str != ns.Str || ns.Str != uses[0].name) {
				t.Errorf("a namespace on %s", item.Raw)
			}
		}
	}
}

func TestSameProtocolIsNeverTranslated(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	for _, tc := range []struct {
		recording string
		target    vendors.Kind
		private   []string
	}{
		{"codex-anthropic", vendors.OpenAI, []string{"session-id", "x-codex-turn-metadata", "originator"}},
		{"claude-code-openai-reasoning", vendors.Anthropic, []string{"anthropic-beta", "x-claude-code-session-id"}},
	} {
		c := cs[tc.recording]
		c.Target = tc.target
		c.Response = map[vendors.Kind]string{vendors.OpenAI: `{"object":"response","output":[]}`, vendors.Anthropic: `{"type":"message","content":[]}`}[tc.target]
		c.ContentType, c.Status = "application/json", http.StatusOK
		var asked []byte
		resp, got, sent := x.send(t, c, func(b []byte) []byte {
			b, _ = sjson.SetBytes(b, "store", true)
			asked = b
			return b
		})
		if resp.StatusCode != http.StatusOK || string(got) != c.Response {
			t.Errorf("%s: the harness got %d %s, want the vendor's bytes", tc.recording, resp.StatusCode, got)
		}
		if want := rewrite(asked, targetModel[tc.target], false); !bytes.Equal(sent.Body, want) {
			t.Errorf("%s: the vendor got a body that is not the harness's", tc.recording)
		}
		for _, h := range tc.private {
			if sent.Headers.Get(h) != c.Headers[h] {
				t.Errorf("%s: header %s did not reach the vendor", tc.recording, h)
			}
		}
		for _, s := range []string{"client_metadata", "x-anthropic-billing-header"} {
			if strings.Contains(string(asked), s) && !strings.Contains(string(sent.Body), s) {
				t.Errorf("%s: %s did not reach the vendor", tc.recording, s)
			}
		}
	}
}

func TestTranslatedRefusals(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	for _, tc := range []struct {
		recording, field, value string
	}{
		{"codex-anthropic", "previous_response_id", `"resp_1"`},
		{"pi-gemini", "previous_response_id", `"resp_1"`},
		{"claude-code-openai-text", "messages", `{"not":"messages"}`},
	} {
		c := cs[tc.recording]
		body, _ := sjson.SetBytes([]byte(c.Body), "model", targetModel[c.Target])
		body, _ = sjson.SetRawBytes(body, tc.field, []byte(tc.value))
		before := x.vendor(c.Target).count()
		resp, got := x.do(http.MethodPost, c.Path, c.Headers, body)
		if resp.StatusCode != http.StatusBadRequest || gjson.GetBytes(got, "error.type").String() != "invalid_request_error" {
			t.Errorf("%s with %s: %d %s, want 400", tc.recording, tc.field, resp.StatusCode, got)
		}
		if x.vendor(c.Target).count() != before {
			t.Errorf("%s with %s reached the vendor", tc.recording, tc.field)
		}
	}
	if calls := x.waitCalls(0); len(calls) != 0 {
		t.Errorf("refused requests were recorded: %+v", calls)
	}
}

func TestTranslatedFastIsDropped(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	for _, tc := range []struct {
		recording, field, value string
	}{
		{"claude-code-openai-text", "speed", "fast"},
		{"claude-code-gemini-tools", "speed", "fast"},
		{"codex-anthropic", "service_tier", "priority"},
		{"codex-gemini", "service_tier", "priority"},
		{"codex-gemini", "service_tier", "fast"},
		{"codex-anthropic", "service_tier", "ultrafast"},
	} {
		c := cs[tc.recording]
		before := len(x.waitCalls(0))
		_, _, sent := x.send(t, c, func(b []byte) []byte {
			b, _ = sjson.SetBytes(b, tc.field, tc.value)
			return b
		})
		for _, s := range []string{`"speed"`, `"priority"`, `"service_tier"`, `"serviceTier"`} {
			if strings.Contains(string(sent.Body), s) {
				t.Errorf("%s with %s %s: the vendor got %s", tc.recording, tc.field, tc.value, s)
			}
		}
		calls := x.waitCalls(before + 1)
		if len(calls) != before+1 || calls[before].Mode != "" || calls[before].ServedSpeed != "" {
			t.Errorf("%s: usage %+v, want the standard mode", tc.recording, calls)
		}
	}
	for _, d := range x.askedDetails() {
		if d["mode"] != "" {
			t.Errorf("models.use was asked for mode %q", d["mode"])
		}
	}
}

func TestTranslatedOutputLimit(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "acme", Kind: vendors.Anthropic, BaseURL: x.anthropic.srv.URL,
		APIKey: "sk-ant-project", Models: []string{"claude-unlisted"}, Status: statusOK})
	c := loadTranslations(t)["codex-anthropic"]
	_, _, sent := x.send(t, c, func(b []byte) []byte {
		b, _ = sjson.SetBytes(b, "model", "acme/claude-unlisted")
		return b
	})
	if n := gjson.GetBytes(sent.Body, "max_tokens").Int(); n != defaultMaxOutputTokens || gjson.GetBytes(sent.Body, "model").String() != "claude-unlisted" || sent.Headers.Get("X-Api-Key") != "sk-ant-project" {
		t.Errorf("max_tokens %d for model %s, want %d with the project's key", n, gjson.GetBytes(sent.Body, "model"), defaultMaxOutputTokens)
	}
	_, _, sent = x.send(t, c, func(b []byte) []byte {
		b, _ = sjson.SetBytes(b, "max_output_tokens", 5000)
		return b
	})
	if n := gjson.GetBytes(sent.Body, "max_tokens").Int(); n != 5000 {
		t.Errorf("max_tokens %d, want the request's 5000", n)
	}
}

func TestTranslatedWebSearch(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	codex := cs["codex-gemini"]
	if !strings.Contains(codex.Body, `"type":"web_search"`) {
		t.Fatal("the Codex recording has no web_search")
	}
	_, _, sent := x.send(t, codex, func(b []byte) []byte {
		b, _ = sjson.SetRawBytes(b, "tools", []byte(`[{"type":"web_search","external_web_access":true}]`))
		return b
	})
	if strings.Contains(string(sent.Body), "googleSearch") {
		t.Errorf("Codex's web_search reached Gemini: %s", gjson.GetBytes(sent.Body, "tools").Raw)
	}
	_, _, sent = x.send(t, cs["claude-code-gemini-tools"], func(b []byte) []byte {
		b, _ = sjson.SetRawBytes(b, "tools", []byte(`[{"type":"web_search_20250305","name":"web_search","max_uses":8}]`))
		return b
	})
	if !strings.Contains(string(sent.Body), "googleSearch") {
		t.Errorf("Claude Code's WebSearch did not reach Gemini as googleSearch: %s", gjson.GetBytes(sent.Body, "tools").Raw)
	}
	_, _, sent = x.send(t, cs["codex-anthropic"], nil)
	if got := gjson.GetBytes(sent.Body, `tools.#(name=="web_search").type`).String(); got != "web_search_20250305" {
		t.Errorf("Codex's web_search reached Claude as %q", got)
	}
}

func TestTranslatedCountTokens(t *testing.T) {
	x := newEnv(t)
	var body []byte
	for _, r := range loadReplay(t) {
		if r.Name == "claude-code-count-tokens" {
			body = []byte(r.Body)
		}
	}
	for _, tc := range []struct {
		target   vendors.Kind
		uri      string
		response string
	}{
		{vendors.OpenAI, "/v1/responses/input_tokens", `{"object":"response.input_tokens","input_tokens":1234}`},
		{vendors.Gemini, "/v1beta/models/gemini-3.5-flash:countTokens", `{"totalTokens":1234,"promptTokensDetails":[{"modality":"TEXT","tokenCount":1234}]}`},
	} {
		c := translation{Name: "count-" + string(tc.target), Path: "/v1/messages/count_tokens", Body: string(body), Target: tc.target,
			Status: http.StatusOK, ContentType: "application/json", Response: tc.response}
		resp, got, sent := x.send(t, c, nil)
		if resp.StatusCode != http.StatusOK || canonical(string(got)) != `{"input_tokens":1234}` {
			t.Errorf("%s: %d %s", tc.target, resp.StatusCode, got)
		}
		if sent.URI != tc.uri {
			t.Errorf("%s: the vendor got %s, want %s", tc.target, sent.URI, tc.uri)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if calls := x.waitCalls(0); len(calls) != 0 {
		t.Errorf("count_tokens was recorded: %+v", calls)
	}
}

func TestTranslatedStreamFailure(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	failure := `data: {"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}` + "\n\n"
	first := sseEvents([]byte(cs["claude-code-gemini-signature"].Response))[0]
	for _, name := range []string{"claude-code-gemini-signature", "codex-gemini"} {
		c := cs[name]
		c.Response = "data: " + string(first.data) + "\n\n" + failure
		before := len(x.waitCalls(0))
		resp, got, _ := x.send(t, c, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s, want the stream already started", name, resp.StatusCode, got)
		}
		noInternals(t, got)
		events := sseEvents(got)
		last := events[len(events)-1]
		if inboundOf(c) == vendors.Anthropic {
			if last.name != "error" || gjson.GetBytes(last.data, "error.type").String() != "rate_limit_error" ||
				gjson.GetBytes(last.data, "error.message").String() != "Resource has been exhausted (e.g. check quota)." {
				t.Errorf("%s: the stream ends with %s %s", name, last.name, last.data)
			}
		} else if last.name != "response.failed" || gjson.GetBytes(last.data, "response.error.code").String() != "rate_limit_exceeded" ||
			gjson.GetBytes(last.data, "response.status").String() != "failed" || gjson.GetBytes(last.data, "response.id").String() == "" {
			t.Errorf("%s: the stream ends with %s %s", name, last.name, last.data)
		}
		calls := x.waitCalls(before + 1)
		if len(calls) != before+1 || calls[before].OK {
			t.Errorf("%s: usage %+v, want a call that is not ok", name, calls)
		}
	}
}

func TestTranslatedProjectProvider(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "acme", Kind: vendors.Anthropic, BaseURL: x.anthropic.srv.URL,
		APIKey: "sk-ant-project", Models: []string{"claude-opus-5-5"}, Status: statusOK})
	c := loadTranslations(t)["codex-anthropic"]
	model := func(b []byte) []byte {
		b, _ = sjson.SetBytes(b, "model", "acme/claude-opus-5-5")
		return b
	}
	resp, got, sent := x.send(t, c, model)
	if resp.StatusCode != http.StatusOK || sent.Headers.Get("X-Api-Key") != "sk-ant-project" || gjson.GetBytes(sent.Body, "model").String() != "claude-opus-5-5" {
		t.Fatalf("%d %.200s: the vendor got %s with key %q", resp.StatusCode, got, gjson.GetBytes(sent.Body, "model"), sent.Headers.Get("X-Api-Key"))
	}
	calls := x.waitCalls(1)
	if len(calls) != 1 || calls[0].Provider != "acme" || calls[0].Scope != usage.ScopeProject || calls[0].Model != "claude-opus-5-5" {
		t.Fatalf("calls %+v", calls)
	}
	c.Status, c.ContentType, c.Response = http.StatusUnauthorized, "application/json", `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`
	resp, got, _ = x.send(t, c, model)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(shouldRetryHeader) != "false" ||
		gjson.GetBytes(got, "error.message").String() != "invalid x-api-key" || gjson.GetBytes(got, "error.code").String() != "invalid_api_key" {
		t.Errorf("%d %v %s, want the vendor's 401 in the OpenAI shape", resp.StatusCode, resp.Header, got)
	}
	waitFor(t, func() bool { return slices.Contains(x.projects.statusWrites(), projectID+"/acme=failing") })
}

func cacheBreakpoints(body []byte) map[string]string {
	out := map[string]string{}
	for _, path := range []string{"system", "tools"} {
		gjson.GetBytes(body, path).ForEach(func(i, b gjson.Result) bool {
			if cc := b.Get("cache_control"); cc.Exists() {
				out[path+"."+i.String()] = cc.Raw
			}
			return true
		})
	}
	gjson.GetBytes(body, "messages").ForEach(func(i, m gjson.Result) bool {
		m.Get("content").ForEach(func(j, b gjson.Result) bool {
			if cc := b.Get("cache_control"); cc.Exists() {
				out["messages."+i.String()+".content."+j.String()] = cc.Raw
			}
			return true
		})
		return true
	})
	return out
}

func TestTranslatedPromptCache(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	c := cs["codex-anthropic-cache"]
	leading := ""
	gjson.Get(c.Body, "input").ForEach(func(_, it gjson.Result) bool {
		if it.Get("role").String() != "developer" && it.Get("role").String() != "system" {
			return false
		}
		it.Get("content").ForEach(func(_, part gjson.Result) bool { leading = part.Get("text").String(); return true })
		return true
	})
	if leading == "" {
		t.Fatal("the recording has no leading developer message")
	}
	midway := func(b []byte) []byte {
		b, _ = sjson.SetRawBytes(b, "input.-1", []byte(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"A developer note in mid-conversation."}]}`))
		return b
	}
	for _, edit := range []func([]byte) []byte{nil, midway} {
		before := len(x.waitCalls(0))
		_, _, sent := x.send(t, c, edit)
		if got := gjson.GetBytes(sent.Body, "cache_control").Raw; canonical(got) != `{"type":"ephemeral"}` {
			t.Errorf("top-level cache_control %s, want automatic caching with the default lifetime", got)
		}
		marks := cacheBreakpoints(sent.Body)
		if len(marks) != 1 {
			t.Fatalf("breakpoints %v, want one on the leading system prompt", marks)
		}
		for at, cc := range marks {
			if !strings.HasPrefix(at, "system.") || canonical(cc) != `{"type":"ephemeral"}` || gjson.GetBytes(sent.Body, at+".text").String() != leading {
				t.Errorf("the breakpoint %s %s marks %.80q, want the last block of the leading developer messages %.80q", at, cc, gjson.GetBytes(sent.Body, at+".text").String(), leading)
			}
		}
		calls := x.waitCalls(before + 1)
		if len(calls) != before+1 || calls[before].Usage.CacheWrite == 0 || calls[before].Usage != vendorUsage(c.Target, c.ContentType, []byte(c.Response)) {
			t.Errorf("usage %+v, want the vendor's cache writes and reads", calls)
		}
	}

	_, _, sent := x.send(t, c, func(b []byte) []byte {
		b, _ = sjson.SetRawBytes(b, "input.2.content.0.cache_control", []byte(`{"type":"ephemeral","ttl":"1h"}`))
		return b
	})
	if marks := cacheBreakpoints(sent.Body); len(marks) != 1 || gjson.GetBytes(sent.Body, "cache_control").Exists() {
		t.Errorf("breakpoints %v and top-level %s, want only the caller's own", marks, gjson.GetBytes(sent.Body, "cache_control").Raw)
	}
	for _, name := range []string{"codex-gemini", "claude-code-openai-text"} {
		_, _, sent := x.send(t, cs[name], nil)
		if strings.Contains(string(sent.Body), "cache_control") || strings.Contains(string(sent.Body), "cachedContent") {
			t.Errorf("%s: a breakpoint reached %s", name, cs[name].Target)
		}
	}
}

func TestTranslatedGeminiProjectProvider(t *testing.T) {
	x := newEnv(t)
	x.projects.put(vendors.Provider{Project: projectID, Name: "gem", Kind: vendors.Gemini, BaseURL: x.gemini.srv.URL,
		APIKey: "gemini-project-key", Models: []string{"gemini-3.5-flash"}, Status: statusOK})
	cs := loadTranslations(t)
	for i, name := range []string{"claude-code-gemini-tools", "codex-gemini"} {
		c := cs[name]
		resp, got, sent := x.send(t, c, func(b []byte) []byte {
			b, _ = sjson.SetBytes(b, "model", "gem/gemini-3.5-flash")
			return b
		})
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(sent.URI, "/v1beta/models/gemini-3.5-flash:") || sent.Headers.Get("X-Goog-Api-Key") != "gemini-project-key" {
			t.Fatalf("%s: %d %.200s: the vendor got %s with key %q", name, resp.StatusCode, got, sent.URI, sent.Headers.Get("X-Goog-Api-Key"))
		}
		calls := x.waitCalls(i + 1)
		if len(calls) != i+1 || calls[i].Provider != "gem" || calls[i].Scope != usage.ScopeProject || calls[i].Model != "gemini-3.5-flash" ||
			calls[i].Usage != vendorUsage(vendors.Gemini, c.ContentType, []byte(c.Response)) {
			t.Fatalf("%s: calls %+v", name, calls)
		}
	}
}

func answerItems(t *testing.T, contentType string, body []byte) []gjson.Result {
	t.Helper()
	if !strings.Contains(contentType, "event-stream") {
		return gjson.GetBytes(body, "output").Array()
	}
	var items []gjson.Result
	for _, ev := range sseEvents(body) {
		if gjson.GetBytes(ev.data, "type").String() == "response.output_item.done" {
			items = append(items, gjson.GetBytes(ev.data, "item"))
		}
	}
	return items
}

func geminiSignatures(contentType, body string) (calls map[string]string, others []string) {
	payloads := []string{body}
	if strings.Contains(contentType, "event-stream") {
		payloads = nil
		for _, ev := range sseEvents([]byte(body)) {
			payloads = append(payloads, string(ev.data))
		}
	}
	calls = map[string]string{}
	for _, p := range payloads {
		gjson.Get(p, "candidates.#.content.parts").ForEach(func(_, parts gjson.Result) bool {
			parts.ForEach(func(_, part gjson.Result) bool {
				if sig := part.Get("thoughtSignature").String(); sig != "" {
					if id := part.Get("functionCall.id").String(); id != "" {
						calls[id] = sig
					} else {
						others = append(others, sig)
					}
				}
				return true
			})
			return true
		})
	}
	return calls, others
}

func wholeGemini(stream string) string {
	var parts []string
	last := ""
	for _, ev := range sseEvents([]byte(stream)) {
		gjson.GetBytes(ev.data, "candidates.0.content.parts").ForEach(func(_, p gjson.Result) bool {
			parts = append(parts, p.Raw)
			return true
		})
		last = string(ev.data)
	}
	out, _ := sjson.SetRaw(last, "candidates.0.content.parts", "["+strings.Join(parts, ",")+"]")
	return out
}

func leaked(body []byte, sigs []string) bool {
	for _, sig := range sigs {
		raw := strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(sig), "=")
		if bytes.Contains(body, []byte(sig[:min(len(sig), 40)])) || bytes.Contains(body, []byte(raw[:min(len(raw), 40)])) {
			return true
		}
	}
	return false
}

func TestTranslatedAnswerReplaysOnEveryVendor(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	parallel := cs["codex-gemini"]
	parallel.Name, parallel.Response = "codex-gemini-parallel", cs["claude-code-gemini-tools"].Response
	twice := parallel
	twice.Name = "codex-gemini-two-signed"
	twice.Response = strings.Replace(parallel.Response, `"id": "call_4957830805403868434"}}`, `"id": "call_4957830805403868434"},"thoughtSignature": "U2Vjb25kU2lnbmF0dXJlIGZvciBhIHRlc3Q="}`, 1)
	whole := twice
	whole.Name, whole.ContentType, whole.Response = "codex-gemini-whole", "application/json", wholeGemini(twice.Response)
	whole.Body, _ = sjson.Set(whole.Body, "stream", false)
	for _, c := range []translation{cs["codex-anthropic"], cs["codex-gemini"], cs["codex-gemini-signature"], parallel, twice, whole} {
		name := c.Name
		_, got, _ := x.send(t, c, nil)
		if strings.Contains(c.ContentType, "event-stream") {
			validResponsesStream(t, got, c.Target, false)
		}
		items := answerItems(t, c.ContentType, got)
		if len(items) == 0 {
			t.Fatalf("%s: the answer has no items", name)
		}
		signed, others := geminiSignatures(c.ContentType, c.Response)
		all := slices.Collect(maps.Values(signed))
		all = append(all, others...)
		if c.Target == vendors.Gemini && len(all) == 0 {
			t.Fatalf("%s: the recording has no signature", name)
		}
		carried := 0
		for i, it := range items {
			if it.Get("type").String() == "reasoning" && slices.Contains(others, it.Get("encrypted_content").String()) {
				carried++
			}
			sig, ok := signed[it.Get("call_id").String()]
			if it.Get("type").String() != "function_call" || !ok {
				continue
			}
			if i+1 == len(items) || items[i+1].Get("type").String() != "reasoning" || !strings.HasPrefix(items[i+1].Get("id").String(), translatedReasoning) ||
				items[i+1].Get("encrypted_content").String() != sig || len(items[i+1].Get("summary").Array()) != 0 {
				t.Errorf("%s: the call %s is not followed by a reasoning item with its signature", name, it.Get("call_id").String())
				continue
			}
			carried++
		}
		if carried != len(all) {
			t.Errorf("%s: the answer carries %d of the vendor's %d signatures", name, carried, len(all))
		}

		outputOf := func(it gjson.Result) []byte {
			return []byte(`{"type":"function_call_output","call_id":` + strconv.Quote(it.Get("call_id").String()) + `,"output":"ok"}`)
		}
		replay, _ := sjson.SetBytes([]byte(c.Body), "model", targetModel[c.Target])
		forked := replay
		for _, it := range items {
			replay, _ = sjson.SetRawBytes(replay, "input.-1", []byte(it.Raw))
			forked, _ = sjson.SetRawBytes(forked, "input.-1", []byte(it.Raw))
			if it.Get("type").String() == "function_call" {
				forked, _ = sjson.SetRawBytes(forked, "input.-1", outputOf(it))
			}
		}
		for _, it := range items {
			if it.Get("type").String() == "function_call" {
				replay, _ = sjson.SetRawBytes(replay, "input.-1", outputOf(it))
			}
		}

		for order, body := range map[string][]byte{"each output after all items": replay, "each output right after its call": forked} {
			again := c
			again.Body = string(body)
			_, _, sent := x.send(t, again, nil)
			if strings.Contains(gjson.GetBytes(sent.Body, "messages.#.content.#.type").Raw, "thinking") {
				t.Errorf("%s, %s: replayed reasoning reached Claude", name, order)
			}
			for _, it := range items {
				if it.Get("type").String() != "function_call" || c.Target != vendors.Gemini {
					continue
				}
				id := it.Get("call_id").String()
				call := gjson.GetBytes(sent.Body, `contents.#.parts.#(functionCall.id==`+strconv.Quote(id)+`)#`)
				response := gjson.GetBytes(sent.Body, `contents.#.parts.#(functionResponse.id==`+strconv.Quote(id)+`)#`)
				if !strings.Contains(call.Raw, "thoughtSignature") || !strings.Contains(response.Raw, "functionResponse") {
					t.Errorf("%s, %s: the call %s went back to Gemini as %.200s and %.200s", name, order, id, call.Raw, response.Raw)
				}
				if sig, ok := signed[id]; ok && !strings.Contains(call.Raw, `"thoughtSignature":`+strconv.Quote(sig)) {
					t.Errorf("%s, %s: the call %s went back to Gemini without its signature: %.200s", name, order, id, call.Raw)
				}
			}
			for _, sig := range others {
				if !strings.Contains(string(sent.Body), `"thoughtSignature":`+strconv.Quote(sig)) {
					t.Errorf("%s, %s: Gemini's signature %.20s... did not go back to Gemini", name, order, sig)
				}
			}
		}

		back := cs["codex-anthropic"]
		back.Target, back.Body, back.Response = vendors.OpenAI, string(replay), `{"object":"response","output":[]}`
		back.ContentType = "application/json"
		_, _, sent := x.send(t, back, nil)
		if want, _ := sjson.SetBytes(replay, "model", targetModel[vendors.OpenAI]); !bytes.Equal(sent.Body, rewrite(want, "", false)) {
			t.Errorf("%s: the replay to OpenAI was not passed through", name)
		}
		if leaked(sent.Body, all) {
			t.Errorf("%s: Gemini's signature reached OpenAI", name)
		}
		for _, it := range items {
			got := gjson.GetBytes(sent.Body, `input.#(id==`+strconv.Quote(it.Get("id").String())+`)`)
			if it.Get("type").String() == "reasoning" {
				if got.Exists() {
					t.Errorf("%s: the reasoning %s that the translation made reached OpenAI", name, it.Get("id").String())
				}
				continue
			}
			checkOpenAIItem(t, got, c.Target)
		}

		if c.Target != vendors.Gemini {
			continue
		}
		claude := cs["codex-anthropic"]
		claude.Body = string(replay)
		_, _, sent = x.send(t, claude, nil)
		if leaked(sent.Body, all) || strings.Contains(gjson.GetBytes(sent.Body, "messages.#.content.#.type").Raw, "thinking") {
			t.Errorf("%s: Gemini's signature reached Claude", name)
		}
	}
}

func TestTranslatedGeminiSignaturePairing(t *testing.T) {
	x := newEnv(t)
	c := loadTranslations(t)["codex-gemini"]
	call := func(id string) string {
		return `{"type":"function_call","name":"exec_command","arguments":"{}","call_id":"` + id + `"}`
	}
	output := func(id string) string {
		return `{"type":"function_call_output","call_id":"` + id + `","output":"ok"}`
	}
	signature := func(id, sig string) string {
		return `{"type":"reasoning","id":"` + signatureItemID(id) + `","summary":[],"encrypted_content":"` + sig + `"}`
	}
	sigs := map[string]string{"call_pair_a": "U2lnbmF0dXJlIEE=", "call_pair_b": "U2lnbmF0dXJlIEI=", "call_pair_c": "U2lnbmF0dXJlIEM="}
	const orphan = "T3JwaGFuIHNpZ25hdHVyZQ=="
	items := []string{
		call("call_pair_a"), call("call_pair_b"), output("call_pair_a"), output("call_pair_b"),
		signature("call_pair_b", sigs["call_pair_b"]), signature("call_pair_a", sigs["call_pair_a"]),
		call("call_pair_c"), output("call_pair_c"), signature("call_pair_c", sigs["call_pair_c"]),
		call("call_pair_d"), signature("call_gone", orphan), output("call_pair_d"),
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Go on."}]}`,
	}
	_, _, sent := x.send(t, c, func(b []byte) []byte {
		for _, it := range items {
			b, _ = sjson.SetRawBytes(b, "input.-1", []byte(it))
		}
		return b
	})
	signatureOf := func(id string) string {
		return gjson.GetBytes(sent.Body, `contents.#.parts.#(functionCall.id==`+strconv.Quote(id)+`)#.thoughtSignature|@flatten|0`).String()
	}
	for id, sig := range sigs {
		if got := signatureOf(id); got != sig {
			t.Errorf("the call %s reached Gemini with the signature %q, want its own %q", id, got, sig)
		}
	}
	if got := signatureOf("call_pair_d"); got != "skip_thought_signature_validator" {
		t.Errorf("the unsigned call reached Gemini with the signature %q, want Gemini's placeholder", got)
	}
	if strings.Contains(string(sent.Body), orphan) {
		t.Errorf("the signature of a call the request does not hold reached Gemini")
	}
	if n := gjson.GetBytes(sent.Body, `contents.#.parts.#(functionResponse.id%"call_pair_*")#|@flatten|#`).Int(); n != 4 {
		t.Errorf("Gemini got %d of the 4 outputs", n)
	}
}

func TestTranslatedReasoningStaysWithItsVendor(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	const geminiState = "R2VtaW5pU2lnbmF0dXJl"
	add := func(b []byte) []byte {
		for _, it := range []string{
			`{"type":"reasoning","id":"rs_0123456789abcdef","summary":[{"type":"summary_text","text":"GPT thought"}],"encrypted_content":"gAAAAABOpenAIReasoning"}`,
			`{"type":"reasoning","id":"rs_msg_1_reasoning_0","summary":[{"type":"summary_text","text":"Gemini thought"}]}`,
			`{"type":"reasoning","id":"rs_msg_2_reasoning_0","summary":[{"type":"summary_text","text":"Claude thought"}]}`,
			`{"type":"reasoning","id":"rs_paddock_0123456789abcdef0123456789abcdef","summary":[{"type":"summary_text","text":"Translated thought"}]}`,
			`{"type":"reasoning","id":"rs_paddock_fedcba9876543210fedcba9876543210","summary":[],"encrypted_content":"` + geminiState + `"}`,
		} {
			b, _ = sjson.SetRawBytes(b, "input.-1", []byte(it))
		}
		b, _ = sjson.SetRawBytes(b, "input.-1", []byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":"Go on."}]}`))
		return b
	}
	for _, name := range []string{"codex-anthropic", "codex-gemini"} {
		c := cs[name]
		_, _, sent := x.send(t, c, add)
		body := string(sent.Body)
		for _, foreign := range []string{"gAAAAABOpenAIReasoning", "GPT thought", "Gemini thought", "Claude thought", "Translated thought"} {
			if strings.Contains(body, foreign) {
				t.Errorf("%s: %q reached %s", name, foreign, c.Target)
			}
		}
		if own := strings.Contains(body, `"thoughtSignature":"`+geminiState+`"`); own != (c.Target == vendors.Gemini) {
			t.Errorf("%s: Gemini's reasoning state reached %s: %v", name, c.Target, own)
		}
		if strings.Contains(gjson.Get(body, "messages.#.content.#.type").Raw, "thinking") {
			t.Errorf("%s: a reasoning block reached Claude", name)
		}
	}
	if n := x.anthropic.count(); n != 1 {
		t.Errorf("Claude got %d requests, want one", n)
	}
}

func TestTranslatedDefaultThinking(t *testing.T) {
	x := newEnv(t)
	models := []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-sonnet-4-6"}
	x.projects.put(vendors.Provider{Project: projectID, Name: "byok", Kind: vendors.Anthropic, BaseURL: x.anthropic.srv.URL,
		APIKey: "project-test-key", Models: models, Status: statusOK})
	cs := loadTranslations(t)
	for _, fixture := range []string{"codex-anthropic", "codex-anthropic-thinking-json"} {
		for _, model := range models {
			t.Run(fixture+"/"+model, func(t *testing.T) {
				for _, tc := range []struct{ reasoning, effort, display string }{
					{`{}`, "", "summarized"},
					{`{"summary":"auto"}`, "", "summarized"},
					{`{"summary":"detailed"}`, "", "summarized"},
					{`{"summary":"none","type":"between_tools","max_tokens":2048}`, "", "omitted"},
					{`{"effort":"","summary":"none"}`, "", "omitted"},
					{`{"effort":"low","summary":"auto"}`, "low", "summarized"},
					{`{"effort":"medium","summary":"none"}`, "medium", "omitted"},
					{`{"effort":"high","summary":"auto"}`, "high", "summarized"},
					{`{"effort":"none"}`, "", ""},
					{"", "", ""},
				} {
					c := cs[fixture]
					c.Body, _ = sjson.Set(c.Body, "max_output_tokens", 96)
					if tc.reasoning == "" {
						c.Body, _ = sjson.Delete(c.Body, "reasoning")
					} else {
						c.Body, _ = sjson.SetRaw(c.Body, "reasoning", tc.reasoning)
					}
					wire := x.sendBothScopes(t, c, model)
					effort, thinking := wire.Get("output_config.effort"), wire.Get("thinking")
					kind := "adaptive"
					if tc.display == "" {
						kind = ""
						if tc.reasoning != "" && model == "claude-sonnet-4-6" {
							kind = "disabled"
						}
					}
					if effort.Exists() != (tc.effort != "") || effort.Str != tc.effort || thinking.Exists() != (kind != "") ||
						thinking.Get("type").Str != kind || thinking.Get("display").Str != tc.display || thinking.Get("budget_tokens").Exists() || wire.Get("max_tokens").Int() != 96 {
						t.Errorf("reasoning %q: thinking %s, effort %q; want %s %s, effort %q", tc.reasoning, thinking.Raw, effort.Raw, kind, tc.display, tc.effort)
					}
				}
			})
		}
	}
}

func TestTranslatedThinkingBudget(t *testing.T) {
	x := newEnv(t)
	models := []string{"claude-opus-4-5", "other-text"}
	x.projects.put(vendors.Provider{Project: projectID, Name: "byok", Kind: vendors.Anthropic, BaseURL: x.anthropic.srv.URL,
		APIKey: "project-test-key", Models: models, Status: statusOK})
	cs := loadTranslations(t)
	const minBudget = anthropic.MinimumReasoningMaxTokens
	for _, model := range models {
		for _, fixture := range []string{"codex-anthropic", "codex-anthropic-thinking-json"} {
			t.Run(fixture+"/"+model, func(t *testing.T) {
				for _, tc := range []struct {
					limit                    int
					reasoning, kind, display string
				}{
					{minBudget - 1, `null`, "", ""},
					{minBudget, `{"effort":"none"}`, "disabled", ""},
					{minBudget, `{"effort":"none","max_tokens":2048}`, "disabled", ""},
					{minBudget, `{}`, "", ""},
					{minBudget + 1, `{"effort":"low","summary":"auto","type":"between_tools","max_tokens":2048}`, "enabled", "summarized"},
					{minBudget + 1, `{"effort":"low","summary":"auto"}`, "enabled", "summarized"},
					{defaultMaxOutputTokens, `{"summary":"auto"}`, "", ""},
					{minBudget + 1, `{"effort":"low","summary":"none"}`, "enabled", "omitted"},
				} {
					c := cs[fixture]
					c.Body = fmt.Sprintf(`{"input":"ask","max_output_tokens":%d,"stream":%t,"reasoning":%s}`, tc.limit, gjson.Get(c.Body, "stream").Bool(), tc.reasoning)
					wire := x.sendBothScopes(t, c, model)
					thinking, effort := wire.Get("thinking"), wire.Get("output_config.effort")
					wantEffort := ""
					if model == "claude-opus-4-5" && tc.kind == "enabled" {
						wantEffort = gjson.Get(tc.reasoning, "effort").Str
					}
					if thinking.Get("type").Str != tc.kind || thinking.Get("display").Str != tc.display || wire.Get("max_tokens").Int() != int64(tc.limit) ||
						thinking.Get("budget_tokens").Exists() != (tc.kind == "enabled") || tc.kind == "enabled" && thinking.Get("budget_tokens").Int() != minBudget ||
						effort.Exists() != (wantEffort != "") || effort.Str != wantEffort {
						t.Errorf("limit %d, reasoning %s: thinking %s, effort %s", tc.limit, tc.reasoning, thinking.Raw, effort.Raw)
					}
				}
				for _, limit := range []int{minBudget - 1, minBudget} {
					body := fmt.Sprintf(`{"model":%q,"input":"ask","max_output_tokens":%d,"stream":%t,"reasoning":{"effort":"low"}}`, model, limit, gjson.Get(cs[fixture].Body, "stream").Bool())
					before, calls := x.anthropic.count(), len(x.waitCalls(0))
					resp, got := x.do(http.MethodPost, "/v1/responses", nil, []byte(body))
					if resp.StatusCode != http.StatusBadRequest || gjson.GetBytes(got, "error.type").Str != "invalid_request_error" ||
						x.anthropic.count() != before || len(x.waitCalls(0)) != calls {
						t.Fatalf("limit %d: want local 400 without a vendor call or usage, got %d", limit, resp.StatusCode)
					}
				}
			})
		}
	}
}

func TestTranslatedThinkingIsRequestLocal(t *testing.T) {
	x := newEnv(t)
	headers := map[string]string{usage.SessionHeader: "ses_test"}
	x.anthropic.reply(http.StatusOK, "application/json", []byte(`{"type":"message","content":[]}`))
	var wg sync.WaitGroup
	for input, reasoning := range map[string]string{"show": `{}`, "hide": `{"summary":"none"}`, "absent": `null`} {
		wg.Go(func() {
			body := fmt.Sprintf(`{"model":"claude-opus-5-5","input":%q,"reasoning":%s,
				"thinking":{"type":"disabled"},"output_config":{"effort":"high"},"client_metadata":{"private":true},"extra_params":{"private":true},
				"tools":[{"type":"function","name":"test","parameters":{"type":"object","properties":{"thinking":{"type":"string"}}}}]}`, input, reasoning)
			x.do(http.MethodPost, "/v1/responses", headers, []byte(body))
		})
	}
	wg.Wait()
	if x.anthropic.count() != 3 {
		t.Fatal("missing concurrent requests")
	}
	for _, sent := range x.anthropic.got {
		wire := gjson.ParseBytes(sent.Body)
		input := texts(wire.Get("messages.0.content"))
		want := map[string]string{"show": "summarized", "hide": "omitted", "absent": ""}[input]
		if wire.Get("thinking.display").Str != want || wire.Get("thinking").Exists() != (want != "") || wire.Get("output_config.effort").Exists() ||
			strings.Contains(wire.Raw, "private") || wire.Get("tools.0.thinking").Exists() || wire.Get("tools.0.input_schema.properties.thinking.type").Str != "string" {
			t.Errorf("thinking crossed request or tool boundaries: %s", wire.Raw)
		}
	}
	native := []byte(`{"model":"claude-opus-5-5","max_tokens":32,"messages":[{"role":"user","content":"native"}]}`)
	x.do(http.MethodPost, "/v1/messages", headers, native)
	if !bytes.Equal(x.anthropic.last(t).Body, native) {
		t.Fatal("changed a later native request")
	}
	x.do(http.MethodPost, "/v1/responses", headers, []byte(`{"model":"gemini-helium","input":"ask"}`))
	if wire := gjson.ParseBytes(x.gemini.last(t).Body); wire.Get("thinking").Exists() || wire.Get("generationConfig.thinkingConfig").Exists() {
		t.Fatal("thinking reached a different provider")
	}
}

func TestTranslatedPromptBlocked(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	resp, got, _ := x.send(t, cs["claude-code-gemini-blocked"], nil)
	events := sseEvents(got)
	last := events[len(events)-1]
	if resp.StatusCode != http.StatusOK || last.name != "error" || gjson.GetBytes(last.data, "error.type").String() != "invalid_request_error" ||
		!strings.Contains(gjson.GetBytes(last.data, "error.message").String(), "OTHER") {
		t.Errorf("a blocked prompt ends the Messages stream with %s %s", last.name, last.data)
	}
	resp, got, _ = x.send(t, cs["claude-code-gemini-blocked-json"], nil)
	if resp.StatusCode != http.StatusBadRequest || gjson.GetBytes(got, "error.type").String() != "invalid_request_error" ||
		!strings.Contains(gjson.GetBytes(got, "error.message").String(), "OTHER") {
		t.Errorf("a blocked prompt answers %d %s", resp.StatusCode, got)
	}
	_, got, _ = x.send(t, cs["codex-gemini-blocked"], nil)
	events = sseEvents(got)
	last = events[len(events)-1]
	if last.name != "response.failed" || gjson.GetBytes(last.data, "response.error.code").String() != "invalid_prompt" ||
		gjson.GetBytes(last.data, "response.error.message").String() != "OTHER" {
		t.Errorf("a blocked prompt ends the Responses stream with %s %s", last.name, last.data)
	}
}
