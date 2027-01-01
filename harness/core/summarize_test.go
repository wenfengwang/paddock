// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

type summaryModel func(Request) (Response, error)

func (m summaryModel) Stream(_ context.Context, req Request, _ func(Delta)) (Response, error) {
	return m(req)
}

func TestSummarizeSmallerWindow(t *testing.T) {
	used, evidence := int64(1000), "file evidence"
	h := transcript{ID: "large", UsedTokens: &used, Steps: []step{
		{Model: "old", Inputs: []Message{{ID: "m", Role: "user", Text: "keep constraint"}}, Output: []Item{{Reasoning: true, Text: "private"}, {Role: "assistant", Text: "first reply"}}},
		{Model: "old", Output: []Item{{Call: &Call{ID: "one", Name: "Read"}, Raw: json.RawMessage(`{"id":"private"}`)}}, Results: []result{{CallID: "one", Output: &evidence}}},
		{Model: "old", Output: []Item{{Role: "assistant", Text: "third reply"}}},
		{Model: "old", Output: []Item{{Role: "assistant", Text: "fourth reply"}}},
	}, Pending: []Message{{ID: "new", Role: "user", Text: "pending"}}}
	var requests []Request
	model := summaryModel(func(req Request) (Response, error) {
		requests = append(requests, req)
		if len(requests) <= 2 {
			return Response{}, fmt.Errorf("wrapped: %w", &ModelError{Kind: "context_too_long"})
		}
		text := fmt.Sprintf("part %d", len(requests)-2)
		return Response{Output: []Item{{Role: "assistant", Text: text}}, Usage: Usage{InputTokens: 10}}, nil
	})
	s := &session{ctx: t.Context(), store: newTestStore(), model: model, config: &Config{Models: map[string]ModelInfo{"small": {ContextWindow: 100}}}}
	s.setModel("small", "low")
	s.base.Tools = []Definition{historyDefinition}
	if err := s.commit(h); err != nil || !s.needsCompact() || s.live.UsedTokens != nil {
		t.Fatalf("switched model: %+v, %v", s.live, err)
	}
	run := &turn{session: s, ctx: t.Context()}
	if err := run.compact(); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 5 || run.trips != 5 || run.usage.InputTokens != 30 {
		t.Fatalf("summary accounting: %d requests, %d trips, %+v", len(requests), run.trips, run.usage)
	}
	for i, want := range []int{7, 5, 3, 3, 3} {
		req := requests[i]
		data, _ := json.Marshal(req.Input)
		if req.Model != "small" || req.Effort != "low" || len(req.Tools) != 0 || len(req.Input) != want || bytes.Contains(data, []byte("pending")) || bytes.Contains(data, []byte("private")) {
			t.Fatalf("summary request %d = %s", i, data)
		}
	}
	if requests[2].Input[0].Text != "keep constraint" || requests[3].Input[0].Call.ID != "one" || requests[3].Input[1].Result.Output != evidence || requests[4].Input[0].Text != "third reply" || requests[4].Input[1].Text != "fourth reply" {
		t.Fatal("lost an input or split a tool group")
	}
	restored, err := resume(s.ctx, s.store, h.ID)
	if err != nil || len(restored.Archive) != 1 || len(restored.Steps) != 1 || restored.UsedTokens != nil || restored.Steps[0].Summary != "part 1\n\npart 2\n\npart 3" || !reflect.DeepEqual(restored.Pending, h.Pending) {
		t.Fatalf("archive publication: %+v %v", restored, err)
	}
}

func TestSummarizeSplitFailureKeepsOriginal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		steps, calls int
	}{
		{"single", 1, 1}, {"depth", 32, 4}, {"untyped", 4, 1}, {"refusal", 2, 3}, {"stop", 2, 3}, {"empty", 2, 3}, {"tool", 2, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := transcript{ID: "original", Pending: []Message{{Role: "user", Text: "do not drop"}}}
			for range tc.steps {
				h.Steps = append(h.Steps, step{Model: "old", Output: []Item{{Role: "assistant", Text: "still here"}}})
			}
			calls := 0
			model := summaryModel(func(Request) (Response, error) {
				calls++
				if tc.name == "untyped" {
					return Response{}, errors.New("context_too_long")
				}
				if calls == 1 || tc.name == "depth" {
					return Response{}, &ModelError{Kind: "context_too_long"}
				}
				resp := Response{Output: []Item{{Role: "assistant", Text: "partial success"}}}
				if calls == 3 {
					switch tc.name {
					case "refusal":
						resp.Refused = true
					case "stop":
						cancel()
					case "empty":
						resp.Output[0].Text = " "
					case "tool":
						resp.Output = append(resp.Output, Item{Call: &Call{ID: "bad", Name: "Write"}})
					}
				}
				return resp, nil
			})
			s := &session{ctx: t.Context(), store: newTestStore(), model: model, base: Request{Model: "small"}}
			if err := s.commit(h); err != nil {
				t.Fatal(err)
			}
			run := &turn{session: s, ctx: ctx, manual: true}
			err := run.compact()
			if err == nil || calls != tc.calls || run.trips != tc.calls || s.live.Compacting {
				t.Fatalf("failure: %v, calls %d, trips %d, context %+v", err, calls, run.trips, s.live)
			}
			if tc.name == "stop" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation: %v", err)
			}
			var failure *ModelError
			if (tc.name == "depth" || tc.name == "single") && (!errors.As(err, &failure) || failure.Kind != "context_too_long") {
				t.Fatalf("lost typed context failure: %v", err)
			}
			restored, err := resume(s.ctx, s.store, h.ID)
			if err != nil || !reflect.DeepEqual(restored, h) || !reflect.DeepEqual(s.history, h) {
				t.Fatalf("changed original: %+v %v", restored, err)
			}
		})
	}
}
