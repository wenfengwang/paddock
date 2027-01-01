// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

var summaryEventFields = map[string]string{
	"response.output_item.added":            "item,output_index,sequence_number,type",
	"response.output_item.done":             "item,output_index,sequence_number,type",
	"response.reasoning_summary_part.added": "item_id,output_index,part,sequence_number,summary_index,type",
	"response.reasoning_summary_part.done":  "item_id,output_index,part,sequence_number,summary_index,type",
	"response.reasoning_summary_text.delta": "delta,item_id,output_index,sequence_number,summary_index,type",
	"response.reasoning_summary_text.done":  "item_id,output_index,sequence_number,summary_index,text,type",
}

func keysOf(v gjson.Result) string {
	var keys []string
	v.ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

func checkReasoningItem(t *testing.T, name string, it gjson.Result) {
	t.Helper()
	for _, k := range strings.Split(keysOf(it), ",") {
		if !slices.Contains([]string{"encrypted_content", "id", "status", "summary", "type"}, k) {
			t.Errorf("%s: reasoning item %s has %q, which OpenAI's has not: %.300s", name, it.Get("id").String(), k, it.Raw)
		}
	}
	if !it.Get("summary").IsArray() {
		t.Errorf("%s: reasoning item %s has no summary: %.300s", name, it.Get("id").String(), it.Raw)
	}
	it.Get("summary").ForEach(func(_, p gjson.Result) bool {
		if keysOf(p) != "text,type" || p.Get("type").String() != "summary_text" {
			t.Errorf("%s: reasoning item %s has the summary part %s", name, it.Get("id").String(), p.Raw)
		}
		return true
	})
}

func summaryTexts(it gjson.Result) []string {
	var out []string
	it.Get("summary").ForEach(func(_, p gjson.Result) bool { out = append(out, p.Get("text").String()); return true })
	return out
}

func streamedReasoning(t *testing.T, name string, body []byte) []gjson.Result {
	t.Helper()
	type open struct {
		parts []string
		part  int64
		text  strings.Builder
	}
	items := map[int64]*open{}
	var done []gjson.Result
	for _, ev := range sseEvents(body) {
		data := gjson.ParseBytes(ev.data)
		typ, idx := data.Get("type").String(), data.Get("output_index").Int()
		r := items[idx]
		if r == nil && (typ != "response.output_item.added" || data.Get("item.type").String() != "reasoning") {
			continue
		}
		if want, ok := summaryEventFields[typ]; !ok || keysOf(data) != want {
			t.Errorf("%s: reasoning output %d has a %s with %s, want OpenAI's %q", name, idx, typ, keysOf(data), want)
			continue
		}
		si := data.Get("summary_index").Int()
		switch typ {
		case "response.output_item.added":
			checkReasoningItem(t, name, data.Get("item"))
			items[idx] = &open{part: -1}
		case "response.reasoning_summary_part.added":
			if r.part != -1 || si != int64(len(r.parts)) || data.Get("part").Raw != `{"type":"summary_text","text":""}` {
				t.Errorf("%s: output %d opens summary part %d with %s after %d parts", name, idx, si, data.Get("part").Raw, len(r.parts))
			}
			r.part = si
			r.text.Reset()
		case "response.reasoning_summary_text.delta":
			if r.part != si || data.Get("delta").String() == "" {
				t.Errorf("%s: output %d has the delta %s to summary part %d", name, idx, data.Get("delta").Raw, si)
			}
			r.text.WriteString(data.Get("delta").String())
		case "response.reasoning_summary_text.done":
			if r.part != si || data.Get("text").String() != r.text.String() {
				t.Errorf("%s: output %d ends summary part %d with %.100q after the deltas %.100q", name, idx, si, data.Get("text").String(), r.text.String())
			}
		case "response.reasoning_summary_part.done":
			if r.part != si || data.Get("part.type").String() != "summary_text" || data.Get("part.text").String() != r.text.String() {
				t.Errorf("%s: output %d closes summary part %d as %.100s after the deltas %.100q", name, idx, si, data.Get("part").Raw, r.text.String())
			}
			r.parts = append(r.parts, r.text.String())
			r.part = -1
		case "response.output_item.done":
			it := data.Get("item")
			checkReasoningItem(t, name, it)
			if got := summaryTexts(it); r.part != -1 || !slices.Equal(got, r.parts) {
				t.Errorf("%s: output %d is done with the summary %q, its events streamed %q", name, idx, got, r.parts)
			}
			done = append(done, it)
			delete(items, idx)
		}
	}
	for idx := range items {
		t.Errorf("%s: reasoning output %d is not done", name, idx)
	}
	return done
}

func vendorThinking(p vendors.Kind, contentType, body string) []string {
	var out []string
	if !strings.Contains(contentType, "event-stream") {
		path := map[vendors.Kind]string{vendors.Anthropic: `content.#(type=="thinking")#.thinking`, vendors.Gemini: `candidates.0.content.parts.#(thought==true)#.text`}[p]
		gjson.Get(body, path).ForEach(func(_, v gjson.Result) bool { out = append(out, v.String()); return true })
		return out
	}
	blocks := map[int64]int{}
	for _, ev := range sseEvents([]byte(body)) {
		data := gjson.ParseBytes(ev.data)
		switch {
		case p == vendors.Gemini:
			data.Get(`candidates.0.content.parts.#(thought==true)#.text`).ForEach(func(_, v gjson.Result) bool { out = append(out, v.String()); return true })
		case data.Get("type").String() == "content_block_start" && data.Get("content_block.type").String() == "thinking":
			blocks[data.Get("index").Int()] = len(out)
			out = append(out, data.Get("content_block.thinking").String())
		case data.Get("delta.type").String() == "thinking_delta":
			out[blocks[data.Get("index").Int()]] += data.Get("delta.thinking").String()
		}
	}
	return out
}

func TestTranslatedReasoningSummaries(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	whole := cs["codex-gemini"]
	whole.Name, whole.ContentType, whole.Response = "codex-gemini-whole", "application/json", wholeGemini(whole.Response)
	whole.Body, _ = sjson.Set(whole.Body, "stream", false)
	for _, c := range []translation{cs["codex-anthropic-thinking"], cs["codex-anthropic-thinking-json"], cs["codex-anthropic"], cs["codex-gemini"], whole} {
		want := vendorThinking(c.Target, c.ContentType, c.Response)
		if len(want) == 0 || (c.Name != "codex-anthropic" && want[0] == "") {
			t.Fatalf("%s: the recording thinks %q", c.Name, want)
		}
		_, got, _ := x.send(t, c, nil)
		var items []gjson.Result
		if strings.Contains(c.ContentType, "event-stream") {
			validResponsesStream(t, got, c.Target, false)
			items = streamedReasoning(t, c.Name, got)
			byID := map[string]string{}
			for _, it := range items {
				byID[it.Get("id").String()] = it.Raw
			}
			for _, ev := range sseEvents(got) {
				gjson.GetBytes(ev.data, `response.output.#(type=="reasoning")#`).ForEach(func(_, it gjson.Result) bool {
					if byID[it.Get("id").String()] != it.Raw {
						t.Errorf("%s: %s lists the reasoning item %.300s, its output_item.done %.300s", c.Name, gjson.GetBytes(ev.data, "type"), it.Raw, byID[it.Get("id").String()])
					}
					return true
				})
			}
		} else {
			items = gjson.GetBytes(got, `output.#(type=="reasoning")#`).Array()
			for _, it := range items {
				checkReasoningItem(t, c.Name, it)
			}
		}
		var summaries []string
		for _, it := range items {
			summaries = append(summaries, summaryTexts(it)...)
		}
		if !slices.Equal(summaries, want) {
			t.Errorf("%s: the vendor thought %q, the harness got the summaries %q", c.Name, want, summaries)
		}
	}
}

func withSummary(stream, text string) string {
	var out []string
	for _, block := range strings.Split(stream, "\n\n") {
		_, data, _ := strings.Cut(block, "data: ")
		ev := gjson.Parse(data)
		reasoning := ev.Get("item.type").String() == "reasoning"
		if reasoning && ev.Get("type").String() == "response.output_item.done" {
			data, _ = sjson.SetRaw(data, "item.summary", `[{"type":"summary_text","text":`+strconv.Quote(text)+`}]`)
			block = "event: response.output_item.done\ndata: " + data
		}
		out = append(out, block)
		if !reasoning || ev.Get("type").String() != "response.output_item.added" {
			continue
		}
		head := fmt.Sprintf(`"item_id":%q,"output_index":%d,"summary_index":0`, ev.Get("item.id").String(), ev.Get("output_index").Int())
		half := len(text) / 2
		for _, e := range [][2]string{
			{"response.reasoning_summary_part.added", `"part":{"type":"summary_text","text":""}`},
			{"response.reasoning_summary_text.delta", `"delta":` + strconv.Quote(text[:half])},
			{"response.reasoning_summary_text.delta", `"delta":` + strconv.Quote(text[half:])},
			{"response.reasoning_summary_text.done", `"text":` + strconv.Quote(text)},
			{"response.reasoning_summary_part.done", `"part":{"type":"summary_text","text":` + strconv.Quote(text) + `}`},
		} {
			out = append(out, "event: "+e[0]+"\ndata: {\"type\":\""+e[0]+"\","+head+","+e[1]+"}")
		}
	}
	return strings.Join(out, "\n\n")
}

type vendorReasoning struct{ added, final, summary string }

func openAIReasoning(contentType, body string) map[string]*vendorReasoning {
	out := map[string]*vendorReasoning{}
	add := func(it gjson.Result, done bool) {
		r := out[it.Get("id").String()]
		if r == nil {
			r = &vendorReasoning{}
			out[it.Get("id").String()] = r
		}
		if done {
			r.final, r.summary = it.Get("encrypted_content").String(), strings.Join(summaryTexts(it), "")
		} else {
			r.added = it.Get("encrypted_content").String()
		}
	}
	if !strings.Contains(contentType, "event-stream") {
		gjson.Get(body, `output.#(type=="reasoning")#`).ForEach(func(_, it gjson.Result) bool { add(it, true); return true })
		return out
	}
	for _, ev := range sseEvents([]byte(body)) {
		data := gjson.ParseBytes(ev.data)
		if data.Get("item.type").String() == "reasoning" {
			add(data.Get("item"), data.Get("type").String() == "response.output_item.done")
		}
	}
	return out
}

func messagesContent(contentType string, body []byte) []map[string]any {
	if !strings.Contains(contentType, "event-stream") {
		var m struct{ Content []map[string]any }
		_ = json.Unmarshal(body, &m)
		return m.Content
	}
	var out []map[string]any
	inputs := map[int]*strings.Builder{}
	for _, ev := range sseEvents(body) {
		data := gjson.ParseBytes(ev.data)
		i := int(data.Get("index").Int())
		switch data.Get("type").String() {
		case "content_block_start":
			var b map[string]any
			_ = json.Unmarshal([]byte(data.Get("content_block").Raw), &b)
			out = append(out, b)
			inputs[i] = &strings.Builder{}
		case "content_block_delta":
			d := data.Get("delta")
			switch d.Get("type").String() {
			case "thinking_delta":
				out[i]["thinking"] = out[i]["thinking"].(string) + d.Get("thinking").String()
			case "signature_delta":
				out[i]["signature"] = out[i]["signature"].(string) + d.Get("signature").String()
			case "text_delta":
				out[i]["text"] = out[i]["text"].(string) + d.Get("text").String()
			case "input_json_delta":
				inputs[i].WriteString(d.Get("partial_json").String())
			}
		case "content_block_stop":
			if out[i]["type"] == "tool_use" && inputs[i].Len() > 0 {
				out[i]["input"] = json.RawMessage(inputs[i].String())
			}
		}
	}
	return out
}

func TestTranslatedEncryptedReasoningIsFinal(t *testing.T) {
	x := newEnv(t)
	cs := loadTranslations(t)
	summarized := cs["claude-code-openai-reasoning"]
	summarized.Name, summarized.Response = "claude-code-openai-summary", withSummary(summarized.Response, "**Reading the file**\n\nI read the file before I change it.")
	for _, c := range []translation{cs["claude-code-openai-reasoning"], cs["claude-code-openai-namespace"], summarized, cs["claude-code-openai-json"]} {
		vendor := openAIReasoning(c.ContentType, c.Response)
		stream := strings.Contains(c.ContentType, "event-stream")
		changed := false
		for id, r := range vendor {
			if r.final == "" || (stream && r.added == "") {
				t.Fatalf("%s: the recording's reasoning %s has no encrypted state", c.Name, id)
			}
			changed = changed || r.added != r.final
		}
		if len(vendor) == 0 || (stream && !changed) {
			t.Fatalf("%s: the recording has no reasoning whose state changes before it is done", c.Name)
		}
		resp, got, _ := x.send(t, c, nil)
		content := messagesContent(resp.Header.Get("Content-Type"), got)
		var thinking []string
		var results []map[string]any
		for _, b := range content {
			switch b["type"] {
			case "thinking":
				thinking = append(thinking, b["thinking"].(string))
			case "redacted_thinking":
				for _, r := range vendor {
					if r.added != "" && r.added != r.final && strings.Contains(b["data"].(string), r.added) {
						t.Errorf("%s: a redacted_thinking block carries the reasoning state the vendor gave before the item was done", c.Name)
					}
				}
			case "tool_use":
				results = append(results, map[string]any{"type": "tool_result", "tool_use_id": b["id"], "content": "ok"})
			}
		}
		var summaries []string
		for _, r := range vendor {
			if r.summary != "" {
				summaries = append(summaries, r.summary)
			}
		}
		if !slices.Equal(thinking, summaries) {
			t.Errorf("%s: the vendor summarized %q, the harness got the thinking %q", c.Name, summaries, thinking)
		}

		assistant, _ := json.Marshal(map[string]any{"role": "assistant", "content": content})
		user, _ := json.Marshal(map[string]any{"role": "user", "content": results})
		next := c
		next.Body, _ = sjson.SetRaw(next.Body, "messages.-1", string(assistant))
		next.Body, _ = sjson.SetRaw(next.Body, "messages.-1", string(user))
		next.Body, _ = sjson.Set(next.Body, "stream", true)
		next.ContentType, next.Response = "text/event-stream", cs["claude-code-openai-text"].Response
		_, _, sent := x.send(t, next, nil)
		for id, r := range vendor {
			replayed := gjson.GetBytes(sent.Body, `input.#(id==`+strconv.Quote(id)+`)#`).Array()
			if len(replayed) != 1 || replayed[0].Get("encrypted_content").String() != r.final {
				t.Errorf("%s: the reasoning %s went back to the vendor %d times, as %.40q..., want its final state %.40q...", c.Name, id, len(replayed),
					gjson.GetBytes(sent.Body, `input.#(id==`+strconv.Quote(id)+`).encrypted_content`).String(), r.final)
			}
		}
	}
}
