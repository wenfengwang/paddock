// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var sessionsByAge = []string{"new session", "running session", "resumed session"}

func (e *trialEnv) failToSet(mode, when string) *fakeadapter.Adapter {
	e.t.Helper()
	var a *fakeadapter.Adapter
	if when != "new session" {
		a = e.firstTurn()
	}
	if when == "resumed session" {
		e.stop()
	}
	applied, turns := len(e.applied("ses_1")), countType(e.env, "session.turn.ended", "main")
	e.gw.SetSessionSettings("ses_1", inMode(mode))
	if when == "resumed session" {
		e.boot(linkv1.Start_START_CRASH)
	}
	if when != "running session" {
		e.gw.UserText("ses_1", "are you there?")
		a = e.op.Next(e.t)
		e.gw.Wait(func() bool { return countType(e.env, "session.turn.ended", "main") == turns+1 })
	}
	if got := changeJSON(e.t, e.waitApplied("ses_1", applied+1), "permissionMode"); !strings.Contains(got, `"error"`) {
		e.t.Fatalf("applied %s", got)
	}
	return a
}

func TestNoTurnStartsInAnotherPermissionMode(t *testing.T) {
	for _, when := range sessionsByAge {
		for mode, instead := range map[string]string{"auto": "bypass", "bypass": "workspace"} {
			t.Run(when+" "+mode, func(t *testing.T) {
				e := newTrialEnv(t)
				e.op.OnOpen = func(a *fakeadapter.Adapter) {
					s := a.State()
					s.PermissionMode = &instead
					a.SetState(s)
					a.Refuse("permissionMode="+mode, noAuto)
				}
				a := e.failToSet(mode, when)
				turns := countType(e.env, "session.turn.ended", "main")
				e.gw.UserText("ses_1", "go on")
				e.turnFails(a, turns+1, autoRefused)
				e.gw.UserCompact("ses_1")
				e.turnFails(a, turns+2, autoRefused)
				if got := findEvent(e.env, "agent.commit.start_failed", ""); got != nil {
					t.Fatalf("a version is at fault: %v", got)
				}

				e.gw.SetSessionSettings("ses_1", &corev1.Config{})
				e.starts(a, "m1", e.gw.UserText("ses_1", "and now?"))
				if got := a.State().GetPermissionMode(); got != instead {
					t.Fatalf("the harness runs in %s", got)
				}
			})
		}
	}
}

func TestAPermissionModeThatWasNotSetIsTriedAgainBeforeATurn(t *testing.T) {
	for _, when := range sessionsByAge {
		t.Run(when, func(t *testing.T) {
			e := newTrialEnv(t)
			e.op.OnOpen = func(a *fakeadapter.Adapter) {
				a.Refuse("permissionMode", errors.New("auto mode availability is not known yet"))
			}
			a := e.failToSet("auto", when)
			a.Refuse("permissionMode", nil)
			applied := len(e.applied("ses_1"))
			e.starts(a, "m1", e.gw.UserText("ses_1", "go on"))
			if got := a.State().GetPermissionMode(); got != "auto" {
				t.Fatalf("the harness runs in %s", got)
			}
			if got := changeJSON(t, e.waitApplied("ses_1", applied+1), "permissionMode"); strings.Contains(got, `"error"`) {
				t.Fatalf("applied %s", got)
			}
		})
	}
}

func TestAHarnessThatLeftTheModelAndTheModeIsPutBackBeforeATurn(t *testing.T) {
	for name, refused := range map[string]error{"it has the mode": nil, "it does not have the mode": noAuto} {
		t.Run(name, func(t *testing.T) {
			e := newTrialEnv(t)
			e.gw.SetSessionSettings("ses_1", inMode("auto"))
			a := e.firstTurn()
			s := a.State()
			s.Model, s.PermissionMode = proto.String("m0"), nil
			a.SetState(s)
			a.Refuse("permissionMode=auto", refused)
			m := e.gw.UserText("ses_1", "go on")
			if refused != nil {
				e.turnFails(a, 2, autoRefused)
				return
			}
			e.starts(a, "m1", m)
			if got := a.State().GetPermissionMode(); got != "auto" {
				t.Fatalf("the harness runs in %q", got)
			}
		})
	}
}

func TestAPermissionModeAndRulesThatAreRefusedAreBothNamed(t *testing.T) {
	e := newTrialEnv(t)
	e.refuseBadPermissions()
	a := e.firstTurn()
	e.gw.SetSessionSettings("ses_1", &corev1.Config{PermissionMode: proto.String("auto"), Rules: denies(badRule)})
	e.gw.UserText("ses_1", "push it")
	e.turnFails(a, 2, autoRefused+"\n"+rulesRefused)
}

func TestPiRunsOnlyInBypass(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		a.Refuse("permissionMode=workspace", fmt.Errorf("%w: pi has no permission system; only bypass", types.ErrPermissionModeUnsupported))
	}
	e.gw.SetConfig(inMode("workspace"))
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", "pi", "")
	e.gw.UserText("ses_1", "first")
	a := e.op.Next(t)
	e.turnFails(a, 1, "config.permissionMode: permission mode unsupported: pi has no permission system; only bypass")
	e.gw.SetSessionSettings("ses_1", inMode("bypass"))
	e.wantTurn(a, e.gw.UserText("ses_1", "and now?"))
}

func TestPermissionsTheHarnessChangedByItselfArePutBackBeforeATurn(t *testing.T) {
	for name, change := range map[string]func(*corev1.Config){
		"mode":  func(s *corev1.Config) { s.PermissionMode = proto.String("bypass") },
		"rules": func(s *corev1.Config) { s.Rules = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTrialEnv(t)
			e.gw.SetSessionSettings("ses_1", &corev1.Config{PermissionMode: proto.String("workspace"), Rules: denies("WebFetch")})
			a := e.firstTurn()
			s := a.State()
			change(s)
			a.SetState(s)
			e.starts(a, "m1", e.gw.UserText("ses_1", "go on"))
			if got := a.State().GetPermissionMode(); got != "workspace" {
				t.Fatalf("the harness runs in %q", got)
			}
			wantDenied(t, a, "WebFetch")
		})
	}
}
