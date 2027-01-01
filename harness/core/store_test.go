// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"testing"
)

type testStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newTestStore() *testStore {
	return &testStore{data: make(map[string][]byte)}
}

func (s *testStore) Load(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(b), nil
}

func (s *testStore) Save(ctx context.Context, key string, b []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = bytes.Clone(b)
	return nil
}

type unavailableStore struct {
	Store
	err error
}

func (s unavailableStore) Load(context.Context, string) ([]byte, error) {
	return nil, fmt.Errorf("read checkpoint: %w", s.err)
}

func TestOpenRetryAfterLoadFailure(t *testing.T) {
	ctx, store := t.Context(), newTestStore()
	original := &session{ctx: ctx, store: store}
	if err := original.accept([]Message{{Text: "keep this input"}}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ResumeID: original.history.ID}
	for _, cause := range []error{errors.New("temporary I/O failure"), fs.ErrPermission, context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			unavailable := unavailableStore{store, cause}
			s, err := Open(ctx, cfg, struct{ Model }{}, struct{ Tools }{}, unavailable)
			if s != nil || !errors.Is(err, cause) || errors.Is(err, ErrConversationLost) {
				t.Errorf("an unavailable checkpoint is not a lost conversation: %v", err)
			}
			retried, err := Open(ctx, cfg, struct{ Model }{}, struct{ Tools }{}, store)
			if err != nil {
				t.Fatal(err)
			}
			defer retried.Close()
			h := retried.state.history
			if h.ID != cfg.ResumeID || len(h.Pending) != 1 || h.Pending[0].Text != "keep this input" {
				t.Fatalf("retry lost the original input: %+v", h)
			}
		})
	}
}

func TestOpenLostCheckpoint(t *testing.T) {
	ctx, store := t.Context(), newTestStore()
	cfg := Config{ResumeID: "existing"}
	missing := unavailableStore{store, fs.ErrNotExist}
	if _, err := Open(ctx, cfg, struct{ Model }{}, struct{ Tools }{}, missing); !errors.Is(err, ErrConversationLost) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing checkpoint: %v", err)
	}
	for _, corrupt := range []string{`{`, `{"id":"other","pending":[{"role":"user"}]}`} {
		if err := store.Save(ctx, TranscriptKey(cfg.ResumeID), []byte(corrupt)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(ctx, cfg, struct{ Model }{}, struct{ Tools }{}, store); !errors.Is(err, ErrConversationLost) {
			t.Fatalf("invalid checkpoint %s: %v", corrupt, err)
		}
	}
}

type readOnlyStore struct{ Store }

func (readOnlyStore) Save(context.Context, string, []byte) error {
	return fs.ErrPermission
}

func TestOpenRecoversSnapshot(t *testing.T) {
	ctx, store := t.Context(), newTestStore()
	used := int64(32)
	h := transcript{
		ID: "existing", UsedTokens: &used,
		Steps: []step{{Model: "m", Output: []Item{{Role: "assistant", Text: "done"}}}},
		Work: workState{
			Children: []*childRecord{{Thread: Thread{ID: "child_busy", State: "running"}}, {Thread: Thread{ID: "child_idle", State: "idle"}}},
			Tasks:    []Task{{ID: "busy", State: "running"}, {ID: "done", State: "completed", Output: &TaskOutput{Text: "ok"}}},
			Notices:  []notice{{Trigger: Trigger{Kind: "task", ID: "done", Outcome: "completed"}, Output: "ok"}},
		},
	}
	original := &session{ctx: ctx, store: store}
	if err := original.commit(h); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ResumeID: h.ID, Model: "m", Effort: "high", Models: map[string]ModelInfo{"m": {ContextWindow: 100}}}
	s, err := Open(ctx, cfg, struct{ Model }{}, struct{ Tools }{}, readOnlyStore{store})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got.ConversationID != h.ID || got.Context.UsedTokens == nil || *got.Context.UsedTokens != used ||
		len(got.Threads) != 1 || got.Threads[0].ID != "child_idle" || len(got.Tasks) != 1 || got.Tasks[0].ID != "done" {
		t.Fatalf("unexpected recovery: %+v", got)
	}
}

func TestCheckpointPendingInputs(t *testing.T) {
	s := &session{ctx: t.Context(), store: newTestStore()}
	first := Message{ID: "first", Role: "user", Text: "goal", Images: []Image{{MediaType: "image/png", Data: []byte{1}}}}
	if err := s.accept([]Message{first, first, {Text: "another"}}); err != nil {
		t.Fatal(err)
	}
	first.Images[0].Data[0] = 2
	if err := s.accept([]Message{first, {ID: "second", Role: "developer", Text: "notice"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.accept([]Message{{ID: "bad", Role: "assistant"}}); err == nil {
		t.Fatal("accepted a model output as input")
	}
	s.store = readOnlyStore{s.store}
	if err := s.accept([]Message{{ID: "late", Text: "late"}}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("failed input commit: %v", err)
	}
	h, err := resume(t.Context(), s.store, s.history.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range [][]Message{h.Pending, s.history.Pending} {
		if len(pending) != 3 || pending[0].Images[0].Data[0] != 1 || pending[1].Role != "user" || pending[1].ID == "" || pending[2].Role != "developer" {
			t.Fatalf("pending inputs: %+v", pending)
		}
	}
}

func TestCheckpointResultFailureKeepsIntent(t *testing.T) {
	s := &session{ctx: t.Context(), store: newTestStore()}
	h := transcript{ID: "thread", Steps: []step{{Model: "model", Output: []Item{{Call: &Call{ID: "call", Name: "Write"}}}, Results: []result{{CallID: "call"}}}}}
	if err := s.commit(h); err != nil {
		t.Fatal(err)
	}
	store := s.store
	s.store = readOnlyStore{store}
	if err := s.recordResult(0, ToolResult{CallID: "call", Output: "saved"}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("failed result commit: %v", err)
	}
	got, err := resume(t.Context(), s.store, h.ID)
	if err != nil || got.Steps[0].Results[0].Output != nil || s.history.Steps[0].Results[0].Output != nil {
		t.Fatalf("published a failed result: %+v, %v", got, err)
	}
	s.store = store
	if err := s.recordResult(0, ToolResult{CallID: "call", IsError: true}); err != nil {
		t.Fatal(err)
	}
	got, err = resume(t.Context(), s.store, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	out := got.modelItems("model")[1].Result
	if out == nil || !out.IsError || out.Output != "" {
		t.Fatalf("empty completed result was treated as unknown: %+v", out)
	}
}
