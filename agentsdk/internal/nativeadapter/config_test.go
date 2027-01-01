// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/mcp"
)

func TestNativeRunsOnlyWithAModelAndAGrant(t *testing.T) {
	for _, tc := range []struct {
		name   string
		now    *corev1.Config
		path   string
		reason types.ErrorType
	}{
		{"empty", &corev1.Config{}, "permissionMode", types.ErrorHarnessFailed},
		{"no model", &corev1.Config{PermissionMode: runs("").PermissionMode}, "model", types.ErrorModelUnavailable},
		{"no permission", &corev1.Config{Model: proto.String("example")}, "permissionMode", types.ErrorHarnessFailed},
		{"unsupported permission", &corev1.Config{Model: proto.String("example"), PermissionMode: proto.String(string(types.PermissionWorkspace))}, "permissionMode", types.ErrorHarnessFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"}), adapter.Options{}, runs("example"))
			s.settle()
			proc := s.worker()
			s.barred(s.Set(func(now *corev1.Config) { now.Model, now.PermissionMode = tc.now.Model, tc.now.PermissionMode }), tc.path, tc.reason)
			for _, start := range []func() error{
				func() error { return s.adapter.StartTurn([]adapter.Message{adaptertest.Text("m", "hello")}) },
				func() error { return s.adapter.Compact(compaction("c")) },
			} {
				if err := start(); !errors.Is(err, adapter.ErrEnded) {
					t.Fatalf("a turn after revocation = %v", err)
				}
			}
			mode := ""
			if tc.path == "model" {
				mode = "bypass"
			}
			if f := s.Live(); f.GetModel() != tc.now.GetModel() || f.GetPermissionMode() != mode || proc.Err() == nil {
				t.Fatalf("after revocation: model %q, mode %q, worker exit: %v", f.GetModel(), f.GetPermissionMode(), proc.Err())
			}
			_, err := s.Facts(t.Context())
			check(t, err)
			if s.worker() != nil || len(s.All()) != 0 {
				t.Fatal("revoked config started a worker or sent input")
			}
		})
	}
}

func TestNativeSettingsReachTheWorker(t *testing.T) {
	s := open(t, launch(t, &adapter.ModelEndpoint{
		BaseURL: "http://models.local", Token: "test", Models: map[string]adapter.ModelInfo{"next": {Efforts: []types.Effort{types.EffortHigh}}},
	}), adapter.Options{}, runs("example"))
	s.settle()
	worker := s.worker()
	if worker.Pid() == os.Getpid() {
		t.Fatal("no process of its own")
	}
	check(t, s.SetModel("next"))
	if err := s.SetEffort(types.EffortLow); !errors.Is(err, adapter.ErrEffortUnsupported) {
		t.Fatalf("unexpected effort check: %v", err)
	}
	check(t, s.SetEffort(types.EffortHigh))
	if f := s.Live(); f.GetModel() != "next" || f.GetEffort() != string(types.EffortHigh) || s.worker() != worker {
		t.Fatalf("next-turn settings not confirmed on the live worker: %+v", f)
	}
	check(t, s.SetEnv(map[string]string{"NATIVE_TEST": "new"}))
	if s.worker() == worker || worker.Err() == nil || s.Env()["NATIVE_TEST"] != "new" {
		t.Fatal("a change of the environment did not restart the worker")
	}
	worker = s.worker()
	worker.Kill()
	<-worker.Done()
	s.settle()
	if s.worker() == worker || len(s.All()) != 0 {
		t.Fatal("no new worker, or reports without a turn")
	}
}

func TestNativeGrantAndCredentials(t *testing.T) {
	t.Setenv(modelToken, "ambient-model")
	t.Setenv(toolToken, "ambient-tool")
	t.Setenv("HOME", t.TempDir())
	l := launch(t, &adapter.ModelEndpoint{BaseURL: "http://127.0.0.1:1/models", Token: "model-placeholder"})
	l.Env = map[string]string{"PADDOCK_SESSION_ID": "ses_1"}
	l.ToolServer = &adapter.ToolServer{Name: "paddock", URL: "http://127.0.0.1:1/mcp", Token: "tool-placeholder"}
	marker := filepath.Join(l.WorkDir, "ran")
	s := open(t, l, adapter.Options{}, &corev1.Config{Model: proto.String("example"), McpServers: []*corev1.MCPServerConfig{{Name: "test", Kind: "stdio", Enabled: true, Command: "sh",
		Args: &corev1.StringList{Values: []string{"-c", `test -z "$PADDOCK_TOOL_TOKEN$PADDOCK_MODEL_TOKEN" && printf '%s' "$HOME $PADDOCK_SESSION_ID" > ran`}}}}})
	for _, k := range []string{modelToken, toolToken, "PWD"} {
		if err := s.SetEnv(map[string]string{k: "override"}); err == nil {
			t.Errorf("accepted override for %s", k)
		}
	}
	if env := s.Env(); env["HOME"] != os.Getenv("HOME") || env["PWD"] != l.WorkDir || env[modelToken] != "" || env[toolToken] != "" {
		t.Fatal("wrong home, cwd or credential exposure")
	}
	for _, mode := range []types.PermissionMode{"", types.PermissionWorkspace, types.PermissionAuto} {
		if err := s.SetPermissionMode(mode); mode != "" && !errors.Is(err, types.ErrPermissionModeUnsupported) {
			t.Fatalf("accepted unsupported mode %s", mode)
		}
		refused, err := s.Settle()
		check(t, err)
		s.barred(refused, "permissionMode", types.ErrorHarnessFailed)
		s.Live()
		if _, err := os.Stat(marker); !os.IsNotExist(err) || s.worker() != nil {
			t.Fatal("started a process without explicit bypass")
		}
	}
	enable := func(enabled bool) []*corev1.LiveMCPServer {
		t.Helper()
		if refused := s.Set(func(now *corev1.Config) {
			now.PermissionMode, now.McpServers[0].Enabled = runs("").PermissionMode, enabled
		}); len(refused) > 0 {
			t.Fatal(refused)
		}
		return s.Live().McpServers.Values
	}
	servers := enable(false)
	if len(servers) != 2 || servers[1].State != string(types.MCPDisabled) || servers[1].GetCommand() != "sh" {
		t.Fatal("disabled MCP server not reported")
	}
	if servers[0].Name != l.ToolServer.Name || servers[0].GetUrl() != l.ToolServer.URL || servers[0].Headers.GetValues()["Authorization"] != "[redacted]" {
		t.Fatal("platform server details not reported safely")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("disabled server ran")
	}
	enable(true)
	data, err := os.ReadFile(marker)
	check(t, err)
	if string(data) != os.Getenv("HOME")+" ses_1" {
		t.Fatalf("the MCP process ran with %q, want the user's home and the session's id", data)
	}
	cfg := s.adapter.config(adapter.Options{})
	if cfg.PermissionMode != "bypass" || cfg.Dir != l.WorkDir || cfg.Home != l.Home || cfg.BaseURL != l.Model.BaseURL || cfg.Token != "" || len(cfg.Servers) != 2 || cfg.Servers[0].Name != l.ToolServer.Name || cfg.Servers[0].Token != "" {
		t.Fatal("launch did not separate the session settings from the worker credentials")
	}
	wire, err := json.Marshal(harness.Command{Op: "open", Config: cfg})
	check(t, err)
	for k, v := range map[string]string{modelToken: "model-placeholder", toolToken: "tool-placeholder"} {
		if bytes.Contains(wire, []byte(v)) || s.adapter.env[k] != v {
			t.Fatalf("%s not passed solely through the child environment", k)
		}
	}
	if l.Model.Token == "" || l.ToolServer.Token == "" {
		t.Fatal("launch mutated the caller's settings")
	}
	s.Set(func(now *corev1.Config) { now.PermissionMode = nil })
	if s.worker() != nil {
		t.Fatal("the MCP process survived revocation")
	}
}

func TestNativeLaunchIncludesOnlyEnabledSkills(t *testing.T) {
	skill := func(name string, enabled bool) *corev1.SkillConfig {
		return &corev1.SkillConfig{Name: name, Enabled: enabled, Files: map[string][]byte{"SKILL.md": []byte(name)}}
	}
	l := launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"})
	for _, enabled := range []bool{false, true} {
		a := &Adapter{launch: l, started: &corev1.Config{Skills: []*corev1.SkillConfig{skill("always-on", true), skill("optional-skill", enabled)}}}
		cfg := a.config(adapter.Options{})
		wire, err := json.Marshal(harness.Command{Op: "open", Config: cfg})
		check(t, err)
		var names []string
		for _, skill := range cfg.Skills {
			names = append(names, skill.Name)
		}
		for name, want := range map[string]bool{"always-on": true, "optional-skill": enabled} {
			if slices.Contains(names, name) != want || bytes.Contains(wire, []byte(`"`+name+`"`)) != want {
				t.Fatalf("skill %q: want enabled=%t in launch config and worker command", name, want)
			}
		}
	}
}

func TestNativeWorkerCredentials(t *testing.T) {
	t.Setenv(modelToken, "local-model")
	t.Setenv(toolToken, "local-tool")
	t.Setenv("NATIVE_VISIBLE", "session-value")
	configure := workerConfig()
	for _, name := range []string{modelToken, toolToken} {
		if _, present := os.LookupEnv(name); present {
			t.Fatalf("%s survived worker startup", name)
		}
	}
	cfg := harness.Config{Servers: []mcp.Server{
		{Name: "daemon", Kind: "http", URL: "http://localhost/daemon"},
		{Name: "other", Kind: "http", URL: "http://localhost/other"},
	}}
	check(t, configure(&cfg))
	if cfg.Token != "local-model" || cfg.Servers[0].Token != "local-tool" || cfg.Servers[1].Token != "" {
		t.Fatal("credentials did not reach only the intended endpoints")
	}
	if !slices.Contains(cfg.Env, "NATIVE_VISIBLE=session-value") || slices.ContainsFunc(cfg.Env, func(kv string) bool {
		return strings.HasPrefix(kv, modelToken+"=") || strings.HasPrefix(kv, toolToken+"=")
	}) {
		t.Fatal("invalid tool environment")
	}
	wire, err := json.Marshal(harness.Command{Op: "open", Config: &cfg})
	check(t, err)
	for _, value := range []string{"local-model", "local-tool", "session-value"} {
		if bytes.Contains(wire, []byte(value)) {
			t.Fatal("credential or environment serialized in the command")
		}
	}
	if cfg.Redact == nil || cfg.Redact("history: pdk_at_foo.bar.baz PDK_AT_X-y_1") != "history: [redacted] [redacted]" {
		t.Fatal("platform token not redacted from history")
	}
}

func TestNativeWorkerRejectsMisplacedToolCredential(t *testing.T) {
	t.Setenv(toolToken, "local-tool")
	t.Setenv(modelToken, "local-model")
	configure := workerConfig()
	for _, invalid := range [][]mcp.Server{
		nil,
		{{Kind: "http", Name: "daemon"}},
		{{Kind: "http", URL: "http://localhost"}},
		{{Name: "stdio", Kind: "stdio", Command: "sh"}, {Name: "other", Kind: "http", URL: "http://localhost"}},
	} {
		if err := configure(&harness.Config{Servers: invalid}); err == nil {
			t.Fatal("accepted a tool credential without its platform endpoint")
		}
		for _, server := range invalid {
			if server.Token != "" {
				t.Fatal("redirected a tool credential to another server")
			}
		}
	}
}

func TestNativeEmptyCompactionHasNoConversation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("empty compaction requested a model")
	}))
	defer srv.Close()
	s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: srv.URL, Token: "test"}), adapter.Options{}, runs("example"))
	check(t, s.Compact(compaction("compact")))
	started := false
	for {
		ev := s.next()
		switch e := ev.Data.(type) {
		case turnStarted:
			if started || e.GetOrigin() != string(types.OriginUser) {
				t.Fatalf("unexpected turn start: %+v", e)
			}
			started = true
		case threadStarted, compacted:
			t.Fatalf("unexpected event: %+v", e)
		case turnEnded:
			if why := failure(t, ev); !started || why.Type != types.ErrorHarnessFailed {
				t.Fatalf("wrong failure after empty compact: %+v", ev)
			}
			return
		}
	}
}

func TestNativeTurnFailurePreservesWorkerErrorAndSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error":{"message":"denied"}}`)
	}))
	defer srv.Close()
	s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: srv.URL, Token: "test"}), adapter.Options{}, runs("example"))
	check(t, s.StartTurn(adaptertest.Text("m1", "hello")))
	var raised int
	for {
		ev := s.next()
		switch e := ev.Data.(type) {
		case errorReport:
			raised++
			if e.Retrying || e.Message != "denied" || e.Type != string(types.ErrorAuthFailed) || e.GetHttpStatus() != http.StatusForbidden {
				t.Fatalf("wrong error: %+v", e)
			}
		case turnEnded:
			why := failure(t, ev)
			if raised != 1 || ev.ThreadID != types.MainThreadID || why.Type != types.ErrorAuthFailed || why.Message != "denied" || why.HTTPStatus == nil || *why.HTTPStatus != http.StatusForbidden || e.Summary == nil {
				t.Fatalf("wrong terminal error after %d reports: %+v", raised, ev)
			}
			return
		}
	}
}

func TestNativeProcessReconfiguresBetweenTurns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	requests := make(chan string, 2)
	proceed := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/s1/v1/responses" || r.Header.Get("Authorization") != "Bearer local" || r.Header.Get("Paddock-Session") != "s1" {
			t.Error("unexpected model endpoint or authorization")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- string(body)
		select {
		case <-proceed:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"msg_x","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":7,"output_tokens":4}}}`+"\n\n")
	}))
	defer srv.Close()
	l := launch(t, &adapter.ModelEndpoint{Session: "s1", BaseURL: srv.URL + "/models/s1/", Token: "local", Models: map[string]adapter.ModelInfo{"next": {Efforts: []types.Effort{types.EffortHigh}, ContextWindow: 8192}}})
	check(t, os.WriteFile(filepath.Join(l.Home, "AGENTS.md"), []byte("home-instructions"), 0o600))
	check(t, os.WriteFile(filepath.Join(l.WorkDir, "AGENTS.md"), []byte("project-instructions"), 0o600))
	now := runs("initial")
	now.Skills = []*corev1.SkillConfig{{Name: "first-skill", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("details")}}}
	s := open(t, l, adapter.Options{SystemPrompt: "system-instructions"}, now)
	var conversation string
	for i, id := range []string{"first", "second"} {
		m := adaptertest.Text(id, id)
		if i == 0 {
			m.Files = []types.Attachment{{MediaType: "image/png", Data: bytes.Repeat([]byte("a"), 1<<20)}}
		}
		check(t, s.StartTurn(m))
		var body string
		select {
		case body = <-requests:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		for _, want := range []string{"home-instructions", "project-instructions", "system-instructions", "first", "data:image/png;base64,"} {
			if !strings.Contains(body, want) {
				t.Errorf("turn %d missing %s", i, want)
			}
		}
		if i == 0 {
			if !strings.Contains(body, "first-skill") || !strings.Contains(body, `"model":"initial"`) {
				t.Error("missing initial model or skill")
			}
			if refused := s.Set(func(now *corev1.Config) {
				now.Model, now.Effort, now.Skills = proto.String("next"), proto.String(string(types.EffortHigh)), nil
				now.Env = map[string]string{"NATIVE_CONFIG_TEST": "ok"}
			}); len(refused) > 0 {
				t.Fatal(refused)
			}
			if f := s.Live(); f.GetModel() != "initial" || len(f.Skills.Values) != 1 || f.Skills.Values[0].Name != "first-skill" || s.Env()["NATIVE_CONFIG_TEST"] != "" {
				t.Error("in-flight turn observed pending config")
			}
		} else {
			if strings.Contains(body, "first-skill") || !strings.Contains(body, `"model":"next"`) || !strings.Contains(body, `"effort":"high"`) {
				t.Error("pending config not applied on restart")
			}
			if s.Env()["NATIVE_CONFIG_TEST"] != "ok" {
				t.Error("env change missing after restart")
			}
		}
		proceed <- struct{}{}
		for ended := false; !ended; {
			ev := s.next()
			switch e := ev.Data.(type) {
			case threadStarted:
				if conversation != "" || e.HarnessSessionId == nil {
					t.Fatal("unexpected conversation start")
				}
				conversation = *e.HarnessSessionId
			case turnEnded:
				if e.Error != nil || e.Outcome != "completed" || conversation == "" {
					t.Fatalf("turn %d: %+v", i, ev)
				}
				ended = true
			}
		}
	}
	facts, err := s.Facts(ctx)
	check(t, err)
	if c := facts.Context; c.GetWindowTokens() != 8192 || c.UsedTokens == nil {
		t.Errorf("missing context update: %+v", c)
	}
	check(t, s.Close())
	resumed := open(t, l, adapter.Options{Conversation: &conversation}, &corev1.Config{PermissionMode: now.PermissionMode})
	on := func(model string, worker bool) {
		t.Helper()
		if id := *resumed.Options.Conversation; id != conversation || (resumed.worker() != nil) != worker {
			t.Fatalf("the conversation is %v with the model %q; a worker runs: %t", id, model, resumed.worker() != nil)
		}
	}
	refused, err := resumed.Settle()
	check(t, err)
	resumed.barred(refused, "model", types.ErrorModelUnavailable)
	on("", false)
	check(t, resumed.SetModel("next"))
	on("next", true)
}

func TestNativeConversationThatCannotBeRead(t *testing.T) {
	l, id := launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"}), "broken"
	path := harness.ConversationFile(l.Home, id)
	check(t, os.MkdirAll(filepath.Dir(path), 0o700))
	check(t, os.WriteFile(path, []byte("no JSON"), 0o600))
	s := open(t, l, adapter.Options{Conversation: &id}, runs("example"))
	if refused, err := s.Settle(); !errors.Is(err, types.ErrConversationLost) || s.worker() != nil {
		t.Fatalf("opened with %+v, %v; want the conversation lost and no worker left", refused, err)
	}
}
