// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/setup"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// fakeSetup is a Setup that is due until its first run ended.
type fakeSetup struct {
	run func(ctx context.Context, v *directory.Version, env map[string]string) error

	mu     sync.Mutex
	due    bool
	runs   []string
	result setup.Result
}

func (f *fakeSetup) Due() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.due
}

func (f *fakeSetup) Run(ctx context.Context, v *directory.Version, env map[string]string) (bool, error) {
	f.mu.Lock()
	f.runs = append(f.runs, v.Setup)
	f.mu.Unlock()
	err := f.run(ctx, v, env)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.due, f.result = false, setup.Result{State: setup.Completed}
	if err != nil {
		f.result = setup.Result{State: setup.Failed, Error: err.Error()}
	}
	return true, err
}

func (f *fakeSetup) Result() setup.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result
}

func (f *fakeSetup) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs)
}

// heldSetup is a setup whose run ends with what the test sends.
func heldSetup() (*fakeSetup, chan error) {
	ends := make(chan error)
	return &fakeSetup{due: true, run: func(ctx context.Context, _ *directory.Version, _ map[string]string) error {
		select {
		case err := <-ends:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}}, ends
}

func (e *env) setupEvents() []*linkv1.Event {
	var out []*linkv1.Event
	for _, l := range e.gw.Log() {
		if strings.HasPrefix(l.Type(), "agent.setup.") {
			out = append(out, l.Event)
		}
	}
	return out
}

func TestTheFirstTurnWaitsForSetup(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	setup, ends := heldSetup()
	e.setup = setup
	first := e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Setup = "setup.sh" })
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.Wait(func() bool { return len(setup.ran()) == 1 })
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	e.settle()
	select {
	case <-e.op.Started:
		t.Fatal("a session started during setup")
	default:
	}
	e.clk.Advance(1500 * time.Millisecond)
	ends <- nil
	a := e.op.Next(t)
	if c := a.NextCall(t); c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	} else {
		c.Return(nil)
	}
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	evs := e.setupEvents()
	if len(evs) != 1 || evs[0].GetType() != "agent.setup.completed" || evs[0].GetActor().GetKind() != "system" || evs[0].SessionId != nil {
		t.Fatalf("events %v", evs)
	}
	if d := evs[0].GetData().GetAgentSetupCompleted(); d.GetCommit() != first.GetLive().GetCommit() || d.GetDurationMs() != 1500 {
		t.Fatalf("completed %v", d)
	}

	// Neither another Welcome nor another version's script runs it again.
	e.reconnect()
	e.waitUse(e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Setup = "other.sh" }))
	e.settle()
	if got := setup.ran(); !slices.Equal(got, []string{"setup.sh"}) || len(e.setupEvents()) != 1 {
		t.Fatalf("setups %v, events %v", got, e.setupEvents())
	}
}

func TestSetupHoldsTheSandbox(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	setup, ends := heldSetup()
	e.setup = setup
	e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Setup = "setup.sh" })
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.Wait(func() bool { return len(setup.ran()) == 1 })
	if got := e.heldBy(); !slices.Equal(got, []string{"setup"}) {
		t.Fatalf("holds %v while the setup script runs", got)
	}
	ends <- errors.New("exit status 1")
	e.gw.Wait(func() bool { return len(e.setupEvents()) == 1 })
	if got := e.heldBy(); len(got) > 0 {
		t.Fatalf("holds %v after the setup script", got)
	}
}

func TestAFailedSetupKeepsNobodyFromWorking(t *testing.T) {
	t.Setenv("PLAIN_TOKEN", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"PLAIN_TOKEN","value":"real-plain","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setup := &fakeSetup{due: true, run: func(context.Context, *directory.Version, map[string]string) error {
		return errors.New("setup.sh: exit status 1: curl: denied real-plain")
	}}
	e.setup = setup
	al := e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Setup = "setup.sh" })
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.running("ses_1")
	evs := e.setupEvents()
	if len(evs) != 1 || evs[0].GetType() != "agent.setup.failed" || evs[0].GetActor().GetKind() != "system" {
		t.Fatalf("events %v", evs)
	}
	if d := evs[0].GetData().GetAgentSetupFailed(); d.GetCommit() != al.GetLive().GetCommit() || d.GetMessage() != "setup.sh: exit status 1: curl: denied paddock-placeholder-PLAIN_TOKEN" {
		t.Fatalf("failed %v", d)
	}
}

func TestSetupGetsTheVersionsEnvironment(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	got := make(chan map[string]string, 1)
	e.setup = &fakeSetup{due: true, run: func(_ context.Context, _ *directory.Version, env map[string]string) error {
		got <- env
		return nil
	}}
	e.gw.SetConfig(&corev1.Config{Env: map[string]string{"FROM_AGENT": "agent"}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	if env := <-got; len(env) != 1 || env["FROM_AGENT"] != "agent" {
		t.Fatalf("env %v", env)
	}
}
