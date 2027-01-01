// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
)

func (e *exchange) responses() bool { return strings.HasPrefix(e.Path, "/v1/responses") }

type toolCall struct {
	id, name, args string
}

type answer struct {
	text    string
	calls   []toolCall
	usage   tokens
	errType string
	errMsg  string
	done    bool
}

func (e *exchange) answer() answer {
	var a answer
	if e.Status/100 != 2 {
		body := gjson.ParseBytes(e.respBody.Bytes())
		a.errMsg = body.Get("error.message").String()
		a.errType = body.Get("error.type").String()
		a.done = true
		return a
	}
	ps := e.payloads()
	if e.responses() {
		a.responses(ps, e.streamed())
	} else {
		a.messages(ps)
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

// judge lists how one attempt's exchanges break fidelity: every vendor call
// pairs with the harness call it served and passes on the vendor's answer, and
// every harness call that got an answer reached a vendor.
func judge(exs []*exchange) []string {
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
	pairs, lone := pairCalls(hs, vs)
	for _, p := range pairs {
		for _, d := range fidelity(p[0], p[1]) {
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
	return out
}

// pairCalls pairs each call the endpoint made to a vendor with the harness's
// call it served. The endpoint makes at most one vendor call per harness
// call, inside that call's span, for the same model.
func pairCalls(harness, vendor []*exchange) (pairs [][2]*exchange, lone []*exchange) {
	taken := map[*exchange]bool{}
	for _, v := range vendor {
		var best *exchange
		bestSame := false
		for _, h := range harness {
			if taken[h] || h.Model != v.Model || h.Start.After(v.Start) || v.Start.After(h.End) {
				continue
			}
			same := len(fidelity(h, v)) == 0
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

// fidelity lists how the answer the harness received differs from the vendor's.
func fidelity(h, v *exchange) []string {
	if v.Injected == injectedUnreachable {
		if h.Status < 500 {
			return []string{fmt.Sprintf("the vendor could not be reached, and the harness received %d", h.Status)}
		}
		return nil
	}
	if h.Cancelled {
		return nil
	}
	var out []string
	if h.Status != v.Status {
		out = append(out, fmt.Sprintf("the harness received %d, the vendor answered %d", h.Status, v.Status))
	}
	if got, want := h.ResponseHeaders["Retry-After"], v.ResponseHeaders["Retry-After"]; got != want {
		out = append(out, fmt.Sprintf("Retry-After %q, the vendor's %q", got, want))
	}
	if !bytes.Equal(h.respBody.Bytes(), v.respBody.Bytes()) {
		out = append(out, fmt.Sprintf("the harness received %d bytes that differ from the vendor's %d", h.respBody.Len(), v.respBody.Len()))
	}
	return out
}
