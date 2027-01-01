// SPDX-License-Identifier: Apache-2.0

package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/internal/sse"
)

type event struct {
	Type          string
	OutputIndex   *int64 `json:"output_index"`
	SummaryIndex  int    `json:"summary_index"`
	Delta         string
	Item          *item
	Part          struct{ Type string }
	Response      *response
	Error         *apiError
	Code, Message string
}

type response struct {
	Status     string
	StopReason string `json:"stop_reason"`
	Output     []*item
	Error      *apiError
	Incomplete *struct{ Reason string } `json:"incomplete_details"`
	Usage      *struct {
		Input  int64 `json:"input_tokens"`
		Output int64 `json:"output_tokens"`
		Cache  struct {
			Read  int64 `json:"cached_tokens"`
			Write int64 `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
	}
}

func (r *response) complete() bool {
	switch strings.ToLower(strings.TrimSpace(r.StopReason)) {
	case "max_tokens", "max_output_tokens", "length", "model_context_window_exceeded", "context_length_exceeded", "content_filter", "pause_turn":
		return false
	}
	return r.Incomplete == nil && (r.Status == "" || r.Status == "completed")
}

func (r *response) refused() bool {
	return r != nil && (strings.EqualFold(strings.TrimSpace(r.StopReason), "refusal") || slices.ContainsFunc(r.Output, (*item).refused))
}

type item struct {
	raw json.RawMessage
	itemFields
}

type itemFields struct {
	Type, Status     string
	Phase            *string
	Content, Summary []part
	CallID           string `json:"call_id"`
	Name, Arguments  string
}

type part struct{ Type, Text, Refusal string }

func (it *item) UnmarshalJSON(data []byte) error {
	it.raw = bytes.Clone(data)
	return json.Unmarshal(data, &it.itemFields)
}

func (it *item) refused() bool {
	return it != nil && slices.ContainsFunc(it.Content, func(p part) bool { return p.Type == "refusal" })
}

func (it *item) text() string {
	parts, separator := it.Summary, "\n\n"
	if len(parts) == 0 {
		parts, separator = it.Content, ""
	}
	var text []string
	for _, p := range parts {
		text = append(text, p.Text+p.Refusal)
	}
	return strings.Join(text, separator)
}

type stream struct {
	emit   func(core.Delta)
	items  map[int64]*item
	parts  map[int64]int
	result core.Response
}

func readStream(ctx context.Context, body io.Reader, late *time.Timer, emit func(core.Delta)) (core.Response, error) {
	s := stream{emit: emit, items: make(map[int64]*item), parts: make(map[int64]int)}
	for data, err := range sse.Data(body, 32<<20) {
		if err != nil {
			return s.result, cut(ctx, "read model stream: "+err.Error())
		}
		late.Stop()
		if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
			break
		}
		var e event
		if err := json.Unmarshal(data, &e); err != nil {
			return s.result, fmt.Errorf("decode model stream event: %w", err)
		}
		if done, err := s.next(e); done || err != nil {
			return s.result, err
		}
	}
	return s.result, cut(ctx, "model stream ended before response.completed")
}

func (s *stream) next(e event) (done bool, err error) {
	r := e.Response
	if r != nil {
		if u := r.Usage; u != nil {
			s.result.Usage = core.Usage{InputTokens: u.Input - u.Cache.Read - u.Cache.Write, OutputTokens: u.Output,
				CacheReadTokens: u.Cache.Read, CacheWriteTokens: u.Cache.Write}
		}
		s.result.StopReason = r.StopReason
		if r.Error != nil {
			e.Error = r.Error
		}
	}
	if e.Error != nil {
		return false, e.Error.failure(nil)
	}
	if strings.HasPrefix(e.Type, "response.refusal.") || e.Part.Type == "refusal" || e.Item.refused() || r.refused() {
		s.result.Refused = true
	}
	switch e.Type {
	case "error", "response.failed", "response.cancelled":
		return false, apiError{Code: e.Code, Message: e.Message}.failure(nil)
	case "response.incomplete", "response.completed":
		if r == nil {
			return false, errors.New("missing terminal model response")
		}
		if e.Type == "response.completed" && r.complete() {
			return true, s.finish(r.Output)
		}
		reason := r.StopReason
		if r.Incomplete != nil && r.Incomplete.Reason != "" {
			reason = r.Incomplete.Reason
		}
		return false, errors.New(strings.TrimSuffix("incomplete model response: "+reason, ": "))
	}
	if e.OutputIndex != nil {
		s.update(*e.OutputIndex, e)
	}
	return false, nil
}

func (s *stream) update(i int64, e event) {
	if e.Type == "response.output_item.done" {
		s.items[i] = e.Item
	} else if _, known := s.items[i]; !known {
		s.items[i] = nil
	}
	switch e.Type {
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if e.Delta == "" {
			return
		}
		if part, shown := s.parts[i]; shown && part != e.SummaryIndex {
			e.Delta = "\n\n" + e.Delta
		}
		s.parts[i] = e.SummaryIndex
		s.emit(core.Delta{Index: i, Reasoning: strings.HasPrefix(e.Type, "response.reasoning"), Text: e.Delta})
	}
}

func (s *stream) finish(final []*item) error {
	if final != nil {
		clear(s.items)
		for i, it := range final {
			s.items[int64(i)] = it
		}
	}
	var output []core.Item
	for _, i := range slices.Sorted(maps.Keys(s.items)) {
		it := s.items[i]
		if it == nil || it.Status != "" && it.Status != "completed" {
			return fmt.Errorf("unfinished model output %d", i)
		}
		item := core.Item{Index: i, Raw: it.raw}
		switch it.Type {
		case "message", "reasoning":
			item.Role, item.Text, item.Phase, item.Reasoning = "assistant", it.text(), it.Phase, it.Type == "reasoning"
		case "function_call":
			item.Call = &core.Call{ID: it.CallID, Name: it.Name, Arguments: json.RawMessage(it.Arguments)}
		}
		output = append(output, item)
	}
	s.result.Output = output
	return nil
}
