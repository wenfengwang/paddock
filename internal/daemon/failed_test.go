// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func turnErrors(e *env, turn string) []*linkv1.Event {
	var out []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.error.raised" && l.Event.GetTurnId() == turn {
			out = append(out, l.Event)
		}
	}
	return out
}

// failedEnd checks that the thread's turn ended failed with reason and
// that its error is the turn's last error that is not a retry. It
// returns the end and the turn's errors without the retries.
func failedEnd(t *testing.T, e *env, thread, reason string) (*linkv1.Event, []*linkv1.Event) {
	t.Helper()
	end := findEvent(e, "session.turn.ended", thread)
	d := end.GetData().GetSessionTurnEnded()
	var raised []*linkv1.Event
	for _, r := range turnErrors(e, end.GetTurnId()) {
		if !r.GetData().GetSessionErrorRaised().GetRetrying() {
			raised = append(raised, r)
		}
	}
	if d.GetOutcome() != "failed" || d.GetReason() != reason || len(raised) == 0 || !proto.Equal(d.GetError(), said(raised[len(raised)-1].GetData().GetSessionErrorRaised())) {
		t.Fatalf("turn end %v with errors %v, want failed %s with its last error", end, raised, reason)
	}
	return end, raised
}

func TestTurnFailedRaisesItsError(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	status := 503
	a.Emit(on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "model_unavailable", Message: "API Error: 503", HttpStatus: proto.Int64(int64(status))}, Summary: &corev1.TurnStats{Usage: &corev1.Usage{InputTokens: 4}}}))
	e.gw.WaitLog("ses_1", "session.turn.ended main failed model_unavailable")
	end, raised := failedEnd(t, e, "main", "model_unavailable")
	if !sameAppend(e.gw.Frames(), raised[0].GetId(), end.GetId()) {
		t.Fatal("missing atomic failure and end")
	}
	r := raised[0].GetData().GetSessionErrorRaised()
	if len(raised) != 1 || raised[0].GetActor().GetKind() != "agent" || r.GetType() != "model_unavailable" || r.GetMessage() != "API Error: 503" ||
		r.GetHttpStatus() != 503 || r.GetRetrying() {
		t.Fatalf("errors %v", raised)
	}
	if end.GetActor().GetKind() != "agent" || end.GetData().GetSessionTurnEnded().GetSummary().GetUsage().GetInputTokens() != 4 {
		t.Fatalf("turn end %v", end)
	}
}

// A TurnFailed whose error the turn's last error already says is recorded
// once; one that says something else is written before the end; a retry is
// never the turn's error.
func TestTurnFailedNamesTheSameErrorOnce(t *testing.T) {
	status := 529
	said := on(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: "model_unavailable", Message: "Overloaded", HttpStatus: proto.Int64(int64(status))})
	retry := on(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "slow down", Retrying: true})
	same := types.TurnError{Type: types.ErrorModelUnavailable, Message: "Overloaded", HTTPStatus: &status}
	other := types.TurnError{Type: types.ErrorHarnessFailed, Message: "Claude Code ended: exit status 1"}
	for _, tt := range []struct {
		name    string
		before  []adapter.Event
		failure types.TurnError
		errors  int
	}{
		{"same", []adapter.Event{said, retry}, same, 1},
		{"other", []adapter.Event{said}, other, 2},
		{"same text, no status", []adapter.Event{said}, types.TurnError{Type: types.ErrorModelUnavailable, Message: "Overloaded"}, 2},
		{"only a retry", []adapter.Event{retry}, types.TurnError{Type: types.ErrorRateLimited, Message: "slow down"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			a, _ := e.running("ses_1")
			a.Emit(tt.before...)
			a.Emit(on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: adapter.Failed(&tt.failure)}))
			e.gw.WaitLog("ses_1", "session.turn.ended main failed "+string(tt.failure.Type)+" summary=null")
			_, raised := failedEnd(t, e, "main", string(tt.failure.Type))
			cause := raised[len(raised)-1].GetData().GetSessionErrorRaised()
			if len(raised) != tt.errors || cause.GetRetrying() || cause.GetMessage() != tt.failure.Message || cause.GetType() != string(tt.failure.Type) {
				t.Fatalf("errors %v, want %d with the last saying %+v", raised, tt.errors, tt.failure)
			}
		})
	}
}

// A TurnFailed without a message, or with a type 261 §4.2 does not list,
// is kept as paddock.session.turn.ended, and the turn still fails with an error
// that says so.
func TestTurnFailedWithoutAnErrorIsKept(t *testing.T) {
	for _, failure := range []types.TurnError{{Type: types.ErrorHarnessFailed}, {Type: "interrupted", Message: "x"}} {
		e := newEnv(t, fakeadapter.AllCaps)
		a, _ := e.running("ses_1")
		a.Emit(on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: adapter.Failed(&failure)}))
		e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
		end, raised := failedEnd(t, e, "main", "harness_failed")
		if len(raised) != 1 || raised[0].GetData().GetSessionErrorRaised().GetMessage() != turnFailedQuietly {
			t.Fatalf("errors %v", raised)
		}
		kept := findEvent(e, "session.harness.emitted", "main")
		if kept.GetTurnId() != end.GetTurnId() || kept.GetData().GetSessionHarnessEmitted().GetRawType() != "paddock.session.turn.ended" {
			t.Fatalf("kept event %v", kept)
		}
	}
}

func TestChildTurnFailed(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	main := types.MainThreadID
	a.Emit(on("ag1", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: &main}), on("ag1", &corev1.SessionTurnStartedData{}),
		on("ag1", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "Agent terminated early"}, Summary: &corev1.TurnStats{Usage: &corev1.Usage{}}}))
	e.gw.WaitLog("ses_1", "session.turn.ended ag1 failed harness_failed")
	_, raised := failedEnd(t, e, "ag1", "harness_failed")
	if len(raised) != 1 || raised[0].GetThreadId() != "ag1" || raised[0].GetData().GetSessionErrorRaised().GetMessage() != "Agent terminated early" {
		t.Fatalf("errors %v", raised)
	}
}

// Every session.error.raised hides the secret values the daemon hands the
// harness, paddock's token and the session's MCP header and env values
// (265 section 4.8), and a failed turn still names the error its adapter
// already reported with them.
func TestErrorTextIsRedacted(t *testing.T) {
	t.Setenv("PLAIN_TOKEN", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"PLAIN_TOKEN","value":"real-plain-secret","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const header = "mcp-header-value-0123"
	agent := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: "http", Url: "https://mcp.example.com/docs",
		Headers: &corev1.StringMap{Values: map[string]string{"X-Key": header}}, Enabled: true}}}
	e.tools = func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.SetConfig(agent)
	tok := ToolToken([]byte("tool-key"), "ses_1")
	a, _ := e.running("ses_1")
	said := "stderr: token=real-plain-secret auth=" + tok + " key=" + header + " \x1b[31mred\x1b[0m"
	a.Emit(on(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: said}),
		on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: said}}))
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	_, raised := failedEnd(t, e, "main", "harness_failed")
	want := "stderr: token=paddock-placeholder-PLAIN_TOKEN auth=[redacted] key=[redacted] \x1b[31mred\x1b[0m"
	if len(raised) != 1 || raised[0].GetData().GetSessionErrorRaised().GetMessage() != want {
		t.Fatalf("errors %v, want one saying %q", raised, want)
	}
	for _, l := range e.gw.Log() {
		if s := l.Event.String(); l.Type() == "session.error.raised" && (strings.Contains(s, "real-plain-secret") || strings.Contains(s, tok) || strings.Contains(s, header)) {
			t.Fatalf("an error holds a value the daemon hands the harness: %s", s)
		}
	}
}

func TestTurnFailedRedactsKeptError(t *testing.T) {
	const marker = "s853x"
	nan := math.NaN()
	for _, tt := range []struct {
		name     string
		typ      types.ErrorType
		noTurn   bool
		summary  *corev1.TurnStats
		wantType string
	}{
		{"invalid type", "unknown-" + marker, false, nil, "unknown-[redacted]"},
		{"no open turn", types.ErrorHarnessFailed, true, nil, "harness_failed"},
		{"bad summary", types.ErrorHarnessFailed, false, &corev1.TurnStats{CostUsd: &nan}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			agent := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: "http", Url: "https://mcp.example.com/docs",
				Headers: &corev1.StringMap{Values: map[string]string{"X-Key": marker}}, Enabled: true}}}
			e.gw.SetConfig(agent)
			a, _ := e.running("ses_1")
			if tt.noTurn {
				a.Emit(turnEnded(types.OutcomeCompleted))
			}
			a.Emit(on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: string(tt.typ), Message: "stderr: denied key=" + marker}, Summary: tt.summary}))
			e.gw.WaitLog("ses_1", "session.harness.emitted main")
			kept := findEvent(e, "session.harness.emitted", "main").GetData().GetSessionHarnessEmitted()
			raw := kept.GetRaw().GetFields()
			if kept.GetRawType() != "paddock.session.turn.ended" || raw["error"].GetStringValue() == "" || strings.Contains(kept.String(), marker) {
				t.Errorf("kept failure: %v", kept)
			}
			if e.logged(marker) {
				t.Error("daemon logged the marker")
			}
			if tt.summary == nil {
				failure := raw["event"].GetStructValue().GetFields()["error"].GetStructValue().GetFields()
				if failure["message"].GetStringValue() != "stderr: denied key=[redacted]" || failure["type"].GetStringValue() != tt.wantType {
					t.Errorf("kept error: %v", failure)
				}
			} else {
				e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
				_, raised := failedEnd(t, e, "main", "harness_failed")
				if got := raised[0].GetData().GetSessionErrorRaised().GetMessage(); got != "stderr: denied key=[redacted]" {
					t.Errorf("raised error: %q", got)
				}
			}
		})
	}
}

func TestErrorValuesSurviveReconfiguration(t *testing.T) {
	t.Setenv("SECRET_A", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"SECRET_A","value":"prefix","hosts":[]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: "http", Url: "https://mcp.example.com", Enabled: true,
		Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer OLD7777", "X": "prefixZZ", "Empty": ""}}}}}
	e.gw.SetConfig(cfg)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	native := func(env map[string]string, failure *string) *corev1.LiveMCPServerList {
		return &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{{Name: "native", Env: &corev1.StringMap{Values: env}, Error: failure}}}
	}
	a.Says(func(f *corev1.LiveFacts) { f.McpServers = native(map[string]string{"A": "QRY7"}, nil) })
	n := len(e.gw.LiveReports())
	e.d.post(func() { e.d.reportLive(e.d.sessions["ses_1"]) })
	e.gw.Wait(func() bool { return len(e.gw.LiveReports()) > n })
	a.Unread("mcpServers", errors.New("not available"))
	a.Emit(on("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: native(map[string]string{"B": "café", "C": "!", "D": "redact"}, ptr("QRY7 café !"))}}))
	e.settle()
	a.Works(&corev1.LiveWork{Threads: []*corev1.LiveThread{{Id: "child", Error: ptr("denied QRY7")}}})
	e.waitWork("ses_1", func(w *corev1.LiveWork) bool {
		return w.Threads[0].Id == "child" && w.Threads[0].GetError() == "denied [redacted]"
	})
	const msg = "OLD7777 prefixZZ prefix QRY7 café !"
	const want = "[redacted] [redacted] paddock-placeholder-SECRET_A [redacted] [redacted] [redacted]"
	a.Refuse("env", errors.New(msg))
	e.gw.SetConfig(&corev1.Config{Env: map[string]string{"K": "val"}})
	change := e.waitApplied("ses_1", 2)
	var saw bool
	for _, c := range fakegateway.Changes(change.GetData().GetSessionConfigApplied()) {
		if c.Change == "env" {
			saw = true
			if deref(c.Error) != want {
				t.Errorf("config failure %q", deref(c.Error))
			}
		}
	}
	if !saw {
		t.Errorf("missing config error: %v", change)
	}
	a.Emit(on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: msg, Retrying: true}),
		on("main", &corev1.SessionRunEndedData{Subtype: "success", IsError: ptr(true), Text: ptr(msg)}),
		on("main", &corev1.SessionRunEndedData{Subtype: "error_during_execution", IsError: ptr(false), Text: ptr(msg)}),
		on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: "OLD7777"}),
		on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "QRY7"}}))
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	end, raised := failedEnd(t, e, "main", "harness_failed")
	if len(raised) != 2 {
		t.Fatal("distinct raw errors merged after masking")
	}
	if got := turnErrors(e, end.GetTurnId())[0].GetData().GetSessionErrorRaised().GetMessage(); got != want {
		t.Errorf("retry %q", got)
	}
	for _, f := range e.gw.Frames() {
		for _, ev := range f.GetAppend().GetEvents() {
			switch ev.GetType() {
			case "session.error.raised", "session.run.ended", "session.harness.changed":
				if r := ev.GetData().GetSessionRunEnded(); r != nil && r.GetText() != want {
					t.Errorf("run text %q", r.GetText())
				}
				b, err := corejson.Marshal(ev)
				if err != nil {
					t.Fatal(err)
				}
				for _, val := range []string{"OLD7777", "prefixZZ", "prefix", "QRY7", "café", "!"} {
					if strings.Contains(string(b), val) {
						t.Errorf("%s contains %s", ev.GetType(), val)
					}
				}
			}
		}
	}
	if e.logged("QRY7") {
		t.Error("logged a hidden value")
	}
}

func TestFailedTurnOwnsOnlyItsCurrentStreams(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	delta := func(id string) adapter.Event {
		return on("main", &corev1.MessagePartialData{MessageId: "reused", Kind: "assistant.text", Text: id, ModelMessageId: ptr(id), BlockIndex: ptr(int64(0))})
	}
	a.Emit(delta("before"), on("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Message: "retry", Retrying: true}),
		delta("after"), on("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "after", StopReason: "error"}),
		on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "final"}}))
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	end, raised := failedEnd(t, e, "main", "harness_failed")
	ids := partialIDs(e)
	stream := func(id string) cutText {
		return cutText{id: ids[id], kind: "assistant.text", text: id, modelMessage: ptr(id), index: ptr(int64(0))}
	}
	all := turnErrors(e, end.GetTurnId())
	if len(all) != 2 || len(raised) != 1 || all[1].GetId() != raised[0].GetId() || findEvent(e, "session.model_message.stopped", "main").GetTurnId() != end.GetTurnId() {
		t.Fatal("missing end, stop, or distinct terminal error")
	}
	e.wantCut(all[0], "superseded", stream("before"))
	e.wantCut(end, "unfinished", stream("after"))
}

func TestErrorRedactsBeforeTruncating(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	servers := &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{{Name: "local", Env: &corev1.StringMap{Values: map[string]string{"A": "SYNTH-7"}}}}}
	a.Emit(on("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: servers}}),
		on("main", &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: strings.Repeat("a", 4093) + "SYNTH-7"}),
		on("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: strings.Repeat("€", 1500) + "SYNTH-7"}}))
	e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
	_, raised := failedEnd(t, e, "main", "harness_failed")
	for _, e := range raised {
		msg := e.GetData().GetSessionErrorRaised().GetMessage()
		if strings.Contains(msg, "SYN") || !utf8.ValidString(msg) || len(msg) > 4096 {
			t.Errorf("unsafe error, %d bytes", len(msg))
		}
	}
}

func TestStartErrorsHideShortValues(t *testing.T) {
	for _, open := range []bool{false, true} {
		e := newEnv(t, fakeadapter.AllCaps)
		e.gw.SetConfig(&corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "local", Kind: "http", Url: "https://mcp.example.com", Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer S7VAL"}}}}})
		err := errors.New("denied S7VAL")
		var ev *linkv1.Event
		if open {
			e.op.FailNext(err)
			e.gw.OpenSession("ses_1", "")
			e.gw.UserText("ses_1", "hello")
			e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
			_, raised := failedEnd(t, e, "main", "harness_failed")
			ev = raised[0]
		} else {
			_, c, _ := e.open("ses_1")
			c.Return(err)
			e.waitBlocked()
			ev = findEvent(e, "session.error.raised", "main")
		}
		if !strings.Contains(ev.GetData().GetSessionErrorRaised().GetMessage(), "denied [redacted]") || e.logged("S7VAL") {
			t.Errorf("open=%v: unsafe start error", open)
		}
	}
}
