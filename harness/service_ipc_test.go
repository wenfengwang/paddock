// SPDX-License-Identifier: Apache-2.0

package harness_test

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
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

const ipcTimeout = time.Minute

type ipcRequest struct {
	Model, Instructions string
	Reasoning           struct{ Effort string }
	Input, Tools        []json.RawMessage
	Stream              bool
	Store               *bool
	partial, reply      chan string
}

type ipcRequests <-chan ipcRequest

func ipcModel(t *testing.T) (harness.Config, ipcRequests) {
	t.Helper()
	requests := make(chan ipcRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := ipcRequest{partial: make(chan string, 1), reply: make(chan string, 1)}
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Error(err)
			return
		}
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/responses" || !c.Stream || c.Store == nil || *c.Store {
			t.Error("expected a stateless streaming Responses request")
		}
		if r.Header.Get("Authorization") != "Bearer test-model-token" || r.Header.Get("X-Project") != "example" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("wrong model headers")
		}
		select {
		case requests <- c:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			select {
			case data := <-c.partial:
				io.WriteString(w, data)
				w.(http.Flusher).Flush()
			case data := <-c.reply:
				io.WriteString(w, data)
				return
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return harness.Config{
		Model: "model", Models: map[string]core.ModelInfo{"model": {ContextWindow: 200, MaxInputTokens: 100}},
		BaseURL: srv.URL, Headers: map[string]string{"X-Project": "example"}, Token: "test-model-token",
		Dir: t.TempDir(), Home: t.TempDir(), PermissionMode: "bypass",
	}, requests
}

func (requests ipcRequests) next(t *testing.T) ipcRequest {
	t.Helper()
	select {
	case c := <-requests:
		return c
	case <-time.After(ipcTimeout):
		t.Fatal("timeout waiting for a model request")
		return ipcRequest{}
	}
}

func (c ipcRequest) checkInput(t *testing.T, want ...string) {
	t.Helper()
	if len(c.Input) != len(want) {
		t.Fatalf("want %d items, got %s", len(want), c.Input)
	}
	for i, part := range want {
		if !strings.Contains(string(c.Input[i]), part) {
			t.Fatalf("missing %q at input %d: %s", part, i, c.Input)
		}
	}
}

func (c ipcRequest) send(tokens int, items ...string) {
	var data strings.Builder
	for i, item := range items {
		fmt.Fprintf(&data, `data: {"type":"response.output_item.done","output_index":%d,"item":%s}`+"\n\n", i, item)
	}
	fmt.Fprintf(&data, `data: {"type":"response.completed","response":{"status":"completed","output":[%s],"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":2},"output_tokens":4}}}`+"\n\n", strings.Join(items, ","), tokens)
	c.reply <- data.String()
}

func ipcText(text string) string {
	return fmt.Sprintf(`{"type":"message","id":"msg_a","role":"assistant","content":[{"type":"output_text","text":%q}]}`, text)
}

type ipcCall struct{ id, name, args string }

func (call ipcCall) item() string {
	return fmt.Sprintf(`{"type":"function_call","id":"fc_%s","call_id":%q,"name":%q,"arguments":%q}`, call.id, call.id, call.name, call.args)
}

func ipcInput(text string) []core.Message {
	return []core.Message{{ID: text, Role: "user", Text: text}}
}

func ipcCheckpoint(t *testing.T, home string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(home)); err != nil {
		t.Fatal(err)
	}
	return dir
}

type ipcSession struct {
	t            *testing.T
	conn         net.Conn
	decoder      *json.Decoder
	done         <-chan error
	seq          int
	opened       harness.Frame
	conversation string
	turn         string
}

func ipcPipe(t *testing.T, cfg harness.Config) *ipcSession {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		done <- harness.Serve(context.Background(), server, server, func(c *harness.Config) error {
			c.Token, c.Env, c.Redact = cfg.Token, cfg.Env, cfg.Redact
			for i := range c.Servers {
				c.Servers[i].Token = cfg.Servers[i].Token
			}
			return nil
		})
	}()
	p := &ipcSession{t: t, conn: client, decoder: json.NewDecoder(client), done: done, conversation: cfg.ResumeID}
	t.Cleanup(p.close)
	return p
}

func openIPC(t *testing.T, cfg harness.Config) *ipcSession {
	t.Helper()
	p := ipcPipe(t, cfg)
	p.opened = p.ok(harness.Command{Op: "open", Config: &cfg})
	if s := p.opened.Snapshot; s == nil || s.ConversationID != cfg.ResumeID {
		t.Fatalf("open snapshot: %+v", s)
	}
	return p
}

func (p *ipcSession) close() {
	p.t.Helper()
	if p.done == nil {
		return
	}
	p.conn.Close()
	select {
	case err := <-p.done:
		if err != nil {
			p.t.Errorf("Serve: %v", err)
		}
	case <-time.After(ipcTimeout):
		p.t.Fatal("Serve did not exit on EOF")
	}
	p.done = nil
}

func (p *ipcSession) read() harness.Frame {
	p.t.Helper()
	if err := p.conn.SetReadDeadline(time.Now().Add(ipcTimeout)); err != nil {
		p.t.Fatal(err)
	}
	var f harness.Frame
	if err := p.decoder.Decode(&f); err != nil {
		p.t.Fatalf("reading frame: %v", err)
	}
	return f
}

func (p *ipcSession) command(c harness.Command) harness.Frame {
	p.t.Helper()
	p.seq++
	c.ID = fmt.Sprintf("request-%d", p.seq)
	if err := p.conn.SetWriteDeadline(time.Now().Add(ipcTimeout)); err != nil {
		p.t.Fatal(err)
	}
	if err := json.NewEncoder(p.conn).Encode(c); err != nil {
		p.t.Fatalf("sending %s: %v", c.Op, err)
	}
	f := p.read()
	if f.ID != c.ID {
		p.t.Fatalf("expected %s reply %s, got %+v (event %+v)", c.Op, c.ID, f, f.Event)
	}
	return f
}

func (p *ipcSession) ok(c harness.Command) harness.Frame {
	p.t.Helper()
	f := p.command(c)
	if f.Error != "" || f.Refused || f.Lost || f.Event != nil {
		p.t.Fatalf("unexpected %s reply: %+v", c.Op, f)
	}
	return f
}

func (p *ipcSession) refused(c harness.Command) {
	p.t.Helper()
	if f := p.command(c); !f.Refused || f.Event != nil || f.Lost {
		p.t.Fatalf("expected %s refusal without an event, got %+v", c.Op, f)
	}
}

func (p *ipcSession) begin(c harness.Command) core.TurnStarted {
	p.t.Helper()
	c.TurnID = p.turn
	f := p.command(c)
	if f.Error != "" || f.Refused || f.Lost || f.Event == nil || f.Event.ThreadID != core.MainThreadID || f.Event.TurnID == "" || f.Event.TurnID == p.turn {
		p.t.Fatalf("first frame of %s: %+v (event %+v)", c.Op, f, f.Event)
	}
	s, ok := f.Event.Data.(core.TurnStarted)
	if !ok || s.Child != nil || len(s.Triggers) != 0 {
		p.t.Fatalf("unexpected %s acceptance: %+v", c.Op, f.Event)
	}
	if c.Op == "start" && s.ConversationID == "" || p.conversation != "" && s.ConversationID != p.conversation {
		p.t.Fatalf("missing or changed conversation id on %s: %q, previous %q", c.Op, s.ConversationID, p.conversation)
	}
	p.turn, p.conversation = f.Event.TurnID, s.ConversationID
	return s
}

func (p *ipcSession) start(text string) {
	p.t.Helper()
	p.begin(harness.Command{Op: "start", Messages: ipcInput(text)})
}

func (p *ipcSession) event() core.Event {
	p.t.Helper()
	f := p.read()
	if f.ID != "" || f.Error != "" || f.Event == nil {
		p.t.Fatalf("expected an event, got %+v", f)
	}
	return *f.Event
}

func ipcFact[T core.EventData](p *ipcSession, thread, turn string) T {
	p.t.Helper()
	e := p.event()
	v, ok := e.Data.(T)
	if !ok || e.ThreadID != thread || e.TurnID != turn {
		p.t.Fatalf("expected %T on %s/%s, got %+v", v, thread, turn, e)
	}
	return v
}

func ipcMain[T core.EventData](p *ipcSession) T {
	p.t.Helper()
	return ipcFact[T](p, core.MainThreadID, p.turn)
}

func (p *ipcSession) tools(c ipcRequest, tokens int, calls ...ipcCall) {
	p.t.Helper()
	items := make([]string, len(calls))
	for i, call := range calls {
		items[i] = call.item()
	}
	c.send(tokens, items...)
	m := ipcMain[core.ModelOutput](p)
	if len(m.Output) != len(calls) || m.Step < 1 {
		p.t.Fatalf("unexpected tool batch: %+v", m)
	}
	for i, want := range calls {
		item := m.Output[i]
		var gotArgs, wantArgs map[string]any
		if item.Index != int64(i) || item.Call == nil || item.Call.ID != want.id || item.Call.Name != want.name ||
			json.Unmarshal(item.Call.Arguments, &gotArgs) != nil || json.Unmarshal([]byte(want.args), &wantArgs) != nil || !reflect.DeepEqual(gotArgs, wantArgs) {
			p.t.Fatalf("tool call %d: %+v, want %+v", i, item.Call, want)
		}
	}
}

func (p *ipcSession) result(id string, failed bool) string {
	p.t.Helper()
	r := ipcMain[core.ToolFinished](p)
	if r.CallID != id || r.IsError != failed || r.Name == "" {
		p.t.Fatalf("unexpected result for %s: %+v", id, r)
	}
	return r.Output
}

func (p *ipcSession) end(outcome string) core.TurnEnded {
	p.t.Helper()
	e := ipcMain[core.TurnEnded](p)
	if e.Outcome != outcome || (e.Err != nil) != (outcome == "failed") || e.Child != nil {
		p.t.Fatalf("expected %s, got %+v", outcome, e)
	}
	return e
}

func (p *ipcSession) finish(c ipcRequest, tokens int, text string) core.TurnEnded {
	p.t.Helper()
	c.send(tokens, ipcText(text))
	m := ipcMain[core.ModelOutput](p)
	end := p.end("completed")
	if len(m.Output) != 1 || m.Output[0].Text != text || m.Step != end.RoundTrips {
		p.t.Fatalf("last output: %+v, end: %+v", m, end)
	}
	return end
}

func TestIPCSteerAndResume(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Instructions = "system instructions"
	for dir, contents := range map[string]string{cfg.Home: "home instructions", cfg.Dir: "project instructions"} {
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := openIPC(t, cfg)
	wantFiles := []string{filepath.Join(cfg.Home, "AGENTS.md"), filepath.Join(cfg.Dir, "AGENTS.md")}
	if files, err := os.ReadDir(cfg.Home); err != nil || len(files) != 1 || !slices.Equal(p.opened.Files, wantFiles) {
		t.Fatalf("instruction files or unexpected transcript on open: %v, %v, %v", p.opened.Files, files, err)
	}
	p.start("first")
	first := requests.next(t)
	for _, want := range []string{cfg.Instructions, "home instructions", "project instructions"} {
		if !strings.Contains(first.Instructions, want) {
			t.Fatalf("missing %s", want)
		}
	}
	for _, op := range []string{"stop", "deliver", "start", "compact"} {
		p.refused(harness.Command{Op: op, TurnID: "other", Messages: ipcInput("stale")})
	}
	msg := ipcInput("steer")
	msg[0].Images = []core.Image{{MediaType: "image/png", Data: []byte("png")}}
	steer := harness.Command{Op: "deliver", TurnID: p.turn, Messages: msg}
	p.ok(steer)
	accepted := ipcCheckpoint(t, cfg.Home)
	first.send(9, ipcText("one"))
	if m := ipcMain[core.ModelOutput](p); m.Step != 1 || len(m.Output) != 1 || m.Output[0].Text != "one" {
		t.Fatal(m)
	}
	second := requests.next(t)
	second.checkInput(t, "first", "one", "data:image/png;base64,cG5n")
	if first.Instructions != second.Instructions {
		t.Fatal("instructions changed between steps")
	}
	end := p.finish(second, 15, "two")
	if end.RoundTrips != 2 || end.Usage != (core.Usage{InputTokens: 20, CacheReadTokens: 4, OutputTokens: 8}) || end.Context.UsedTokens == nil || *end.Context.UsedTokens != 19 {
		t.Fatalf("accounting: %+v", end)
	}
	p.refused(steer)
	p.close()

	cfg.ResumeID = p.conversation
	p = openIPC(t, cfg)
	if !reflect.DeepEqual(p.opened.Snapshot.Context, end.Context) {
		t.Fatalf("resumed context: %+v", p.opened.Snapshot.Context)
	}
	continuation := harness.Command{Op: "start", Messages: []core.Message{{Role: "developer", Text: "check the current state"}}}
	p.begin(continuation)
	third := requests.next(t)
	third.checkInput(t, "first", "one", "steer", "two", `"role":"developer"`)
	p.finish(third, 10, "ok")
	p.close()

	cfg.Home = accepted
	p = openIPC(t, cfg)
	p.begin(continuation)
	recovered := requests.next(t)
	recovered.checkInput(t, "first", "steer", "check the current state")
	if !strings.Contains(string(recovered.Input[1]), "data:image/png;base64,cG5n") {
		t.Fatalf("image not durable at acknowledgment: %s", recovered.Input)
	}
	p.finish(recovered, 10, "ok")
}

func TestIPCHTTPFailureKeepsUnprocessedInput(t *testing.T) {
	cfg, requests := ipcModel(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0.001")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"please retry later"}}`)
	}))
	t.Cleanup(srv.Close)
	original := cfg.BaseURL
	cfg.BaseURL = srv.URL
	p := openIPC(t, cfg)
	p.start("pending")
	for attempt := range 5 {
		if e := ipcMain[core.ModelRetrying](p); e.Attempt != attempt+1 || e.Step != e.Attempt || e.Err.Kind != "rate_limited" {
			t.Fatalf("retry: %+v", e)
		}
	}
	end := p.end("failed")
	var failure *core.ModelError
	if !errors.As(end.Err, &failure) || failure.Kind != "rate_limited" || failure.Message != "please retry later" || failure.HTTPStatus == nil || *failure.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("model error: %T %v", end.Err, end.Err)
	}
	if end.RoundTrips != 6 || end.Context.UsedTokens != nil {
		t.Fatalf("failed request accounting: %+v", end)
	}
	p.close()
	cfg.ResumeID, cfg.BaseURL = p.conversation, original
	p = openIPC(t, cfg)
	p.start("retry")
	c := requests.next(t)
	c.checkInput(t, "pending", "retry")
	p.finish(c, 10, "ok")
}

func ipcServers(t *testing.T) []mcp.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/one":
			if r.Header.Get("Authorization") != "Bearer test-tool-token" || r.Header.Get("X-Project") != "" {
				t.Error("wrong first server credentials")
			}
		case "/two":
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Project") != "other" {
				t.Error("wrong second server credentials")
			}
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name      string
				Arguments struct{ Query string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18"}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"inspect","inputSchema":{"type":"object"}}]}`
		case "tools/call":
			if req.Params.Name != "inspect" || req.Params.Arguments.Query != r.URL.Path {
				t.Error("MCP call routed to wrong server")
			}
			result = fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, "result from "+r.URL.Path)
		default:
			t.Errorf("unexpected MCP method %q", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	t.Cleanup(srv.Close)
	return []mcp.Server{
		{Name: "one", Kind: "http", URL: srv.URL + "/one", Token: "test-tool-token"},
		{Name: "two", Kind: "http", URL: srv.URL + "/two", Headers: map[string]string{"X-Project": "other"}},
	}
}

func TestIPCToolServersAndEnvironment(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Env = []string{"VISIBLE=from the session"}
	cfg.Servers = ipcServers(t)
	p := openIPC(t, cfg)
	if servers := p.opened.Servers; len(servers) != 2 || servers[0].State != "loaded" || servers[1].State != "loaded" {
		t.Fatalf("MCP servers: %+v", servers)
	}
	p.start("inspect")
	c := requests.next(t)
	defs := fmt.Sprintf("%s", c.Tools)
	if !strings.Contains(defs, "mcp__one__inspect") || !strings.Contains(defs, "mcp__two__inspect") || strings.Contains(defs, cfg.Servers[0].Token) {
		t.Fatal("wrong MCP definitions in model request")
	}
	p.tools(c, 9,
		ipcCall{"one", "mcp__one__inspect", `{"query":"/one"}`},
		ipcCall{"two", "mcp__two__inspect", `{"query":"/two"}`},
		ipcCall{"env", "Bash", `{"command":"printf %s \"$VISIBLE\""}`})
	for _, want := range []struct{ id, text string }{{"one", "result from /one"}, {"two", "result from /two"}, {"env", "from the session"}} {
		if out := p.result(want.id, false); !strings.Contains(out, want.text) {
			t.Fatalf("unexpected result for %s: %s", want.id, out)
		}
	}
	c = requests.next(t)
	c.checkInput(t, "inspect", "mcp__one__inspect", "mcp__two__inspect", "Bash", "result from /one", "result from /two", "from the session")
	p.finish(c, 10, "done")
}

func TestIPCMissingSessionHome(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Home = filepath.Join(cfg.Home, "new")
	cfg.ResumeID = "missing"
	p := ipcPipe(t, cfg)
	if f := p.command(harness.Command{Op: "open", Config: &cfg}); !f.Lost || f.Error == "" || f.Event != nil {
		t.Fatalf("missing conversation: %+v", f)
	}
	p.close()
	if _, err := os.Stat(cfg.Home); !os.IsNotExist(err) {
		t.Fatalf("resume created home: %v", err)
	}
	cfg.ResumeID = ""
	p = openIPC(t, cfg)
	p.start("first")
	p.finish(requests.next(t), 12, "done")
	if info, err := os.Stat(cfg.Home); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("session home: %v, %v", info, err)
	}
}

func TestIPCRejectedOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("rejected open contacted an MCP server")
	}))
	t.Cleanup(srv.Close)
	seed, requests := ipcModel(t)
	p := openIPC(t, seed)
	p.start("saved")
	p.finish(requests.next(t), 11, "done")
	p.close()
	cfg := seed
	cfg.ResumeID, cfg.Servers = p.conversation, []mcp.Server{{Name: "test", Kind: "http", URL: srv.URL}}
	for _, missing := range []string{"model", "permission"} {
		bad := cfg
		if missing == "model" {
			bad.Model = ""
		} else {
			bad.PermissionMode = ""
		}
		p = ipcPipe(t, bad)
		if f := p.command(harness.Command{Op: "open", Config: &bad}); f.Error == "" || f.Lost || f.Event != nil {
			t.Fatalf("open without %s: %+v", missing, f)
		}
		p.refused(harness.Command{Op: "start", Messages: ipcInput("hi")})
		p.close()
	}
}

func TestIPCSet(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Models["other"] = core.ModelInfo{Efforts: []string{"high"}, ContextWindow: 4096}
	p := openIPC(t, cfg)
	c := harness.Command{Op: "set", Model: "other", Effort: "low"}
	if f := p.command(c); f.Error == "" || f.Event != nil {
		t.Fatalf("unsupported effort: %+v", f)
	}
	c.Effort = "high"
	p.ok(c)
	if s := p.snapshot(); s.Model != c.Model || s.Effort != c.Effort || s.Context.WindowTokens != 4096 || s.Context.UsedTokens != nil {
		t.Fatalf("set: %+v", s)
	}
	if files, err := os.ReadDir(cfg.Home); err != nil || len(files) != 0 || len(requests) != 0 {
		t.Fatalf("set started a conversation: %v, %v", files, err)
	}
	if s := p.begin(harness.Command{Op: "start", Messages: ipcInput("first")}); s.Context.WindowTokens != 4096 {
		t.Fatalf("first acceptance: %+v", s)
	}
	r := requests.next(t)
	if r.Model != c.Model || r.Reasoning.Effort != c.Effort {
		t.Fatalf("model and effort = %q, %q", r.Model, r.Reasoning.Effort)
	}
	p.finish(r, 10, "done")
}

func TestIPCHistoryRedaction(t *testing.T) {
	cfg, requests := ipcModel(t)
	cfg.Instructions = "private instructions"
	cfg.Servers = ipcServers(t)
	p := openIPC(t, cfg)
	p.start("searchable: " + cfg.Token + " " + cfg.Servers[0].Token + " " + cfg.Instructions)
	p.tools(requests.next(t), 8, ipcCall{"history", "History", `{}`})
	out := p.result("history", false)
	if !strings.Contains(out, "searchable: [redacted] [redacted] [redacted]") || strings.Contains(out, cfg.Token) || strings.Contains(out, cfg.Servers[0].Token) || strings.Contains(out, cfg.Instructions) {
		t.Fatal("history did not redact the model token, MCP token and instructions")
	}
	p.finish(requests.next(t), 8, "done")
}
