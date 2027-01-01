// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func readHistory(t *testing.T, s *session, args string) []historyEntry {
	t.Helper()
	out, err := s.historyTool(json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	var entries []historyEntry
	if len(out) > 32<<10 || !utf8.ValidString(out) || json.Unmarshal([]byte(out), &entries) != nil || entries == nil {
		t.Fatalf("invalid or oversized History response (%d bytes)", len(out))
	}
	return entries
}

func TestHistoryVisibleTextOnly(t *testing.T) {
	redact := strings.NewReplacer("private-model", "[redacted]", "private-tool", "[redacted]", "private-prompt", "[redacted]")
	s := &session{ctx: t.Context(), store: newTestStore(), config: &Config{Redact: redact.Replace}}
	output := "file evidence private-model private-tool private-prompt Bearer private-bearer"
	recursive := "private-previous-history"
	s.history = transcript{ID: "main", Steps: []step{{
		Model: "model",
		Inputs: []Message{
			{ID: "a", Role: "user", Text: "user goal", Images: []Image{{MediaType: "image/png", Data: []byte("private-image")}}},
			{ID: "b", Role: "developer", Text: "private-system"},
			{Role: "user", Text: "private-notification"},
		},
		Output: []Item{
			{Role: "assistant", Reasoning: true, Text: "private-reasoning"},
			{Role: "assistant", Text: "answer", Raw: json.RawMessage(`{"text":"private-part"}`)},
			{Call: &Call{ID: "a", Name: "Read", Arguments: json.RawMessage(`{"file_path":"private-arg"}`)}},
			{Call: &Call{ID: "b", Name: "History"}},
			{Call: &Call{ID: "c", Name: "Bash"}},
		},
		Results: []result{{CallID: "a", Output: &output}, {CallID: "b", Output: &recursive}, {CallID: "c"}},
	}}}
	for _, archived := range []bool{false, true} {
		if archived {
			h := s.history
			if err := s.archivePrefix(&h, 1); err != nil {
				t.Fatal(err)
			}
			h.Steps = []step{{Model: "model", Summary: "private-summary", Inputs: h.Steps[0].Inputs}}
			if err := s.commit(h); err != nil {
				t.Fatal(err)
			}
		}
		entries := readHistory(t, s, `{}`)
		if len(entries) != 3 || entries[0].Role != "user" || entries[0].Text != "user goal" || entries[1].Role != "assistant" || entries[1].Text != "answer" || entries[2].Tool != "Read" || entries[2].Role != "tool" || !strings.Contains(entries[2].Text, "file evidence") || strings.Contains(entries[2].Text, "private") {
			t.Fatalf("visible history (archived=%t): %+v", archived, entries)
		}
		if got := readHistory(t, s, `{"query":"private"}`); len(got) != 0 {
			t.Fatal("matched private content")
		}
	}
}

func TestHistoryArchivePublicationAndWindows(t *testing.T) {
	store := newTestStore()
	s := &session{ctx: t.Context(), store: store, config: &Config{}}
	h := transcript{ID: "one", Steps: []step{{Model: "model", Output: []Item{{Role: "assistant", Text: "first"}}}}}
	if err := s.commit(h); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		n := len(h.Steps)
		if err := s.archivePrefix(&h, n); err != nil {
			t.Fatal(err)
		}
		if len(h.Steps) != n || len(s.history.Archive) != i || len(readHistory(t, s, `{}`)) != i+1 {
			t.Fatal("archive published before transcript commit")
		}
		h.Steps = []step{{Model: "model", Summary: "compressed"}, {Model: "model", Output: []Item{{Role: "assistant", Text: fmt.Sprintf("next %d", i)}}}}
		if err := s.commit(h); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	s.history, err = resume(s.ctx, s.store, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := readHistory(t, s, `{"start":1,"limit":2}`); len(got) != 2 || got[0].Index != 1 || got[0].Text != "first" || got[1].Text != "next 0" {
		t.Fatalf("archive window: %+v", got)
	}
	if got := readHistory(t, s, `{"query":"NeXt","limit":1}`); len(got) != 1 || got[0].Index != 3 || got[0].Text != "next 1" {
		t.Fatalf("latest match: %+v", got)
	}
	if got := readHistory(t, s, `{"query":"next","start":2,"limit":1}`); len(got) != 1 || got[0].Index != 2 {
		t.Fatalf("window by original index: %+v", got)
	}
	if got := h.modelItems("other"); len(got) != 2 || strings.Contains(got[0].Text, "first") {
		t.Fatalf("archive added back to model input: %+v", got)
	}
	other := &session{ctx: s.ctx, store: store, config: s.config, history: transcript{ID: "two"}}
	if got := readHistory(t, other, `{}`); len(got) != 0 {
		t.Fatal("read an unrelated archive")
	}
	other.history.Archive = h.Archive
	if out, err := other.historyTool(json.RawMessage(`{}`)); err == nil || out != "" {
		t.Fatal("accepted another conversation's archive reference")
	}
	delete(store.data, historyKey(h.ID, 0))
	s.history, err = resume(s.ctx, store, h.ID)
	if err != nil {
		t.Fatal("an unavailable archive page prevented resume", err)
	}
	if got := readHistory(t, s, `{"limit":1}`); len(got) != 1 || got[0].Text != "next 1" {
		t.Fatal("loaded older segments for a recent window")
	}
	if out, err := s.historyTool(json.RawMessage(`{"start":1}`)); err == nil || out != "" {
		t.Fatal("silently ignored missing archive")
	}
}

func TestHistoryToolOutputIsValidText(t *testing.T) {
	output := strings.Repeat("\x80", 5000) + "still visible"
	s := &session{config: &Config{Redact: strings.NewReplacer("private-model", "[redacted]").Replace}}
	s.history.Steps = []step{{
		Output:  []Item{{Call: &Call{ID: "a", Name: "private-model"}}},
		Results: []result{{CallID: "a", Output: &output}},
	}}
	if got := readHistory(t, s, `{}`); len(got) != 1 || strings.Contains(got[0].Tool, "private") || !strings.Contains(got[0].Text, "still visible") {
		t.Fatal("failed to normalize tool output or exposed a credential in a tool name")
	}
}

func TestHistoryLimitsAndLiteralSearch(t *testing.T) {
	s := &session{config: &Config{}}
	for _, args := range []string{`{"path":"other"}`, `{"thread":"child"}`, `{"limit":51}`, `{"limit":0}`, `{"start":0}`, `{"start":-1}`} {
		if _, err := s.historyTool(json.RawMessage(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	for range 60 {
		value := strings.Repeat("€", 10000) + "a.*b" + strings.Repeat("\n", 2000)
		s.history.Steps = append(s.history.Steps, step{Output: []Item{{Role: "assistant", Text: value}}})
	}
	if got := readHistory(t, s, `{"query":"a.*b","limit":50}`); len(got) == 0 || !strings.Contains(got[len(got)-1].Text, "a.*b") || got[len(got)-1].Index != 60 {
		t.Fatalf("missing long match (%d entries)", len(got))
	}
	if got := readHistory(t, s, `{"query":"a.+b"}`); len(got) != 0 {
		t.Fatal("interpreted query as a regular expression")
	}
}
