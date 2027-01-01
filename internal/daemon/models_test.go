// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/modelcatalog/remedy"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == NativeCommand {
		if err := RunNative(); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
}

func nativeEnv(t *testing.T, cfg *corev1.Config) (*env, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses" || r.Header.Get("Paddock-Session") != "ses_1" || r.Header.Get("Authorization") != "Bearer upstream" {
			t.Error("native request did not pass through the session's model forwarder")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_x","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":7,"output_tokens":4}}}`+"\n\n")
	}))
	t.Cleanup(up.Close)
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.workspace, e.credential = t.TempDir(), "upstream"
	e.opener = e.realOpener()
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"native": {BaseUrl: up.URL, ProviderModels: []string{"example", "other"}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", "native", "")
	e.gw.SetSessionSettings("ses_1", cfg)
	return e, &calls
}

func TestNativeRequiresAnExplicitModelAndBypass(t *testing.T) {
	for _, tt := range []struct {
		name        string
		mode, model *string
		compact     bool
		reason      string
	}{
		{"no-config", nil, nil, false, "harness_failed"},
		{"no-mode", nil, proto.String("example"), false, "harness_failed"},
		{"unsupported-mode", proto.String("workspace"), proto.String("example"), true, "harness_failed"},
		{"before-route-check", proto.String("auto"), proto.String("absent"), false, "harness_failed"},
		{"no-model", proto.String("bypass"), nil, false, "model_unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, calls := nativeEnv(t, &corev1.Config{PermissionMode: tt.mode, Model: tt.model})
			var id string
			if tt.compact {
				id = e.gw.UserCompact("ses_1")
			} else {
				id = e.gw.UserText("ses_1", "hi")
			}
			e.gw.WaitLog("ses_1", "session.turn.ended main failed "+tt.reason+" summary=null")
			end := lastMainEnd(e)
			if msg := startError(t, e, end, tt.reason); !strings.Contains(msg, "native") || acceptedOf(e, id).GetTurnId() != end.GetTurnId() || calls.Load() != 0 {
				t.Fatalf("turn error %q, requests %d, log %v", msg, calls.Load(), e.sessionLog("ses_1"))
			}
			e.gw.SetSessionSettings("ses_1", &corev1.Config{PermissionMode: proto.String("bypass"), Model: proto.String("example")})
			next := e.gw.UserText("ses_1", "try again")
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			if acceptedOf(e, next).GetTurnId() != lastMainEnd(e).GetTurnId() || calls.Load() != 1 {
				t.Fatalf("requests %d after granting bypass: %v", calls.Load(), e.sessionLog("ses_1"))
			}
		})
	}
}

func TestNativeRemovingBypassRevokesTheAppliedGrant(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cfg    *corev1.Config
		reason string
	}{
		{"permission", &corev1.Config{Model: proto.String("other")}, "harness_failed"},
		{"model", &corev1.Config{PermissionMode: proto.String("bypass")}, "model_unavailable"},
		{"both", &corev1.Config{}, "harness_failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, calls := nativeEnv(t, &corev1.Config{PermissionMode: proto.String("bypass"), Model: proto.String("example")})
			e.gw.UserText("ses_1", "hi")
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			e.gw.SetSessionSettings("ses_1", &corev1.Config{PermissionMode: proto.String("bypass"), Model: proto.String("other")})
			e.waitApplied("ses_1", 2)
			e.gw.Wait(func() bool { return e.lastModel() == "other" })
			e.gw.SetSessionSettings("ses_1", tt.cfg)
			applied := e.waitApplied("ses_1", 3)
			if tt.cfg.PermissionMode == nil {
				if got := changeJSON(t, applied, "permissionMode"); got != `{"change":"permissionMode","from":"bypass","to":null,"action":"removed"}` {
					t.Errorf("permission removal %s", got)
				}
			}
			if tt.cfg.Model == nil {
				if got := changeJSON(t, applied, "model"); got != `{"change":"model","from":"other","to":null,"action":"removed"}` {
					t.Errorf("model removal %s", got)
				}
			}
			e.gw.Wait(func() bool {
				rs := e.gw.LiveReports()
				f := rs[len(rs)-1].GetFacts()
				return (tt.cfg.PermissionMode != nil || f.PermissionMode == nil) && (tt.cfg.Model != nil || f.Model == nil) && f.McpServers != nil && len(f.GetMcpServers().GetValues()) == 0
			})
			e.gw.UserText("ses_1", "after revocation")
			e.gw.WaitLog("ses_1", "session.turn.ended main failed "+tt.reason+" summary=null")
			missing := "explicit permissionMode bypass"
			if tt.cfg.PermissionMode != nil {
				missing = "explicit model"
			}
			if got := startError(t, e, lastMainEnd(e), tt.reason); !strings.Contains(got, missing) || calls.Load() != 1 {
				t.Fatalf("%d calls of the model after the revocation, and the turn failed with %q, want %q", calls.Load(), got, missing)
			}
		})
	}
}

func TestARefusalThatNoTurnRunsWithIsTheTurnsError(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		a.Refuse("permissionMode", fmt.Errorf("native: %w", &types.TurnError{Type: types.ErrorModelUnavailable, Message: "endpoint refused the requested settings", HTTPStatus: ptr(403)}))
	}
	e.gw.SetConfig(&corev1.Config{PermissionMode: proto.String("workspace")})
	e.gw.OpenSession("ses_1", "")
	compact := e.gw.UserCompact("ses_1")
	next := e.gw.UserText("ses_1", "behind the compact")
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.Wait(func() bool { return len(e.gw.Queued("ses_1")) == 0 })
	e.settle()
	e.op.Next(t).NoCall(t)
	if acceptedOf(e, compact).GetTurnId() == acceptedOf(e, next).GetTurnId() || acceptedOf(e, next).GetTurnId() != lastMainEnd(e).GetTurnId() {
		t.Fatalf("rejected compact took the next batch: %v", e.sessionLog("ses_1"))
	}
	for _, l := range e.gw.Log() {
		if l.Type() != "session.turn.ended" {
			continue
		}
		msg := startError(t, e, l.Event, "model_unavailable")
		if msg != "endpoint refused the requested settings" || turnErrors(e, l.Event.GetTurnId())[0].GetData().GetSessionErrorRaised().GetHttpStatus() != 403 {
			t.Fatalf("the turn failed with %q", msg)
		}
	}
}

func TestUnavailableModelEndsTheTurnAsTheSystem(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"claude-code": {
		Models: map[string]*linkv1.ModelInfo{"claude-opus-5-5": {}}, ProviderModels: []string{"acme/kept"}}})
	e.gw.SetConfig(&corev1.Config{Model: proto.String("acme/gone")})
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hi")
	e.gw.WaitLog("ses_1", "session.turn.ended main failed model_unavailable summary=null")
	if got := startError(t, e, findEvent(e, "session.turn.ended", "main"), "model_unavailable"); got != remedy.NoProvider("acme/gone", "claude-code") {
		t.Errorf("turn error %q", got)
	}
}

func TestModelOnlyAnotherHarnessRunsIsUnavailable(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("gpt-5.5")})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{
		"claude-code": {Models: map[string]*linkv1.ModelInfo{"claude-opus-5-5": {Protocol: "anthropic"}}, ProviderModels: []string{"claude-opus-5-5"}},
		"pi":          {Models: map[string]*linkv1.ModelInfo{"gpt-5.5": {Protocol: "openai"}}, ProviderModels: []string{"gpt-5.5"}},
	})
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hi")
	e.gw.WaitLog("ses_1", "session.turn.ended main failed model_unavailable summary=null")
	if got := startError(t, e, findEvent(e, "session.turn.ended", "main"), "model_unavailable"); !strings.HasPrefix(got, "no model provider offers gpt-5.5 to claude-code: ") {
		t.Errorf("turn error %q", got)
	}
}

// TestModelTheHarnessCannotTakeFailsTheTurn: the harness opens on the
// session's model; when it refuses it the turn ends failed with
// model_unavailable and the harness's error, before StartTurn. The next
// message tries again, and a refusal that only stands is not told again.
func TestModelTheHarnessCannotTakeFailsTheTurn(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("claude-opus-5-6")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	refused := errors.New(`claudeadapter: set_model: Couldn't confirm model "claude-opus-5-6" with the API, so the model was not changed.`)
	e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Refuse("model", refused) }
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hi")
	a := e.op.Next(t)
	if a.Now.GetModel() != "claude-opus-5-6" {
		t.Errorf("opened with model %q, want the session's", a.Now.GetModel())
	}
	e.gw.WaitLog("ses_1", "session.turn.ended main failed model_unavailable summary=null")
	end := findEvent(e, "session.turn.ended", "main")
	if got := startError(t, e, end, "model_unavailable"); !strings.Contains(got, "claude-opus-5-6") || !strings.Contains(got, refused.Error()) {
		t.Errorf("turn error %q", got)
	}
	if acc := acceptedOf(e, m); acc == nil || acc.GetTurnId() != end.GetTurnId() {
		t.Errorf("accepted = %v, want by turn %s", acc, end.GetTurnId())
	}
	e.gw.UserText("ses_1", "hi?")
	e.gw.Wait(func() bool { return countType(e, "session.turn.ended", "main") == 2 })
	wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 model:added!")
	e.settle()
	a.NoCall(t)

	a.Refuse("model", nil)
	m2 := e.gw.UserText("ses_1", "again")
	if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m2}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=2 model:changed")
}

// TestModelSetAgainBeforeTheTurn: a harness found on another model before a
// turn is set back by one more apply, and the turn then starts on the
// session's model. A harness on the session's model gets no extra apply.
func TestModelSetAgainBeforeTheTurn(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-want")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 model:added")

	st := a.State()
	st.Model = proto.String("fake-default")
	a.SetState(st)
	m := e.gw.UserText("ses_1", "next")
	if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	ev := e.waitApplied("ses_1", 2)
	if got := changeJSON(t, ev, "model"); got != `{"change":"model","from":"fake-default","to":"m-want","action":"changed"}` {
		t.Errorf("model change %s", got)
	}
	if a.State().GetModel() != "m-want" {
		t.Errorf("the turn started on %q", a.State().GetModel())
	}
}

// TestSmallModelBeforeTheTurn: a small model the harness has no place for
// (ErrUnsupported) does not hold the turn and is not read again; one it
// cannot take fails the turn like the model.
func TestSmallModelBeforeTheTurn(t *testing.T) {
	t.Run("unsupported", func(t *testing.T) {
		e := newEnvOnly(t, fakeadapter.AllCaps)
		e.gw.SetConfig(&corev1.Config{SmallModel: proto.String("claude-haiku-5-5")})
		e.boot(linkv1.Start_START_FIRST_BOOT)
		e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Refuse("smallModel", types.ErrUnsupported) }
		a, _ := e.running("ses_1")
		a.Emit(turnEnded(types.OutcomeCompleted))
		e.gw.WaitLog("ses_1", "session.turn.ended main completed")
		m := e.gw.UserText("ses_1", "next")
		if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m}) {
			t.Fatalf("call %s %v", c.Method, c.IDs())
		}
		e.settle()
		wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 smallModel:added!")
	})
	t.Run("refused", func(t *testing.T) {
		e := newEnvOnly(t, fakeadapter.AllCaps)
		e.gw.SetConfig(&corev1.Config{SmallModel: proto.String("claude-haiku-5-5")})
		e.boot(linkv1.Start_START_FIRST_BOOT)
		e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Refuse("smallModel", errBoom) }
		e.gw.OpenSession("ses_1", "")
		e.gw.UserText("ses_1", "hi")
		a := e.op.Next(t)
		e.gw.WaitLog("ses_1", "session.turn.ended main failed model_unavailable summary=null")
		if got := startError(t, e, findEvent(e, "session.turn.ended", "main"), "model_unavailable"); !strings.Contains(got, "claude-haiku-5-5") || !strings.Contains(got, errBoom.Error()) {
			t.Errorf("turn error %q", got)
		}
		e.settle()
		a.NoCall(t)
	})
}

func TestTurnEndWithNoOpenTurnIsKept(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hi")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.harness.emitted main")
	kept := findEvent(e, "session.harness.emitted", "main").GetData().GetSessionHarnessEmitted()
	if kept.GetRawType() != "paddock.session.turn.ended" || kept.GetRaw().GetFields()["error"].GetStringValue() == "" ||
		kept.GetRaw().GetFields()["event"].GetStructValue().GetFields()["threadId"].GetStringValue() != "main" {
		t.Errorf("kept event = %v", kept)
	}
}

func TestTurnStartOverAnOpenTurnIsKept(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hi")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnStarted(types.OriginHarness), turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return findEvent(e, "session.turn.ended", "main") != nil })
	var started, ended []string
	for _, l := range e.gw.Log() {
		switch l.Type() {
		case "session.turn.started":
			started = append(started, l.Event.GetTurnId())
		case "session.turn.ended":
			ended = append(ended, l.Event.GetTurnId())
		}
	}
	if len(started) != 1 || len(ended) != 1 || started[0] != ended[0] {
		t.Fatalf("turns started %v, ended %v; want the one open turn to go on and end", started, ended)
	}
	kept := findEvent(e, "session.harness.emitted", "main")
	if kept.GetTurnId() != started[0] || kept.GetData().GetSessionHarnessEmitted().GetRawType() != "paddock.session.turn.started" {
		t.Errorf("kept event = %v", kept)
	}
}

func TestTurnEndWithASummaryThatDoesNotConvertIsKeptInItsTurn(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hi")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	nan := math.NaN()
	end := on(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: "completed", Summary: &corev1.TurnStats{Usage: &corev1.Usage{}, CostUsd: &nan}})
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), end)
	e.gw.Wait(func() bool { return findEvent(e, "session.turn.ended", "main") != nil })
	ended := findEvent(e, "session.turn.ended", "main")
	kept := findEvent(e, "session.harness.emitted", "main")
	if kept == nil || kept.GetTurnId() != ended.GetTurnId() || kept.GetData().GetSessionHarnessEmitted().GetRawType() != "paddock.session.turn.ended" {
		t.Errorf("kept event = %v, turn end = %v", kept, ended)
	}
}
