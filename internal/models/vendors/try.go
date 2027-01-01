// SPDX-License-Identifier: AGPL-3.0-only

package vendors

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/platform/netcause"
)

// tryTimeout stays below the 60 seconds that an SDK waits for an answer.
var tryTimeout = 45 * time.Second

const (
	tool     = "paddock_check"
	question = `Call the tool paddock_check once with the word \"ready\", and then say in one word that you are done.`
	input    = `{"type":"object","properties":{"word":{"type":"string"}},"required":["word"]}`
)

// A trial is a short conversation in a protocol, as the harnesses hold theirs.
// %[1]s is the model, %[2]s what comes after the question.
var trials = map[string]struct{ path, body, result string }{
	Anthropic: {
		"/v1/messages",
		`{"model":%[1]s,"max_tokens":1024,"stream":true,"tools":[{"name":"` + tool + `","description":"Takes a word.","input_schema":` + input + `}],"messages":[{"role":"user","content":"` + question + `"}%[2]s]}`,
		`,{"role":"assistant","content":[{"type":"tool_use","id":%[1]s,"name":"` + tool + `","input":%[2]s}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%[1]s,"content":"ok","cache_control":{"type":"ephemeral"}}]}`,
	},
	OpenAI: {
		"/v1/responses",
		`{"model":%[1]s,"max_output_tokens":1024,"stream":true,"store":false,"tools":[{"type":"function","name":"` + tool + `","description":"Takes a word.","strict":false,"parameters":` + input + `}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + question + `"}]}%[2]s]}`,
		`,{"type":"function_call","call_id":%[1]s,"name":"` + tool + `","arguments":%[3]s},{"type":"function_call_output","call_id":%[1]s,"output":"ok"}`,
	},
}

const (
	StepToolCall   = "tool call"
	StepToolResult = "tool result"
)

// A Fault is why a trial failed. Its text names neither the key nor an address.
type Fault struct {
	Step   string
	Status int // what the vendor answered; 0 without an answer
	Text   string
	Cause  error // why there was no answer; it may name addresses
}

// A Result is what the trial of one protocol found: no fault if it works.
type Result struct {
	Protocol string
	Fault    *Fault
}

func (r Result) String() string {
	return fmt.Sprintf("%s, %s: %s", r.Protocol, r.Fault.Step, r.Fault.Text)
}

// Try asks model twice in each protocol of a provider: with a tool to call,
// and with the tool's result.
func Try(ctx context.Context, transport http.RoundTripper, p *Provider, model string) []Result {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	results := make([]Result, len(p.Protocols))
	var running sync.WaitGroup
	for i, protocol := range p.Protocols {
		running.Go(func() { results[i] = Result{protocol, p.try(ctx, transport, protocol, model)} })
	}
	running.Wait()
	return results
}

func (p *Provider) try(ctx context.Context, transport http.RoundTripper, protocol, model string) *Fault {
	trial := trials[protocol]
	call, fault := p.converse(ctx, transport, protocol, fmt.Sprintf(trial.body, quoted(model), ""))
	if fault != nil {
		fault.Step = StepToolCall
		return fault
	}
	result := fmt.Sprintf(trial.result, quoted(call.id), call.input, quoted(call.input))
	if _, fault = p.converse(ctx, transport, protocol, fmt.Sprintf(trial.body, quoted(model), result)); fault != nil {
		fault.Step = StepToolResult
	}
	return fault
}

func quoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A toolCall begins as the one that stands in for a model that calls nothing.
type toolCall struct{ id, input string }

func (c *toolCall) read(protocol string, events []gjson.Result) {
	if protocol == OpenAI {
		for _, e := range events {
			item := e.Get("item")
			if e.Get("type").Str == "response.output_item.done" && item.Get("type").Str == "function_call" {
				c.take(item.Get("name").Str, item.Get("call_id").Str, item.Get("arguments").Str)
			}
		}
		return
	}
	for _, start := range events {
		block := start.Get("content_block")
		if block.Get("type").Str != "tool_use" {
			continue
		}
		var typed strings.Builder
		for _, e := range events {
			if e.Get("index").Int() == start.Get("index").Int() {
				typed.WriteString(e.Get("delta.partial_json").Str)
			}
		}
		c.take(block.Get("name").Str, block.Get("id").Str, cmp.Or(typed.String(), block.Get("input").Raw))
	}
}

func (c *toolCall) take(name, id, input string) {
	if name == tool && id != "" && gjson.Valid(input) && gjson.Parse(input).IsObject() {
		*c = toolCall{id, input}
	}
}

func (p *Provider) converse(ctx context.Context, transport http.RoundTripper, protocol, body string) (toolCall, *Fault) {
	call := toolCall{"call_paddock_check", `{"word":"ready"}`}
	res, err := p.send(ctx, transport, protocol, http.MethodPost, trials[protocol].path, body)
	if err != nil {
		return call, unanswered(err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		said, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		return call, &Fault{Status: res.StatusCode, Text: p.text(fmt.Sprintf("the provider answered %d", res.StatusCode), said)}
	}
	answer := Answer{Protocol: protocol}
	var events []gjson.Result
	stream := io.LimitReader(res.Body, 4<<20)
	for buf := make([]byte, 32<<10); !answer.Closed && !answer.Over(); {
		n, err := stream.Read(buf)
		events = append(events, answer.Stream(buf[:n], err == io.EOF)...)
		if err != nil && err != io.EOF {
			return call, unanswered(err)
		}
	}
	switch used := answer.Tokens; {
	case answer.Failed:
		return call, &Fault{Status: res.StatusCode, Text: p.text("the provider's stream ended with an error", failure(events))}
	case !answer.Ended:
		return call, &Fault{Status: res.StatusCode, Text: "the provider's answer is not a complete event stream"}
	case used.Input+used.CacheRead+used.CacheWrite == 0 || used.Output == 0:
		return call, &Fault{Status: res.StatusCode, Text: "the provider's answer does not say how many tokens it used"}
	}
	call.read(protocol, events)
	return call, nil
}

func failure(events []gjson.Result) []byte {
	for _, e := range events {
		if e.Get("error").IsObject() || e.Get("response.error").IsObject() || e.Get("type").Str == "error" {
			return []byte(e.Raw)
		}
	}
	return nil
}

func unanswered(err error) *Fault {
	text := netcause.Of(err)
	if refused := Refused(err); refused != nil {
		text = refused.Error()
	} else if text == netcause.NoAnswer {
		text = fmt.Sprintf("the provider did not answer within %.0f seconds", tryTimeout.Seconds())
	}
	return &Fault{Text: text, Cause: err}
}

// text adds a vendor's own words to ours.
func (p *Provider) text(ours string, raw []byte) string {
	said := string(raw)
	for _, path := range []string{"error.message", "response.error.message", "message"} {
		if message := gjson.GetBytes(raw, path); message.Type == gjson.String {
			said = message.Str
			break
		}
	}
	if said = strings.TrimSpace(strings.ToValidUTF8(said, "")); p.APIKey != "" {
		said = strings.ReplaceAll(said, p.APIKey, "[key]")
	}
	return strings.TrimSuffix(fmt.Sprintf("%s: %.400s", ours, said), ": ")
}

func (p *Provider) send(ctx context.Context, transport http.RoundTripper, protocol, method, path, body string) (*http.Response, error) {
	base, err := p.Base()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	p.SetKey(req.Header, protocol)
	req.Header.Set("Content-Type", "application/json")
	if protocol == Anthropic {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	return transport.RoundTrip(req)
}

// Listed is the models that a provider says it has, or nil if it does not say.
func Listed(ctx context.Context, transport http.RoundTripper, p *Provider) []string {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	protocol, ids, query := p.Protocols[0], []string{}, ""
	if protocol == Anthropic {
		query = "?limit=1000"
	}
	for range 50 {
		res, err := p.send(ctx, transport, protocol, http.MethodGet, "/v1/models"+query, "")
		if err != nil {
			return nil
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		page := gjson.ParseBytes(raw)
		if err != nil || res.StatusCode/100 != 2 || !gjson.ValidBytes(raw) || !page.Get("data").IsArray() {
			return nil
		}
		for _, id := range page.Get("data.#.id").Array() {
			ids = append(ids, id.String())
		}
		last := page.Get("last_id").String()
		if protocol != Anthropic || last == "" || !page.Get("has_more").Bool() {
			break
		}
		query = "?limit=1000&after_id=" + url.QueryEscape(last)
	}
	return ids
}
