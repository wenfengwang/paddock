// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

func (h *Handler) translate(w http.ResponseWriter, r *http.Request, c *call) {
	key, done := h.translator.admit(c)
	defer done()
	ctx := schemas.NewBifrostContext(c.ctx, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, key)
	schemas.ExtractAndSetUserAgentFromHeaders(r.Header, ctx)
	body, refused := h.beforeTranslation(c)
	if refused != nil {
		refused.write(w, c.protocol)
		return
	}
	req, err := toBifrost(ctx, c.protocol, c.provider.Kind, body)
	if err != nil {
		refuse(http.StatusBadRequest, "the request body cannot be read: %v", err).write(w, c.protocol)
		return
	}
	req.Provider, req.Model, req.Fallbacks = custom+schemas.ModelProvider(c.provider.Kind), c.Model, nil
	if c.stream && c.path != countTokensPath {
		h.translateStream(ctx, w, c, req)
		return
	}
	out, f := h.wholeAnswer(ctx, c, req)
	if f != nil {
		f.write(w, c.protocol)
		return
	}
	b, err := marshalWire(out, "extra_fields")
	if err != nil {
		refuse(http.StatusBadGateway, "the model provider's answer cannot be converted: %v", err).write(w, c.protocol)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

func (h *Handler) wholeAnswer(ctx *schemas.BifrostContext, c *call, req *schemas.BifrostResponsesRequest) (any, *failure) {
	if c.path == countTokensPath {
		resp, err := h.translator.client.CountTokensRequest(ctx, req)
		if err != nil {
			return nil, c.failure(err)
		}
		return anthropic.ToAnthropicCountTokensResponse(resp), nil
	}
	resp, err := h.translator.client.ResponsesRequest(ctx, req)
	if err != nil {
		return nil, c.failure(err)
	}
	if f := c.tooLong(); f != nil {
		return nil, f
	}
	if c.protocol != vendors.Anthropic {
		b, err := marshalWire(resp.WithDefaults())
		out := edit(b)
		out.set("output", openAIItems(out.get("output"), c.provider.Kind))
		if err != nil {
			return nil, refuse(http.StatusBadGateway, "the model provider's answer cannot be converted: %v", err)
		}
		return json.RawMessage(out), nil
	}
	if resp.Error != nil && resp.Error.Code == refusedPrompt {
		return nil, vendorFailure(resp.Error.Code, resp.Error.Message)
	}
	out := anthropic.ToAnthropicResponsesResponse(ctx, resp)
	out.ExtraFields = nil
	if out.StopReason == stopContentFilter {
		out.StopReason = anthropic.AnthropicStopReasonRefusal
	}
	return out, nil
}

const (
	stopContentFilter = anthropic.AnthropicStopReason("content_filter")
	refusedPrompt     = "invalid_prompt"
)

func vendorFailure(code, message string) *failure {
	if code == refusedPrompt {
		return refuse(http.StatusBadRequest, "the model refused the prompt: %s", message)
	}
	return refuse(http.StatusBadGateway, "%s", message)
}

func toBifrost(ctx *schemas.BifrostContext, protocol, target vendors.Kind, body []byte) (*schemas.BifrostResponsesRequest, error) {
	if protocol == vendors.OpenAI {
		var in openai.OpenAIResponsesRequest
		err := schemas.Unmarshal(body, &in)
		return in.ToBifrostResponsesRequest(ctx), err
	}
	var in anthropic.AnthropicMessageRequest
	if err := schemas.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	req := in.ToBifrostResponsesRequest(ctx)
	if target == vendors.Gemini && in.Thinking != nil && in.Thinking.Type == "adaptive" && in.Thinking.BudgetTokens == nil &&
		(in.OutputConfig == nil || in.OutputConfig.Effort == nil) && req.Params != nil && req.Params.Reasoning != nil {
		req.Params.Reasoning.Effort = nil
	}
	req.ExtractAnthropicBillingHeader()
	return req, nil
}

func marshalWire(v any, drop ...string) ([]byte, error) {
	b, err := schemas.Marshal(v)
	for _, path := range drop {
		if err == nil {
			b, err = sjson.DeleteBytes(b, path)
		}
	}
	return b, err
}

type sse struct {
	w       http.ResponseWriter
	started bool
	broken  bool
}

func (s *sse) send(event string, v any, drop ...string) {
	data, err := marshalWire(v, drop...)
	if err != nil || s.broken {
		return
	}
	if !s.started {
		s.w.Header().Set("Content-Type", "text/event-stream")
		s.w.Header().Set("Cache-Control", "no-cache")
		s.started = true
	}
	_, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	s.broken = err != nil
}

type streamRenderer interface {
	render(out *sse, ev *schemas.BifrostResponsesStreamResponse)
	fail(out *sse, f *failure)
}

func (h *Handler) translateStream(ctx *schemas.BifrostContext, w http.ResponseWriter, c *call, req *schemas.BifrostResponsesRequest) {
	ch, failed := h.translator.client.ResponsesStreamRequest(ctx, req)
	if failed != nil {
		c.failure(failed).write(w, c.protocol)
		return
	}
	var r streamRenderer = &responsesStream{vendor: c.provider.Kind, ids: map[string]string{}}
	if c.protocol == vendors.Anthropic {
		defer anthropic.ReleaseStreamPromptUsage(ctx)
		r = &messagesStream{ctx: ctx}
	}
	out := &sse{w: w}
	reasoning := &finalReasoning{}
	for chunk := range ch {
		if chunk == nil || c.failed {
			continue
		}
		ev, refused := chunk.BifrostResponsesStreamResponse, chunk.BifrostError
		if refused == nil && ev == nil {
			continue
		}
		var f *failure
		if refused != nil {
			f = c.failure(refused)
		} else if isFailure(ev) {
			c.failed, f = true, c.tooLong()
		}
		switch {
		case f == nil:
			for _, ev := range reasoning.next(ev) {
				r.render(out, ev)
			}
		case out.started:
			r.fail(out, f)
		default:
			f.write(w, c.protocol)
		}
		if out.started && !out.broken {
			_ = http.NewResponseController(w).Flush()
		}
	}
}

func isFailure(ev *schemas.BifrostResponsesStreamResponse) bool {
	return ev.Type == schemas.ResponsesStreamResponseTypeFailed || ev.Type == schemas.ResponsesStreamResponseTypeError
}

type messagesStream struct {
	ctx *schemas.BifrostContext
}

func (m *messagesStream) render(out *sse, chunk *schemas.BifrostResponsesStreamResponse) {
	if isFailure(chunk) {
		b, _ := marshalWire(chunk)
		said := gjson.ParseBytes(b)
		if e := said.Get("response.error"); e.IsObject() {
			said = e
		}
		m.fail(out, vendorFailure(said.Get("code").Str, said.Get("message").Str))
		return
	}
	for _, ev := range anthropic.ToAnthropicResponsesStreamResponse(m.ctx, chunk) {
		if ev == nil {
			continue
		}
		if ev.Delta != nil && ev.Delta.StopReason != nil && *ev.Delta.StopReason == stopContentFilter {
			ev.Delta.StopReason = schemas.Ptr(anthropic.AnthropicStopReasonRefusal)
		}
		out.send(string(ev.Type), ev)
	}
}

func (m *messagesStream) fail(out *sse, f *failure) {
	out.send(string(anthropic.AnthropicStreamEventTypeError), f.body(vendors.Anthropic))
}

type responsesStream struct {
	vendor   vendors.Kind
	id       string
	seq      int
	ids      map[string]string
	inserted []int
}

func (r *responsesStream) render(out *sse, chunk *schemas.BifrostResponsesStreamResponse) {
	ev := chunk.WithDefaults()
	if ev == nil {
		return
	}
	b, err := marshalWire(ev, "extra_fields", "response.extra_fields")
	e := edit(b)
	if err != nil || !e.summaryEvent() {
		return
	}
	var signature json.RawMessage
	if item := e.get("item"); item.Exists() {
		own, state := openAIItem(item, r.vendor)
		r.ids[item.Get("id").Str] = own.get("id").Str
		e.set("item", json.RawMessage(own))
		if e.get("type").Str == "response.output_item.done" {
			signature = state
		}
	}
	if id := r.ids[e.get("item_id").Str]; id != "" {
		e.set("item_id", id)
	}
	if output := e.get("response.output"); output.Exists() {
		e.set("response.output", openAIItems(output, r.vendor))
	}
	r.id = cmp.Or(e.get("response.id").Str, r.id)
	index := e.get("output_index")
	at := int(index.Int())
	for _, after := range r.inserted {
		if int64(after) < index.Int() {
			at++
		}
	}
	if index.Exists() {
		e.set("output_index", at)
	}
	r.send(out, e)
	if signature == nil {
		return
	}
	r.inserted = append(r.inserted, int(index.Int()))
	for _, typ := range []string{"response.output_item.added", "response.output_item.done"} {
		event := edit("{}")
		event.set("type", typ)
		event.set("output_index", at+1)
		event.set("item", signature)
		r.send(out, event)
	}
}

func (r *responsesStream) send(out *sse, e edit) {
	e.set("sequence_number", r.seq)
	r.seq++
	out.send(e.get("type").Str, json.RawMessage(e))
}

func (r *responsesStream) fail(out *sse, f *failure) {
	code := "server_error"
	if f.status == http.StatusTooManyRequests {
		code = "rate_limit_exceeded"
	}
	resp := map[string]any{"object": "response", "status": "failed", "error": map[string]any{"code": code, "message": f.message}}
	if r.id != "" {
		resp["id"] = r.id
	}
	out.send("response.failed", map[string]any{"type": "response.failed", "sequence_number": r.seq, "response": resp})
}
