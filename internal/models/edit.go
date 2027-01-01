// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

const defaultMaxOutputTokens = 32_000

// An edit changes single fields of a request and leaves every other byte as it came.
type edit []byte

func (e *edit) get(path string) gjson.Result { return gjson.GetBytes(*e, path) }

func (e *edit) set(path string, value any) {
	if b, err := sjson.SetBytes(*e, path, value); err == nil {
		*e = b
	}
}

func (e *edit) drop(path string) {
	if b, err := sjson.DeleteBytes(*e, path); err == nil {
		*e = b
	}
}

func (e *edit) dropEach(list string, match func(gjson.Result) bool) {
	for i, item := range slices.Backward(e.get(list).Array()) {
		if match(item) {
			e.drop(fmt.Sprintf("%s.%d", list, i))
		}
	}
}

func rewrite(body []byte, model string, setModel bool) []byte {
	e := edit(body)
	if !gjson.ValidBytes(e) {
		return body
	}
	if setModel {
		e.set("model", model)
	}
	e.drop("thinking.display")
	if bytes.Contains(e, []byte(translatedReasoning)) {
		e.dropEach("input", func(item gjson.Result) bool {
			return item.Get("type").Str == "reasoning" && strings.HasPrefix(item.Get("id").Str, translatedReasoning)
		})
	}
	return e
}

func (h *Handler) beforeTranslation(c *call) ([]byte, *failure) {
	e := edit(c.body)
	if !gjson.ValidBytes(e) {
		return nil, refuse(http.StatusBadRequest, "the request body cannot be read: it is not JSON")
	}
	e.drop("speed")
	if c.protocol != vendors.OpenAI {
		return e, nil
	}
	if e.get("previous_response_id").String() != "" {
		return nil, refuse(http.StatusBadRequest, "model %s does not keep earlier responses: send the whole conversation instead of previous_response_id", c.Model)
	}
	if slices.Contains([]string{"priority", "fast", "ultrafast"}, e.get("service_tier").Str) {
		e.drop("service_tier")
	}
	e.ownReasoning(c.provider.Kind)
	if c.provider.Kind == vendors.Gemini {
		e.dropEach("tools", func(tool gjson.Result) bool { return strings.HasPrefix(tool.Get("type").Str, "web_search") })
		return e, nil
	}
	if e.get("max_output_tokens").Type == gjson.Null {
		limit := int64(defaultMaxOutputTokens)
		if m, ok := h.catalog.Lookup(c.Model); ok && m.MaxOutputTokens > 0 {
			limit = m.MaxOutputTokens
		}
		e.set("max_output_tokens", limit)
	}
	e.drop("reasoning.max_tokens")
	e.drop("reasoning.type")
	switch effort := e.get("reasoning.effort").Str; {
	case effort == "":
		e.drop("reasoning")
	case effort != schemas.ReasoningEffortNone && !adaptive(c.Model) && e.get("max_output_tokens").Int() <= anthropic.MinimumReasoningMaxTokens:
		return nil, refuse(http.StatusBadRequest, "model %s requires max_output_tokens greater than %d for reasoning", c.Model, anthropic.MinimumReasoningMaxTokens)
	}
	return e, nil
}

func adaptive(model string) bool {
	caps := schemas.ResolveModelCaps(schemas.Anthropic, model)
	return caps.SupportsAdaptiveThinking(anthropic.DefaultSupportsAdaptiveThinking(caps.Model()))
}

func (c *call) afterTranslation(body []byte) []byte {
	e := edit(body)
	switch c.provider.Kind {
	case vendors.OpenAI:
		// OpenAI puts a function loaded by search into a namespace of the
		// function's own name, and refuses a later call without it.
		searched := map[string]bool{}
		for _, tool := range e.get("tools").Array() {
			searched[tool.Get("name").Str] = tool.Get("defer_loading").Bool()
		}
		input := []json.RawMessage{}
		for _, item := range e.get("input").Array() {
			own := edit(item.Raw)
			if item.Get("role").Str == "system" {
				own.set("role", "developer")
			}
			if name := item.Get("name").Str; item.Get("type").Str == "function_call" && searched[name] {
				own.set("namespace", name)
			}
			input = append(input, json.RawMessage(own))
		}
		e.set("input", input)
	case vendors.Anthropic:
		asked := gjson.GetBytes(c.body, "reasoning")
		if asked.IsObject() && asked.Get("effort").Str == "" && adaptive(c.Model) {
			display := "summarized"
			if asked.Get("summary").Str == "none" {
				display = "omitted"
			}
			e.set("thinking", map[string]string{"type": "adaptive", "display": display})
		}
		if bytes.Contains(e, []byte(`"cache_control"`)) {
			break
		}
		mark := map[string]string{"type": "ephemeral"}
		e.set("cache_control", mark)
		if system := e.get("system"); system.Type == gjson.String {
			e.set("system", []map[string]any{{"type": "text", "text": system.Str, "cache_control": mark}})
		} else if n := len(system.Array()); n > 0 {
			e.set(fmt.Sprintf("system.%d.cache_control", n-1), mark)
		}
	}
	return e
}
