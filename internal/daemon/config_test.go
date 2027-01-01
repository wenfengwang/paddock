// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

// applied returns the session's session.config.applied events.
func (e *env) applied(sid string) []*linkv1.Event {
	var out []*linkv1.Event
	for _, l := range e.gw.Log() {
		if l.Type() == "session.config.applied" && l.Event.GetSessionId() == sid {
			out = append(out, l.Event)
		}
	}
	return out
}

// waitApplied waits for the session's n-th session.config.applied and
// returns it.
func (e *env) waitApplied(sid string, n int) *linkv1.Event {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(e.applied(sid)) >= n })
	return e.applied(sid)[n-1]
}

// changeJSON is one applied change as the log writes it.
func changeJSON(t *testing.T, ev *linkv1.Event, path string) string {
	t.Helper()
	for _, c := range fakegateway.Changes(ev.GetData().GetSessionConfigApplied()) {
		if c.Change == path {
			b, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
	}
	t.Fatalf("no change %s in %v", path, ev)
	return ""
}

func has(c *corev1.Config, paths ...string) bool {
	return !slices.ContainsFunc(paths, func(path string) bool { return configmerge.At(c, path) == nil })
}

func serverOf(a *fakeadapter.Adapter, name string) *corev1.MCPServerConfig {
	s, _ := configmerge.At(a.State(), "mcpServers."+name).(*corev1.MCPServerConfig)
	return s
}

func liveServers(from ...*fakeadapter.Adapter) *corev1.LiveMCPServerList {
	out := &corev1.LiveMCPServerList{}
	for _, a := range from {
		for _, s := range a.State().GetMcpServers() {
			out.Values = append(out.Values, fakeadapter.LiveServer(s))
		}
	}
	return out
}

// liveFacts are what the gateway was told last of what the session's harness runs with.
func (e *env) liveFacts(sid string) *corev1.LiveFacts {
	e.t.Helper()
	var out *corev1.LiveFacts
	e.gw.Wait(func() bool {
		for _, r := range e.gw.LiveReports() {
			if r.GetSessionId() == sid {
				out = r.GetFacts()
			}
		}
		return out != nil
	})
	return out
}

func wantLine(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("config log:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// A config apply with a failed change and with entries the harness has from
// elsewhere (262 section 7): the desired config of the version and the
// session is applied, a failed change is recorded with its error and is not
// in last_applied, the next apply tries it again, entries from elsewhere and
// unmanaged env keys are never touched, and an entry the next version lacks
// is removed.
func TestConfigApplyWithFailuresAndEntriesFromElsewhere(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-agent"), Env: map[string]string{"A": "1"},
		McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github", Enabled: true}},
		Plugins:    []*corev1.PluginConfig{{Name: "formatter", Enabled: true}},
		Skills:     []*corev1.SkillConfig{{Name: "review", Enabled: true}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		a.Refuse("speed", types.ErrUnsupported)
		s := a.State()
		s.Skills = []*corev1.SkillConfig{{Name: "builtin", Enabled: true}}
		a.SetState(s)
	}
	e.gw.OpenSession("ses_1", "")
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Speed: proto.String("fast")})
	m := e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	c := a.NextCall(t)
	if c.Method != "StartTurn" || !slices.Equal(c.IDs(), []string{m}) {
		t.Fatalf("call %s %v", c.Method, c.IDs())
	}
	// The apply ran before the turn started.
	ev := e.waitApplied("ses_1", 1)
	wantLine(t, e.configLog("ses_1"),
		"session.config.applied version=2 model:added speed:added! env:added mcpServers.github:added plugins.formatter:added skills.review:added")
	if ev.Cause != nil || ev.GetActor().GetKind() != "system" || ev.ThreadId != nil {
		t.Fatalf("applied at open: cause %v actor %v thread %v", ev.Cause, ev.GetActor(), ev.ThreadId)
	}
	if got := changeJSON(t, ev, "model"); got != `{"change":"model","from":null,"to":"m-agent","action":"added"}` {
		t.Fatalf("model change %s", got)
	}
	if got := changeJSON(t, ev, "speed"); !strings.Contains(got, `"from":null,"to":"fast","action":"added","error":"`) {
		t.Fatalf("speed change %s", got)
	}
	if got := changeJSON(t, ev, "env"); got != `{"change":"env","from":{"A":null},"to":{"A":"1"},"action":"added"}` {
		t.Fatalf("env change %s", got)
	}
	if b, _ := corejson.Marshal(ev.GetData().GetSessionConfigApplied()); !strings.Contains(string(b), `"mcpServers.github":null`) ||
		!strings.Contains(string(b), `"mcpServers":[{"name":"github","kind":"http","command":"","args":null,"env":null,"url":"https://mcp.example.com/github","headers":null,"enabled":true}]`) {
		t.Fatalf("applied %s", b)
	}
	st := a.State()
	if st.GetModel() != "m-agent" || st.Env["A"] != "1" || !has(st, "mcpServers.github", "plugins.formatter", "skills.review") {
		t.Fatalf("the harness runs with %v", st)
	}
	if st.Env["PATH"] != "/usr/bin" || st.GetSpeed() != "standard" || !has(st, "mcpServers.fs", "plugins.p", "skills.builtin") {
		t.Fatalf("the harness's own entries changed: %v", st)
	}
	e.settle()
	last := e.gw.LastApplied("ses_1")
	if last.GetModel() != "m-agent" || last.Speed != nil || last.GetEnv()["A"] != "1" || len(last.GetSkills()) != 1 {
		t.Fatalf("last_applied %v", last)
	}

	// The next version drops the skill and env A and sets env B. The apply
	// runs during the turn, with the version's cause, and tries the failed
	// change again.
	c.Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	next := e.gw.SetConfig(&corev1.Config{Model: proto.String("m-agent"), Env: map[string]string{"B": "2"},
		McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github", Enabled: true}},
		Plugins:    []*corev1.PluginConfig{{Name: "formatter", Enabled: true}}})
	ev = e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=3 speed:changed! env:changed skills.review:removed")
	if ev.GetCause() != next.GetCause() || ev.GetData().GetSessionConfigApplied().GetCommit() != next.GetLive().GetCommit() {
		t.Fatalf("applied %v, want the version %v", ev, next)
	}
	if got := changeJSON(t, ev, "env"); got != `{"change":"env","from":{"A":"1","B":null},"to":{"A":null,"B":"2"},"action":"changed"}` {
		t.Fatalf("env change %s", got)
	}
	st = a.State()
	if _, ok := st.Env["A"]; ok || st.Env["B"] != "2" || st.Env["PATH"] != "/usr/bin" {
		t.Fatalf("env %v", st.Env)
	}
	if !has(st, "skills.builtin") || has(st, "skills.review") {
		t.Fatalf("skills %v", st.Skills)
	}
	if a.Stops() != 0 || a.Closed() {
		t.Fatal("the apply disturbed the running turn")
	}

	// Once the setter works, the next apply fixes the failed change.
	a.Refuse("speed", nil)
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Speed: proto.String("fast")})
	e.waitApplied("ses_1", 3)
	wantLine(t, e.configLog("ses_1")[2:], "session.config.applied version=3 speed:changed")
	e.settle()
	if got := e.gw.LastApplied("ses_1").GetSpeed(); got != "fast" {
		t.Fatalf("last_applied speed %q", got)
	}
}

// A conversation reopened by a new daemon process starts on the harness's
// defaults; the apply at open sets it back, and removes an entry that a
// version dropped while the daemon was down, but not the harness's own.
func TestConfigAppliedAtReopen(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-agent"),
		Skills: []*corev1.SkillConfig{{Name: "review", Enabled: true}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 model:added skills.review:added")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	e.settle()

	// While no daemon runs, the next version drops the skill.
	e.stop()
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-agent")})
	e.op.OnOpen = func(a *fakeadapter.Adapter) {
		// The reopened harness runs its default model and still has the
		// skill on its disk, next to a built-in one.
		s := a.State()
		s.Skills = []*corev1.SkillConfig{{Name: "review", Enabled: true}, {Name: "builtin", Enabled: true}}
		a.SetState(s)
	}
	e.boot(linkv1.Start_START_RESTART)
	m := e.gw.UserText("ses_1", "again")
	b := e.op.Next(t)
	if b.Opts.Conversation == nil || *b.Opts.Conversation != "hs_1" {
		t.Fatalf("reopened without the harness session id: %v", b.Opts.Conversation)
	}
	c := b.NextCall(t)
	if !slices.Equal(c.IDs(), []string{m}) {
		t.Fatalf("StartTurn %v", c.IDs())
	}
	ev := e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=3 skills.review:removed")
	if ev.Cause != nil {
		t.Fatalf("the apply at open has cause %q", ev.GetCause())
	}
	if st := b.State(); st.GetModel() != "m-agent" || !has(st, "skills.builtin") || has(st, "skills.review") {
		t.Fatalf("state %v", st)
	}
}

// TestAChangeWaitsForANewProcessUntilNothingRuns: it is taken during a running turn without stopping it, and the log says
// so then. The new process starts on the same conversation once the turn is over.
func TestAChangeWaitsForANewProcessUntilNothingRuns(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	a.NeedsNew("model")
	cause := e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
	ev := e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=1 model:changed")
	if ev.GetCause() != cause {
		t.Fatalf("cause %q, want %q", ev.GetCause(), cause)
	}
	// A message during the turn is still delivered.
	m2 := e.gw.UserText("ses_1", "more")
	if d := a.NextCall(t); d.Method != "Deliver" || !slices.Equal(d.IDs(), []string{m2}) {
		t.Fatalf("call %s %v", d.Method, d.IDs())
	} else {
		d.Return(nil)
	}
	e.settle()
	if a.Stops() != 0 || a.Closed() || len(e.op.Opened()) != 1 || a.State().GetModel() != "fake-model" {
		t.Fatalf("the change did not wait: stops %d closed %v opened %d model %s", a.Stops(), a.Closed(), len(e.op.Opened()), a.State().GetModel())
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	b := e.op.Next(t)
	if !a.Closed() || deref(b.Opts.Conversation) != "hs_1" || b.State().GetModel() != "m-new" {
		t.Fatalf("after the turn: closed %v, conversation %q, model %s", a.Closed(), deref(b.Opts.Conversation), b.State().GetModel())
	}
	// Nothing differs any more, so the next apply changes nothing.
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
	e.waitApplied("ses_1", 3)
	wantLine(t, e.configLog("ses_1")[2:], "session.config.applied version=1")
}

// The model is applied before the effort and the speed, which are read
// again after a model change and compared on the new model: an effort the
// new model does not offer is a failed change, and the harness keeps none.
func TestEffortAndSpeedFollowTheModel(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m-big"), Effort: proto.String("max"), Speed: proto.String("fast")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Offer("m-small", "low", "medium") }
	a, _ := e.running("ses_1")
	ev := e.waitApplied("ses_1", 1)
	wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 model:added effort:added speed:added")
	if got := changeJSON(t, ev, "speed"); got != `{"change":"speed","from":null,"to":"fast","action":"added"}` {
		t.Fatalf("speed change %s", got)
	}
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-small")})
	ev = e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=2 model:changed effort:added!")
	if got := changeJSON(t, ev, "effort"); !strings.Contains(got, `"from":null,"to":"max","action":"added","error":"`) {
		t.Fatalf("effort change %s", got)
	}
	if st := a.State(); st.GetModel() != "m-small" || st.Effort != nil || st.GetSpeed() != "fast" {
		t.Fatalf("state %v", st)
	}
	e.settle()
	if last := e.gw.LastApplied("ses_1"); last.GetModel() != "m-small" || last.GetEffort() != "max" || last.GetSpeed() != "fast" {
		t.Fatalf("last_applied %v", last)
	}
}

func TestASessionsConfigIsTheVersionsWithItsOwnOnTop(t *testing.T) {
	version := &corev1.Config{Model: proto.String("v"), PermissionMode: proto.String("workspace"), Env: map[string]string{"A": "v", "B": "v"},
		Skills: []*corev1.SkillConfig{{Name: "s", Enabled: true}, {Name: "u", Enabled: true}}}
	v := &directory.Version{Config: version}
	got := (&Daemon{}).config(&session{state: &linkv1.SessionState{Config: fakegateway.Layer(&corev1.Config{PermissionMode: proto.String("auto"), Env: map[string]string{"B": "s", "C": "s"},
		Skills: []*corev1.SkillConfig{{Name: "s", Enabled: false}}, AskUserTimeout: proto.Int64(60)})}}, v)
	b, _ := json.Marshal(map[string]any{"model": got.GetModel(), "perm": got.GetPermissionMode(), "env": got.GetEnv(),
		"skills": []any{got.GetSkills()[0].GetName(), got.GetSkills()[0].GetEnabled(), got.GetSkills()[1].GetName()}})
	if string(b) != `{"env":{"A":"v","B":"s","C":"s"},"model":"v","perm":"auto","skills":["s",false,"u"]}` || got.AskUserTimeout != nil {
		t.Fatalf("desired %s", b)
	}
	if !version.GetSkills()[0].GetEnabled() || version.GetEnv()["B"] != "v" {
		t.Fatal("the merge changed the version's config")
	}
}

// A turn waits for the apply at open; versions that go live during an apply
// make one more apply afterwards, with the latest one and its cause.
func TestApplyHoldsTurnAndRunsOnceMoreAfterAChange(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	gate := make(chan struct{})
	e.op.SetGate(gate)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "hello")
	<-e.op.Started
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	last := e.gw.SetConfig(&corev1.Config{Model: proto.String("m3")})
	e.waitUse(last)
	close(gate)
	a := e.op.Next(t)
	c := a.NextCall(t)
	if !slices.Equal(c.IDs(), []string{m}) {
		t.Fatalf("StartTurn %v", c.IDs())
	}
	ev := e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1"), "session.config.applied version=2 model:added", "session.config.applied version=4 model:changed")
	if ev.GetCause() != last.GetCause() {
		t.Fatalf("cause %q, want %q", ev.GetCause(), last.GetCause())
	}
	if a.Now.GetModel() != "m1" || len(a.Sets()) == 0 || a.Sets()[0].GetModel() != "m3" || a.State().GetModel() != "m3" {
		t.Fatalf("the harness was opened with %v and given %v", a.Now, a.Sets())
	}
}

// A version that goes live while the link is down is in the next Welcome,
// which runs the apply for an open adapter, with no cause.
func TestReconnectAppliesAVersionLostWhileDown(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m1")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)
	e.settle()

	w := e.daemonWelcomes()
	e.gw.Disconnect()
	e.gw.Wait(func() bool { return !e.gw.Connected() })
	e.gw.SetConfig(&corev1.Config{Model: proto.String("m2")})
	e.gw.Wait(func() bool {
		if e.daemonWelcomes() > w {
			return true
		}
		e.clk.Advance(minute)
		return false
	})
	ev := e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=3 model:changed")
	if ev.Cause != nil {
		t.Fatalf("cause %q", ev.GetCause())
	}
	if a.State().GetModel() != "m2" {
		t.Fatalf("the harness runs with %v", a.State())
	}

	// A reconnect that changes nothing runs no apply.
	e.reconnect()
	e.settle()
	if n := len(e.applied("ses_1")); n != 2 {
		t.Fatalf("%d applies", n)
	}
}

// A Welcome whose last_applied lacks an apply not yet acknowledged keeps the
// daemon's copy, so a version that later drops the entry removes it.
func TestWelcomeKeepsTheDaemonsLastApplied(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	al := e.gw.SetConfig(&corev1.Config{Skills: []*corev1.SkillConfig{{Name: "x", Enabled: true}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)
	e.settle()

	// The gateway's state as if the applied frame had not reached it.
	done := make(chan struct{})
	e.d.post(func() {
		st := proto.Clone(e.d.sessions["ses_1"].state).(*linkv1.SessionState)
		st.LastApplied = nil
		st.Queued = nil
		e.d.welcome(link.Welcome{Welcome: &linkv1.Welcome{AgentLive: al}, Sessions: []*linkv1.SessionState{st}})
		close(done)
	})
	<-done
	e.gw.SetConfig(&corev1.Config{})
	e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=3 skills.x:removed")
	if has(a.State(), "skills.x") {
		t.Fatalf("skills %v", a.State().GetSkills())
	}
}

// TestWhatRunsIsToldWhileTheHarnessTakesSettings: however long it takes them.
func TestWhatRunsIsToldWhileTheHarnessTakesSettings(t *testing.T) {
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)
	gate := make(chan struct{})
	a.SetSetGate(gate)
	defer close(gate)
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Model: proto.String("m-new")})
	e.gw.Wait(func() bool { return len(a.Sets()) == 1 })
	a.Emit(background("k1", "c1")...)
	e.waitWork("ses_1", func(w *corev1.LiveWork) bool { return len(w.Threads) == 2 && len(w.Tasks) == 1 })
}

func TestMCPEntryReferencesAPlainSecret(t *testing.T) {
	t.Setenv("PLAIN_TOKEN", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"PLAIN_TOKEN","value":"real-plain","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: "http", Url: "https://mcp.example.com/docs",
		Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer ${secrets.PLAIN_TOKEN}"}}, Enabled: true}}}
	e.gw.SetConfig(agent)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	ev := e.waitApplied("ses_1", 1)
	if h := serverOf(a, "docs").GetHeaders().GetValues(); h["Authorization"] != "Bearer real-plain" {
		t.Fatalf("headers the harness got %v", h)
	}
	if got := changeJSON(t, ev, "mcpServers.docs"); strings.Contains(got, "real-plain") {
		t.Fatalf("mcp change %s", got)
	}
}

func TestAServerWhoseSecretMakesItsAddressUnsafeIsRefused(t *testing.T) {
	t.Setenv("DOCS", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"DOCS","value":"http://docs.example.com","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	servers := func(names ...string) *corev1.Config {
		c := &corev1.Config{}
		for _, name := range names {
			c.McpServers = append(c.McpServers, &corev1.MCPServerConfig{Name: name, Kind: "http", Url: "${secrets.DOCS}/mcp", Enabled: true})
		}
		return c
	}
	e.gw.SetConfig(servers("at-start"))
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	applied := map[string]*linkv1.Event{"at-start": e.waitApplied("ses_1", 1)}
	e.gw.SetConfig(servers("at-start", "later"))
	applied["later"] = e.waitApplied("ses_1", 2)
	for name, ev := range applied {
		if got := changeJSON(t, ev, "mcpServers."+name); !strings.Contains(got, "its url must be an https URL") || strings.Contains(got, "example.com") {
			t.Errorf("applied %s", got)
		}
		if serverOf(a, name) != nil {
			t.Errorf("the harness has %s", serverOf(a, name))
		}
	}
}

func TestMCPEntriesHoldSecretValues(t *testing.T) {
	t.Setenv("DEPLOY_TOKEN", "")
	t.Setenv("MIRROR_TOKEN", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[`+
		`{"name":"DEPLOY_TOKEN","value":"real-deploy","hosts":[{"host":"mcp.example.com","header":"Authorization","auth":"bearer","injected":false}]},`+
		`{"name":"MIRROR_TOKEN","value":"paddock-placeholder-MIRROR_TOKEN","hosts":[{"host":"mirror.example.com","header":"Authorization","auth":"bearer","injected":true}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mcp := func(env map[string]string) *corev1.Config {
		return &corev1.Config{Env: env, McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github",
			Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer paddock-placeholder-DEPLOY_TOKEN", "X-Mirror": "paddock-placeholder-MIRROR_TOKEN"}},
			Enabled: true}}}
	}
	e.gw.SetConfig(mcp(nil))
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	a := e.op.Next(t)
	ev := e.waitApplied("ses_1", 1)
	if h := serverOf(a, "github").GetHeaders().GetValues(); h["Authorization"] != "Bearer real-deploy" || h["X-Mirror"] != "paddock-placeholder-MIRROR_TOKEN" {
		t.Fatalf("headers the harness got %v", h)
	}
	if got := changeJSON(t, ev, "mcpServers.github"); strings.Contains(got, "real-deploy") || !strings.Contains(got, `"Authorization":"Bearer paddock-placeholder-DEPLOY_TOKEN"`) {
		t.Fatalf("mcp change %s", got)
	}
	for _, m := range e.liveFacts("ses_1").GetMcpServers().GetValues() {
		if m.GetName() == "github" && m.GetHeaders().GetValues()["Authorization"] != secretenv.Redacted {
			t.Fatalf("the live facts have %v", m)
		}
	}

	if c := a.NextCall(t); c.Method != "StartTurn" {
		t.Fatalf("call %s", c.Method)
	} else {
		c.Return(nil)
	}
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser), on(types.MainThreadID, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: liveServers(a)}}))
	e.gw.WaitLog("ses_1", "session.harness.changed main")
	for _, l := range e.gw.Log() {
		if l.Type() != "session.harness.changed" {
			continue
		}
		b, err := corejson.Marshal(l.Event.GetData().GetSessionHarnessChanged())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "real-deploy") || !strings.Contains(string(b), `"Authorization":"[redacted]"`) {
			t.Fatalf("harness change %s", b)
		}
	}

	e.gw.SetConfig(mcp(map[string]string{"B": "2"}))
	e.waitApplied("ses_1", 2)
	wantLine(t, e.configLog("ses_1")[1:], "session.config.applied version=3 env:added")
}

func TestMCPEntriesMaskReplacedValues(t *testing.T) {
	t.Setenv("DEPLOY_TOKEN", "")
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[`+
			`{"name":"DEPLOY_TOKEN","value":"`+value+`","hosts":[{"host":"mcp.example.com","header":"Authorization","auth":"bearer","injected":false}]}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mcp := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github",
		Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer paddock-placeholder-DEPLOY_TOKEN"}}, Enabled: true}}}
	write("real-deploy-1")
	e.gw.SetConfig(mcp)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)

	write("real-deploy-2")
	e.running("ses_2")
	e.waitApplied("ses_2", 1)

	a.Refuse("mcpServers.github", errors.New("rejected Bearer real-deploy-2"))
	e.gw.SetConfig(mcp)
	ev := e.waitApplied("ses_1", 2)
	got := changeJSON(t, ev, "mcpServers.github")
	if strings.Contains(got, "real-deploy") || !strings.Contains(got, `"from":{`) || !strings.Contains(got, "rejected [redacted]") {
		t.Fatalf("mcp change %s", got)
	}
}

// The MCP servers the harness reports, such as the tool server with the
// daemon's bearer token, reach events and query answers with every header
// and env value redacted and their names kept (265 section 4.7).
func TestHarnessMCPServersRedacted(t *testing.T) {
	const token = "tool-token-0123456789abcdef"
	e := newEnv(t, fakeadapter.AllCaps)
	a, _ := e.running("ses_1")
	servers := func() *corev1.LiveMCPServerList {
		return &corev1.LiveMCPServerList{Values: []*corev1.LiveMCPServer{{Name: ToolServerName, State: "loaded", Kind: proto.String("http"), Url: proto.String("http://u:" + token + "@127.0.0.1:4000/mcp?key=" + token + "&flag"),
			Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer " + token}}, Env: &corev1.StringMap{Values: map[string]string{"API_KEY": token}}, Error: proto.String("connect: 401 for Bearer " + token)}}}
	}
	told := servers()
	a.Says(func(f *corev1.LiveFacts) { f.McpServers = told })
	a.Emit(on(types.MainThreadID, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: servers()}}))
	e.gw.WaitLog("ses_1", "session.harness.changed main")
	for _, l := range e.gw.Log() {
		b, err := corejson.Marshal(l.Event)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), token) {
			t.Fatalf("%s holds the token: %s", l.Type(), b)
		}
		if l.Type() == "session.harness.changed" && (!strings.Contains(string(b), `"name":"`+ToolServerName+`"`) ||
			!strings.Contains(string(b), `"Authorization":"[redacted]"`) || !strings.Contains(string(b), `"API_KEY":"[redacted]"`) ||
			!strings.Contains(string(b), `"url":"http://[redacted]@127.0.0.1:4000/mcp?key=[redacted]`) || !strings.Contains(string(b), `connect: 401 for [redacted]`)) {
			t.Fatalf("harness change %s", b)
		}
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	var facts *corev1.LiveFacts
	e.gw.Wait(func() bool {
		facts = e.liveFacts("ses_1")
		return len(facts.GetMcpServers().GetValues()) == 1 && facts.McpServers.Values[0].GetName() == ToolServerName
	})
	m := facts.McpServers.Values[0]
	if strings.Contains(facts.String(), token) || m.GetHeaders().GetValues()["Authorization"] != secretenv.Redacted || m.GetEnv().GetValues()["API_KEY"] != secretenv.Redacted {
		t.Fatalf("the live facts are %v", facts)
	}
	if !proto.Equal(told, servers()) {
		t.Fatalf("the harness's own record became %v", told)
	}
}

// A failed MCP server change hides the tool server's token and the server's
// header values in its error, and its from shows the harness's server
// redacted.
func TestMCPChangeRedactsFromAndError(t *testing.T) {
	const old = "harness-header-0123456789"
	tok := ToolToken([]byte("tool-key"), "ses_1")
	e := toolEnv(t)
	mcp := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "github", Kind: "http", Url: "https://mcp.example.com/github", Enabled: true}}}
	e.gw.SetConfig(mcp)
	a, _ := e.running("ses_1")
	e.waitApplied("ses_1", 1)

	st := a.State()
	for _, s := range st.McpServers {
		if s.Name == "github" {
			s.Url, s.Headers = "https://u:"+old+"@mcp.example.com/github?key="+old, &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer " + old}}
		}
	}
	a.SetState(st)
	a.Refuse("mcpServers.github", fmt.Errorf("rejected Bearer %s for %s", old, tok))
	e.gw.SetConfig(mcp)
	got := changeJSON(t, e.waitApplied("ses_1", 2), "mcpServers.github")
	if strings.Contains(got, old) || strings.Contains(got, tok) || !strings.Contains(got, `"from":{`) ||
		!strings.Contains(got, `"Authorization":"[redacted]"`) || !strings.Contains(got, `"url":"https://[redacted]@mcp.example.com/github?key=[redacted]"`) ||
		!strings.Contains(got, "rejected [redacted] for [redacted]") {
		t.Fatalf("mcp change %s", got)
	}
	for _, l := range e.gw.Log() {
		b, err := corejson.Marshal(l.Event)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), old) || strings.Contains(string(b), tok) {
			t.Fatalf("%s holds a header value or the token: %s", l.Type(), b)
		}
	}
}

func TestASecretsOldAndNewValueAreToldNowhere(t *testing.T) {
	t.Setenv("DEPLOY_TOKEN", "")
	t.Setenv("DB_PASSWORD", "")
	e := newStatusEnv(t)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	write := func(which string) {
		t.Helper()
		if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"DEPLOY_TOKEN","value":"`+which+`-deploy","hosts":[]},`+
			`{"name":"DB_PASSWORD","value":"`+which+`-password","hosts":[]}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config := func(note string) *corev1.Config {
		return &corev1.Config{Env: map[string]string{"NOTE": note, "DEPLOY_TOKEN": "the config's own"}, McpServers: []*corev1.MCPServerConfig{
			{Name: "docs", Kind: "http", Url: "https://mcp.example.com/docs", Enabled: true,
				Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "Bearer ${secrets.DEPLOY_TOKEN}"}}},
			{Name: "db", Kind: "stdio", Command: "db-server", Enabled: true, Env: &corev1.StringMap{Values: map[string]string{"PASSWORD": "${secrets.DB_PASSWORD}"}}},
		}}
	}
	write("old")
	e.gw.SetConfig(config("first"))
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	st := a.State()
	st.Env["DEPLOY_TOKEN"] = "old-deploy"
	a.SetState(st)
	failure := "rejected Bearer old-deploy and old-password, new-deploy and new-password"
	a.Refuse("mcpServers", errors.New(failure))
	a.Refuse("env", errors.New(failure))
	write("new")
	e.gw.OpenSession("ses_2", "")
	e.gw.UserText("ses_2", "hello")
	other := e.op.Next(t)
	other.NextCall(t).Return(nil)
	e.gw.SetConfig(config("second"))
	e.waitApplied("ses_1", 2)
	e.gw.SetConfig(config("third"))
	ev := e.waitApplied("ses_1", 3)
	for _, path := range []string{"env", "mcpServers.docs", "mcpServers.db"} {
		if got := changeJSON(t, ev, path); !strings.Contains(got, `"error":"rejected [redacted] and `) {
			t.Errorf("the change is %s", got)
		}
	}
	if had := ev.GetData().GetSessionConfigApplied().GetHad()["env"].GetStructValue().GetFields(); had["DEPLOY_TOKEN"].GetKind() == nil || had["DEPLOY_TOKEN"].GetStringValue() != "" {
		t.Errorf("the harness had %v", had)
	}
	a.Emit(on(types.MainThreadID, &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: liveServers(a, other)}}), on(types.MainThreadID, &corev1.SessionErrorRaisedData{Type: "harness_failed", Message: failure, Retrying: true}))
	e.gw.WaitLog("ses_1", "session.error.raised main")
	e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"running"`})

	var told []string
	for _, f := range e.gw.Frames() {
		told = append(told, f.String())
	}
	files, err := filepath.Glob(filepath.Join(e.userHome, ".paddock", "status", "*"))
	more, _ := filepath.Glob(filepath.Join(e.userHome, ".paddock", "status", "sessions", "*"))
	if err != nil || len(files) == 0 || len(more) == 0 {
		t.Fatalf("the status files are %v and %v: %v", files, more, err)
	}
	for _, name := range append(files, more...) {
		if b, err := os.ReadFile(name); err == nil {
			told = append(told, string(b))
		}
	}
	for _, value := range []string{"old-deploy", "new-deploy", "old-password", "new-password"} {
		for _, text := range told {
			if strings.Contains(text, value) {
				t.Errorf("%s is told in %s", value, text)
			}
		}
		if e.logged(value) {
			t.Errorf("%s is in the daemon's log", value)
		}
	}
}

func TestWhatTheHarnessRefusesIsToldAsLongAsItStands(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	config := &corev1.Config{Model: proto.String("m"), Plugins: []*corev1.PluginConfig{{Name: "fmt", Enabled: true}}}
	e.op.OnOpen = func(a *fakeadapter.Adapter) { a.Refuse("plugins.fmt", errBoom) }
	e.gw.SetConfig(config)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.settle()
	applied := func(n int, had string, refused ...string) {
		t.Helper()
		got := e.waitApplied("ses_1", n).GetData().GetSessionConfigApplied()
		if fmt.Sprint(slices.Sorted(maps.Keys(got.GetHad()))) != had || !slices.Equal(slices.Sorted(maps.Keys(got.GetRefused())), refused) {
			t.Fatalf("applied %v, want a change of %s and %v refused", got, had, refused)
		}
	}
	applied(1, "[model plugins.fmt]", "plugins.fmt")
	st := a.State()
	st.Model = proto.String("the harness's own")
	a.SetState(st)
	e.gw.UserText("ses_1", "again")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	applied(2, "[model plugins.fmt]", "plugins.fmt")
	if got := e.gw.LastApplied("ses_1"); got.GetModel() != "m" || len(got.GetPlugins()) != 0 {
		t.Fatalf("the harness has %v", got)
	}
	a.Refuse("plugins.fmt", nil)
	e.gw.SetConfig(config)
	applied(3, "[plugins.fmt]")
}

func TestAnEntryThatTheHarnessWouldNotGiveUpIsRemovedLater(t *testing.T) {
	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.gw.SetConfig(&corev1.Config{Env: map[string]string{"A": "1"}, Plugins: []*corev1.PluginConfig{{Name: "fmt", Enabled: true}}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	a.Refuse("env", errBoom)
	a.Refuse("plugins", errBoom)
	e.gw.SetConfig(&corev1.Config{})
	refused := e.waitApplied("ses_1", 2).GetData().GetSessionConfigApplied().GetRefused()
	if !maps.Equal(refused, map[string]string{"env": "boom", "plugins.fmt": "boom"}) {
		t.Fatalf("refused %v", refused)
	}
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.UserText("ses_1", "it goes on")
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser))
	a.Refuse("env", nil)
	a.Refuse("plugins", nil)
	e.gw.SetConfig(&corev1.Config{})
	e.waitApplied("ses_1", 3)
	wantLine(t, e.configLog("ses_1")[2:], "session.config.applied version=4 env:removed plugins.fmt:removed")
	if st := a.State(); st.Env["A"] != "" || has(st, "plugins.fmt") {
		t.Fatalf("the harness has %v", st)
	}
}
