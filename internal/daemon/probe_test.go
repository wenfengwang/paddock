// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) harnessReports(h harnesses.Harness) []*linkv1.HarnessReport {
	return slices.DeleteFunc(e.gw.HarnessReports(), func(r *linkv1.HarnessReport) bool { return r.GetHarness() != string(h) })
}

func (e *env) probesOf(h harnesses.Harness) []*fakeadapter.Adapter {
	return slices.DeleteFunc(e.op.Probes(), func(a *fakeadapter.Adapter) bool { return a.Harness != h })
}

func (e *env) waitHarnessReports(n int) {
	e.t.Helper()
	e.gw.Wait(func() bool {
		for _, h := range harnesses.All {
			if len(e.harnessReports(h)) < n {
				return false
			}
		}
		return true
	})
}

func (e *env) probing() bool {
	got := make(chan bool, 1)
	e.d.post(func() {
		busy := false
		for _, p := range e.d.probes {
			busy = busy || p.running
		}
		got <- busy
	})
	return <-got
}

func (e *env) probesIdle() {
	e.t.Helper()
	e.gw.Wait(func() bool { return !e.probing() })
	e.settle()
}

func TestNativeProbeReportsBuiltInSubagents(t *testing.T) {
	launch := harnesses.Launch{Home: filepath.Join(t.TempDir(), "unused")}
	d, r := &Daemon{cfg: Config{Open: harnesses.Open}, ctx: t.Context()}, &linkv1.HarnessReport{}
	refused, err := d.runProbe(harnesses.Native, launch, &corev1.Config{}, &corev1.Config{}, time.Minute, r)
	if subs := r.GetSubagents().GetValues(); err != nil || len(refused) != 0 || len(subs) != 1 || subs[0].GetName() != "general-purpose" {
		t.Fatalf("native probe: %v, refused: %v, subagents: %v", err, refused, subs)
	}
	if _, err := os.Stat(launch.Home); !os.IsNotExist(err) {
		t.Fatalf("probe touched a session home: %v", err)
	}
}

func TestHarnessProbeReportsEachHarnessAtStart(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	e.probesIdle()
	for _, h := range harnesses.All {
		rs := e.harnessReports(h)
		if len(rs) != 1 {
			t.Fatalf("%s: %d reports at start, want 1", h, len(rs))
		}
		r := rs[0]
		if cmds := r.GetCommands().GetValues(); len(cmds) != 1 || cmds[0].GetName() != "review" {
			t.Fatalf("%s: commands %v", h, cmds)
		}
		if subs := r.GetSubagents().GetValues(); len(subs) != 1 || subs[0].GetName() != "reviewer" {
			t.Fatalf("%s: subagents %v", h, r.GetSubagents())
		}
		if r.GetCheckedAt() == "" {
			t.Fatalf("%s: no checkedAt", h)
		}
		for _, a := range e.probesOf(h) {
			if !a.Opts.Probe || a.Opts.SystemPrompt != "" || a.Opts.Conversation != nil {
				t.Fatalf("%s: opened with %+v", h, a.Opts)
			}
			if a.Launch.WorkDir != "/workspace" || a.Launch.Home != filepath.Join(e.homeRoot, ".probe-"+string(h)) || a.Launch.ToolServer != nil {
				t.Fatalf("%s: launched with %+v", h, a.Launch)
			}
			if !a.Closed() {
				t.Fatalf("%s: the probe's adapter is still open", h)
			}
		}
	}
	if n := len(e.op.Opened()); n != 0 {
		t.Fatalf("the probe opened %d session adapters", n)
	}
}

func TestHarnessProbeRunsAgainForAVersionWithOtherSkills(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	e.probesIdle()
	e.gw.SetConfig(&corev1.Config{Skills: []*corev1.SkillConfig{{Name: "lint", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("x")}}}})
	e.waitHarnessReports(2)
	e.probesIdle()
	for _, h := range harnesses.All {
		if n := len(e.harnessReports(h)); n != 2 {
			t.Fatalf("%s: %d reports, want 2", h, n)
		}
	}
	e.waitUse(e.gw.SetConfig(&corev1.Config{Model: proto.String("m"), Skills: []*corev1.SkillConfig{{Name: "lint", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("x")}}}}))
	e.probesIdle()
	for _, h := range harnesses.All {
		if n := len(e.harnessReports(h)); n != 2 {
			t.Fatalf("%s: %d reports after a version with the same skills, want 2", h, n)
		}
	}
}

func TestHarnessProbeRunsOnceWhenTheDaemonGoesIdleAfterTurns(t *testing.T) {
	e := newEnvOnly(t, types.Capabilities{})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	e.probesIdle()
	a, _ := e.running("ses_1")
	m := e.gw.UserText("ses_1", "more")
	e.waitRefused("ses_1", m)
	a.Emit(turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m + "-2"}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	e.probesIdle()
	if n := len(e.harnessReports(harnesses.ClaudeCode)); n != 1 {
		t.Fatalf("%d reports between two turns, want 1", n)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.waitHarnessReports(2)
	e.probesIdle()
	time.Sleep(50 * time.Millisecond)
	e.probesIdle()
	for _, h := range harnesses.All {
		if n := len(e.harnessReports(h)); n != 2 {
			t.Fatalf("%s: %d reports after the daemon went idle, want 2", h, n)
		}
	}
}

func TestHarnessProbeCoalescesConcurrentTriggers(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	gate := make(chan struct{})
	var mu sync.Mutex
	opens := map[harnesses.Harness]int{}
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		mu.Lock()
		opens[a.Harness]++
		first := opens[a.Harness] == 1
		mu.Unlock()
		if first {
			<-gate
		}
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	for _, name := range []string{"a", "b", "c"} {
		e.waitUse(e.gw.SetConfig(&corev1.Config{Skills: []*corev1.SkillConfig{{Name: name, Enabled: true}}}))
	}
	e.waitUse(e.gw.SetConfig(nil))
	close(gate)
	e.waitHarnessReports(1)
	e.probesIdle()
	time.Sleep(50 * time.Millisecond)
	e.probesIdle()
	for _, h := range harnesses.All {
		if n := len(e.probesOf(h)); n != 2 {
			t.Fatalf("%s: %d probes for five triggers during one, want 2", h, n)
		}
		if n := len(e.harnessReports(h)); n != 1 {
			t.Fatalf("%s: %d reports, want 1 from the rerun", h, n)
		}
	}
}

func TestHarnessProbeAppliesOnlyTheAgentsExtensions(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	version := &corev1.Config{
		Model:          proto.String("m-version"),
		Marketplaces:   []*corev1.MarketplaceConfig{{Name: "mk", Source: "a/mk"}},
		PermissionMode: proto.String("workspace"),
		Env:            map[string]string{"A": "1"},
		McpServers:     []*corev1.MCPServerConfig{{Name: "lint", Kind: "stdio", Command: "lint", Enabled: true}},
		Plugins:        []*corev1.PluginConfig{{Name: "review@mk", Enabled: true}},
		Skills:         []*corev1.SkillConfig{{Name: "fmt", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("x")}}},
	}
	e.gw.SetConfig(version)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	e.probesIdle()
	extensions := func(c *corev1.Config) *corev1.Config {
		return &corev1.Config{Marketplaces: c.Marketplaces, Plugins: c.Plugins, Skills: c.Skills}
	}
	for _, h := range harnesses.All {
		probes := e.probesOf(h)
		if len(probes) != 1 {
			t.Fatalf("%s: %d probe adapters, want one", h, len(probes))
		}
		if a := probes[0]; !proto.Equal(a.Now, extensions(version)) || !proto.Equal(a.Last, &corev1.Config{}) {
			t.Fatalf("%s: the probe was opened with %v after %v", h, a.Now, a.Last)
		}
	}

	e.gw.OpenSession("ses_1", "")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Plugins: []*corev1.PluginConfig{{Name: "mine@mk", Enabled: true}}})
	before := len(e.op.Probes())
	next := proto.CloneOf(version)
	next.Skills[0].Files["SKILL.md"] = []byte("y")
	e.gw.SetConfig(next)
	e.waitHarnessReports(2)
	e.probesIdle()
	for _, a := range e.op.Probes()[before:] {
		if !proto.Equal(a.Now, extensions(next)) || !proto.Equal(a.Last, extensions(version)) {
			t.Fatalf("%s: the probe was opened with %v after %v", a.Harness, a.Now, a.Last)
		}
	}
}

func TestHarnessProbeFailureSendsNothing(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.probeTimeout = 50 * time.Millisecond
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		switch a.Harness {
		case harnesses.ClaudeCode:
			return errors.New("claude is not installed")
		case harnesses.Pi:
			a.SetFactsGate(make(chan struct{}))
		}
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitCodexReport()
	e.probesIdle()
	for _, h := range []harnesses.Harness{harnesses.ClaudeCode, harnesses.Pi} {
		if n := len(e.harnessReports(h)); n != 0 {
			t.Fatalf("%s: a failed probe sent %d reports", h, n)
		}
	}
	if !e.logged("the harness probe failed", "harness=claude-code") || !e.logged("the harness probe failed", "harness=pi") {
		t.Fatal("a failed probe logged no warning")
	}
}

func (e *env) waitCodexReport() {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(e.harnessReports(harnesses.Codex)) > 0 })
}

func TestHarnessProbeWhoseHarnessOpensSlowlyStillReports(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.probeTimeout = 50 * time.Millisecond
	gate := make(chan struct{})
	e.op.SetOnProbe(func(*fakeadapter.Adapter) error {
		<-gate
		return nil
	})
	e.gw.SetConfig(&corev1.Config{Skills: []*corev1.SkillConfig{{Name: "fmt", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("x")}}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	time.Sleep(300 * time.Millisecond)
	if n := len(e.harnessReports(harnesses.ClaudeCode)); n != 0 {
		t.Fatalf("%d reports before the harness was open", n)
	}
	close(gate)
	e.waitHarnessReports(1)
}

func TestHarnessProbeIsNotWork(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	gate := make(chan struct{})
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		a.SetFactsGate(gate)
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.Wait(func() bool { return len(e.op.Probes()) == len(harnesses.All) })
	quiet := make(chan bool, 1)
	e.d.post(func() { quiet <- e.d.idleNow() && len(e.d.holds()) == 0 && e.d.link.Unacked() == 0 })
	if !<-quiet {
		t.Fatal("a running probe kept the daemon from being quiet")
	}
	close(gate)
	e.waitHarnessReports(1)
	e.probesIdle()
	for _, f := range e.gw.Frames() {
		switch f.GetFrame().(type) {
		case *linkv1.DaemonFrame_Append, *linkv1.DaemonFrame_LiveReport, *linkv1.DaemonFrame_Partial, *linkv1.DaemonFrame_Progress:
			t.Fatalf("the probe sent %T", f.GetFrame())
		}
	}
}

func TestHarnessProbeWithoutSubagentsLeavesThemUnset(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		if a.Harness != harnesses.ClaudeCode {
			a.Unread("subagents", types.ErrUnsupported)
		}
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	if r := e.harnessReports(harnesses.ClaudeCode)[0]; r.Subagents == nil {
		t.Fatal("claude-code: subagents unset")
	}
	for _, h := range harnesses.All {
		if h == harnesses.ClaudeCode {
			continue
		}
		if r := e.harnessReports(h)[0]; r.Subagents != nil || r.GetCommands() == nil {
			t.Fatalf("%s: report %v, want commands and unset subagents", h, r)
		}
	}
}

func TestHarnessProbeModelEndpointIsRefused(t *testing.T) {
	up := newModelUpstream(t)
	close(up.release)
	e, file := modelEnv(t, false, up.srv.URL)
	writeCredential(t, file, "cred-1")
	e.waitHarnessReports(1)
	probes := e.probesOf(harnesses.ClaudeCode)
	m := probes[0].Launch.Model
	if m == nil || m.Session != "" || !strings.HasPrefix(m.BaseURL, e.d.tools.base+"/models/") {
		t.Fatalf("the probe's model endpoint %+v", m)
	}
	resp := modelRequest(t, m.BaseURL+"/v1/messages", m.Token)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the model route answered the probe %d", resp.StatusCode)
	}
	if auths, _, _ := up.seen(); len(auths) != 0 {
		t.Fatalf("the probe's request reached the model endpoint: %q", auths)
	}
}

func TestHarnessProbeRunsAfterSetup(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.workspace = t.TempDir()
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		dir := filepath.Join(a.Launch.WorkDir, ".claude", "commands")
		a.Says(func(facts *corev1.LiveFacts) {
			facts.Commands = &corev1.CommandList{}
			entries, _ := os.ReadDir(dir)
			for _, f := range entries {
				facts.Commands.Values = append(facts.Commands.Values, &corev1.Command{Name: strings.TrimSuffix(f.Name(), ".md")})
			}
		})
		return nil
	})
	gate := make(chan struct{})
	workspace := e.workspace
	e.setup = &fakeSetup{due: true, run: func(ctx context.Context, _ *directory.Version, _ map[string]string) error {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
		dir := filepath.Join(workspace, ".claude", "commands")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "deploy.md"), []byte("Deploy.\n"), 0o644)
	}}
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitHarnessReports(1)
	e.probesIdle()
	if cmds := e.harnessReports(harnesses.ClaudeCode)[0].GetCommands().GetValues(); len(cmds) != 0 {
		t.Fatalf("commands before setup %v", cmds)
	}
	close(gate)
	e.gw.Wait(func() bool {
		rs := e.harnessReports(harnesses.ClaudeCode)
		cmds := rs[len(rs)-1].GetCommands().GetValues()
		return len(cmds) == 1 && cmds[0].GetName() == "deploy"
	})
}

func TestHarnessProbeTriesAgainAfterOneThatTimedOut(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.probeTimeout = 50 * time.Millisecond
	var mu sync.Mutex
	opens := 0
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		if a.Harness != harnesses.ClaudeCode {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		opens++
		if opens == 1 {
			a.SetFactsGate(make(chan struct{}))
		}
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitCodexReport()
	e.probesIdle()
	if n := len(e.harnessReports(harnesses.ClaudeCode)); n != 0 {
		t.Fatalf("a probe that timed out sent %d reports", n)
	}
	if !e.logged("the harness probe failed", "harness=claude-code") {
		t.Fatal("no warning for the probe that timed out")
	}
	e.gw.SetConfig(&corev1.Config{Skills: []*corev1.SkillConfig{{Name: "fmt", Enabled: true}}})
	e.gw.Wait(func() bool { return len(e.harnessReports(harnesses.ClaudeCode)) == 1 })
}

func TestHarnessProbeReportLostWhileDisconnectedIsSentAfterWelcome(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	gate := make(chan struct{})
	e.op.SetOnProbe(func(a *fakeadapter.Adapter) error {
		if a.Harness == harnesses.ClaudeCode {
			a.SetFactsGate(gate)
		}
		return nil
	})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.waitCodexReport()
	w := e.daemonWelcomes()
	e.gw.Disconnect()
	e.gw.Wait(func() bool { return !e.d.link.Connected() })
	close(gate)
	e.gw.Wait(func() bool { return !e.probing() })
	if n := len(e.harnessReports(harnesses.ClaudeCode)); n != 0 {
		t.Fatalf("%d reports reached the gateway while disconnected", n)
	}
	e.gw.Wait(func() bool {
		if e.daemonWelcomes() > w {
			return true
		}
		e.clk.Advance(minute)
		return false
	})
	e.gw.Wait(func() bool { return len(e.harnessReports(harnesses.ClaudeCode)) == 1 })
	if n := len(e.probesOf(harnesses.ClaudeCode)); n != 1 {
		t.Fatalf("the reconnect probed again (%d probes); the report should be resent", n)
	}
}
