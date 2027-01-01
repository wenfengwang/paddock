// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) wantTurn(a *fakeadapter.Adapter, id string) {
	e.t.Helper()
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{id}) {
		e.t.Fatalf("call %s %v, want StartTurn [%s]", c.Method, c.IDs(), id)
	}
	c.Return(nil)
}

func (e *env) told(a *fakeadapter.Adapter) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(a.Launch.Home, "CLAUDE.md"))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// arrivals lets the directory catch up once for every value sent, and has one in it for the first time.
func (e *env) arrivals() chan<- struct{} {
	arrived := make(chan struct{}, 1)
	arrived <- struct{}{}
	e.arrive = func(ctx context.Context, _ *linkv1.AgentLive) error {
		select {
		case <-arrived:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return arrived
}

func TestATurnWaitsForTheVersionThatArrives(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	arrived := e.arrivals()
	first := e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitUse(first)
	a, _ := e.running("ses_1")

	next := e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	e.gw.Wait(func() bool {
		got := make(chan bool, 1)
		e.d.post(func() { got <- e.d.arriving != nil })
		return <-got
	})
	steer := e.gw.UserText("ses_1", "in the running turn")
	if c := a.NextCall(t); c.Method != "Deliver" || !slices.Equal(c.IDs(), []string{steer}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	} else {
		c.Return(nil)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	m := e.gw.UserText("ses_1", "after the commit")
	e.noCall(a)

	arrived <- struct{}{}
	e.wantTurn(a, m)
	ev := e.waitApplied("ses_1", 2)
	if a.State().GetModel() != "m2" || ev.GetCause() != next.GetCause() {
		t.Fatalf("the turn started on %s, and the config was applied for %q", a.State().GetModel(), ev.GetCause())
	}
}

func TestATurnWaitsForTheTemplatesNewVersion(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	arrived := e.arrivals()
	e.gw.SetDirectory(map[string]string{"paddock.yaml": "{}\n"})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")

	two := e.gw.AddTemplate("maintainer", 2, map[string]string{"paddock.yaml": "{}\n"})
	e.gw.Wait(func() bool {
		got := make(chan bool, 1)
		e.d.post(func() { got <- e.d.announced.GetTemplate().GetCommits()[2] == two })
		return <-got
	})
	m := e.gw.UserText("ses_1", "merge template-2")
	e.noCall(a)

	arrived <- struct{}{}
	e.wantTurn(a, m)
}

func TestAnUpdateWaitsForTheVersionThatArrives(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	r := newReleases(e)
	close(r.gate)
	arrived := e.arrivals()
	first := e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitUse(first)

	e.gw.SetDown(true)
	e.gw.Wait(func() bool { return !e.gw.Connected() })
	second := e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	e.gw.SetDown(false)
	r.fetch(e, "v0.2.0")
	r.stays(e, "while a version was on its way")
	arrived <- struct{}{}
	e.waitUse(second)
	e.settle()
	r.moves(e, "v0.2.0")
}

func TestAVersionThatCannotBeUsedHoldsOnlyTheFirstTurn(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	answers := make(chan error)
	e.arrive = func(ctx context.Context, _ *linkv1.AgentLive) error {
		select {
		case err := <-answers:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	first := e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	e.waitKnown("ses_1", m)
	answers <- errors.New("no space left on device")
	e.gw.Wait(func() bool { return len(turnErrors(e, "")) == 1 })
	d := turnErrors(e, "")[0].GetData().GetSessionErrorRaised()
	if d.GetType() != "harness_failed" || !strings.Contains(d.GetMessage(), "queued") || !strings.Contains(d.GetMessage(), "Paddock cannot use the agent's live version: no space left on device") {
		t.Fatalf("error %v", d)
	}
	if !slices.Equal(e.gw.Queued("ses_1"), []string{m}) || len(e.op.Opened()) != 0 {
		t.Fatalf("queued %v, opened %d", e.gw.Queued("ses_1"), len(e.op.Opened()))
	}
	e.reconnect()
	answers <- nil
	e.waitUse(first)
	a := e.op.Next(t)
	e.wantTurn(a, m)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")

	// Later versions that cannot be used leave the one in use.
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	m = e.gw.UserText("ses_1", "again")
	e.noCall(a)
	answers <- errors.New("no space left on device")
	e.wantTurn(a, m)
	if a.State().GetModel() != "m1" || len(turnErrors(e, "")) != 1 {
		t.Fatalf("the turn started on %s after %v", a.State().GetModel(), turnErrors(e, ""))
	}
}

func TestNewInstructionsStartTheHarnessAgainOnceItIsIdle(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	version := func(model, instructions string) *linkv1.AgentLive {
		return e.gw.SetVersion(func(v *linkv1.Version) {
			v.Definition.Config, v.Definition.Instructions = &corev1.Config{Model: proto.String(model)}, instructions
		})
	}
	version("m1", "Be brief.\n")
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	if got := e.told(a); got != agentdir.Prompt(true)+"\nBe brief.\n" {
		t.Fatalf("the harness was told %q", got)
	}
	a.Emit(on(types.MainThreadID, &corev1.SessionTaskStartedData{TaskId: "sh1", Kind: "shell"}))
	e.gw.WaitLog("ses_1", "session.task.started main")
	e.waitUse(version("m1", "Be kind.\n"))
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")

	m := e.gw.UserText("ses_1", "while the task runs")
	e.wantTurn(a, m)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted),
		on(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: "sh1", Outcome: "completed"}))
	e.gw.WaitLog("ses_1", "session.task.ended main")
	e.settle()
	if a.Closed() {
		t.Fatal("the harness started again before its next turn")
	}

	m = e.gw.UserText("ses_1", "after the task")
	b := e.op.Next(t)
	e.gw.Wait(a.Closed)
	e.wantTurn(b, m)
	if b.Opts.Conversation == nil || *b.Opts.Conversation != "hs_1" || e.told(b) != agentdir.Prompt(true)+"\nBe kind.\n" {
		t.Fatalf("opened %v and told %q", b.Opts.Conversation, e.told(b))
	}
	b.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.Wait(func() bool { return len(e.gw.Queued("ses_1")) == 0 })
	e.settle()

	e.waitUse(version("m2", "Be kind.\n"))
	m = e.gw.UserText("ses_1", "on another model")
	e.wantTurn(b, m)
	if b.Closed() || b.State().GetModel() != "m2" {
		t.Fatalf("a version with the same instructions: closed %v, model %s", b.Closed(), b.State().GetModel())
	}
}

func TestAHarnessStartsAgainWhenTheEnvironmentChangesWhoReadsTheIndex(t *testing.T) {
	const about = "\nBe brief.\n"
	off := map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}
	e := newEnvOnly(t, fakeadapter.AllCaps)
	index := func(text string) string {
		if err := os.WriteFile(filepath.Join(e.memory, "MEMORY.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return "\n" + indexHeading + "\n\n" + text
	}
	reads := func(a *fakeadapter.Adapter, itself bool, index string) {
		t.Helper()
		own := ""
		if itself {
			own = e.memory
		}
		if got := e.told(a); got != agentdir.Prompt(true)+about+index || a.Launch.Memory != own {
			t.Fatalf("a harness with its own memory in %q was told %q", a.Launch.Memory, got)
		}
	}
	ends := func(a *fakeadapter.Adapter) {
		a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
		e.gw.Wait(func() bool { return len(e.gw.Queued("ses_1")) == 0 })
		e.settle()
	}
	set := func(env map[string]string) {
		n := len(e.configLog("ses_1"))
		e.gw.SetSessionSettings("ses_1", &corev1.Config{Env: env})
		e.waitApplied("ses_1", n+1)
	}
	e.gw.SetVersion(func(v *linkv1.Version) {
		v.Definition.Config, v.Definition.Instructions = &corev1.Config{Model: proto.String("m1")}, "Be brief.\n"
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	index("- the first\n")
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	reads(a, true, "")

	set(off)
	want := index("- the second\n")
	m := e.gw.UserText("ses_1", "it no longer reads the index")
	b := e.op.Next(t)
	e.wantTurn(b, m)
	reads(b, false, want)
	ends(b)

	set(map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "true", "OTHER": "1"})
	m = e.gw.UserText("ses_1", "another value for the same, and another variable")
	e.wantTurn(b, m)
	ends(b)

	set(nil)
	m = e.gw.UserText("ses_1", "it reads the index again")
	c := e.op.Next(t)
	e.wantTurn(c, m)
	reads(c, true, "")
	ends(c)
	if !a.Closed() || !b.Closed() {
		t.Fatalf("the harnesses before are closed: %v, %v", a.Closed(), b.Closed())
	}

	e.gw.OpenSession("ses_2", "")
	e.gw.SetSessionSettings("ses_2", &corev1.Config{Env: off})
	m = e.gw.UserText("ses_2", "a new session")
	d := e.op.Next(t)
	e.wantTurn(d, m)
	reads(d, false, want)
}

func TestAnAgentIsToldThatItMayNotChangeItself(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.gw.SetSelfEdit(false)
	e.gw.Wait(func() bool { return !e.inUse().Frame.GetSelfEdit() })
	m := e.gw.UserText("ses_1", "hello")
	b := e.op.Next(t)
	e.wantTurn(b, m)
	if got := e.told(b); got != agentdir.Prompt(false) || got == agentdir.Prompt(true) {
		t.Fatalf("the harness was told %q", got)
	}
}
