// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const badRule = "Bash(git push --force:*)"

var (
	unreadable = errors.New("Codex cannot read the deny rule `" + badRule + "`. Codex says: Parse error")
	noAuto     = errors.New("Cannot set permission mode to auto: auto mode unavailable for this model")

	rulesRefused = "config.rules: " + unreadable.Error()
	autoRefused  = "config.permissionMode: " + noAuto.Error()
)

func denies(rules ...string) *corev1.Rules { return &corev1.Rules{Deny: rules} }

func inMode(mode string) *corev1.Config { return &corev1.Config{PermissionMode: proto.String(mode)} }

func (e *env) refuseBadPermissions() {
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		s := a.State()
		s.Rules = nil
		a.SetState(s)
		a.Refuse("rules="+badRule, unreadable)
		a.Refuse("permissionMode=auto", noAuto)
	}
}

func (e *env) turnFails(a *fakeadapter.Adapter, n int, why string) {
	e.t.Helper()
	e.gw.Wait(func() bool { return countType(e, "session.turn.ended", "main") == n })
	a.NoCall(e.t)
	if got := startError(e.t, e, lastMainEnd(e), "harness_failed"); got != why {
		e.t.Fatalf("the turn failed with\n%s\nwant\n%s", got, why)
	}
}

func wantDenied(t *testing.T, a *fakeadapter.Adapter, rules ...string) {
	t.Helper()
	if got := a.State().GetRules(); len(got.GetAllow()) != 0 || !slices.Equal(got.GetDeny(), rules) {
		t.Fatalf("the harness runs with the rules %q, want to deny %q", got, rules)
	}
}

func TestNoTurnStartsWithoutTheRules(t *testing.T) {
	e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
	e.refuseBadPermissions()
	e.gw.SetConfig(&corev1.Config{Rules: denies("WebFetch", badRule)})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "first")
	a := e.op.Next(t)
	e.turnFails(a, 1, rulesRefused)
	e.gw.UserCompact("ses_1")
	e.turnFails(a, 2, rulesRefused)
	wantDenied(t, a)
	if queued := e.gw.Queued("ses_1"); len(queued) != 0 {
		t.Fatalf("still queued: %v", queued)
	}

	e.gw.SetConfig(&corev1.Config{Rules: denies("WebFetch", "Bash(git push:*)")})
	e.wantTurn(a, e.gw.UserText("ses_1", "and now?"))
	wantDenied(t, a, "WebFetch", "Bash(git push:*)")
	e.wantReports()
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "yes"))
	e.wantReports(&linkv1.ReportVersionRequest{Commit: e.gw.LiveCommit(), SessionId: "ses_1"})
}

func TestAVersionWhosePermissionsAreRefusedIsRolledBack(t *testing.T) {
	for name, tc := range map[string]struct {
		good, bad *corev1.Config
		runs, why string
	}{
		"rules":          {&corev1.Config{Rules: denies("Bash(git push:*)")}, &corev1.Config{Rules: denies(badRule)}, "bypass [] [Bash(git push:*)]", rulesRefused},
		"permissionMode": {inMode("workspace"), inMode("auto"), "workspace [] []", autoRefused},
	} {
		t.Run(name, func(t *testing.T) {
			e := &trialEnv{env: newEnvOnly(t, fakeadapter.AllCaps)}
			with := func(message string, c *corev1.Config) *linkv1.AgentLive {
				c.Model = proto.String("m1")
				return e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Config, v.Message = c, message })
			}
			var a *fakeadapter.Adapter
			wantPermissions := func() {
				t.Helper()
				if s := a.State(); fmt.Sprintf("%s %v %v", s.GetPermissionMode(), s.GetRules().GetAllow(), s.GetRules().GetDeny()) != tc.runs {
					t.Fatalf("the harness runs with %v, want %s", s, tc.runs)
				}
			}
			e.refuseBadPermissions()
			e.good = with("The first version", tc.good)
			e.gw.SetGood(e.good.GetLive().GetCommit())
			e.boot(linkv1.Start_START_FIRST_BOOT)
			e.gw.OpenSession("ses_1", "")
			a = e.firstTurn()
			e.bad = with("limit it in another way", tc.bad)
			e.refused(3)
			good := e.asked("m1")
			wantPermissions()
			a.Emit(turnStarted(types.OriginHarness), textMessage("main", "a task has ended"), turnEnded(types.OutcomeCompleted))
			e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == 2 })
			e.wantReports()
			e.wantNews(
				e.failed(e.bad, 1, tc.why),
				e.failed(e.bad, 2, tc.why),
				e.failed(e.bad, 3, tc.why),
				"session.turn.started main origin=harness",
				"message.created main assistant.text",
				"session.turn.ended main completed",
			)

			m := e.gw.UserText("ses_1", "push it")
			e.waitKnown("ses_1", m)
			a.NoCall(t)
			answers(good)
			e.refused(1)
			e.starts(a, "m1", m)
			wantPermissions()
			a.Emit(turnStarted(types.OriginUser), textMessage("main", "I cannot."), turnEnded(types.OutcomeCompleted))
			e.wantNews(
				"message.queued user.text push it",
				e.failed(e.bad, 4, tc.why),
				"session.turn.started main origin=user",
				"message.accepted main "+m,
				"message.created main assistant.text",
				"session.turn.ended main completed",
			)
			e.wantReports(&linkv1.ReportVersionRequest{Commit: e.bad.GetLive().GetCommit(), SessionId: "ses_1", Error: didNotStart(tc.why)})
		})
	}
}

func TestASessionsOwnRulesRollBackNothing(t *testing.T) {
	e := newTrialEnv(t)
	e.refuseBadPermissions()
	a := e.firstTurn()
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Rules: denies(badRule)})
	for n := range 2 {
		e.gw.UserText("ses_1", "push it")
		e.turnFails(a, n+2, rulesRefused)
	}
	if got := findEvent(e.env, "agent.commit.start_failed", ""); got != nil {
		t.Fatalf("a version is at fault: %v", got)
	}
	e.wantReports()
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Rules: denies("Bash(git push:*)")})
	e.starts(a, "m1", e.gw.UserText("ses_1", "and now?"))
	wantDenied(t, a, "Bash(git push:*)")
}

func TestAHarnessWithoutRulesRuns(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		a.Refuse("rules", fmt.Errorf("pi: %w", types.ErrUnsupported))
	}
	e.gw.SetConfig(&corev1.Config{Rules: denies("Bash(git push:*)")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", "pi", "")
	m := e.gw.UserText("ses_1", "first")
	a := e.op.Next(t)
	e.wantTurn(a, m)
	if got := changeJSON(t, e.waitApplied("ses_1", 1), "rules"); !strings.Contains(got, `"error":"pi: unsupported"`) {
		t.Fatalf("applied %s", got)
	}
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), textMessage("main", "hi"), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")

	a.Refuse("model", errors.New("no answer"))
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m2")})
	e.waitApplied("ses_1", 2)
	a.Refuse("model", nil)
	e.wantTurn(a, e.gw.UserText("ses_1", "second"))
}

func TestRulesThatWereNotSetAreTriedAgainBeforeATurn(t *testing.T) {
	e := newTrialEnv(t)
	e.refuseBadPermissions()
	a := e.firstTurn()
	a.Refuse("rules", errors.New("check rules: codex execpolicy check: context deadline exceeded: no output"))
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Rules: denies("Bash(git push:*)")})
	if got := changeJSON(t, e.waitApplied("ses_1", 2), "rules"); !strings.Contains(got, `"error"`) {
		t.Fatalf("applied %s", got)
	}
	a.Refuse("rules", nil)
	e.starts(a, "m1", e.gw.UserText("ses_1", "push it"))
	wantDenied(t, a, "Bash(git push:*)")
	if got := changeJSON(t, e.waitApplied("ses_1", 3), "rules"); strings.Contains(got, `"error"`) {
		t.Fatalf("applied %s", got)
	}
}

func TestPermissionsAreNotBlamedForAHarnessThatDoesNotAnswer(t *testing.T) {
	e := newTrialEnv(t)
	a := e.firstTurn()
	a.FailSet(errors.New("no answer"))
	e.op.FailNext(errors.New("no answer"), errors.New("no answer"))
	e.gw.SetSessionSettings("ses_1", &corev1.Config{PermissionMode: proto.String("workspace"), Rules: denies("Bash(git push:*)")})
	e.gw.UserText("ses_1", "push it")
	e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == 2 })
	if got, want := startError(t, e.env, lastMainEnd(e.env), "harness_failed"), "no answer"; got != want {
		t.Fatalf("the turn failed with %q, want %q", got, want)
	}
}
