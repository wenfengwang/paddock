// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// besideSubagent opens a session whose main thread rests while a subagent runs beside it.
func (e *env) besideSubagent(sid string) *fakeadapter.Adapter {
	e.t.Helper()
	a, _ := e.running(sid)
	a.Emit(background("k1", "c1")[:2]...)
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog(sid, "session.turn.ended main completed")
	return a
}

func subagentEnds(a *fakeadapter.Adapter) { a.Emit(over("c1", types.OutcomeCompleted)) }

func TestARuleTakenOutBesideASubagentIsGoneFromTheNextProcess(t *testing.T) {
	const rule = "Bash(rm:*)"
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Rules: &corev1.Rules{Allow: []string{rule}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a := e.besideSubagent("ses_1")
	if !slices.Contains(a.State().GetRules().GetAllow(), rule) {
		t.Fatalf("the first process allows %v", a.State().GetRules().GetAllow())
	}
	a.NeedsNew("rules")
	e.gw.SetConfig(&corev1.Config{})
	e.waitApplied("ses_1", 2)
	e.settle()
	if a.Closed() || len(e.op.Opened()) != 1 {
		t.Fatalf("the subagent lost its process: closed %v, opened %d", a.Closed(), len(e.op.Opened()))
	}
	subagentEnds(a)
	if allows := e.op.Next(t).State().GetRules().GetAllow(); slices.Contains(allows, rule) {
		t.Fatalf("the next process still allows %v", allows)
	}
}

func TestSettingsThatFailedAskForANewProcess(t *testing.T) {
	t.Run("nothing runs", func(t *testing.T) {
		e := newEnv(t, fakeadapter.AllCaps)
		a, _ := e.running("ses_1")
		a.Emit(turnEnded(types.OutcomeCompleted))
		e.gw.WaitLog("ses_1", "session.turn.ended main completed")
		a.FailSet(errBoom)
		cause := e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
		b := e.op.Next(t)
		if !a.Closed() || deref(b.Opts.Conversation) != "hs_1" || b.State().GetModel() != "m-new" {
			t.Fatalf("closed %v, conversation %q, model %s", a.Closed(), deref(b.Opts.Conversation), b.State().GetModel())
		}
		if ev := e.waitApplied("ses_1", 2); ev.GetCause() != cause || len(ev.GetData().GetSessionConfigApplied().GetRefused()) != 0 {
			t.Fatalf("the log says %v", ev)
		}
	})
	t.Run("a subagent runs", func(t *testing.T) {
		e := newEnv(t, fakeadapter.AllCaps)
		a := e.besideSubagent("ses_1")
		a.FailSet(errBoom)
		cause := e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
		e.gw.Wait(func() bool { return len(a.Sets()) == 1 })
		m := e.gw.UserText("ses_1", "go on")
		e.gw.WaitLog("ses_1", "session.turn.ended main failed harness_failed summary=null")
		end := lastMainEnd(e)
		if why := startError(t, e, end, "harness_failed"); acceptedOf(e, m).GetTurnId() != end.GetTurnId() || why != "could not prepare the harness: boom" {
			t.Fatalf("the turn failed with %q", why)
		}
		// The harness takes them now, and still has to start anew.
		a.FailSet(nil)
		e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new"), Effort: proto.String("high")})
		if ev := e.waitApplied("ses_1", 2); ev.GetCause() == cause || a.State().GetModel() != "m-new" || a.Closed() {
			t.Fatalf("the harness has %s, closed %v, and the log says %v", a.State().GetModel(), a.Closed(), ev)
		}
		subagentEnds(a)
		if b := e.op.Next(t); !a.Closed() || deref(b.Opts.Conversation) != "hs_1" {
			t.Fatalf("closed %v, conversation %q", a.Closed(), deref(b.Opts.Conversation))
		}
	})
}

func TestAChangeThatWaitsForASubagentIsInForceWithItsEnd(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a := e.besideSubagent("ses_1")
	a.NeedsNew("model")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
	e.waitApplied("ses_1", 2)
	e.settle()
	if facts := e.liveFacts("ses_1"); a.Closed() || facts.GetModel() != "fake-model" {
		t.Fatalf("beside the subagent the harness has %s, closed %v", facts.GetModel(), a.Closed())
	}
	subagentEnds(a)
	b := e.op.Next(t)
	e.gw.Wait(func() bool { return e.liveFacts("ses_1").GetModel() == "m-new" })
	if b.NoCall(t); !a.Closed() || deref(b.Opts.Conversation) != "hs_1" || len(e.configLog("ses_1")) != 2 {
		t.Fatalf("closed %v, conversation %q, settings %v", a.Closed(), deref(b.Opts.Conversation), e.configLog("ses_1"))
	}
}

func TestWhatAHarnessReportsAsItClosesIsNotTheNextOnes(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	a.NeedsNew("model")
	a.Inside("Close", threadStarted("hs_late"), turnStarted(types.OriginHarness), textMessage("main", "too late"))
	want := append(e.log("ses_1"), "session.config.updated")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
	b := e.op.Next(t)
	if log := e.log("ses_1"); deref(b.Opts.Conversation) != "hs_1" || !slices.Equal(log, want) {
		t.Fatalf("the next one goes on with %q, and the log is %q", deref(b.Opts.Conversation), log)
	}
	e.nextTurn("ses_1", b)
}

func TestATurnWithTheSettingsAsTheyWereSaysNothingOfThem(t *testing.T) {
	for _, h := range harnesses.All {
		t.Run(string(h), func(t *testing.T) {
			caps, _ := harnesses.Capabilities(h)
			e := newEnvOnly(t, caps)
			e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(h): {ProviderModels: []string{"fake-model"}}})
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenHarnessSession("ses_1", string(h), "")
			a, _ := e.nextTurn("ses_1", nil)
			e.nextTurn("ses_1", a)
			e.nextTurn("ses_1", a)
			e.settle()
			wantLine(t, e.configLog("ses_1"), "session.config.applied version=1")
			if d := e.applied("ses_1")[0].GetData().GetSessionConfigApplied(); d.GetConfig().Model != nil || len(d.GetHad()) != 0 {
				t.Fatalf("the log says %v", d)
			}
		})
	}
}
