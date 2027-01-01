// SPDX-License-Identifier: Apache-2.0

package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/harness/core"
)

type memoryModel chan inference

type inference struct {
	core.Request
	reply chan prediction
}

type prediction struct {
	core.Response
	deltas []core.Delta
	err    error
}

func (m memoryModel) Stream(ctx context.Context, req core.Request, emit func(core.Delta)) (core.Response, error) {
	q := inference{req, make(chan prediction, 1)}
	select {
	case m <- q:
	case <-ctx.Done():
		return core.Response{}, ctx.Err()
	}
	select {
	case p := <-q.reply:
		for _, d := range p.deltas {
			emit(d)
		}
		return p.Response, p.err
	case <-ctx.Done():
		return core.Response{}, ctx.Err()
	}
}

func text(s string) core.Item {
	return core.Item{Role: "assistant", Text: s}
}

func call(id, name, args string) core.Item {
	return core.Item{Call: &core.Call{ID: id, Name: name, Arguments: json.RawMessage(args)}}
}

func (q inference) send(items ...core.Item) {
	for i := range items {
		items[i].Index = int64(i)
	}
	q.reply <- prediction{Response: core.Response{Output: items, Usage: core.Usage{InputTokens: 4, OutputTokens: 1}}}
}

var errSave = errors.New("injected save failure")

type memoryStore struct {
	mu      sync.Mutex
	data    map[string][]byte
	mainKey string
	fail    bool
}

func (s *memoryStore) Load(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.data[key]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(data), nil
}

func (s *memoryStore) Save(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail && (s.mainKey == "" || key == s.mainKey) {
		s.fail = false
		return errSave
	}
	if s.mainKey == "" {
		s.mainKey = key
	}
	s.data[key] = bytes.Clone(data)
	return nil
}

func (s *memoryStore) failNextMainSave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = true
}

func (s *memoryStore) checkpoint() *memoryStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &memoryStore{data: maps.Clone(s.data), mainKey: s.mainKey}
}

type memoryTools struct {
	run    func(context.Context, *memoryTools, string, json.RawMessage) (string, error)
	shells chan *memoryShell
}

func (m *memoryTools) NewThread() core.Tools {
	return &memoryTools{run: m.run, shells: m.shells}
}

func (*memoryTools) Definitions(foregroundOnly bool) []core.Definition {
	var defs []core.Definition
	for _, name := range []string{"Read", "Grep", "Glob", "Write", "Edit", "Bash", "mcp__example__act"} {
		schema := `{"type":"object"}`
		if name == "Bash" && !foregroundOnly {
			schema = `{"type":"object","properties":{"run_in_background":{"type":"boolean"}}}`
		}
		defs = append(defs, core.Definition{Name: name, Parameters: json.RawMessage(schema)})
	}
	return defs
}

func (m *memoryTools) Run(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if m.run != nil {
		return m.run(ctx, m, name, args)
	}
	return name + " result", nil
}

func (m *memoryTools) StartShell(ctx context.Context, args json.RawMessage, allowBackground bool) (core.Shell, error) {
	var a struct {
		Command    string
		Background bool `json:"run_in_background"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.Background && !allowBackground {
		return nil, errors.New("background not allowed")
	}
	sh := &memoryShell{command: a.Command, background: a.Background, done: make(chan struct{})}
	context.AfterFunc(ctx, sh.Cancel)
	select {
	case m.shells <- sh:
		return sh, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type memoryShell struct {
	command    string
	background bool
	done       chan struct{}
	once       sync.Once
	err        error
}

func (s *memoryShell) Command() string       { return s.command }
func (s *memoryShell) Background() bool      { return s.background }
func (s *memoryShell) Done() <-chan struct{} { return s.done }
func (s *memoryShell) Cancel()               { s.finish(context.Canceled) }
func (s *memoryShell) finish(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.done)
	})
}
func (s *memoryShell) Output() core.TaskOutput {
	select {
	case <-s.done:
		return core.TaskOutput{Text: "report", TotalBytes: 6}
	default:
		return core.TaskOutput{Text: "busy", TotalBytes: 4}
	}
}
func (s *memoryShell) Result() (string, *int, error) {
	if s.err != nil {
		return "", nil, s.err
	}
	return s.Output().Text, new(int), nil
}

type host struct {
	*core.Session
	t            *testing.T
	model        memoryModel
	tools        *memoryTools
	store        *memoryStore
	conversation string
	last         string
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{t: t, model: make(memoryModel, 16), tools: &memoryTools{shells: make(chan *memoryShell, 64)}, store: &memoryStore{data: make(map[string][]byte)}}
	h.open("")
	return h
}

func (h *host) open(id string) {
	h.t.Helper()
	cfg := core.Config{
		ResumeID: id, Model: "model", Effort: "high", Instructions: "shared instructions",
		Models: map[string]core.ModelInfo{
			"model":  {ContextWindow: 200, Efforts: []string{"high"}},
			"worker": {ContextWindow: 120, MaxInputTokens: 100, Efforts: []string{"low"}},
		},
		Skills: []core.Skill{{Name: "check", Description: "Review changes", Files: map[string][]byte{"SKILL.md": []byte("checklist")}}},
	}
	ctx, cancel := context.WithTimeout(h.t.Context(), time.Minute)
	h.t.Cleanup(cancel)
	s, err := core.Open(ctx, cfg, h.model, h.tools, h.store)
	must(h.t, err)
	h.t.Cleanup(func() { s.Close() })
	h.Session, h.last = s, ""
}

func (h *host) restart() {
	h.t.Helper()
	committed := h.store.checkpoint()
	must(h.t, h.Close())
	h.store = committed
	h.open(h.conversation)
}

func (h *host) snapshot() core.Snapshot {
	h.t.Helper()
	s, err := h.Snapshot()
	must(h.t, err)
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func next[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatalf("unexpected end of %T", ch)
		}
		return v
	case <-time.After(time.Minute):
		t.Fatalf("timed out waiting for %T", ch)
		panic("unreachable")
	}
}

type run struct {
	*host
	thread, turn string
}

func (h *host) start(id, prompt string) run {
	h.t.Helper()
	turn, err := h.Start(h.last, []core.Message{{ID: id, Role: "user", Text: prompt}})
	must(h.t, err)
	h.last = turn
	r := run{h, core.MainThreadID, turn}
	start := event[core.TurnStarted](r)
	if start.ConversationID == "" || h.conversation != "" && h.conversation != start.ConversationID || start.Child != nil || len(start.Triggers) != 0 {
		h.t.Fatalf("unexpected main turn: %+v", start)
	}
	h.conversation = start.ConversationID
	return r
}

// wake is the turn that the session starts by itself for background results.
func (h *host) wake(triggers ...core.Trigger) run {
	h.t.Helper()
	e := next(h.t, h.Events())
	start, ok := e.Data.(core.TurnStarted)
	if !ok || e.ThreadID != core.MainThreadID || e.TurnID == "" || e.TurnID == h.last || start.ConversationID != h.conversation || !slices.Equal(start.Triggers, triggers) {
		h.t.Fatalf("want a turn for %+v, got %+v", triggers, e)
	}
	h.last = e.TurnID
	return run{h, core.MainThreadID, e.TurnID}
}

func event[T core.EventData](r run) T {
	r.t.Helper()
	e := next(r.t, r.Events())
	v, ok := e.Data.(T)
	if !ok || e.ThreadID != r.thread || e.TurnID != r.turn {
		r.t.Fatalf("want %T on %s/%s, got %T: %+v", v, r.thread, r.turn, e.Data, e)
	}
	return v
}

func (r run) respond(q inference, items ...core.Item) core.ModelOutput {
	r.t.Helper()
	q.send(items...)
	out := event[core.ModelOutput](r)
	if !reflect.DeepEqual(out.Output, items) {
		r.t.Fatalf("model output = %+v, want %+v", out.Output, items)
	}
	return out
}

func (r run) result(id string, failed bool) core.ToolFinished {
	r.t.Helper()
	got := event[core.ToolFinished](r)
	if got.CallID != id || got.IsError != failed {
		r.t.Fatalf("want result for %q (error=%t), got %+v", id, failed, got)
	}
	return got
}

func (r run) end(outcome string) core.TurnEnded {
	r.t.Helper()
	end := event[core.TurnEnded](r)
	if end.Outcome != outcome || (end.Err != nil) != (outcome == "failed") {
		r.t.Fatalf("want turn outcome %s, got %+v", outcome, end)
	}
	return end
}

func (r run) finish(reply string) core.TurnEnded {
	r.t.Helper()
	r.respond(next(r.t, r.model), text(reply))
	return r.end("completed")
}
