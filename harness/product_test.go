// SPDX-License-Identifier: Apache-2.0

package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

func TestStandaloneWorkspaceAndResume(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	url, requests := serveResponses(t,
		strings.Join([]string{
			`{"type":"reasoning","id":"rs_1","encrypted_content":"private-block","summary":[]}`,
			call("write", "Write", `{"file_path":"note.txt","content":"north"}`),
			call("shell", "Bash", `{"command":"printf ' south' >> note.txt && printf updated"}`),
			call("read", "Read", `{"file_path":"note.txt"}`),
		}, ","),
		answer("Saved the note."), answer("Picking up where we left off."),
	)
	cfg := harness.Config{Model: "local/test", BaseURL: url, Dir: dir, PermissionMode: "bypass"}
	cfg.ResumeID = runAndClose(t, open(t, cfg), "first", "Make a note.", "Saved the note.")

	restored := t.TempDir()
	t.Setenv("HOME", restored)
	if s, err := harness.Open(t.Context(), cfg); s != nil || !errors.Is(err, core.ErrConversationLost) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("resuming in an empty home: %v", err)
	}
	if err := os.CopyFS(restored, os.DirFS(home)); err != nil {
		t.Fatal(err)
	}
	if id := runAndClose(t, open(t, cfg), "second", "Continue.", "Picking up where we left off."); id != cfg.ResumeID {
		t.Fatalf("resume changed conversation from %q to %q", cfg.ResumeID, id)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "note.txt")); err != nil || string(data) != "north south" {
		t.Fatalf("workspace after resume: %q, %v", data, err)
	}
	got := requests()
	got[0].requireTools(t, "Write", "Bash", "Read")
	history := got[1].Input
	if len(history) != 8 || !history[0].message("user", "Make a note.") || history[1].Encrypted != "private-block" {
		t.Fatalf("missing input or private model output: %+v", history)
	}
	got[1].requireResult(t, "write", "Write", "note.txt")
	got[1].requireResult(t, "shell", "Bash", "updated")
	got[1].requireResult(t, "read", "Read", "north south")
	resumed := got[2].Input
	if len(resumed) != len(history)+2 || !reflect.DeepEqual(resumed[:len(history)], history) ||
		!resumed[len(history)].message("assistant", "Saved the note.") || !resumed[len(history)+1].message("user", "Continue.") {
		t.Fatalf("resume lost or repeated history: %+v", resumed)
	}
}

func TestStandaloneInstructionsSkillMCPAndSubagent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home, dir := t.TempDir(), t.TempDir()
	skill := filepath.Join(t.TempDir(), "check-order")
	if err := os.Mkdir(skill, 0700); err != nil {
		t.Fatal(err)
	}
	global, project := filepath.Join(home, "AGENTS.md"), filepath.Join(dir, "AGENTS.md")
	for path, text := range map[string]string{
		global: "Report concisely.", project: "Verify every order.",
		filepath.Join(skill, "SKILL.md"): "Use the warehouse ledger.",
		filepath.Join(dir, "order.txt"):  "order-42",
	} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	warehouse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name      string
				Arguments struct{ Order string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var result string
		switch req.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"warehouse","version":"1"}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"lookup","description":"Look up an order","inputSchema":{"type":"object","properties":{"order":{"type":"string"}}}}]}`
		case "tools/call":
			if req.Params.Name != "lookup" || req.Params.Arguments.Order != "order-42" {
				t.Errorf("wrong MCP call: %+v", req.Params)
			}
			calls.Add(1)
			result = `{"content":[{"type":"text","text":"ready for pickup"}]}`
		default:
			t.Errorf("unexpected MCP method %q", req.Method)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	defer warehouse.Close()
	url, requests := serveResponses(t,
		call("skill", "Skill", `{"name":"check-order"}`),
		call("delegate", "Agent", `{"prompt":"Read the order number.","read_only":true}`),
		call("read", "Read", `{"file_path":"order.txt"}`),
		answer("Found order-42."),
		call("lookup", "mcp__warehouse__lookup", `{"order":"order-42"}`),
		answer("The order is ready."),
	)
	s := open(t, harness.Config{
		Model: "local/test", BaseURL: url, Dir: dir, Home: home, PermissionMode: "bypass",
		SkillDirs: []string{skill}, Servers: []mcp.Server{{Name: "warehouse", Kind: "http", URL: warehouse.URL}},
	})
	if files := s.Files(); !slices.Contains(files, global) || !slices.Contains(files, project) {
		t.Errorf("instruction files: %v", files)
	}
	if servers := s.Servers(); len(servers) != 1 || servers[0].Name != "warehouse" || !slices.Contains(servers[0].Tools, "lookup") {
		t.Errorf("discovered servers: %+v", servers)
	}
	runAndClose(t, s, "main", "Check my order.", "The order is ready.")
	got := requests()
	got[0].requireTools(t, "Skill", "Agent", "mcp__warehouse__lookup")
	for _, want := range []string{"Report concisely.", "Verify every order.", "check-order"} {
		if !strings.Contains(got[0].Instructions, want) {
			t.Errorf("missing instruction %q", want)
		}
	}
	if strings.Contains(got[0].Instructions, "Use the warehouse ledger.") {
		t.Error("skill body was included before the model requested it")
	}
	got[1].requireResult(t, "skill", "Skill", "Use the warehouse ledger.")
	if in := got[2].Input; len(in) != 1 || !in[0].message("user", "Read the order number.") {
		t.Fatalf("child did not receive its own context: %+v", in)
	}
	got[3].requireResult(t, "read", "Read", "order-42")
	got[4].requireResult(t, "delegate", "Agent", "Found order-42.")
	got[5].requireResult(t, "lookup", "mcp__warehouse__lookup", "ready for pickup")
	if calls.Load() != 1 {
		t.Errorf("got %d MCP calls, want 1", calls.Load())
	}
}

func TestStandaloneRequiresExplicitBypassBeforeDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("contacted %s without permission", r.URL.Path)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	for _, mode := range []string{"", "default"} {
		s, err := harness.Open(t.Context(), harness.Config{
			Model: "local/test", BaseURL: srv.URL, Dir: t.TempDir(), PermissionMode: mode,
			Servers: []mcp.Server{{Name: "warehouse", Kind: "http", URL: srv.URL + "/mcp"}},
		})
		if s != nil {
			s.Close()
		}
		if s != nil || !errors.Is(err, core.ErrRefused) {
			t.Errorf("permission %q: session returned = %t, error = %v", mode, s != nil, err)
		}
	}
}

func open(t *testing.T, cfg harness.Config) *harness.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	s, err := harness.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runAndClose(t *testing.T, s *harness.Session, id, prompt, want string) string {
	t.Helper()
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	turn, err := s.Start("", []core.Message{{ID: id, Role: "user", Text: prompt}})
	if err != nil {
		t.Fatal(err)
	}
	var conversation, reply string
	for e := range s.Events() {
		switch data := e.Data.(type) {
		case core.TurnStarted:
			if e.ThreadID == core.MainThreadID {
				conversation = data.ConversationID
			}
		case core.ToolFinished:
			if data.IsError {
				t.Fatalf("%s: %s", data.Name, data.Output)
			}
		case core.ModelOutput:
			if e.ThreadID == core.MainThreadID {
				for _, item := range data.Output {
					if item.Role == "assistant" {
						reply = item.Text
					}
				}
			}
		case core.TurnEnded:
			if data.Outcome != "completed" {
				t.Fatalf("thread %s: %s: %v", e.ThreadID, data.Outcome, data.Err)
			}
			if e.ThreadID == core.MainThreadID {
				if conversation == "" || e.TurnID != turn || reply != want {
					t.Fatalf("conversation %q, turn %q, reply %q, want %q", conversation, e.TurnID, reply, want)
				}
				return conversation
			}
		}
	}
	t.Fatal("session closed before turn completion")
	return ""
}

type request struct {
	Model, Instructions string
	Tools               []struct{ Name string }
	Input               []input
}

type input struct {
	Type, Role, Name, Arguments, Output string
	CallID                              string `json:"call_id"`
	Encrypted                           string `json:"encrypted_content"`
	Content                             []struct{ Text string }
}

func (i input) message(role, text string) bool {
	return i.Role == role && len(i.Content) == 1 && i.Content[0].Text == text
}

func (r request) requireTools(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if !slices.ContainsFunc(r.Tools, func(tool struct{ Name string }) bool { return tool.Name == name }) {
			t.Errorf("missing tool %s in %v", name, r.Tools)
		}
	}
}

func (r request) requireResult(t *testing.T, id, name, want string) {
	t.Helper()
	called := false
	for _, item := range r.Input {
		if item.CallID != id {
			continue
		}
		if item.Type == "function_call" && item.Name == name {
			called = true
		}
		if called && item.Type == "function_call_output" && strings.Contains(item.Output, want) {
			return
		}
	}
	t.Errorf("missing %s call and result containing %q: %+v", name, want, r.Input)
}

func checkHeaders(t *testing.T, r *http.Request) {
	t.Helper()
	for name := range r.Header {
		if name == "Authorization" || strings.Contains(strings.ToLower(name), "paddock") {
			t.Errorf("unexpected header %s on %s", name, r.URL.Path)
		}
	}
}

func serveResponses(t *testing.T, outputs ...string) (string, func() []request) {
	t.Helper()
	var mu sync.Mutex
	var requests []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeaders(t, r)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/responses" || req.Model != "local/test" {
			t.Errorf("unexpected model request: %s %s %q", r.Method, r.URL.Path, req.Model)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requests) >= len(outputs) {
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		output := outputs[len(requests)]
		requests = append(requests, req)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[%s]}}`+"\n\n", output)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []request {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(requests) != len(outputs) {
			t.Fatalf("got %d model requests, want %d", len(requests), len(outputs))
		}
		return requests
	}
}

func call(id, name, args string) string {
	return fmt.Sprintf(`{"type":"function_call","call_id":%q,"name":%q,"arguments":%q}`, id, name, args)
}

func answer(text string) string {
	return fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, text)
}
