// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type modelStub struct {
	srv      *httptest.Server
	provider string
	inspect  bool
	mu       sync.Mutex
	seen     []string
	paths    []string
	efforts  []string
	speeds   []string
	bodies   []string
}

func anthropicURL(vars map[string]string) string {
	return cmp.Or(vars["ANTHROPIC_BASE_URL"], "https://api.anthropic.com")
}

func anthropicStub(t *testing.T, vars map[string]string) *modelStub {
	return newModelStub(t, anthropicURL(vars), func(h http.Header) { h.Set("X-Api-Key", vars["ANTHROPIC_API_KEY"]) })
}

func newModelStub(t *testing.T, upstream string, authorize func(h http.Header)) *modelStub {
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	s := &modelStub{}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = target.Host
		r.Out.Header.Del("Authorization")
		r.Out.Header.Del("X-Api-Key")
		authorize(r.Out.Header)
	}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if bearer == "" {
			bearer = r.Header.Get("X-Api-Key")
		}
		s.mu.Lock()
		s.seen = append(s.seen, bearer)
		s.paths = append(s.paths, r.URL.Path)
		provider, inspect := s.provider, s.inspect
		s.mu.Unlock()
		if provider != "" || inspect {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.bodies = append(s.bodies, string(body))
			s.mu.Unlock()
			var req map[string]any
			if json.Unmarshal(body, &req) == nil {
				if m, ok := req["model"].(string); ok {
					req["model"] = strings.TrimPrefix(m, provider+"/")
					body, _ = json.Marshal(req)
				}
				configs := []any{req["output_config"]}
				if msgs, ok := req["messages"].([]any); ok && len(msgs) > 0 {
					if last, ok := msgs[len(msgs)-1].(map[string]any); ok {
						configs = append(configs, last["output_config"])
					}
				}
				if sp, ok := req["speed"].(string); ok {
					s.mu.Lock()
					s.speeds = append(s.speeds, sp)
					s.mu.Unlock()
				}
				for _, oc := range configs {
					if oc, ok := oc.(map[string]any); ok {
						if e, ok := oc["effort"].(string); ok {
							s.mu.Lock()
							s.efforts = append(s.efforts, e)
							s.mu.Unlock()
						}
					}
				}
			}
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			r.Header.Del("Content-Length")
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *modelStub) requests() (bearers, paths []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen), slices.Clone(s.paths)
}

// turnCompletes waits for the end of the one turn of ses_1.
func (e *env) turnCompletes() {
	e.t.Helper()
	for end := time.Now().Add(4 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		log := e.gw.SessionLog("ses_1")
		ended := slices.IndexFunc(log, func(l string) bool { return strings.HasPrefix(l, "session.turn.ended") })
		if ended >= 0 && strings.Contains(log[ended], " completed") {
			return
		}
		if ended >= 0 || time.Now().After(end) {
			for _, l := range e.gw.Log() {
				if raised := l.Event.GetData().GetSessionErrorRaised(); raised != nil {
					e.t.Logf("error: %v", raised)
				}
			}
			e.t.Fatalf("the turn did not complete; log:\n%s", strings.Join(log, "\n"))
		}
	}
}

func testModelEndpoint(t *testing.T, h harnesses.Harness, fileCredential bool) {
	bin := pinnedCLIs(t)
	local := filepath.Join(repoRoot(t), ".harness-local")
	isolate(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	credential := ids.New("cred")
	homes := t.TempDir()
	config := &corev1.Config{}
	var stub *modelStub
	var protocols map[string]string
	switch h {
	case harnesses.ClaudeCode:
		stub = anthropicStub(t, readEnv(t, filepath.Join(local, "claude.env")))
	case harnesses.Codex:
		config.Model = proto.String("gpt-6.3-astra")
		key := readEnv(t, filepath.Join(local, "codex.env"))["OPENAI_API_KEY"]
		config, err := os.ReadFile(filepath.Join(local, "codex-config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(homes, "ses_1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homes, "ses_1", "config.toml"), config, 0o600); err != nil {
			t.Fatal(err)
		}
		stub = newModelStub(t, "https://api.openai.com", func(hd http.Header) { hd.Set("Authorization", "Bearer "+key) })
	case harnesses.Pi:
		vars := readEnv(t, filepath.Join(local, "pi.env"))
		provider := vars["AGENTSDK_PI_PROVIDER"]
		switch provider {
		case "anthropic":
			stub = anthropicStub(t, vars)
		case "openai":
			key := vars["OPENAI_API_KEY"]
			stub = newModelStub(t, "https://api.openai.com", func(hd http.Header) { hd.Set("Authorization", "Bearer "+key) })
		default:
			t.Fatalf("pi.env names provider %q; the test covers anthropic and openai", provider)
		}
		stub.provider = provider
		protocols = map[string]string{provider: provider}
		config.Model = proto.String(provider + "/" + vars["AGENTSDK_PI_MODEL"])
	}
	var routes []string
	if model := config.GetModel(); model != "" {
		routes = []string{model}
	}

	e := newEnvOnly(t, fakeadapter.AllCaps)
	var launchMu sync.Mutex
	var launches []harnesses.Launch
	e.opener = func(ctx context.Context, h harnesses.Harness, l harnesses.Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
		if o.Probe {
			return e.op.Open(ctx, h, l, o, now, last)
		}
		launchMu.Lock()
		launches = append(launches, l)
		launchMu.Unlock()
		return harnesses.Open(ctx, h, l, o, now, last)
	}
	e.workspace, e.homeRoot = t.TempDir(), homes
	if fileCredential {
		dir := t.TempDir()
		file := filepath.Join(dir, "models")
		if err := os.WriteFile(file, []byte(credential+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e.modelCredential = func() string {
			b, _ := os.ReadFile(file)
			return strings.TrimSpace(string(b))
		}
	} else {
		credential = EgressPlaceholder
		e.credential = credential
	}
	e.gw.SetConfig(config)
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(h): {BaseUrl: stub.srv.URL, ProviderProtocols: protocols, ProviderModels: routes}})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", string(h), "")
	e.gw.UserText("ses_1", "Reply with the single word ok.")

	e.turnCompletes()
	launchMu.Lock()
	for _, l := range launches {
		want := adapter.ModelEndpoint{BaseURL: e.d.tools.base + "/models/ses_1", Token: ToolToken([]byte("tool-key"), "ses_1")}
		if l.Model == nil || l.Model.BaseURL != want.BaseURL || l.Model.Token != want.Token {
			t.Errorf("the harness was launched with model endpoint %+v, want %q with its token", l.Model, want.BaseURL)
		}
	}
	if len(launches) == 0 {
		t.Error("the harness was never launched")
	}
	launchMu.Unlock()
	bearers, paths := stub.requests()
	calls := 0
	for i, b := range bearers {
		model := strings.HasSuffix(paths[i], "/messages") || strings.HasSuffix(paths[i], "/responses")
		if model {
			calls++
		}
		if (model || b != "") && b != credential {
			t.Errorf("request %d to %s authenticated with something other than the model credential", i, paths[i])
		}
	}
	if calls == 0 {
		t.Fatalf("the harness never called the model through the endpoint: %q", paths)
	}
	t.Logf("%s reached the model endpoint at %q", h, paths)
}

func TestModelEndpointClaudeCodeRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.ClaudeCode, false)
}
func TestModelEndpointCodexRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.Codex, false)
}
func TestModelEndpointPiRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.Pi, false)
}

func TestModelForwarderClaudeCodeRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.ClaudeCode, true)
}
func TestModelForwarderCodexRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.Codex, true)
}
func TestModelForwarderPiRealCLI(t *testing.T) {
	testModelEndpoint(t, harnesses.Pi, true)
}

// A deployment provider's model, served under its bare id through the model
// endpoint, takes an effort level on Claude Code and Pi, and fast mode where
// the catalog says the model offers it; elsewhere fast is a failed change.
// The harness runs it with the catalog's context window. The endpoint
// forwards to the Anthropic API, or, with PADDOCK_TEST_MODELS_URL and
// PADDOCK_TEST_MODELS_TOKEN, to a running model endpoint.
func testModelInfo(t *testing.T, h harnesses.Harness, model string, fast bool) {
	bin := pinnedCLIs(t)
	envFile := map[harnesses.Harness]string{harnesses.ClaudeCode: "claude.env", harnesses.Pi: "pi.env"}[h]
	vars := readEnv(t, filepath.Join(repoRoot(t), ".harness-local", envFile))
	isolate(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stub *modelStub
	if gateway := os.Getenv("PADDOCK_TEST_MODELS_URL"); gateway != "" {
		token := os.Getenv("PADDOCK_TEST_MODELS_TOKEN")
		stub = newModelStub(t, gateway, func(hd http.Header) { hd.Set("Authorization", "Bearer "+token) })
	} else {
		stub = anthropicStub(t, vars)
	}
	stub.inspect = true
	endpoint := testEndpoint(t, stub.srv.URL)
	credential := ids.New("cred")

	e := newEnvOnly(t, fakeadapter.AllCaps)
	e.opener, e.workspace, e.credential = e.realOpener(), t.TempDir(), credential
	e.gw.SetConfig(&corev1.Config{Model: proto.String(model), Effort: proto.String("xhigh"), Speed: proto.String("fast")})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(h): endpoint})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", string(h), "")
	e.gw.UserText("ses_1", "Reply with the single word ok.")

	e.turnCompletes()
	var effort, speed *fakegateway.Change
	for _, ev := range e.applied("ses_1") {
		for _, c := range fakegateway.Changes(ev.GetData().GetSessionConfigApplied()) {
			switch c.Change {
			case "effort":
				effort = &c
			case "speed":
				speed = &c
			}
		}
	}
	if effort == nil || effort.Error != nil {
		t.Fatalf("effort xhigh on %s: %v; log:\n%s", model, effort, strings.Join(e.gw.SessionLog("ses_1"), "\n"))
	}
	if speed == nil || (speed.Error == nil) != fast {
		t.Fatalf("speed fast on %s: %v, want applied %v", model, speed, fast)
	}
	stub.mu.Lock()
	efforts, speeds := slices.Clone(stub.efforts), slices.Clone(stub.speeds)
	stub.mu.Unlock()
	if !slices.Contains(efforts, "xhigh") {
		t.Fatalf("no request carried effort xhigh: %q", efforts)
	}
	if slices.Contains(speeds, "fast") != fast {
		t.Fatalf("requests carried speeds %q, want fast %v", speeds, fast)
	}
	var window, want int64
	for _, l := range e.gw.Log() {
		if l.Type() == "session.turn.ended" && l.Event.GetSessionId() == "ses_1" {
			window = l.Event.GetData().GetSessionTurnEnded().GetSummary().GetContext().GetWindowTokens()
		}
	}
	want = endpoint.Models[model].GetContextWindow()
	if window != want {
		t.Fatalf("%s ran %s with a context window of %d tokens, want %d", h, model, window, want)
	}
	t.Logf("%s on %s: effort xhigh applied and sent (%q); speed fast applied %v (%q) %s; context window %d", h, model, efforts, fast, speeds, deref(speed.Error), window)
}

func TestModelInfoEffortClaudeCodeRealCLI(t *testing.T) {
	testModelInfo(t, harnesses.ClaudeCode, "claude-sonnet-5-5", false)
}
func TestModelInfoFastClaudeCodeRealCLI(t *testing.T) {
	testModelInfo(t, harnesses.ClaudeCode, "claude-opus-5-5", true)
}
func TestModelInfoEffortPiRealCLI(t *testing.T) {
	testModelInfo(t, harnesses.Pi, "claude-sonnet-5-5", false)
}

func testEndpoint(t *testing.T, url string) *linkv1.ModelEndpoint {
	e := &linkv1.ModelEndpoint{BaseUrl: url, Models: map[string]*linkv1.ModelInfo{}}
	facts := modelcatalog.FromFile(catalogtest.Models(t,
		modelcatalog.Provider{Name: "anthropic", Protocols: []string{"anthropic"}, Models: []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}},
		modelcatalog.Provider{Name: "openai", Protocols: []string{"openai"}, Models: []string{"gpt-5.5"}},
	))
	for _, p := range facts.Providers() {
		for _, id := range p.Models {
			m, _ := facts.Lookup(id)
			e.Models[id] = &linkv1.ModelInfo{Protocol: p.Protocols[0], Efforts: m.ConfigEfforts(), Fast: slices.Contains(m.Speeds, "fast"), ContextWindow: m.ContextWindow, MaxInputTokens: m.MaxInputTokens, MaxOutputTokens: m.NonStreamingOutputLimit()}
			e.ProviderModels = append(e.ProviderModels, id)
		}
	}
	return e
}
