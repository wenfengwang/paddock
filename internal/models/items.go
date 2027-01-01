// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

const (
	maxOpenAIID         = 64
	translatedReasoning = "rs_paddock_"
	signatureReasoning  = translatedReasoning + "ts_"
)

var itemIDPrefixes = map[string]string{"message": "msg_", "function_call": "fc_", "custom_tool_call": "ctc_", "web_search_call": "ws_", "reasoning": "rs_"}

// openAIItems makes the items of a translated answer ones that OpenAI, too,
// takes back.
func openAIItems(output gjson.Result, vendor vendors.Kind) []json.RawMessage {
	out := []json.RawMessage{}
	for _, item := range output.Array() {
		own, signature := openAIItem(item, vendor)
		out = append(out, json.RawMessage(own))
		if signature != nil {
			out = append(out, signature)
		}
	}
	return out
}

// openAIItem also returns the reasoning item that carries a Gemini function
// call's thought signature, which its call_id cannot hold, to the harness and
// back. Its id is derived from the call_id, which pairs it with its call in a
// later request wherever the harness puts it.
func openAIItem(item gjson.Result, vendor vendors.Kind) (e edit, signature json.RawMessage) {
	e = edit(item.Raw)
	typ := item.Get("type").Str
	if id := item.Get("id"); id.Exists() {
		e.set("id", openAIItemID(typ, id.Str))
	}
	if callID, sealed, ok := strings.Cut(item.Get("call_id").Str, providerUtils.ThoughtSignatureSeparator); ok {
		e.set("call_id", callID)
		state, err := base64.RawURLEncoding.DecodeString(sealed)
		if err == nil && len(state) > 0 && vendor == vendors.Gemini && typ == "function_call" {
			signature, _ = json.Marshal(map[string]any{"type": "reasoning", "id": signatureItemID(callID), "summary": []string{}, "encrypted_content": state})
		}
	}
	if typ == "reasoning" {
		if vendor != vendors.Gemini {
			e.drop("encrypted_content")
		}
		if len(item.Get("summary").Array()) == 0 {
			summary := []map[string]string{}
			for _, text := range item.Get(`content.#(type=="reasoning_text")#.text`).Array() {
				summary = append(summary, map[string]string{"type": "summary_text", "text": text.Str})
			}
			e.set("summary", summary)
		}
		e.drop("content")
		e.drop("role")
	}
	return e, signature
}

// summaryEvent turns an event about a thought's text into one about a summary.
// It is false for one that says nothing.
func (e *edit) summaryEvent() bool {
	typ := e.get("type").Str
	switch typ {
	case "response.output_item.added", "response.output_item.done":
		e.drop("content_index")
		e.drop("item_id")
		return true
	case "response.content_part.added", "response.content_part.done":
		if e.get("part.type").Str != "reasoning_text" {
			return true
		}
		text := ""
		if typ == "response.content_part.done" {
			text = e.get("part.text").Str
		}
		e.set("type", strings.Replace(typ, "content_part", "reasoning_summary_part", 1))
		e.drop("part")
		e.set("part.type", "summary_text")
		e.set("part.text", text)
		e.set("summary_index", 0)
	case "response.reasoning_summary_text.delta":
		if e.get("delta").Str == "" {
			return false
		}
	case "response.reasoning_summary_text.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
	default:
		return true
	}
	e.drop("content_index")
	e.drop("signature")
	return true
}

// finalReasoning holds a reasoning item's output_item.added back until the
// item's next event: a vendor may change the item's state until the item is
// done, as OpenAI changes its encrypted reasoning. An item done at once is
// added with its final state; any other is added without state, which its
// output_item.done brings.
type finalReasoning struct {
	added *schemas.BifrostResponsesStreamResponse
}

func (f *finalReasoning) next(ev *schemas.BifrostResponsesStreamResponse) []*schemas.BifrostResponsesStreamResponse {
	added := f.added
	f.added = nil
	var out []*schemas.BifrostResponsesStreamResponse
	if added != nil {
		a := *added
		if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && ev.Item != nil && ev.OutputIndex != nil && added.OutputIndex != nil &&
			*ev.OutputIndex == *added.OutputIndex {
			a.Item = ev.Item
		} else {
			a.Item = withoutState(added.Item)
		}
		out = append(out, &a)
	}
	if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded && isReasoning(ev.Item) {
		f.added = ev
		return out
	}
	return append(out, ev)
}

func isReasoning(m *schemas.ResponsesMessage) bool {
	return m != nil && m.Type != nil && *m.Type == schemas.ResponsesMessageTypeReasoning
}

func withoutState(m *schemas.ResponsesMessage) *schemas.ResponsesMessage {
	c := *m
	c.Content = nil
	c.ResponsesReasoning = &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}}
	return &c
}

func signatureItemID(callID string) string {
	sum := sha256.Sum256([]byte(callID))
	return signatureReasoning + hex.EncodeToString(sum[:16])
}

func openAIItemID(typ, id string) string {
	prefix, ok := itemIDPrefixes[typ]
	if !ok {
		return id
	}
	if typ == "reasoning" {
		sum := sha256.Sum256([]byte(id))
		return translatedReasoning + hex.EncodeToString(sum[:16])
	}
	if !strings.HasPrefix(id, prefix) {
		id = prefix + id
	}
	if len(id) > maxOpenAIID {
		sum := sha256.Sum256([]byte(id))
		id = prefix + hex.EncodeToString(sum[:])[:maxOpenAIID-len(prefix)]
	}
	return id
}

// ownReasoning drops the reasoning of other vendors from a conversation, and
// puts Gemini's signatures back behind their calls.
func (e *edit) ownReasoning(vendor vendors.Kind) {
	input := e.get("input")
	if !input.IsArray() {
		return
	}
	signatures := map[string]json.RawMessage{}
	out := []json.RawMessage{}
	for _, item := range input.Array() {
		id, raw := item.Get("id").Str, json.RawMessage(item.Raw)
		if item.Get("type").Str != "reasoning" {
			out = append(out, raw)
		} else if vendor == vendors.Gemini && item.Get("encrypted_content").Str != "" && strings.HasPrefix(id, signatureReasoning) {
			signatures[id] = raw
		} else if vendor == vendors.Gemini && item.Get("encrypted_content").Str != "" && strings.HasPrefix(id, translatedReasoning) {
			out = append(out, raw)
		}
	}
	for i := 0; i < len(out); i++ {
		id := signatureItemID(gjson.GetBytes(out[i], "call_id").Str)
		if signature := signatures[id]; signature != nil && gjson.GetBytes(out[i], "type").Str == "function_call" {
			out = slices.Insert(out, i+1, signature)
			delete(signatures, id)
		}
	}
	e.set("input", out)
}
