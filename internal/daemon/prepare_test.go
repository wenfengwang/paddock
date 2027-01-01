// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func checkStartFailure(t *testing.T, e *env, a *fakeadapter.Adapter, id, reason string) string {
	t.Helper()
	e.gw.WaitLog("ses_1", "session.turn.ended main failed "+reason+" summary=null")
	e.settle()
	a.NoCall(t)
	var end *linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.ended" {
			end = l.Event
		}
	}
	if acc := acceptedOf(e, id); acc == nil || acc.GetTurnId() != end.GetTurnId() || len(e.gw.Queued("ses_1")) != 0 {
		t.Fatalf("input not accepted by failed turn: %v, %v", acc, end)
	}
	return startError(t, e, end, reason)
}

// waitDue waits until the session's harness is to be given its settings.
func (e *env) waitDue(sid string) {
	e.t.Helper()
	e.gw.Wait(func() bool {
		due := make(chan bool, 1)
		e.d.post(func() { due <- e.d.due(e.d.sessions[sid]) })
		return <-due
	})
}

func TestEffortMustBeConfirmedBeforeDispatch(t *testing.T) {
	for _, fault := range []string{"refused", "refused at a higher one", "not offered", "compact"} {
		t.Run(fault, func(t *testing.T) {
			e := newEnvOnly(t, fakeadapter.AllCaps)
			e.gw.SetConfig(&corev1.Config{Model: proto.String("m"), SmallModel: proto.String("m"), Effort: proto.String("xhigh")})
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				s := a.State()
				s.Model, s.SmallModel, s.Effort = proto.String("m"), proto.String("m"), proto.String("high")
				if fault == "refused at a higher one" {
					s.Effort = proto.String("max")
				}
				if fault == "not offered" {
					a.Offer("m", "high")
				} else {
					a.Refuse("effort", errBoom)
				}
				a.SetState(s)
			}
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenSession("ses_1", "")
			var id string
			if fault == "compact" {
				id = e.gw.UserCompact("ses_1")
			} else {
				id = e.gw.UserText("ses_1", "first")
			}
			a := e.op.Next(t)
			if got := checkStartFailure(t, e, a, id, "harness_failed"); !strings.Contains(got, "xhigh") || !strings.Contains(got, "m") {
				t.Fatalf("missing requirement: %q", got)
			}
			if got := changeJSON(t, e.waitApplied("ses_1", 1), "effort"); !strings.Contains(got, `"error"`) || e.gw.LastApplied("ses_1").Effort != nil {
				t.Fatalf("applied unverified effort: %s", got)
			}
			e.gw.Wait(func() bool { return e.liveFacts("ses_1").GetEffort() == a.State().GetEffort() })
			a.Refuse("effort", nil)
			a.Offer("m", "high", "xhigh")
			next := e.gw.UserText("ses_1", "retry")
			c := a.NextCall(t)
			if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{next}) || a.State().GetEffort() != "xhigh" {
				t.Fatalf("retry %s %v at %v", c.Method, c.IDs(), a.State().GetEffort())
			}
			c.Return(nil)
		})
	}
}

func TestAHarnessThatEndedFailsTheTurnWithItsLastLines(t *testing.T) {
	ended := types.TurnError{Type: types.ErrorHarnessFailed, Message: "Pi ended: exit status 1\nError: Cannot find module '/no/such.js'"}
	for _, at := range []string{"its start", "its settings"} {
		t.Run(at, func(t *testing.T) {
			e := newEnv(t, fakeadapter.AllCaps)
			if at == "its settings" {
				a, _ := e.running("ses_1")
				a.Emit(turnEnded(types.OutcomeCompleted))
				e.gw.WaitLog("ses_1", "session.turn.ended main completed")
				a.FailSet(fmt.Errorf("pi: get_state: %w", &ended))
			} else {
				e.gw.OpenSession("ses_1", "")
			}
			e.op.FailNext(fmt.Errorf("pi: start: %w", &ended))
			e.gw.UserText("ses_1", "go on")
			e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
			_, raised := failedEnd(t, e, "main", "harness_failed")
			if got := raised[0].GetData().GetSessionErrorRaised(); len(raised) != 1 || got.GetType() != "harness_failed" || got.GetMessage() != ended.Message {
				t.Fatalf("the errors are %v", raised)
			}
		})
	}
}

func TestEffortRecheckedAfterRebootAndInheritedOnSwitch(t *testing.T) {
	for _, reboot := range []bool{true, false} {
		t.Run(map[bool]string{true: "reboot", false: "switch"}[reboot], func(t *testing.T) {
			e := newEnvOnly(t, fakeadapter.AllCaps)
			e.gw.SetConfig(&corev1.Config{Model: proto.String("m"), Effort: proto.String("xhigh")})
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				s := a.State()
				s.Model, s.Effort = proto.String("m"), proto.String("high")
				a.SetState(s)
				a.Offer("other", "medium")
			}
			e.boot(linkv1.Start_START_FIRST_BOOT)
			a, _ := e.running("ses_1")
			a.Emit(turnEnded(types.OutcomeCompleted))
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			if reboot {
				e.stop()
				open := e.op.OnOpen
				e.op.OnOpen = func(a *fakeadapter.Adapter) { open(a); a.Refuse("effort", errBoom) }
				e.boot(linkv1.Start_START_REBOOT)
			} else {
				e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("other")})
				e.waitApplied("ses_1", 2)
				a.NoCall(t)
			}
			id := e.gw.UserText("ses_1", "next")
			if reboot {
				a = e.op.Next(t)
				if a.Opts.Conversation == nil {
					t.Fatal("did not reopen")
				}
			}
			checkStartFailure(t, e, a, id, "harness_failed")
			if e.gw.LastApplied("ses_1").GetEffort() != "xhigh" {
				t.Fatal("lost prior successful effort")
			}
			a.Refuse("effort", nil)
			e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("other"), Effort: proto.String("medium")})
			next := e.gw.UserText("ses_1", "again")
			c := a.NextCall(t)
			if !slices.Equal(c.IDs(), []string{next}) || a.State().GetEffort() != "medium" {
				t.Fatal("replayed or used stale effort")
			}
			c.Return(nil)
		})
	}
}

func TestCodexDefaultRouteAndManualCompact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		routes []string
		reason string
	}{
		{"empty", nil, "model_unavailable"},
		{"project only", []string{"own/default-id"}, "model_unavailable"},
		{"compact", []string{"other"}, "model_unavailable"},
		{"read failed", nil, "harness_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvOnly(t, fakeadapter.AllCaps)
			known := map[string]*linkv1.ModelInfo{"default-id": {}}
			e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"codex": {ProviderModels: tc.routes, Models: known}})
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				s := a.State()
				s.Model = proto.String("default-id")
				a.SetState(s)
				if tc.name == "read failed" {
					a.Unread("model", errBoom)
				}
			}
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenHarnessSession("ses_1", "codex", "")
			var id string
			if tc.name == "compact" {
				id = e.gw.UserCompact("ses_1")
			} else {
				id = e.gw.UserText("ses_1", "first")
			}
			a := e.op.Next(t)
			msg := checkStartFailure(t, e, a, id, tc.reason)
			if tc.reason == "model_unavailable" && !strings.Contains(msg, "default-id") {
				t.Fatalf("missing resolved id: %s", msg)
			}
			a.Unread("model", nil)
			e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"codex": {ProviderModels: []string{"default-id"}, Models: known}})
			next := e.gw.UserCompact("ses_1")
			c := a.NextCall(t)
			if c.Method != "Compact" || !slices.Equal(c.IDs(), []string{next}) || e.gw.LastApplied("ses_1").Model != nil {
				t.Fatalf("retry %s %v", c.Method, c.IDs())
			}
			c.Return(nil)
		})
	}
}

func TestStartCheckUsesLatestIntent(t *testing.T) {
	for _, what := range []string{"settings", "endpoint", "reconnect", "cancel", "autonomous", "ended", "ended twice"} {
		t.Run(what, func(t *testing.T) {
			e := newEnvOnly(t, fakeadapter.AllCaps)
			e.gw.SetConfig(&corev1.Config{Model: proto.String("m")})
			e.boot(linkv1.Start_START_FIRST_BOOT)
			a, _ := e.running("ses_1")
			a.Emit(turnEnded(types.OutcomeCompleted))
			e.gw.WaitLog("ses_1", "session.turn.ended main completed")
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			entered := make(chan struct{})
			a.BeforeSet(sync.OnceFunc(func() { close(entered); <-gate }))
			id := e.gw.UserText("ses_1", "queued")
			e.gw.Wait(func() bool {
				select {
				case <-entered:
					return true
				default:
					return false
				}
			})
			method := "StartTurn"
			switch what {
			case "settings":
				e.gw.SetSessionSettings("ses_1", &corev1.Config{Effort: proto.String("xhigh")})
				e.waitDue("ses_1")
			case "endpoint":
				e.d.post(func() {
					e.d.frame(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_ModelEndpoints{ModelEndpoints: &linkv1.ModelEndpoints{Endpoints: map[string]*linkv1.ModelEndpoint{"claude-code": {}}}}})
				})
				e.sync()
			case "reconnect":
				e.reconnect()
			case "cancel":
				e.gw.UserStopTarget("ses_1", &corev1.StopContent{CancelQueued: true})
				e.gw.Wait(func() bool { return len(e.gw.Queued("ses_1")) == 0 })
				id = e.gw.UserText("ses_1", "after stop")
			case "autonomous":
				a.Emit(turnStarted(types.OriginHarness))
				e.gw.WaitLog("ses_1", "session.turn.started main origin=harness")
				method = "Deliver"
			}
			release()
			if what == "endpoint" {
				checkStartFailure(t, e, a, id, "model_unavailable")
				return
			}
			c := a.NextCall(t)
			if strings.HasPrefix(what, "ended") {
				a.End()
				a = e.op.Next(t)
				c = a.NextCall(t)
				if what == "ended twice" {
					a.End()
					checkStartFailure(t, e, a, id, "harness_failed")
					return
				}
			}
			if c.Method != method || !slices.Equal(c.IDs(), []string{id}) {
				t.Fatalf("call %s %v", c.Method, c.IDs())
			}
			if what == "settings" && a.State().GetEffort() != "xhigh" {
				t.Fatal("used stale config")
			}
			c.Return(errors.New("not accepted"))
		})
	}
}

func TestReleaseOnlyAfterRemovingInheritedEffort(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Effort: proto.String("high")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", "codex", "")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Effort: proto.String("max")})
	e.gw.UserText("ses_1", "first")
	a := e.op.Next(t)
	c := a.NextCall(t)
	c.Return(nil)
	a.Emit(threadStarted("hs"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{})
	e.waitApplied("ses_1", 2)
	if a.State().GetEffort() != "high" {
		t.Fatal("ignored inherited effort")
	}
	a.Refuse("effort", errBoom)
	e.gw.SetConfig(nil)
	if got := changeJSON(t, e.waitApplied("ses_1", 3), "effort"); !strings.Contains(got, `"to":null,"action":"removed","error"`) || e.gw.LastApplied("ses_1").GetEffort() != "high" {
		t.Fatalf("invalid removal: %s", got)
	}
	a.NoCall(t)
	id := e.gw.UserText("ses_1", "blocked")
	checkStartFailure(t, e, a, id, "harness_failed")
	a.Refuse("effort", nil)
	next := e.gw.UserText("ses_1", "next")
	c = a.NextCall(t)
	if got := changeJSON(t, e.waitApplied("ses_1", 4), "effort"); got != `{"change":"effort","from":"high","to":null,"action":"removed"}` || e.gw.LastApplied("ses_1").Effort != nil || a.State().Effort != nil || !slices.Equal(c.IDs(), []string{next}) {
		t.Fatalf("release %s: %v", got, c.IDs())
	}
	wantLine(t, e.configLog("ses_1")[3:], "session.config.applied version=3 effort:removed")
	c.Return(nil)
}

func TestNoSmallModelRouteAndFailedModelPriority(t *testing.T) {
	for _, field := range []string{"no-slot", "model", "smallModel"} {
		t.Run(field, func(t *testing.T) {
			e := newEnvOnly(t, fakeadapter.AllCaps)
			e.gw.SetConfig(&corev1.Config{Model: proto.String("m"), SmallModel: proto.String("other"), Effort: proto.String("max")})
			names := []string{"m"}
			if field != "no-slot" {
				names = append(names, "other")
			}
			e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{"claude-code": {ProviderModels: names}})
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				if field == "no-slot" {
					a.Refuse("smallModel", types.ErrUnsupported)
				} else {
					a.Refuse(field, errBoom)
					a.Refuse("effort", errors.New("of another model"))
				}
			}
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenSession("ses_1", "")
			id := e.gw.UserText("ses_1", "queued")
			a := e.op.Next(t)
			if field == "no-slot" {
				c := a.NextCall(t)
				if !slices.Equal(c.IDs(), []string{id}) {
					t.Fatal(c.IDs())
				}
				c.Return(nil)
				return
			}
			if got := checkStartFailure(t, e, a, id, "model_unavailable"); !strings.HasSuffix(got, "boom") {
				t.Fatalf("the turn failed with %q", got)
			}
		})
	}
}

func TestConfigDoesNotPassUnsettledStartOrSteer(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, c, id := e.open("ses_1")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Effort: proto.String("high")})
	e.waitDue("ses_1")
	if len(a.Sets()) != 0 {
		t.Fatal("applied during StartTurn")
	}
	c.Return(nil)
	a.Emit(threadStarted("hs"), turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+id)
	e.waitApplied("ses_1", 2)
	steer := e.gw.UserText("ses_1", "more")
	delivery := a.NextCall(t)
	if delivery.Method != "Deliver" || !slices.Equal(delivery.IDs(), []string{steer}) {
		t.Fatal(delivery.Method)
	}
	a.Refuse("effort", errBoom)
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Effort: proto.String("max")})
	e.waitApplied("ses_1", 3)
	delivery.Return(nil)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "message.accepted main "+steer)
	if acceptedOf(e, id).GetTurnId() != acceptedOf(e, steer).GetTurnId() {
		t.Fatal("steer reassigned to a new turn")
	}
	blocked := e.gw.UserText("ses_1", "new")
	checkStartFailure(t, e, a, blocked, "harness_failed")
}

func TestPreparationErrorUsesSessionRedaction(t *testing.T) {
	const marker = "KEY123"
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Effort: proto.String("max"), McpServers: []*corev1.MCPServerConfig{{Name: "local", Kind: "http", Url: "https://mcp.example.com", Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer " + marker}}}}})
	e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Refuse("effort", errors.New("denied "+marker)) }
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	id := e.gw.UserText("ses_1", "first")
	got := checkStartFailure(t, e, e.op.Next(t), id, "harness_failed")
	if !strings.Contains(got, "denied [redacted]") || e.logged(marker) {
		t.Fatal("unmasked preparation error")
	}
	for _, applied := range e.applied("ses_1") {
		if !strings.Contains(changeJSON(t, applied, "effort"), "denied [redacted]") {
			t.Fatal("unmasked apply error")
		}
	}
}
