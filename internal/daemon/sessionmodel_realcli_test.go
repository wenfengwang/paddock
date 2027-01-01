// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// TestSessionModelClaudeCodeRealCLI runs the pinned Claude Code against a
// fake model endpoint. Opening a session and reopening its
// conversation after a daemon restart start Claude Code on the session's
// model, so it makes no request of its own to confirm a model and no request
// on its default model. A model the endpoint does not confirm, with a 503 or
// no answer within Claude Code's 15 s, fails the next turn with
// model_unavailable and Claude Code's answer before any turn request.
func TestSessionModelClaudeCodeRealCLI(t *testing.T) {
	t.Run("503", func(t *testing.T) { testSessionModel(t, false) })
	t.Run("timeout", func(t *testing.T) { testSessionModel(t, true) })
}

func isolateHarnesses(t *testing.T) {
	t.Helper()
	bin := pinnedCLIs(t)
	isolate(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DISABLE_AUTOUPDATER", "1")
	t.Setenv("DISABLE_TELEMETRY", "1")
	t.Setenv("DISABLE_ERROR_REPORTING", "1")
}

func TestLiveContextClaudeCodeRealCLI(t *testing.T) {
	isolateHarnesses(t)
	t.Setenv("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "1")
	var failures atomic.Int32
	var stub fakeModel
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages/count_tokens" {
			stub.serve(w, r)
			return
		}
		time.Sleep(650 * time.Millisecond)
		failures.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Should-Retry", "false")
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`)
	}))
	t.Cleanup(srv.Close)
	const sid, model = "ses_1", "claude-opus-5-5"
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.opener, e.workspace, e.credential = e.realOpener(), t.TempDir(), ids.New("cred")
	file := filepath.Join(e.workspace, "CLAUDE.md")
	if err := os.WriteFile(file, []byte("Synthetic project instructions.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e.gw.SetConfig(&corev1.Config{Model: proto.String(model)})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(harnesses.ClaudeCode): testEndpoint(t, srv.URL)})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession(sid, "")
	e.gw.UserText(sid, "seed")
	e.gw.WaitLog(sid, "session.turn.ended main completed")
	e.boot(linkv1.Start_START_RESTART)
	for i, next := range []string{"claude-haiku-5-5", model} {
		before := len(stub.seen())
		change := time.Now()
		e.gw.SetSessionSettings(sid, &corev1.Config{Model: proto.String(next)})
		queued := time.Now()
		id := e.gw.UserText(sid, "continue")
		e.gw.Wait(func() bool { return e.gw.LastApplied(sid).GetModel() == next })
		applied := time.Since(change)
		e.gw.WaitLog(sid, "message.accepted main "+id)
		accepted := time.Since(queued)
		turn := acceptedOf(e, id).GetTurnId()
		e.gw.Wait(func() bool { return findEvent(e, "session.turn.ended", "main").GetTurnId() == turn })
		if findEvent(e, "session.turn.ended", "main").GetData().GetSessionTurnEnded().GetOutcome() != "completed" {
			t.Fatal("turn failed")
		}
		if !slices.ContainsFunc(stub.seen()[before:], func(c modelCall) bool { return c.Stream && c.Model == next }) {
			t.Fatal("generation did not use the selected model")
		}
		e.gw.Wait(func() bool { return e.lastModel() == next })
		reports := e.gw.LiveReports()
		c := reports[len(reports)-1].GetFacts().GetContext()
		t.Logf("turn after resume=%d model change=%v queued to accepted=%v count failures=%d", i+1, applied, accepted, failures.Load())
		if c.GetWindowTokens() == 0 || c.GetAutoCompact().GetThresholdTokens() == 0 || len(c.GetBreakdown().GetValues()) == 0 ||
			!slices.ContainsFunc(c.GetMemoryFiles().GetValues(), func(m *corev1.MemoryFile) bool { return m.Path == file && m.Tokens != nil }) {
			t.Fatal("live context missing window, compaction threshold, breakdown or memory file")
		}
	}
	e.waitLiveIdle(sid)
	if n := failures.Load(); n != 0 {
		t.Fatalf("automatic reports issued %d counts", n)
	}
}

// TestPaddocksModelCommandClaudeCodeRealCLI changes the model of a running
// conversation of the pinned Claude Code. set_model leaves the lines of a
// /model command there with the next message, as if the user had typed it, and
// the hook's sentence says who ran it, also once the conversation is resumed.
// The sentence comes with the next request, so a change while a tool runs puts
// it before those lines.
func TestPaddocksModelCommandClaudeCodeRealCLI(t *testing.T) {
	t.Run("between turns", func(t *testing.T) { testPaddocksModelCommand(t, false) })
	t.Run("while a tool runs", func(t *testing.T) { testPaddocksModelCommand(t, true) })
}

func testPaddocksModelCommand(t *testing.T, toolRuns bool) {
	isolateHarnesses(t)
	const first, second = "claude-sonnet-5-5", "claude-opus-5-5"
	const command, sentence = "<command-name>/model</command-name>", "Paddock ran that command, not the user."
	stub := newFakeModel(t)
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.opener, e.workspace, e.credential = e.realOpener(), t.TempDir(), ids.New("cred")
	e.gw.SetConfig(&corev1.Config{Model: proto.String(first)})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(harnesses.ClaudeCode): testEndpoint(t, stub.srv.URL)})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", string(harnesses.ClaudeCode), "")
	ended := func(n int, model string, commands, sentences int) {
		t.Helper()
		if end := turnEnd(t, e, n, 2*time.Minute); !strings.Contains(end, " completed") {
			t.Fatalf("turn %d ended %q", n, end)
		}
		calls := slices.DeleteFunc(stub.seen(), func(c modelCall) bool { return !c.Stream })
		c := calls[len(calls)-1]
		if c.Model != model || strings.Count(c.body, command) != commands || strings.Count(c.body, sentence) != sentences {
			t.Errorf("turn %d ran on %s with %d /model commands and %d sentences about them, want %s, %d and %d",
				n, c.Model, strings.Count(c.body, command), strings.Count(c.body, sentence), model, commands, sentences)
		}
	}
	change := func() {
		e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String(second)})
		e.gw.Wait(func() bool { return e.gw.LastApplied("ses_1").GetModel() == second })
	}
	e.gw.UserText("ses_1", "Reply with the single word ok.")
	ended(1, first, 0, 0)
	if toolRuns {
		runs, end := filepath.Join(t.TempDir(), "runs"), filepath.Join(t.TempDir(), "end")
		stub.script(func(c modelCall) modelAnswer {
			if c.result != nil {
				return modelAnswer{text: "ok"}
			}
			return modelAnswer{command: "touch " + runs + "; until [ -e " + end + " ]; do sleep 0.1; done"}
		})
		e.gw.UserText("ses_1", "Wait for the file.")
		e.gw.Wait(func() bool { _, err := os.Stat(runs); return err == nil })
		change()
		if err := os.WriteFile(end, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ended(2, second, 0, 1)
		stub.script(nil)
	} else {
		change()
		e.gw.UserText("ses_1", "Reply with the single word ok.")
		ended(2, second, 1, 1)
	}
	e.gw.UserText("ses_1", "Reply with the single word ok.")
	ended(3, second, 1, 1)
	e.boot(linkv1.Start_START_RESTART)
	e.gw.UserText("ses_1", "Reply with the single word ok.")
	ended(4, second, 1, 1)
}

func testSessionModel(t *testing.T, hang bool) {
	isolateHarnesses(t)
	const model, refused = "claude-sonnet-5-5", "gpt-5.5"
	stub := newFakeModel(t)
	e := newEnvOnly(t, fakeadapter.AllCaps)
	var mu sync.Mutex
	var opened []adapter.Options
	var models []string
	e.opener = func(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
		if o.Probe {
			return e.op.Open(ctx, h, l, o, now, last)
		}
		mu.Lock()
		opened, models = append(opened, o), append(models, now.GetModel())
		mu.Unlock()
		return harnesses.Open(ctx, h, l, o, now, last)
	}
	e.workspace, e.credential = t.TempDir(), ids.New("cred")
	e.gw.SetConfig(&corev1.Config{Model: proto.String(model)})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(harnesses.ClaudeCode): testEndpoint(t, stub.srv.URL)})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", string(harnesses.ClaudeCode), "")

	e.gw.UserText("ses_1", "Reply with the single word ok.")
	if end := turnEnd(t, e, 1, 2*time.Minute); !strings.Contains(end, " completed") {
		t.Fatalf("the first turn ended %q", end)
	}
	e.boot(linkv1.Start_START_RESTART)
	e.gw.UserText("ses_1", "Reply with the single word ok.")
	if end := turnEnd(t, e, 2, 2*time.Minute); !strings.Contains(end, " completed") {
		t.Fatalf("the turn after the restart ended %q", end)
	}
	mu.Lock()
	if !slices.Equal(models, []string{model, model}) || opened[0].Conversation != nil || opened[1].Conversation == nil {
		t.Errorf("opened with %v and %+v, want the session's model, then its conversation", models, opened)
	}
	mu.Unlock()
	calls := stub.seen()
	for _, c := range calls {
		if c.confirmation() || c.Model == "claude-opus-5-5" || c.Stream && c.Model != model {
			t.Errorf("request %+v: want only turn requests on %s", c, model)
		}
	}
	for i, ev := range e.applied("ses_1") {
		for _, c := range fakegateway.Changes(ev.GetData().GetSessionConfigApplied()) {
			if c.Change == "model" && (i > 0 || c.Action != "added") {
				t.Errorf("opening changed the model: %v", c)
			}
		}
	}

	stub.failModel(refused, hang)
	n := len(e.applied("ses_1"))
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String(refused)})
	e.waitAppliedWithin(t, n+1, time.Minute)
	before := len(stub.seen())
	e.gw.UserText("ses_1", "Reply with the single word ok.")
	if end := turnEnd(t, e, 3, 2*time.Minute); end != "session.turn.ended main failed model_unavailable summary=null" {
		t.Fatalf("the turn after the refused model ended %q", end)
	}
	cause := startError(t, e, findEvent(e, "session.turn.ended", "main"), "model_unavailable")
	want := "API error: 503"
	if hang {
		want = `Couldn't confirm model "` + refused + `"`
	}
	if !strings.Contains(cause, want) {
		t.Errorf("turn error %q, want Claude Code's %q", cause, want)
	}
	after := stub.seen()[before:]
	for _, c := range after {
		if !c.confirmation() || c.Model != refused {
			t.Errorf("request %+v after the refused model: want only its confirmation", c)
		}
	}
	if len(after) == 0 {
		t.Error("the turn's apply never asked Claude Code for the model")
	}
	t.Logf("requests before the change: %+v", calls)
	t.Logf("requests for the turn: %+v; turn error %q", after, cause)
}

func turnEnd(t *testing.T, e *env, n int, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		var ends []string
		for _, l := range e.gw.SessionLog("ses_1") {
			if strings.HasPrefix(l, "session.turn.ended") {
				ends = append(ends, l)
			}
		}
		if len(ends) >= n {
			return ends[n-1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn %d did not end; log:\n%s", n, strings.Join(e.gw.SessionLog("ses_1"), "\n"))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (e *env) waitAppliedWithin(t *testing.T, n int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for len(e.applied("ses_1")) < n {
		if time.Now().After(deadline) {
			t.Fatalf("no session.config.applied %d; log:\n%s", n, strings.Join(e.gw.SessionLog("ses_1"), "\n"))
		}
		time.Sleep(200 * time.Millisecond)
	}
}
