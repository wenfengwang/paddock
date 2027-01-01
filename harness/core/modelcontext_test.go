// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestModelItemsProjectOnlyForeignOutput(t *testing.T) {
	answer, phase := "verified result", "private phase"
	h := transcript{Steps: []step{{
		Model:  "old",
		Inputs: []Message{{ID: "first", Role: "user", Text: "do not write"}, {ID: "notice", Role: "developer", Text: "check current state"}},
		Output: []Item{
			{Role: "assistant", Reasoning: true, Text: "private thought", Raw: json.RawMessage(`{"state":"private reasoning"}`)},
			{Role: "assistant", Text: "answer declined", Phase: &phase, Index: 5, Raw: json.RawMessage(`{"annotations":["private citation"]}`)},
			{Call: &Call{ID: "c1", Name: "Read", Arguments: json.RawMessage(`{"file_path":"a"}`)}, Raw: json.RawMessage(`{"signature":"private signature"}`)},
			{Call: &Call{ID: "c2", Name: "Write", Arguments: json.RawMessage(`{}`)}},
			{Raw: json.RawMessage(`{"data":"private payload"}`)},
		},
		Results: []result{{CallID: "c1", Output: &answer}, {CallID: "c2"}},
	}, {
		Model:  "new",
		Output: []Item{{Reasoning: true, Raw: json.RawMessage(`{"state":"current reasoning"}`)}, {Role: "assistant", Text: "done"}},
	}}, Pending: []Message{{ID: "next", Role: "user", Text: "next constraint"}}}
	before, _ := json.Marshal(h)
	got := h.modelItems("new")
	projected, _ := json.Marshal(got)
	if len(got) != 10 || bytes.Contains(projected, []byte("private")) || got[2].Index != 0 || got[2].Phase != nil {
		t.Fatalf("unexpected projection: %s", projected)
	}
	for i, want := range []string{"do not write", "check current state", "answer declined", "file_path", "Write", answer, "unknown", "current reasoning", "done", "next constraint"} {
		data, _ := json.Marshal(got[i])
		if !bytes.Contains(data, []byte(want)) {
			t.Fatalf("item %d = %s, want %q", i, data, want)
		}
	}
	for i, id := range []string{"c1", "c2"} {
		if got[3+i].Call.ID != id || got[5+i].Result.CallID != id {
			t.Fatalf("broken call pair: %+v", got)
		}
	}
	after, _ := json.Marshal(h)
	if !bytes.Equal(before, after) || !reflect.DeepEqual(got[7:9], h.Steps[1].Output) {
		t.Fatal("rewrote stored or same-model output")
	}
	if !reflect.DeepEqual(h.modelItems("old")[2:7], h.Steps[0].Output) {
		t.Fatal("changed same-model replay")
	}
	h.Steps[0].Model = ""
	projected, _ = json.Marshal(h.modelItems("new"))
	if bytes.Contains(projected, []byte("private")) {
		t.Fatal("reused output from an unknown model")
	}
}

func TestModelContextUsageBelongsToProducingModel(t *testing.T) {
	used := int64(81)
	h := transcript{ID: "session", UsedTokens: &used, Steps: []step{{Model: "old", Output: []Item{{Role: "assistant", Text: "prior"}}}}}
	cfg := &Config{Model: "new", Models: map[string]ModelInfo{
		"old": {ContextWindow: 1000}, "new": {ContextWindow: 200, MaxInputTokens: 100},
	}}
	s := &session{ctx: t.Context(), config: cfg, history: h, store: newTestStore()}
	s.setModel(cfg.Model, cfg.Effort)
	if s.live.WindowTokens != 100 || *s.live.ThresholdTokens != 80 || s.live.UsedTokens != nil || !s.needsCompact() {
		t.Fatalf("switched context: %+v", s.live)
	}
	if err := s.commit(h); err != nil || s.live.UsedTokens != nil {
		t.Fatalf("commit restored a foreign count: %v, %+v", err, s.live)
	}
	s.setModel("old", "low")
	if s.base.Model != "old" || s.base.Effort != "low" || s.live.WindowTokens != 1000 || s.live.UsedTokens == nil || *s.live.UsedTokens != 81 || s.needsCompact() {
		t.Fatalf("switched back: %+v", s.live)
	}
	s.setModel("unknown", "")
	if s.live.UsedTokens != nil || s.live.WindowTokens != 0 || s.live.ThresholdTokens != nil || cfg.Model != "new" || cfg.Effort != "" {
		t.Fatalf("stale model context or changed configuration: %+v", s.live)
	}
	s.setModel("new", "")
	h.Steps[0].Model = "new"
	if err := s.commit(h); err != nil || s.live.UsedTokens == nil || *s.live.UsedTokens != 81 || !s.needsCompact() {
		t.Fatalf("new measurement: %v, %+v", err, s.live)
	}
	h.UsedTokens = nil
	if err := s.commit(h); err != nil || s.needsCompact() {
		t.Fatalf("repeated compaction after resetting usage: %v, %+v", err, s.live)
	}
}
