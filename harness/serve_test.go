// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.paddockai.dev/harness/core"
)

type protocolClient struct {
	t      *testing.T
	conn   net.Conn
	reader *json.Decoder
	done   chan error
	turn   string
}

func servePipe(t *testing.T, configure func(*Config) error) *protocolClient {
	t.Helper()
	client, host := net.Pipe()
	p := &protocolClient{t: t, conn: client, reader: json.NewDecoder(client), done: make(chan error, 1)}
	go func() {
		p.done <- Serve(context.Background(), host, host, configure)
		host.Close()
	}()
	t.Cleanup(p.close)
	return p
}

func (p *protocolClient) close() {
	p.t.Helper()
	if p.done == nil {
		return
	}
	p.conn.Close()
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Error(err)
		}
	case <-time.After(time.Minute):
		p.t.Error("Serve did not exit on EOF")
	}
	p.done = nil
}

func (p *protocolClient) read() Frame {
	p.t.Helper()
	if err := p.conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		p.t.Fatal(err)
	}
	var f Frame
	if err := p.reader.Decode(&f); err != nil {
		p.t.Fatal(err)
	}
	return f
}

func (p *protocolClient) send(c Command) Frame {
	p.t.Helper()
	if err := p.conn.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
		p.t.Fatal(err)
	}
	if err := json.NewEncoder(p.conn).Encode(c); err != nil {
		p.t.Fatal(err)
	}
	f := p.read()
	if f.ID != c.ID {
		p.t.Fatalf("wanted %s reply %q, got %+v", c.Op, c.ID, f)
	}
	return f
}

func (p *protocolClient) begin(op, id string) core.TurnStarted {
	p.t.Helper()
	c := Command{ID: "req-" + id, Op: op, TurnID: p.turn}
	if op == "start" {
		c.Messages = []core.Message{{ID: "msg-" + id, Text: "start"}}
	}
	f := p.send(c)
	if f.Error != "" {
		p.t.Fatalf("%s: %+v", op, f)
	}
	return p.started(f)
}

func (p *protocolClient) started(f Frame) core.TurnStarted {
	p.t.Helper()
	if f.Event == nil || f.Event.ThreadID != core.MainThreadID || f.Event.TurnID == "" || f.Event.TurnID == p.turn {
		p.t.Fatalf("missing main turn: %+v (event %+v)", f, f.Event)
	}
	start, ok := f.Event.Data.(core.TurnStarted)
	if !ok {
		p.t.Fatalf("wanted TurnStarted, got %T", f.Event.Data)
	}
	p.turn = f.Event.TurnID
	return start
}

func (p *protocolClient) event() core.EventData {
	p.t.Helper()
	f := p.read()
	if f.ID != "" || f.Event == nil {
		p.t.Fatalf("unexpected reply: %+v", f)
	}
	if _, ok := f.Event.Data.(core.TurnStarted); ok && f.Event.ThreadID == core.MainThreadID {
		p.t.Fatal("extra main TurnStarted without a command")
	}
	return f.Event.Data
}

func serveConfig(t *testing.T, handle http.HandlerFunc) *Config {
	s := httptest.NewServer(handle)
	t.Cleanup(s.Close)
	return &Config{Dir: t.TempDir(), Home: t.TempDir(), BaseURL: s.URL, Model: "test", PermissionMode: "bypass"}
}

const protocolText = `{"type":"message","role":"assistant","id":"m","content":[{"type":"output_text","text":"reply"}]}`

func protocolResponse(w http.ResponseWriter, item string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, `data: {"type":"response.output_item.done","output_index":0,"item":%s}`+"\n\n", item)
	fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[%s],"usage":{"input_tokens":10,"output_tokens":1}}}`+"\n\n", item)
}

func TestServeCommands(t *testing.T) {
	var calls atomic.Int32
	cfg := serveConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local" || r.URL.Path != "/v1/responses" {
			t.Error("incorrect in-process configuration")
		}
		if calls.Add(1) == 1 {
			protocolResponse(w, `{"type":"function_call","id":"f","call_id":"ask","name":"AskUser","arguments":"{\"questions\":[{\"id\":\"q\",\"prompt\":\"Name?\"}]}"}`)
			return
		}
		protocolResponse(w, protocolText)
	})
	if err := os.WriteFile(filepath.Join(cfg.Dir, "AGENTS.md"), []byte("Instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	p := servePipe(t, func(cfg *Config) error {
		cfg.Token = "local"
		return nil
	})
	if f := p.send(Command{ID: "open", Op: "open", Config: cfg}); f.Error != "" || f.Snapshot == nil || f.Snapshot.ConversationID != "" || len(f.Files) != 1 {
		t.Fatalf("open: %+v", f)
	}
	if f := p.send(Command{ID: "unknown", Op: "wake"}); !f.Refused || f.Event != nil {
		t.Fatalf("unknown command: %+v", f)
	}
	if p.begin("compact", "empty").ConversationID != "" {
		t.Fatal("empty compaction created a conversation")
	}
	if end := p.event().(core.TurnEnded); end.Outcome != "failed" || end.Err == nil {
		t.Fatal("empty compaction did not report failure after acceptance")
	}
	id := p.begin("start", "first").ConversationID
	if id == "" {
		t.Fatal("no conversation ID in first start ACK")
	}
	if out := p.event().(core.ModelOutput); out.Output[0].Call.ID != "ask" || out.Output[0].Raw != nil {
		t.Fatal("missing public model call")
	}
	q := p.event().(core.QuestionAsked)
	if f := p.send(Command{ID: "busy", Op: "start", TurnID: p.turn, Messages: []core.Message{{Text: "wait"}}}); !f.Refused || f.Event != nil {
		t.Fatalf("unexpected start: %+v", f)
	}
	answer := "Ada"
	if f := p.send(Command{ID: "answer", Op: "answer", TurnID: p.turn, RequestID: q.CallID, Answers: map[string]core.Answer{"q": {Text: &answer}}}); f.Error != "" {
		t.Fatal(f.Error)
	}
	if result := p.event().(core.ToolFinished); result.CallID != "ask" || !strings.Contains(result.Output, answer) {
		t.Fatal(result)
	}
	for _, turn := range []string{"first", "second"} {
		if turn == "second" && p.begin("start", turn).ConversationID != id {
			t.Fatal("subsequent start ACK lost conversation ID")
		}
		if out := p.event().(core.ModelOutput); out.Output[0].Text != "reply" {
			t.Fatal(out)
		}
		if end := p.event().(core.TurnEnded); end.Outcome != "completed" {
			t.Fatal(end)
		}
	}
	if p.begin("compact", "summary").ConversationID != id {
		t.Fatal("compact ACK lost conversation ID")
	}
	if _, ok := p.event().(core.CompactionStarted); !ok {
		t.Fatal("missing compaction start")
	}
	if !p.event().(core.Compacted).Manual || p.event().(core.TurnEnded).Outcome != "completed" {
		t.Fatal("compact failed")
	}
}

func TestServeSetSelectsTheNextModel(t *testing.T) {
	cfg := serveConfig(t, func(w http.ResponseWriter, r *http.Request) {
		protocolResponse(w, protocolText)
	})
	cfg.Models = map[string]core.ModelInfo{
		"test":  {ContextWindow: 1000},
		"other": {ContextWindow: 3000, MaxInputTokens: 2000, Efforts: []string{"high"}},
	}
	p := servePipe(t, nil)
	if f := p.send(Command{ID: "open", Op: "open", Config: cfg}); f.Error != "" {
		t.Fatal(f.Error)
	}
	p.begin("start", "first")
	if _, ok := p.event().(core.ModelOutput); !ok || p.event().(core.TurnEnded).Outcome != "completed" {
		t.Fatal("missing first model response")
	}
	tokens := func(n int64) *int64 { return &n }
	for _, want := range []core.Snapshot{
		{Model: "other", Effort: "high", Context: core.Context{WindowTokens: 2000, ThresholdTokens: tokens(1600)}},
		{Model: "test", Context: core.Context{WindowTokens: 1000, ThresholdTokens: tokens(800), UsedTokens: tokens(11)}},
	} {
		if f := p.send(Command{ID: "set", Op: "set", Model: want.Model, Effort: want.Effort}); f.Error != "" {
			t.Fatal(f.Error)
		}
		got := p.send(Command{ID: "check", Op: "snapshot"}).Snapshot
		if got == nil || got.Model != want.Model || got.Effort != want.Effort || !reflect.DeepEqual(got.Context, want.Context) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
}

func TestServeStartsATurnForBackgroundResults(t *testing.T) {
	var calls atomic.Int32
	cfg := serveConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			protocolResponse(w, `{"type":"function_call","id":"f","call_id":"job","name":"Bash","arguments":"{\"command\":\"printf done\",\"run_in_background\":true}"}`)
			return
		}
		protocolResponse(w, protocolText)
	})
	p := servePipe(t, nil)
	if f := p.send(Command{ID: "open", Op: "open", Config: cfg}); f.Error != "" {
		t.Fatal(f.Error)
	}
	id := p.begin("start", "run").ConversationID
	var taskID string
	var ended, pending bool
	for !ended || taskID == "" {
		switch v := p.event().(type) {
		case core.TaskChanged:
			if v.Task.State == "completed" {
				taskID = v.Task.ID
				pending = v.Pending
			}
		case core.TurnEnded:
			ended, pending = true, v.Pending
		}
	}
	if !pending {
		t.Fatal("no turn announced for the completion")
	}
	f := p.read()
	if own := p.started(f); f.ID != "" || own.ConversationID != id || len(own.Triggers) != 1 || own.Triggers[0].ID != taskID {
		t.Fatalf("%+v: %+v", f, own)
	}
	if _, ok := p.event().(core.ModelOutput); !ok || p.event().(core.TurnEnded).Pending || calls.Load() != 3 {
		t.Fatal("the turn did not consume the completion")
	}
}

func TestServeSteerStopAndEOF(t *testing.T) {
	started := make(chan struct{}, 1)
	cfg := serveConfig(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(time.Minute):
			t.Error("model request not canceled")
		}
	})
	p := servePipe(t, nil)
	if f := p.send(Command{ID: "open", Op: "open", Config: cfg}); f.Error != "" {
		t.Fatal(f.Error)
	}
	for _, turn := range []string{"stop", "eof"} {
		p.begin("start", turn)
		select {
		case <-started:
		case <-time.After(time.Minute):
			t.Fatal("missing model request")
		}
		if turn == "eof" {
			p.close()
			return
		}
		if f := p.send(Command{ID: "invalid", Op: "deliver", TurnID: p.turn}); !f.Refused {
			t.Fatal("accepted an empty delivery")
		}
		msg := core.Message{Text: "steer", Images: []core.Image{{MediaType: "image/png", Data: make([]byte, 128<<10)}}}
		if f := p.send(Command{ID: "steer", Op: "deliver", TurnID: p.turn, Messages: []core.Message{msg}}); f.Error != "" {
			t.Fatal(f.Error)
		}
		if f := p.send(Command{ID: "cancel", Op: "stop", TurnID: p.turn}); f.Error != "" || p.event().(core.TurnEnded).Outcome != "stopped" {
			t.Fatal("did not stop the main turn")
		}
	}
}

func TestServeFailures(t *testing.T) {
	failure := errors.New("temporarily unavailable")
	p := servePipe(t, func(*Config) error { return failure })
	if f := p.send(Command{ID: "bad", Op: "start"}); f.Error == "" || f.Lost || !f.Refused {
		t.Fatalf("invalid request: %+v", f)
	}
	cfg := serveConfig(t, nil)
	cfg.ResumeID = "missing"
	if f := p.send(Command{ID: "transient", Op: "open", Config: cfg}); !strings.Contains(f.Error, "temporarily unavailable") || f.Lost || f.Refused {
		t.Fatalf("transient failure: %+v", f)
	}
	failure = nil
	if f := p.send(Command{ID: "missing", Op: "open", Config: cfg}); f.Error == "" || !f.Lost || f.Refused || f.Snapshot != nil {
		t.Fatalf("missing conversation: %+v", f)
	}
	if err := Serve(t.Context(), strings.NewReader("{\n"), io.Discard, nil); err == nil {
		t.Fatal("malformed input did not end the protocol")
	}
}

func TestPendingStartOnlyAcknowledgesMatchingMainEvent(t *testing.T) {
	s := server{id: "request", turn: "t"}
	for _, e := range []core.Event{
		{ThreadID: "child", TurnID: "t", Data: core.TurnStarted{}},
		{ThreadID: "main", TurnID: "old", Data: core.TurnStarted{}},
		{ThreadID: "main", TurnID: "old", Data: core.TurnEnded{}},
		{ThreadID: "main", TurnID: "t", Data: core.TaskChanged{}},
		{ThreadID: "main", Data: core.TaskChanged{}},
	} {
		if f := s.event(e); f.ID != "" || f.Event == nil {
			t.Fatalf("backlog stole an ACK: %+v", f)
		}
	}
	e := core.Event{ThreadID: "main", TurnID: "t", Data: core.TurnStarted{ConversationID: "s"}}
	if f := s.event(e); f.ID != "request" || f.Event == nil || s.turn != "" {
		t.Fatalf("main start ACK: %+v", f)
	}
}
