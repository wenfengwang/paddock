// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"testing"
)

func TestRecoverToolBatch(t *testing.T) {
	s := &session{ctx: t.Context(), store: newTestStore()}
	first := "already written"
	h := transcript{ID: "session", Steps: []step{{
		Model:  "old",
		Inputs: []Message{{ID: "m", Role: "user", Text: "save"}},
		Output: []Item{
			{Reasoning: true, Raw: json.RawMessage(`{"state":"opaque"}`)},
			{Call: &Call{ID: "one", Name: "Write", Arguments: json.RawMessage(`{}`)}},
			{Call: &Call{ID: "two", Name: "Bash", Arguments: json.RawMessage(`{}`)}},
		},
		Results: []result{{CallID: "one", Output: &first}, {CallID: "two"}},
	}}, Pending: []Message{{ID: "next", Role: "user", Text: "steer"}}}
	if err := s.commit(h); err != nil {
		t.Fatal(err)
	}
	got, err := resume(s.ctx, s.store, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	items := got.modelItems("old")
	if len(items) != 7 || !strings.Contains(string(items[1].Raw), "opaque") || items[2].Raw != nil || items[4].Result.Output != first || !strings.Contains(items[5].Result.Output, "unknown") || items[6].Text != "steer" {
		t.Fatalf("restored items = %+v", items)
	}
}

func TestHistoryArchiveFailedCommit(t *testing.T) {
	s := &session{ctx: t.Context(), store: newTestStore(), config: &Config{}}
	h := transcript{ID: "first", Steps: []step{{Model: "model", Output: []Item{{Role: "assistant", Text: "original"}}}}}
	if err := s.commit(h); err != nil {
		t.Fatal(err)
	}
	if err := s.archivePrefix(&h, 1); err != nil {
		t.Fatal(err)
	}
	h.Steps = []step{{Model: "model", Summary: "not committed"}}
	s.store = readOnlyStore{s.store}
	if err := s.commit(h); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("commit failure: %v", err)
	}
	restored, err := resume(s.ctx, s.store, h.ID)
	if err != nil || len(restored.Archive) != 0 || len(restored.Steps) != 1 {
		t.Fatalf("partially published archive: %+v %v", restored, err)
	}
	if entries := readHistory(t, s, `{}`); len(entries) != 1 || entries[0].Text != "original" {
		t.Fatalf("history after failure: %+v", entries)
	}
}

func TestLostTranscript(t *testing.T) {
	store := newTestStore()
	if _, err := resume(t.Context(), store, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing conversation: %v", err)
	}
	for _, contents := range []string{
		`{`, `{}`, `{"id":"other","pending":[{"role":"user","text":"other"}]}`,
	} {
		if err := store.Save(t.Context(), TranscriptKey("x"), []byte(contents)); err != nil {
			t.Fatal(err)
		}
		if _, err := resume(t.Context(), store, "x"); err == nil {
			t.Fatalf("resumed corrupt conversation: %s", contents)
		}
	}
}
