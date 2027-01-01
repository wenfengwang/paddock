// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/localserver"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	"go.paddockai.dev/paddock"
)

// when calls then as soon as the text is written.
type when struct {
	text string
	then func()
}

func (w when) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.text) {
		w.then()
	}
	return len(p), nil
}

func TestMain(m *testing.M) { pgtest.Main(m) }

type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func startLocalServer(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("paddock server's tests need Linux")
	}
	home := localserver.Home{Dir: t.TempDir()}
	ls := porttest.Listeners{}
	httpAddr, grpcAddr := ls.Bind(t, "127.0.0.1"), ls.Bind(t, "127.0.0.1")
	key := func() string {
		b := make([]byte, 32)
		rand.Read(b)
		return base64.StdEncoding.EncodeToString(b)
	}
	secret := key()
	file := fmt.Sprintf(`deployment: { name: local, public_url: "http://%[1]s" }
database: { url: %[3]q }
keys: { token: [%[4]q], runtime: [%[5]q], encryption: %[6]q, deployment_secret: %[7]q }
server: { listen: { http: "%[1]s", grpc: "%[2]s" } }
gateway: { public_addr: "gateway.example.com:443" }
models:
  public_url: "http://%[1]s/models"
  providers: [{ name: anthropic, protocols: [anthropic], api_key: unused }]
  catalog:
    claude-opus-5-5: {provider: anthropic}
    claude-sonnet-5-5: {provider: anthropic}
    claude-haiku-5-5: {provider: anthropic}
sandbox: { providers: [{ name: local, kind: local, default: true }] }
`, httpAddr, grpcAddr, pgtest.URL(t), key(), key(), key(), secret)
	if err := os.WriteFile(home.ConfigFile(), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"PATH": os.Getenv("PATH")}
	fake := e2bfake.New()
	t.Cleanup(fake.Close)
	ctx, cancel := context.WithCancel(context.Background())
	logs := &logBuffer{}
	ready, stopWaiting := context.WithTimeout(ctx, time.Minute)
	defer stopWaiting()
	done := make(chan error, 1)
	go func() {
		done <- localserver.Run(ctx, localserver.Options{Home: home.Dir, Listen: ls.Listen, Getenv: func(k string) string { return vars[k] },
			Stdout: logs, Sandbox: fake.Provider()})
		stopWaiting()
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("paddock server: %v", err)
			}
		case <-time.After(time.Minute):
			t.Error("paddock server did not stop")
		}
		if t.Failed() {
			t.Logf("server log:\n%s", logs)
		}
	})
	base := "http://" + httpAddr
	req, err := http.NewRequestWithContext(ready, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	for {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-ready.Done():
			t.Fatalf("paddock server never healthy: %v", ready.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	read := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PADDOCK_CREDENTIAL", secret)
	t.Setenv("PADDOCK_BASE_URL", base)
	t.Setenv("PADDOCK_PROJECT", read(home.LocalProjectFile()))
}

func liveJSON(t *testing.T, v any, args ...string) {
	t.Helper()
	r := run(t, append(args, "--json")...)
	if r.code != 0 {
		t.Fatalf("paddock %s: %+v", strings.Join(args, " "), r)
	}
	if err := json.Unmarshal([]byte(r.stdout), v); err != nil {
		t.Fatalf("paddock %s: %v\n%s", strings.Join(args, " "), err, r.stdout)
	}
}

func writeLiveTemplate(t *testing.T, name, extra string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "paddock.yaml"), []byte(templateYAML(name)+extra), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, "templates", "create", dir); r.code != 0 || !strings.Contains(r.stdout, name+"@1") {
		t.Fatalf("templates create: %+v", r)
	}
}

func TestAgainstPaddockServer(t *testing.T) {
	startLocalServer(t)

	t.Run("projects", func(t *testing.T) {
		var p paddock.Project
		liveJSON(t, &p, "projects", "create", "scratch")
		if r := run(t, "projects", "rename", p.ID, "renamed"); r.code != 0 || !strings.Contains(r.stdout, "renamed") {
			t.Fatalf("rename: %+v", r)
		}
		if r := run(t, "projects", "get", p.ID); r.code != 0 || !strings.Contains(r.stdout, "renamed") {
			t.Fatalf("get: %+v", r)
		}
		var ag paddock.Agent
		liveJSON(t, &ag, "agents", "create", "--project", p.ID)
		if r := run(t, "projects", "delete", p.ID); r.code != 1 || !strings.Contains(r.stderr, "project_not_empty") || !strings.Contains(r.stderr, "agents") {
			t.Fatalf("delete a project with an agent: %+v", r)
		}
		if r := run(t, "agents", "delete", ag.ID); r.code != 0 {
			t.Fatalf("agents delete: %+v", r)
		}
		if r := run(t, "projects", "delete", p.ID); r.code != 0 {
			t.Fatalf("delete the empty project: %+v", r)
		}
		if r := run(t, "projects", "get", p.ID); r.code != 1 {
			t.Fatalf("get a deleted project: %+v", r)
		}
	})

	t.Run("templates and agents", func(t *testing.T) {
		writeLiveTemplate(t, "needs-token", "secrets:\n  - name: TOKEN\n")
		if r := run(t, "agents", "create", "--template", "needs-token"); r.code != 1 || !strings.Contains(r.stderr, "TOKEN") {
			t.Fatalf("create without a value for a secret the template lists: %+v", r)
		}
		var ag paddock.Agent
		liveJSON(t, &ag, "agents", "create", "--template", "needs-token", "--secret", "TOKEN=t1", "--secret", "EXTRA=e1", "--secret-host", "EXTRA=api.example.com")
		var secrets []paddock.SecretInfo
		liveJSON(t, &secrets, "agents", "secrets", "list", ag.ID)
		byName := map[string]paddock.SecretInfo{}
		for _, s := range secrets {
			byName[s.Name] = s
		}
		if len(secrets) != 2 || len(byName["EXTRA"].Hosts) != 1 || byName["TOKEN"].Name != "TOKEN" || len(byName["TOKEN"].Hosts) != 0 {
			t.Fatalf("secrets %+v", secrets)
		}
		if r := run(t, "agents", "secrets", "delete", ag.ID, "TOKEN"); r.code != 0 {
			t.Fatalf("delete a secret the template lists: %+v", r)
		}
		if r := run(t, "templates", "delete", "needs-token"); r.code != 0 {
			t.Fatalf("delete a template with an agent: %+v", r)
		}
		if r := run(t, "agents", "update", ag.ID, "--idle-sleep", "400"); r.code != 0 {
			t.Fatalf("update: %+v", r)
		}
		if r := run(t, "agents", "get", ag.ID); r.code != 0 || !strings.Contains(r.stdout, "400s") {
			t.Fatalf("get after --idle-sleep 400: %+v", r)
		}
		var got paddock.Agent
		liveJSON(t, &got, "agents", "get", ag.ID)
		if got.IdleSleepSeconds == nil || *got.IdleSleepSeconds != 400 || got.Sandbox.IdleSleepSeconds != 400 {
			t.Fatalf("idle sleep %v %d", got.IdleSleepSeconds, got.Sandbox.IdleSleepSeconds)
		}
		if want := (paddock.TemplateRef{Name: "needs-token", Version: 1, Latest: 1}); got.Commit == "" || !got.SelfEdit || got.Template == nil || *got.Template != want {
			t.Fatalf("agent %+v", got)
		}
		if r := run(t, "agents", "update", ag.ID, "--self-edit", "false"); r.code != 0 {
			t.Fatalf("update --self-edit false: %+v", r)
		}
		liveJSON(t, &got, "agents", "get", ag.ID)
		if got.SelfEdit {
			t.Fatal("the agent may still change itself")
		}
		if r := run(t, "agents", "delete", ag.ID); r.code != 0 {
			t.Fatalf("agents delete: %+v", r)
		}
	})

	t.Run("sessions, config and events", func(t *testing.T) {
		writeLiveTemplate(t, "plain", "")
		var ag paddock.Agent
		liveJSON(t, &ag, "agents", "create", "--template", "plain")
		var first, again paddock.CreateSessionResult
		liveJSON(t, &first, "sessions", "create", ag.ID, "--external-id", "thread-1", "--message", "hello")
		liveJSON(t, &again, "sessions", "create", ag.ID, "--external-id", "thread-1", "--message", "hello again")
		if !first.Created || again.Created || first.Session.ID != again.Session.ID || first.MessageID == nil {
			t.Fatalf("creates %+v %+v", first, again)
		}
		if r := run(t, "sessions", "create", ag.ID, "--external-id", "thread-1"); r.code != 0 || !strings.Contains(r.stdout, first.Session.ID) {
			t.Fatalf("create again: %+v", r)
		}
		var other paddock.CreateSessionResult
		liveJSON(t, &other, "sessions", "create", ag.ID, "--external-id", "thread-2", "--message", "elsewhere")
		var receipt paddock.SendReceipt
		liveJSON(t, &receipt, "sessions", "send", first.Session.ID, "more")
		if receipt.SessionID != first.Session.ID {
			t.Fatalf("send %+v", receipt)
		}
		if r := run(t, "sessions", "live", first.Session.ID); r.code != 0 || r.stdout == "" {
			t.Fatalf("sessions live: %+v", r)
		}

		if r := run(t, "config", "mcp", "set", "github", `{"kind":"http","url":"https://api.githubcopilot.com/mcp/"}`, "--agent", ag.ID); r.code != 0 {
			t.Fatalf("mcp set: %+v", r)
		}
		if r := run(t, "config", "mcp", "disable", "github", "--session", first.Session.ID); r.code != 0 {
			t.Fatalf("mcp disable: %+v", r)
		}
		var layers paddock.ConfigLayers
		liveJSON(t, &layers, "config", "get", "--session", first.Session.ID)
		if layers.Session == nil || len(layers.Session.MCPServers) != 1 || layers.Session.MCPServers[0].EnabledOnly == nil ||
			layers.Session.MCPServers[0].EnabledOnly.Enabled || len(layers.Merged.MCPServers) != 1 || layers.Merged.MCPServers[0].Enabled {
			b, _ := json.Marshal(layers)
			t.Fatalf("layers %s", b)
		}
		if r := run(t, "config", "get", "--session", first.Session.ID); r.code != 0 || !strings.Contains(r.stdout, "disabled") ||
			!strings.Contains(r.stdout, "agent, session (enabled only)") {
			t.Fatalf("config get: %+v", r)
		}

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// By the event of "more" the stream has also passed the message to the other session.
		untilMore := runOpts{ctx: ctx, also: when{receipt.MessageID, cancel}}
		r := runWith(t, untilMore, "events", "stream", "--session", first.Session.ID, "--json")
		if r.code != 0 || ctx.Err() != context.Canceled {
			t.Fatalf("events stream: %v, %+v", ctx.Err(), r)
		}
		sc := bufio.NewScanner(strings.NewReader(r.stdout))
		for sc.Scan() {
			var e paddock.Event
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				t.Fatalf("line %q: %v", sc.Text(), err)
			}
			if e.SessionID != nil && *e.SessionID != first.Session.ID {
				t.Fatalf("events stream --session %s printed an event of %s: %s", first.Session.ID, *e.SessionID, sc.Text())
			}
		}
		if r := run(t, "events", "list", ag.ID, "--types", "message.queued"); r.code != 0 || !strings.Contains(r.stdout, other.Session.ID) ||
			!strings.Contains(r.stdout, first.Session.ID) {
			t.Fatalf("events list of the agent: %+v", r)
		}
		if r := run(t, "sessions", "stop", first.Session.ID, "--task", "tsk_none"); r.code != 0 {
			t.Fatalf("stop a task: %+v", r)
		}
	})
}
