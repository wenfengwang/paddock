// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// The daemon's environment is the process environment; a value of the settings wins over it, and an empty one takes the
// key out.
func TestProcessEnvInherited(t *testing.T) {
	t.Setenv("PADDOCK_A", "base")
	t.Setenv("PADDOCK_B", "base")
	t.Setenv("PADDOCK_C", "base")
	env := environment(adaptercore.Launch{}, &corev1.Config{Env: map[string]string{"PADDOCK_B": "over", "PADDOCK_C": ""}})
	if env["PADDOCK_A"] != "base" || env["PADDOCK_B"] != "over" {
		t.Errorf("PADDOCK_A = %q and PADDOCK_B = %q, want base and over", env["PADDOCK_A"], env["PADDOCK_B"])
	}
	if _, set := env["PADDOCK_C"]; set {
		t.Error("env holds PADDOCK_C")
	}
}

func TestModelEndpointEnv(t *testing.T) {
	env := newPiEnv(t)
	env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "sandbox-credential"}
	a, state := env.open(t)
	set := a.Env()
	if state.Info(t, 1).Env[endpointTokenEnv] != "sandbox-credential" {
		t.Error("the process env lacks the model token")
	}
	if _, ok := set[endpointTokenEnv]; ok {
		t.Error("Env holds the model token")
	}
	if err := a.SetEnv(map[string]string{endpointTokenEnv: "other"}); err == nil {
		t.Error("SetEnv of the model token was accepted")
	}
}

func register(home string, e *adapter.ModelEndpoint, model string) error {
	_, err := (&Adapter{launch: adaptercore.Launch{Launch: adapter.Launch{Home: home, Model: e}}}).register(model)
	return err
}

func TestEndpointAPI(t *testing.T) {
	protocols := map[string]string{"own": "openai", "anth": "anthropic"}
	endpoint := &adapter.ModelEndpoint{ProviderProtocols: protocols, Models: map[string]adapter.ModelInfo{
		"claude-opus-5-5": {Protocol: "anthropic"}, "gpt-5.5": {Protocol: "openai"}}}
	for model, want := range map[string]string{
		"claude-opus-5-5": "anthropic-messages",
		"gpt-5.5":         "openai-responses",
		"claude-unknown":  "",
		"own/m-1":         "openai-responses",
		"anth/claude-x":   "anthropic-messages",
		"missing/claude":  "",
		"own/":            "",
	} {
		got, err := endpointAPI(endpoint, model)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("endpointAPI(%q) = %q, %v; want %q", model, got, err, want)
		}
	}
	if err := register(t.TempDir(), endpoint, "missing/m"); err == nil || !strings.Contains(err.Error(), `"missing"`) {
		t.Errorf("a provider without a protocol was registered: %v, want an error naming it", err)
	}
}

// A catalog model is registered with the context window, output limit and
// reasoning levels the endpoint gives for it; any other model is registered
// without them.
func TestEndpointModelEfforts(t *testing.T) {
	models := map[string]adapter.ModelInfo{
		"claude-sonnet-5-5": {Protocol: "anthropic", Efforts: []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh, types.EffortXHigh, types.EffortMax},
			ContextWindow: 1_000_000, MaxOutputTokens: 128_000},
		"gpt-5.5": {Protocol: "openai", Efforts: []types.Effort{types.EffortLow, types.EffortMedium, types.EffortHigh, types.EffortXHigh}, Fast: true,
			ContextWindow: 1_050_000, MaxOutputTokens: 128_000},
	}
	for _, tc := range []struct{ model, want string }{
		{"claude-sonnet-5-5", `{"api":"anthropic-messages","compat":{"forceAdaptiveThinking":true,"supportsMidConvoEffort":true},"contextWindow":1000000,"id":"claude-sonnet-5-5","maxTokens":128000,"reasoning":true,` +
			`"thinkingLevelMap":{"high":"high","low":"low","max":"max","medium":"medium","minimal":null,"off":null,"xhigh":"xhigh"}}`},
		{"gpt-5.5", `{"api":"openai-responses","contextWindow":1050000,"id":"gpt-5.5","maxTokens":128000,"reasoning":true,` +
			`"thinkingLevelMap":{"high":"high","low":"low","max":null,"medium":"medium","minimal":null,"off":null,"xhigh":"xhigh"}}`},
		{"own/m-1", `{"api":"openai-responses","id":"own/m-1"}`},
	} {
		home := t.TempDir()
		if err := register(home, &adapter.ModelEndpoint{BaseURL: "http://models.local", ProviderProtocols: map[string]string{"own": "openai"}, Models: models}, tc.model); err != nil {
			t.Fatal(err)
		}
		base, model := registeredModel(t, home)
		if model != tc.want {
			t.Errorf("%s: model = %s, want %s", tc.model, model, tc.want)
		}
		wantBase := "http://models.local"
		if strings.Contains(tc.want, "openai-responses") {
			wantBase += "/v1"
		}
		if base != wantBase {
			t.Errorf("%s: baseUrl = %s, want %s", tc.model, base, wantBase)
		}
		if file, _ := os.ReadFile(filepath.Join(home, "models.json")); !strings.Contains(string(file), `"supportsStrictMode": true`) {
			t.Errorf("%s: Pi will not say which tools are strict, and OpenAI takes them all as strict: %s", tc.model, file)
		}
	}
}

func registeredModel(t *testing.T, home string) (string, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Providers map[string]struct {
			BaseURL string           `json:"baseUrl"`
			Models  []map[string]any `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers[providerName]
	if len(p.Models) != 1 {
		t.Fatalf("registered models = %s, want one", p.Models)
	}
	return p.BaseURL, asJSON(p.Models[0])
}

func asJSON(v map[string]any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func TestAStartWithoutAModelKeepsTheRegistrationForItsAddressAndSession(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "models.json")
	start := func(base, session, model string) {
		t.Helper()
		if err := register(home, &adapter.ModelEndpoint{BaseURL: base, Session: session, Models: map[string]adapter.ModelInfo{
			"gpt-5.5": {Protocol: "openai", ContextWindow: 1_050_000}, "claude-sonnet-5-5": {Protocol: "anthropic"}}}, model); err != nil {
			t.Fatal(err)
		}
	}
	start("http://127.0.0.1:1", "ses_source", "")
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a start without a model wrote %s: %v", file, err)
	}
	for model, path := range map[string]string{"gpt-5.5": "/v1", "claude-sonnet-5-5": ""} {
		start("http://127.0.0.1:1", "ses_source", model)
		_, registered := registeredModel(t, home)
		start("http://127.0.0.1:2", "ses_fork", "")
		if base, now := registeredModel(t, home); base != "http://127.0.0.1:2"+path || now != registered {
			t.Errorf("registered %s at %s, want %s at the new address", now, base, registered)
		}
		if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), "ses_fork") || strings.Contains(string(b), "ses_source") {
			t.Errorf("the calls are not booked on the session that makes them: %v\n%s", err, b)
		}
	}
	if err := os.WriteFile(file, []byte(`{"providers":{"paddock":null}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	start("http://127.0.0.1:2", "ses_fork", "")
}

func TestEndpointModelLimits(t *testing.T) {
	for _, tc := range []struct {
		window, input, output int64
		want                  string
	}{
		{100, 75, 30, `{"api":"api","contextWindow":75,"id":"id","maxTokens":30}`},
		{75, 100, -1, `{"api":"api","contextWindow":75,"id":"id"}`},
		{0, 75, 0, `{"api":"api","contextWindow":75,"id":"id"}`},
		{100, 0, 30, `{"api":"api","contextWindow":100,"id":"id","maxTokens":30}`},
		{-1, 0, 30, `{"api":"api","id":"id","maxTokens":30}`},
		{0, -1, 0, `{"api":"api","id":"id"}`},
	} {
		m := adapter.ModelInfo{ContextWindow: tc.window, MaxInputTokens: tc.input, MaxOutputTokens: tc.output}
		if got := asJSON(endpointModel("id", "api", m)); got != tc.want {
			t.Errorf("limits %+v: got %s, want %s", m, got, tc.want)
		}
	}
}

func TestEndpointModelSwitch(t *testing.T) {
	env := newPiEnv(t)
	env.writeSession(t, "s1")
	settings := filepath.Join(env.home, "settings.json")
	const policy = `{"compaction":{"enabled":false,"reserveTokens":160000}}`
	if err := os.WriteFile(settings, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint := &adapter.ModelEndpoint{BaseURL: "http://models.local", ProviderProtocols: map[string]string{"byo": "openai", "paddock": "openai"}, Models: map[string]adapter.ModelInfo{
		"gpt-6.3-astra":         {Protocol: "openai", ContextWindow: 1_050_000, MaxInputTokens: 922_000, MaxOutputTokens: 128_000},
		"gemini-helium":         {Protocol: "openai", ContextWindow: 1_048_576, MaxOutputTokens: 65_536},
		"paddock/gpt-6.3-astra": {Protocol: "openai", MaxInputTokens: 32_000, MaxOutputTokens: 8_192},
	}}
	steps := []struct {
		model  string
		window int64
		want   string
	}{
		{"gpt-6.3-astra", 922_000, `{"api":"openai-responses","contextWindow":922000,"id":"gpt-6.3-astra","maxTokens":128000}`},
		{"gemini-helium", 1_048_576, `{"api":"openai-responses","contextWindow":1048576,"id":"gemini-helium","maxTokens":65536}`},
		{"byo/gpt-6.3-astra", 0, `{"api":"openai-responses","id":"byo/gpt-6.3-astra"}`},
		{"gpt-6.3-astra", 922_000, `{"api":"openai-responses","contextWindow":922000,"id":"gpt-6.3-astra","maxTokens":128000}`},
		{"paddock/gpt-6.3-astra", 32_000, `{"api":"openai-responses","contextWindow":32000,"id":"paddock/gpt-6.3-astra","maxTokens":8192}`},
	}
	var invs []fakeharness.Invocation
	for _, step := range steps {
		var tr traffic
		if step.window == 0 {
			tr = turn()
		}
		invs = append(invs, runs(t, "paddock", step.model, step.window, tr))
	}
	env.endpoint = endpoint
	a, state := env.openWith(t, adapter.Options{Conversation: ptr("s1")}, &corev1.Config{Model: &steps[0].model}, invs...)
	for i, step := range steps {
		if err := a.SetModel(step.model); err != nil {
			t.Fatalf("switch to %s: %v", step.model, err)
		}
		if _, got := registeredModel(t, env.home); got != step.want {
			t.Errorf("registered %s, want %s", got, step.want)
		}
		args := strings.Join(state.Info(t, i+1).Args, " ")
		if !strings.Contains(args, "--session-id s1 --provider paddock --model "+step.model+" ") {
			t.Errorf("%s: args %q", step.model, args)
		}
		if step.window == 0 {
			a.give("m1")
			evs := untilTurnEnded(t, a)
			ended := ofType[turnEnded](evs)
			if len(ended) != 1 || lastEnd(evs) != types.OutcomeCompleted || ended[0].Summary == nil {
				t.Fatalf("want a completed turn with a summary, got %s", adaptertest.Describe(evs))
			}
			if got := ended[0].Summary.Context; got != nil {
				t.Errorf("new model inherited context %+v", got)
			}
		}
	}
	if got, err := os.ReadFile(settings); err != nil || string(got) != policy {
		t.Errorf("compaction settings changed: %s, %v", got, err)
	}
}

func TestEndpointModelIsTheOneAskedFor(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		accepted    bool
	}{
		{"exact", `{"provider":"paddock","id":"byo/m","contextWindow":93000}`, true},
		{"none", `null`, false},
		{"wrong provider", `{"provider":"other","id":"byo/m","contextWindow":1000}`, false},
		{"wrong id", `{"provider":"paddock","id":"m","contextWindow":1000}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPiEnv(t)
			env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", ProviderProtocols: map[string]string{"byo": "openai"},
				Models: map[string]adapter.ModelInfo{"original": {Protocol: "openai"}}}
			second := fakeharness.Invocation{Answers: map[string]json.RawMessage{"get_state": json.RawMessage(`{"model":` + tc.state + `}`)}}
			a, _ := env.openWith(t, adapter.Options{}, &corev1.Config{Model: ptr("original")}, runs(t, "paddock", "original", 91000, nil), second)
			if refused := a.runs(); len(refused) > 0 {
				t.Fatalf("refused %v", refused)
			}
			if err := a.SetModel("byo/m"); (err == nil) != tc.accepted {
				t.Fatalf("SetModel error = %v, want accepted %t", err, tc.accepted)
			}
		})
	}
}

func TestEndpointModelRefusal(t *testing.T) {
	for _, when := range []string{"idle", "during turn"} {
		t.Run(when, func(t *testing.T) {
			env := newPiEnv(t)
			env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", ProviderProtocols: map[string]string{"byo": "openai"},
				Models: map[string]adapter.ModelInfo{"original": {Protocol: "openai", ContextWindow: 120_000, MaxInputTokens: 92_000, MaxOutputTokens: 4_096}}}
			var tr traffic
			if when == "during turn" {
				tr.prompt()
				tr.steer("s1", "go on")
				tr.steerTaken("go on")
				tr.settled(false)
			}
			restored := runs(t, "paddock", "original", 91000, nil)
			restored.Answers["get_session_stats"] = json.RawMessage(`{"contextUsage":{"contextWindow":90000}}`)
			a, _ := env.openWith(t, adapter.Options{}, &corev1.Config{Model: ptr("original")}, runs(t, "paddock", "original", 91000, tr), runs(t, "byo", "refused", 7000, nil), restored)
			checkOriginal := func() {
				t.Helper()
				if got := a.Live().GetModel(); got != "original" {
					t.Fatalf("Pi runs %q", got)
				}
				if _, got := registeredModel(t, env.home); got != `{"api":"openai-responses","contextWindow":92000,"id":"original","maxTokens":4096}` {
					t.Errorf("registered %s, want the original model and limits", got)
				}
			}
			checkOriginal()
			if when == "during turn" {
				a.give("m1")
			}
			if err := a.SetModel("missing/model"); err == nil || !strings.Contains(err.Error(), "no protocol") {
				t.Fatalf("model with no provider protocol: %v", err)
			}
			no := a.Set(func(now *corev1.Config) { now.Model = ptr("byo/refused") })["model"]
			if when == "during turn" {
				if no != nil {
					t.Fatal(no)
				}
				checkOriginal()
				if err := a.Deliver(userMsg("m2", "go on")); err != nil {
					t.Fatal(err)
				}
				untilTurnEnded(t, a)
				no = a.runs()["model"]
			}
			if no == nil || !strings.Contains(no.Error(), "byo/refused") {
				t.Errorf("a different provider's model is refused with %v", no)
			}
			if got := a.Live().GetModel(); got != "refused" {
				t.Fatalf("model after the refusal = %q; want the one that Pi runs", got)
			}
			if err := a.SetModel("original"); err != nil {
				t.Fatal(err)
			}
			checkOriginal()
			if window := a.Live().Context.WindowTokens; window != 90_000 {
				t.Fatalf("restored context window = %d; want Pi's report", window)
			}
		})
	}
}

func TestModelEndpointNeedsAModel(t *testing.T) {
	env := newPiEnv(t)
	env.writeSession(t, "s1")
	const registration = `{"contextWindow":20000,"id":"claude-x"}`
	if err := os.WriteFile(filepath.Join(env.home, "models.json"), []byte(`{"providers":{"paddock":{"models":[`+registration+`]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", Models: map[string]adapter.ModelInfo{"claude-x": {Protocol: "anthropic", MaxInputTokens: 16_000}}}
	a, _ := env.openWith(t, adapter.Options{Conversation: ptr("s1")}, &corev1.Config{}, runs(t, "anthropic", "claude-x", 0, nil))
	if no := a.runs()["model"]; no == nil || !strings.Contains(no.Error(), "needs a model") {
		t.Errorf("a different provider's model is refused with %v", no)
	}
	if _, got := registeredModel(t, env.home); got != registration {
		t.Errorf("a different provider's model changed the registration to %s", got)
	}
}

// A conversation goes on with the model that its earlier process ran on the endpoint, as long as the endpoint has it.
func TestEndpointModelOfAReopenedConversation(t *testing.T) {
	env := newPiEnv(t)
	env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t", Models: map[string]adapter.ModelInfo{"m-1": {Protocol: "anthropic"}}}
	if err := register(env.home, env.endpoint, "m-1"); err != nil {
		t.Fatal(err)
	}
	a, _ := env.open(t, runs(t, "paddock", "m-1", 1000, turn()))
	a.give("m1")
	if evs := untilTurnEnded(t, a); lastEnd(evs) != types.OutcomeCompleted {
		t.Fatalf("the turn ended with %s", adaptertest.Describe(evs))
	}
	a.Close()

	env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "t"}
	a, _ = env.open(t, runs(t, "paddock", "m-1", 1000, turn()))
	if no := a.runs()["model"]; no == nil || !strings.Contains(no.Error(), "names no protocol") {
		t.Errorf("a model that the endpoint no longer has is refused with %v", no)
	}
	if m := a.Live().GetModel(); m != "m-1" {
		t.Errorf("Pi runs %q", m)
	}
}

func TestEndpointModelResumeLimits(t *testing.T) {
	known := adapter.ModelInfo{ContextWindow: 1_050_000, MaxInputTokens: 922_000, MaxOutputTokens: 128_000}
	for _, tc := range []struct {
		name, command, registered string
		info                      adapter.ModelInfo
	}{
		{"prompt", "prompt", `{"id":"byo/m","contextWindow":1050000,"maxTokens":128000}`, known},
		{"compact", "compact", `{"id":"byo/m","contextWindow":1050000,"maxTokens":128000}`, known},
		{"current", "prompt", "", known},
		{"Pi defaults", "prompt", "", adapter.ModelInfo{}},
		{"other full id", "prompt", `{"id":"m","contextWindow":1050000}`, known},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPiEnv(t)
			env.writeSession(t, "s1")
			env.endpoint = &adapter.ModelEndpoint{BaseURL: "http://models.local", ProviderProtocols: map[string]string{"byo": "openai"},
				Models: map[string]adapter.ModelInfo{"byo/m": tc.info}}
			refresh := tc.registered != ""
			if refresh {
				file := `{"providers":{"paddock":{"models":[` + tc.registered + `]}}}`
				if err := os.WriteFile(filepath.Join(env.home, "models.json"), []byte(file), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := register(env.home, env.endpoint, "byo/m"); err != nil {
				t.Fatal(err)
			}
			tr := turn()
			if tc.command == "compact" {
				tr = nil
				tr.send(`{"id":"k1","type":"compact"}`)
				tr.recv(`{"id":"k1","type":"response","command":"compact","success":true,"data":` + compactResult + `}`)
			}
			var invs []fakeharness.Invocation
			if refresh {
				first := runs(t, "paddock", "byo/m", 1_050_000, nil)
				first.RejectMethod = tc.command
				invs = append(invs, first)
			}
			invs = append(invs, runs(t, "paddock", "byo/m", 922_000, tr))
			a, state := env.openWith(t, adapter.Options{Conversation: ptr("s1")}, &corev1.Config{}, invs...)
			var err error
			if tc.command == "compact" {
				err = a.Compact(compactMessage("c1"))
			} else {
				err = a.StartTurn(userMsg("m1", "first"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if evs := untilTurnEnded(t, a); lastEnd(evs) != types.OutcomeCompleted {
				t.Fatalf("%s did not complete: %s", tc.command, adaptertest.Describe(evs))
			}
			want := `{"api":"openai-responses","contextWindow":922000,"id":"byo/m","maxTokens":128000}`
			if tc.info.ContextWindow == 0 {
				want = `{"api":"openai-responses","id":"byo/m"}`
			}
			if refresh {
				if args := strings.Join(state.Info(t, 2).Args, " "); !strings.Contains(args, "--session-id s1 --provider paddock --model byo/m ") {
					t.Errorf("resume args %s", args)
				}
			}
			if _, got := registeredModel(t, env.home); got != want {
				t.Errorf("registered %s, want %s", got, want)
			}
		})
	}
}

func TestEndpointSendsTheSessionHeader(t *testing.T) {
	home := t.TempDir()
	if err := register(home, &adapter.ModelEndpoint{BaseURL: "http://models.local", Session: "ses_1", Models: map[string]adapter.ModelInfo{"gpt-5.5": {Protocol: "openai"}}}, "gpt-5.5"); err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Providers map[string]struct {
			Headers map[string]string `json:"headers"`
		} `json:"providers"`
	}
	if err := adaptercore.ReadJSON(filepath.Join(home, "models.json"), &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers[providerName].Headers["Paddock-Session"]; got != "ses_1" {
		t.Fatalf("Paddock-Session = %q", got)
	}
}
