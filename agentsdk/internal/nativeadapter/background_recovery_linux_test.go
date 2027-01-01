// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/types"
)

func TestResumeAfterLosingBackgroundWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	t.Setenv("BASH_ENV", "")
	work := t.TempDir()
	recovered := make(chan []backgroundInput, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", backgroundRecoveryModel(t, recovered))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	l := launch(t, &adapter.ModelEndpoint{
		BaseURL: srv.URL, Session: "session", Token: "test",
		Models: map[string]adapter.ModelInfo{"example": {}, "worker": {}},
	})
	l.WorkDir = work
	resume := func(id *string) *session {
		t.Helper()
		s := open(t, l, adapter.Options{Conversation: id}, runs("example"))
		t.Cleanup(func() {
			s.Close()
			main := false
			for _, ev := range s.All() {
				switch ev.Data.(type) {
				case taskStarted, taskEnded, threadStarted, threadEnded, turnStarted, turnEnded:
					if main {
						t.Errorf("unexpected event after the main turn: %#v", ev)
					}
				}
				_, end := ev.Data.(turnEnded)
				main = main || end && ev.ThreadID == types.MainThreadID
			}
		})
		return s
	}

	first := resume(nil)
	check(t, first.StartTurn(adaptertest.Text("start", "Start both jobs.")))
	_, thread := recoveryEvent[threadStarted](first)
	id := thread.HarnessSessionId
	if id == nil || *id == "" {
		t.Fatal("missing conversation id")
	}
	if ev, end := recoveryEvent[turnEnded](first); ev.ThreadID != types.MainThreadID || end.Outcome != "completed" {
		t.Fatalf("expected main to finish first, got %+v", ev)
	}
	markers := []string{filepath.Join(work, "shell"), filepath.Join(work, "child")}
	for _, path := range markers {
		for {
			if b, err := os.ReadFile(path); err == nil && len(b) != 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatalf("missing side effect: %s", path)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	var begun []string
	for _, ev := range first.All() {
		switch e := ev.Data.(type) {
		case threadStarted:
			if e.GetBackground() {
				begun = append(begun, ev.ThreadID)
			}
		case taskStarted:
			begun = append(begun, e.TaskId)
		}
	}
	live := first.Runs()
	slices.Sort(begun)
	if slices.Sort(live); len(live) != 2 || !slices.Equal(live, begun) {
		t.Fatalf("expected two live background jobs: %v of %v", live, begun)
	}
	check(t, first.Close())

	resumed := resume(id)
	resumed.settle()
	if w := resumed.Works(); len(w.Threads) != 1 || w.Threads[0].Id != types.MainThreadID || len(w.Tasks) != 0 {
		t.Fatalf("expected only the resumed main thread: %+v", w)
	}
	check(t, resumed.StartTurn(adaptertest.Text("next", "What happened?")))
	var started bool
userTurn:
	for {
		ev, data := recoveryEvent[proto.Message](resumed)
		switch e := data.(type) {
		case threadStarted, threadEnded, taskStarted, taskEnded:
			t.Fatalf("replayed or invented background event: %#v", ev)
		case turnStarted:
			if started || ev.ThreadID != types.MainThreadID || e.GetOrigin() != string(types.OriginUser) || len(e.Triggers) != 0 {
				t.Fatalf("unexpected turn after resume: %+v", ev)
			}
			started = true
		case turnEnded:
			if !started || ev.ThreadID != types.MainThreadID || e.Outcome != "completed" {
				t.Fatalf("unexpected end after resume: %+v", ev)
			}
			break userTurn
		}
	}
	check(t, resumed.Close())
	select {
	case input := <-recovered:
		var unknown string
		var next bool
		for _, item := range input {
			if item.Role != "user" {
				continue
			}
			text := string(item.Content)
			if strings.Contains(text, "unknown") {
				unknown += text
			}
			next = next || strings.Contains(text, "What happened?")
		}
		for _, id := range begun {
			if !next || !strings.Contains(unknown, id) {
				t.Fatalf("expected unknown outcomes for %v with fresh input; fresh input=%t, notices=%q", begun, next, unknown)
			}
		}
	default:
		t.Fatal("no model request for the next user input")
	}
	for _, path := range markers {
		if got, err := os.ReadFile(path); err != nil || string(got) != "x" {
			t.Errorf("expected one side effect in %s, got %q: %v", path, got, err)
		}
	}
}

type backgroundInput struct {
	Role    string
	Content json.RawMessage
}

func backgroundRecoveryModel(t *testing.T, recovered chan<- []backgroundInput) http.HandlerFunc {
	var main, child atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			Input []backgroundInput
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var output string
		if req.Model == "worker" {
			if child.Add(1) != 1 {
				t.Error("restarted the background child")
				return
			}
			output = `{"type":"function_call","call_id":"write","name":"Bash","arguments":"{\"command\":\"printf x >> child; exec /bin/sleep 8\"}"}`
		} else {
			switch n := main.Add(1); n {
			case 1:
				output = `{"type":"function_call","call_id":"shell","name":"Bash","arguments":"{\"command\":\"printf x >> shell; exec /bin/sleep 8\",\"run_in_background\":true}"},` +
					`{"type":"function_call","call_id":"spawn","name":"Agent","arguments":"{\"prompt\":\"Write a receipt.\",\"model\":\"worker\",\"run_in_background\":true}"}`
			case 2:
				output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Started both jobs."}]}`
			case 3:
				recovered <- req.Input
				output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking both jobs."}]}`
			default:
				t.Errorf("unexpected main model request %d", n)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[%s]}}`+"\n\n", output)
	}
}
