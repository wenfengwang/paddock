// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/types"
)

func TestCrashDuringToolDoesNotReplaySideEffect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	work := t.TempDir()
	marker, err := os.CreateTemp(work, "receipt-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { marker.Close() })

	committed := make(chan struct{})
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", blockingCharge(t, marker, committed))
	mux.HandleFunc("POST /v1/responses", recoveryModel(t, &requests))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	l := launch(t, &adapter.ModelEndpoint{BaseURL: srv.URL, Session: "session", Token: "test"})
	l.WorkDir, l.ToolServer = work, &adapter.ToolServer{Name: "shop", URL: srv.URL + "/mcp", Token: "test"}
	start := func(id *string, msg adapter.Message) *session {
		t.Helper()
		s := open(t, l, adapter.Options{Conversation: id}, runs("example"))
		check(t, s.StartTurn(msg))
		return s
	}

	first := start(nil, adaptertest.Text("user", "Pay invoice 42."))
	_, thread := recoveryEvent[threadStarted](first)
	id := thread.HarnessSessionId
	if id == nil || *id == "" {
		t.Fatal("missing conversation id")
	}
	p := first.worker()
	child, err := os.FindProcess(p.Pid())
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	select {
	case <-committed:
	case <-ctx.Done():
		t.Fatal("tool did not commit")
	}
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
		t.Fatal("native process did not exit")
	}

	ev, failed := recoveryEvent[turnEnded](first)
	if why := failure(t, ev); ev.ThreadID != types.MainThreadID || why.Type != types.ErrorHarnessFailed || !strings.Contains(why.Message, "signal: killed") || failed.Summary != nil {
		t.Fatalf("wrong process failure: %+v", ev)
	}
	resumed := start(id, notice("continue", "Interrupted. Check the state before continuing."))
	ev, end := recoveryEvent[turnEnded](resumed)
	if end.Outcome != "completed" || requests.Load() != 2 {
		t.Fatalf("continuation ended %+v after %d model requests", ev, requests.Load())
	}
	if got, err := os.ReadFile(marker.Name()); err != nil || string(got) != "paid\n" {
		t.Fatalf("want exactly one charge, got %q: %v", got, err)
	}
}

func recoveryEvent[T proto.Message](s *session) (adapter.Event, T) {
	s.t.Helper()
	for {
		ev := s.next()
		if raised, ok := ev.Data.(errorReport); ok {
			s.t.Fatal(raised.Message)
		}
		if data, ok := ev.Data.(T); ok {
			return ev, data
		}
		if end, _ := ev.Data.(turnEnded); ev.Err != nil || end.GetError() != nil {
			s.t.Fatal(ev)
		}
	}
}

func blockingCharge(t *testing.T, marker *os.File, committed chan<- struct{}) http.HandlerFunc {
	var calls atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			t.Error(err)
			return
		}
		var result string
		switch rpc.Method {
		case "initialize":
			result = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"shop","version":"1"}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"charge","inputSchema":{"type":"object","properties":{}}}]}`
		case "tools/call":
			if _, err := marker.WriteString("paid\n"); err != nil {
				t.Error(err)
			}
			if calls.Add(1) == 1 {
				close(committed)
				select {
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
				return
			}
			t.Error("replayed charge after crash")
			result = `{"content":[{"type":"text","text":"paid"}]}`
		default:
			t.Errorf("unexpected MCP method %s", rpc.Method)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, rpc.ID, result)
	}
}

func recoveryModel(t *testing.T, requests *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Type, Role, Name, Output string
				CallID                   string `json:"call_id"`
				Content                  []struct{ Text string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		n := requests.Add(1)
		output := `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking status."}]}`
		switch n {
		case 1:
			output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Charging now."}]},` +
				`{"type":"function_call","id":"fc_1","call_id":"call_charge","name":"mcp__shop__charge","arguments":"{}"}`
		case 2:
			in := req.Input
			text := func(i int, role, want string) bool {
				return in[i].Role == role && len(in[i].Content) == 1 && in[i].Content[0].Text == want
			}
			if len(in) != 5 || !text(0, "user", "Pay invoice 42.") || !text(1, "assistant", "Charging now.") ||
				in[2].Type != "function_call" || in[2].CallID != "call_charge" || in[2].Name != "mcp__shop__charge" ||
				in[3].Type != "function_call_output" || in[3].CallID != in[2].CallID || !strings.Contains(in[3].Output, "result unknown") ||
				!text(4, "developer", "Interrupted. Check the state before continuing.") {
				t.Errorf("unexpected recovered input: %+v", in)
			}
		default:
			t.Errorf("unexpected model request %d", n)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"resp_%d","status":"completed","output":[%s]}}`+"\n\n", n, output)
	}
}
