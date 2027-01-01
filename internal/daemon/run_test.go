// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type runEnv struct {
	t       *testing.T
	paths   Paths
	gw      *fakegateway.Gateway
	op      *fakeadapter.Opener
	user    *account.User
	clock   clock.Clock
	addr    string
	real    bool
	mu      sync.Mutex
	opened  []harnesses.Launch
	opening func()
	restart chan os.Signal
	cancel  context.CancelFunc
	errc    chan error

	functions Functions
}

func newRunEnv(t *testing.T) *runEnv {
	e := &runEnv{t: t, user: account.Current(), paths: Paths{Root: t.TempDir()}, gw: fakegateway.New(t, agentID), op: fakeadapter.NewOpener(fakeadapter.AllCaps)}
	e.gw.SetDirectory(map[string]string{"paddock.yaml": "config: {}\n"})
	e.paths.Socket, e.addr = filepath.Join(shortDir(t), "paddockd.sock"), porttest.Addr(t)
	return e
}

func shortDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "pdk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func (e *runEnv) open(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
	if !o.Probe {
		e.mu.Lock()
		e.opened = append(e.opened, l)
		e.mu.Unlock()
		if e.opening != nil {
			e.opening()
		}
		if e.real {
			return harnesses.Open(ctx, h, l, o, now, last)
		}
	}
	return e.op.Open(ctx, h, l, o, now, last)
}

func (e *runEnv) launches() []harnesses.Launch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]harnesses.Launch(nil), e.opened...)
}

func (e *runEnv) boot(start linkv1.Start, previous string) {
	e.t.Helper()
	e.stop()
	hellos := len(e.gw.Hellos())
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.errc, e.restart = cancel, make(chan error, 1), make(chan os.Signal, 1)
	self, err := os.Executable()
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := RunConfig{Paths: e.paths, ToolAddr: e.addr, Restart: e.restart, Binary: self,
		Config: Config{AgentID: agentID, Version: "0.1.0", ModelCredential: testCredential{token: func() string { return "sandbox-credential" }}, Start: start, PreviousVersion: previous,
			Gateway: e.gw.Client(), Open: e.open, User: e.user, Functions: e.functions, Clock: e.clock, Log: slog.New(slog.NewTextHandler(testOut(), nil))}}
	go func() { e.errc <- Run(ctx, cfg) }()
	e.t.Cleanup(e.stop)
	e.gw.Wait(func() bool { return len(e.gw.Hellos()) > hellos || len(e.errc) > 0 })
	if len(e.gw.Hellos()) == hellos {
		e.cancel = nil
		e.t.Fatalf("the daemon did not start: %v", <-e.errc)
	}
}

func (e *runEnv) stop() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	<-e.errc
	e.cancel = nil
	e.gw.Retire(e.hello().GetInstanceId())
}

func (e *runEnv) hello() *linkv1.Hello {
	h := e.gw.Hellos()
	return h[len(h)-1]
}

func TestRunStartReasons(t *testing.T) {
	for _, c := range []struct {
		start    linkv1.Start
		previous string
	}{
		{linkv1.Start_START_FIRST_BOOT, ""},
		{linkv1.Start_START_REBOOT, ""},
		{linkv1.Start_START_CRASH, ""},
		{linkv1.Start_START_RESTART, ""},
		{linkv1.Start_START_UPDATE, "0.0.9"},
	} {
		t.Run(c.start.String(), func(t *testing.T) {
			e := newRunEnv(t)
			e.boot(c.start, "0.0.9")
			h := e.hello()
			if h.GetStart() != c.start || h.GetPreviousVersion() != c.previous || h.GetAgentId() != agentID || h.GetDaemonVersion() != "0.1.0" {
				t.Errorf("Hello = %v, want start %s and previous version %q", h, c.start, c.previous)
			}
		})
	}
}

func TestRunSetsUpTheSandboxOnce(t *testing.T) {
	e := newRunEnv(t)
	files := map[string]string{
		"paddock.yaml": "environment:\n  setup: setup.sh\nconfig:\n  env:\n    FROM_AGENT: agent\n",
		"setup.sh":     "echo \"$FROM_AGENT\" >> setup.log\n",
	}
	first := e.gw.SetDirectory(files)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.gw.Wait(func() bool { return len(e.logged("agent.setup.")) == 1 })
	ev := e.logged("agent.setup.")[0]
	if d := ev.GetData().GetAgentSetupCompleted(); d.GetCommit() != first || d.GetDurationMs() < 0 {
		t.Errorf("event %v", ev)
	}
	next := e.gw.Commit("Another script", map[string]string{"setup.sh": "echo again >> setup.log\n"})
	e.boot(linkv1.Start_START_RESTART, "")
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	e.gw.Wait(func() bool { return len(e.logged("session.config.applied")) == 1 })
	if got := e.logged("session.config.applied")[0].GetData().GetSessionConfigApplied().GetCommit(); got != next {
		t.Errorf("the session runs %s, want %s", got, next)
	}
	data, err := os.ReadFile(filepath.Join(e.paths.Workspace(), "setup.log"))
	if err != nil || string(data) != "agent\n" || len(e.logged("agent.setup.")) != 1 {
		t.Errorf("setup.log = %q, %v; want one run of the first version's script with the agent's env", data, err)
	}
}

func (e *runEnv) logged(prefix string) []*linkv1.Event {
	var out []*linkv1.Event
	for _, l := range e.gw.Log() {
		if strings.HasPrefix(l.Type(), prefix) {
			out = append(out, l.Event)
		}
	}
	return out
}

func TestRunLaunchesWithTheModelEndpoint(t *testing.T) {
	e := newRunEnv(t)
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{
		"claude-code": {BaseUrl: "http://models.local/anthropic", Models: map[string]*linkv1.ModelInfo{"claude-opus-5-5": {Efforts: []string{"low"}, Fast: true}}},
		"native": {BaseUrl: "http://models.local/native", ProviderModels: []string{"acme/example"},
			Models: map[string]*linkv1.ModelInfo{"acme/example": {Protocol: "openai", Efforts: []string{"high"}, ContextWindow: 8192}}},
		"pi": {BaseUrl: "http://models.local/pi", ProviderProtocols: map[string]string{"acme": "openai"},
			Models: map[string]*linkv1.ModelInfo{"claude-sonnet-5-5": {Protocol: "anthropic", Efforts: []string{"low", "max"}, ContextWindow: 1_000_000, MaxInputTokens: 900_000, MaxOutputTokens: 128_000}}},
	})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.gw.OpenHarnessSession("ses_1", "claude-code", "")
	e.gw.OpenHarnessSession("ses_2", "pi", "")
	e.gw.OpenHarnessSession("ses_3", "codex", "")
	e.gw.OpenHarnessSession("ses_4", "native", "")
	model, mode := "acme/example", "bypass"
	e.gw.SetSessionSettings("ses_4", &corev1.Config{Model: &model, PermissionMode: &mode})
	for _, s := range []string{"ses_1", "ses_2", "ses_3", "ses_4"} {
		e.gw.UserText(s, "hello")
	}
	e.gw.Wait(func() bool { return len(e.launches()) == 4 })
	key, err := toolKey(e.paths.ToolKey())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]*adapter.ModelEndpoint{
		"ses_1": {BaseURL: "http://" + e.addr + "/models/ses_1", Token: ToolToken(key, "ses_1"),
			Models: map[string]adapter.ModelInfo{"claude-opus-5-5": {Efforts: []types.Effort{types.EffortLow}, Fast: true}}},
		"ses_2": {BaseURL: "http://" + e.addr + "/models/ses_2", Token: ToolToken(key, "ses_2"), ProviderProtocols: map[string]string{"acme": "openai"},
			Models: map[string]adapter.ModelInfo{"claude-sonnet-5-5": {Protocol: "anthropic", Efforts: []types.Effort{types.EffortLow, types.EffortMax}, ContextWindow: 1_000_000, MaxInputTokens: 900_000, MaxOutputTokens: 128_000}}},
		"ses_3": nil,
		"ses_4": {BaseURL: "http://" + e.addr + "/models/ses_4", Token: ToolToken(key, "ses_4"),
			Models: map[string]adapter.ModelInfo{"acme/example": {Protocol: "openai", Efforts: []types.Effort{types.EffortHigh}, ContextWindow: 8192}}},
	}
	for _, l := range e.launches() {
		id := filepath.Base(l.Home)
		if l.Home != filepath.Join(e.paths.Sessions(), id) || l.WorkDir != e.paths.Workspace() {
			t.Errorf("%s: home %s, workdir %s", id, l.Home, l.WorkDir)
		}
		w := want[id]
		switch {
		case w == nil && l.Model != nil:
			t.Errorf("%s: model endpoint %+v, want none", id, l.Model)
		case w != nil && (l.Model == nil || l.Model.Session != id || l.Model.BaseURL != w.BaseURL || l.Model.Token != w.Token || !maps.Equal(l.Model.ProviderProtocols, w.ProviderProtocols) ||
			!maps.EqualFunc(l.Model.Models, w.Models, func(a, b adapter.ModelInfo) bool {
				return a.Fast == b.Fast && slices.Equal(a.Efforts, b.Efforts) && a.ContextWindow == b.ContextWindow && a.MaxInputTokens == b.MaxInputTokens && a.MaxOutputTokens == b.MaxOutputTokens
			})):
			t.Errorf("%s: model endpoint %+v, want %+v", id, l.Model, w)
		}
		if l.ToolServer == nil || l.ToolServer.URL != "http://"+e.addr+"/mcp/"+id {
			t.Errorf("%s: tool server %+v", id, l.ToolServer)
		}
	}
}

func (e *runEnv) mcp(sessionID, token string) int {
	e.t.Helper()
	code, err := e.tryMCP(sessionID, token)
	if err != nil {
		e.t.Fatal(err)
	}
	return code
}

func (e *runEnv) tryMCP(sessionID, token string) (int, error) {
	req, _ := http.NewRequest(http.MethodPost, "http://"+e.addr+"/mcp/"+sessionID,
		bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, nil
}

func TestRunToolServerKeepsItsKeyAcrossRestarts(t *testing.T) {
	e := newRunEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	e.gw.Wait(func() bool { return len(e.launches()) == 1 })
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(turnStarted(types.OriginUser), turnEnded(types.OutcomeCompleted))
	first := e.launches()[0].ToolServer
	info, err := os.Stat(e.paths.ToolKey())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the tool key file: %v, %v; want mode 0600", info, err)
	}
	data, _ := os.ReadFile(e.paths.ToolKey())
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || first.Token != ToolToken(key, "ses_1") {
		t.Fatalf("the session's token is not derived from the key on the disk: %v", err)
	}
	if code := e.mcp("ses_1", first.Token); code != http.StatusOK {
		t.Fatalf("tools/list before the restart: %d", code)
	}

	e.restart <- syscall.SIGHUP
	select {
	case err := <-e.errc:
		if ExitCode(err) != ExitRestart {
			t.Fatalf("Run after a restart request = %v, want the planned-restart exit", err)
		}
		e.cancel()
		e.cancel = nil
	case <-time.After(time.Minute):
		t.Fatal("the daemon did not exit for the restart")
	}
	e.boot(linkv1.Start_START_RESTART, "")
	e.gw.Wait(func() bool { return e.hello().GetStart() == linkv1.Start_START_RESTART })
	again, _ := os.ReadFile(e.paths.ToolKey())
	if !bytes.Equal(again, data) {
		t.Fatal("the restarted daemon made a new tool key")
	}
	deadline := time.Now().Add(time.Minute)
	for code, err := e.tryMCP("ses_1", first.Token); err != nil || code != http.StatusOK; code, err = e.tryMCP("ses_1", first.Token) {
		if time.Now().After(deadline) {
			t.Fatal("the harness's token does not reach the restarted daemon's tool server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code := e.mcp("ses_1", ToolToken([]byte("other"), "ses_1")); code != http.StatusUnauthorized {
		t.Errorf("a token from another key: %d, want 401", code)
	}
}

func TestRunServesTheHoldSocket(t *testing.T) {
	e := newRunEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := holdreport.NewClient(e.paths.PlatformSocket(), clock.Real())
	go c.Run(ctx)
	report := func() holdreport.Answer {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
			if a, err := c.Report(1, 0, false); err == nil {
				return a
			}
			if time.Now().After(deadline) {
				t.Fatal("the sandbox service could not report to the daemon")
			}
		}
	}
	if a := report(); a.Env == nil || len(a.Env) > 0 {
		t.Errorf("without a file the answer is %+v", a)
	}
	file := secretenv.Path(e.paths.Root)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	hosts := `[{"host":"git.example.com","header":"Authorization","auth":"basic","username":"bot"}]`
	for _, value := range []string{"one", "two"} {
		text := `{"secrets":[{"name":"TOKEN","value":"` + value + `","hosts":` + hosts + `}]}`
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		a := report()
		if a.Env["TOKEN"] != value || !strings.Contains(a.Env["GIT_CONFIG_VALUE_1"], "--host 'git.example.com'") {
			t.Errorf("with the secret %q the answer is %+v", value, a)
		}
	}
	if err := errors.Join(os.Remove(file), os.Mkdir(file, 0o755)); err != nil {
		t.Fatal(err)
	}
	if a := report(); a.Env != nil || !strings.Contains(a.Error, file) {
		t.Errorf("with a file that cannot be read the answer is %+v", a)
	}
	r := e.gw.Request(linkv1.Query_QUERY_WORK, time.Now().Add(time.Minute), time.Minute)
	if !r.GetResult().GetWork().GetHold() {
		t.Errorf("Work = %v, want a hold while an exec runs", r)
	}
}

func TestExitCode(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
	}{
		{ErrRestart, ExitRestart},
		{ErrUpdate, ExitUpdate},
		{ErrUnheard, ExitUnheard},
		{ErrAckTimeout, ExitCrash},
		{context.Canceled, ExitCrash},
		{nil, ExitCrash},
	} {
		if got := ExitCode(c.err); got != c.code {
			t.Errorf("ExitCode(%v) = %d, want %d", c.err, got, c.code)
		}
	}
}

func TestToolKeyReplacesABadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tool-key")
	for _, bad := range []string{"", "zz\n", "abcd\n"} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		key, err := toolKey(path)
		if err != nil || len(key) != toolKeySize {
			t.Fatalf("toolKey over %q = %d bytes, %v; want a new key", bad, len(key), err)
		}
		again, err := toolKey(path)
		if err != nil || !bytes.Equal(again, key) {
			t.Fatalf("the new key was not kept: %v", err)
		}
	}
}
