// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
)

const tooLongCode = "context_length_exceeded"

// A meter reads a vendor's own bytes as they pass.
type meter struct {
	kind vendors.Kind
	mu   sync.Mutex
	reading
}

type reading struct {
	sent       bool
	status     int
	retryAfter string
	frames     providerUtils.SSEFramer
	messages   anthropic.AnthropicPassthroughStreamUsage
	tokens     usage.Tokens
	report     string
	speed      string
	ended      bool // the vendor has finished its answer
	closed     bool // all bytes of the answer have come
	failed     bool
	tooLong    *string
}

// begin starts over: Bifrost sends some requests a second time, and only the
// last answer counts.
func (m *meter) begin() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reading = reading{sent: true}
}

func (m *meter) answered(res *http.Response) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status, m.retryAfter = res.StatusCode, res.Header.Get("Retry-After")
}

func (m *meter) ok(translated bool) bool {
	return m.status/100 == 2 && !m.failed && (m.ended || m.closed && !translated)
}

// over is true after the ending event of a Responses stream, behind which a
// vendor may keep the connection open.
func (m *meter) over() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ended && m.kind == vendors.OpenAI
}

func (m *meter) stream(b []byte, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	events := m.frames.Write(b)
	if err == io.EOF {
		m.closed = true
		events = append(events, m.frames.Flush())
	}
	for _, event := range events {
		if gjson.ValidBytes(event) {
			m.read(gjson.ParseBytes(event), false)
		}
	}
}

func (m *meter) whole(b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed = true; gjson.ValidBytes(b) {
		m.read(gjson.ParseBytes(b), true)
	}
}

func (m *meter) read(doc gjson.Result, whole bool) {
	if m.failed || m.ended && m.kind == vendors.OpenAI {
		return
	}
	m.failed = !m.ended && (doc.Get("type").Str == "error" || doc.Get("error").IsObject())
	m.ended = m.ended || whole || m.failed
	var counts *schemas.BifrostLLMUsage
	switch m.kind {
	case vendors.Anthropic:
		m.ended = m.ended || doc.Get("type").Str == "message_delta"
		reported, _ := single(doc, "usage")
		if message := doc.Get("message"); message.Exists() {
			reported = message.Get("usage")
		}
		if speed, ok := single(reported, "speed"); speed.Exists() {
			m.speed = servedSpeed(m.kind, speed, ok)
		}
		if u := m.messages.ObserveEvent([]byte(doc.Raw)); u != nil && numbered(reported) {
			counts = u.LLMUsage
		}
	case vendors.OpenAI:
		m.ended = m.ended || openai.EndsOpenAIPassthroughStream([]byte(doc.Raw))
		answer := doc
		if !whole {
			answer, _ = single(doc, "response")
		}
		m.failed = m.failed || answer.Get("status").Str == "failed" || doc.Get("type").Str == "response.failed"
		if tier, ok := single(answer, "service_tier"); m.ended {
			m.speed = servedSpeed(m.kind, tier, ok)
		}
		var u schemas.ResponsesResponseUsage
		if reported := answer.Get("usage"); numbered(reported) && json.Unmarshal([]byte(reported.Raw), &u) == nil {
			counts = u.ToBifrostLLMUsage()
		}
	case vendors.Gemini:
		m.failed = m.failed || doc.Get("promptFeedback.blockReason").Str != ""
		m.ended = m.ended || m.failed || doc.Get("candidates.0.finishReason").Str != ""
		var u gemini.GenerateContentResponseUsageMetadata
		if reported := doc.Get("usageMetadata"); reported.Exists() && json.Unmarshal([]byte(reported.Raw), &u) == nil {
			counts = gemini.ConvertGeminiUsageMetadataToResponsesUsage(&u).ToBifrostLLMUsage()
		}
	}
	if counts != nil {
		m.tokens, m.report = tokens(counts), usage.ReportPartial
		if m.ended {
			m.report = usage.ReportFinal
		}
	}
	for _, at := range []string{"@this", "error", "response.error"} {
		if said := doc.Get(at); m.tooLong == nil && said.Get("code").Str == tooLongCode {
			m.tooLong = schemas.Ptr(said.Get("message").Str)
		}
	}
}

func numbered(counts gjson.Result) bool {
	return counts.Get("input_tokens").Type == gjson.Number || counts.Get("output_tokens").Type == gjson.Number
}

func tokens(u *schemas.BifrostLLMUsage) usage.Tokens {
	t := usage.Tokens{Input: int64(u.PromptTokens), Output: int64(u.CompletionTokens)}
	if d := u.PromptTokensDetails; d != nil {
		t.CacheRead, t.CacheWrite = int64(d.CachedReadTokens), int64(d.CachedWriteTokens)
		t.Input -= t.CacheRead + t.CacheWrite
	}
	return t
}

// single refuses a second field of the same name: it is open which one counts.
func single(doc gjson.Result, field string) (value gjson.Result, ok bool) {
	n := 0
	doc.ForEach(func(k, v gjson.Result) bool {
		if k.Str == field {
			if n++; n == 1 {
				value = v
			}
		}
		return n < 2
	})
	return value, n < 2
}

func servedSpeed(kind vendors.Kind, value gjson.Result, ok bool) string {
	switch name := value.Str; {
	case !ok:
		return ""
	case name == "fast", kind == vendors.OpenAI && name == "priority":
		return "fast"
	case kind == vendors.Anthropic && name == "standard", kind == vendors.OpenAI && name == "default":
		return "standard"
	}
	return ""
}

func requestedMode(kind vendors.Kind, body []byte) (mode string, valid bool) {
	field := "service_tier"
	if kind == vendors.Anthropic {
		field = "speed"
	}
	asked, ok := single(gjson.ParseBytes(body), field)
	if ok && (asked.Type == gjson.Null || kind == vendors.OpenAI && (asked.Str == "auto" || asked.Str == "flex")) {
		return "", true
	}
	speed := servedSpeed(kind, asked, ok)
	return strings.TrimPrefix(speed, "standard"), speed != ""
}
