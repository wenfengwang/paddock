// SPDX-License-Identifier: Apache-2.0

package harnesses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

var fakeBin string

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == NativeCommand {
		if err := RunNative(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	dir, err := os.MkdirTemp("", "agentsdk-harnesses-fake-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := fakeharness.Build(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	fakeBin = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return c
}

func launch(t *testing.T) Launch {
	return Launch{WorkDir: t.TempDir(), Home: t.TempDir()}
}

// The harnesses are these, with the capabilities of 262 section 4.1.
func TestCapabilities(t *testing.T) {
	if !slices.Equal(All, []Harness{ClaudeCode, Codex, Pi, Native}) {
		t.Fatalf("unexpected harnesses or order: %v", All)
	}
	images := func(max int64, inline bool) []types.NativeAttachment {
		var out []types.NativeAttachment
		for _, m := range []string{"image/png", "image/jpeg", "image/gif", "image/webp"} {
			out = append(out, types.NativeAttachment{MediaType: m, MaxSize: max, Inline: inline})
		}
		return out
	}
	full := types.Capabilities{DeliverIntoRunningTurn: true, ChildThreads: true, HarnessTurns: true, Tasks: true}
	claude, codex, native := full, full, full
	claude.Attachments = append(images(3_932_160, true), types.NativeAttachment{MediaType: "application/pdf", MaxSize: 20 << 20, Inline: true})
	codex.Attachments = images(0, false)
	native.Attachments = images(3_932_160, true)
	for h, want := range map[Harness]types.Capabilities{
		ClaudeCode: claude,
		Codex:      codex,
		Pi:         {DeliverIntoRunningTurn: true, Attachments: images(3_932_160, true)},
		Native:     native,
	} {
		t.Run(string(h), func(t *testing.T) {
			if got, err := Capabilities(h); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("Capabilities(%s) = %+v, %v; want %+v", h, got, err, want)
			}
			memory := "AGENTS.md"
			if h == ClaudeCode {
				memory = "CLAUDE.md"
			}
			if name, err := MemoryFile(h); err != nil || name != memory {
				t.Errorf("MemoryFile(%s) = %q, %v; want %q", h, name, err, memory)
			}
		})
	}
}

func TestOpenUnknown(t *testing.T) {
	a, _, err := Open(ctx(t), "gemini", launch(t), adapter.Options{}, &corev1.Config{}, &corev1.Config{})
	if err == nil || a != nil {
		t.Fatalf("Open of an unknown harness = %v, %v; want an error and no adapter", a, err)
	}
}

// Open with a conversation that the harness cannot go on with fails with
// ErrConversationLost and returns no adapter.
func TestOpenLost(t *testing.T) {
	id := "no-such-conversation"
	for _, h := range All {
		t.Run(string(h), func(t *testing.T) {
			fakeharness.Use(t, fakeBin, fakeharness.Script{})
			a, _, err := Open(ctx(t), h, launch(t), adapter.Options{Conversation: &id}, &corev1.Config{}, &corev1.Config{})
			if !errors.Is(err, types.ErrConversationLost) || a != nil {
				t.Errorf("Open = %v, %v; want ErrConversationLost and no adapter", a, err)
			}
		})
	}
}

// Each harness process runs in Launch.WorkDir, with its home variable at
// Launch.Home, the daemon's environment and Launch.Env on top. Claude Code
// keeps its memory in Launch.Memory, and Codex keeps none. The scripted process
// exits at once, which is enough to see how it was started, and Open says so.
func TestOpenLaunch(t *testing.T) {
	memory := map[Harness]func(l Launch) string{
		ClaudeCode: func(l Launch) string {
			return `{"autoMemoryDirectory":"` + l.Memory + `","autoMemoryEnabled":true,"env":{"CLAUDE_CODE_DISABLE_AUTO_MEMORY":"","CLAUDE_CODE_DISABLE_CRON":"1"}}`
		},
		Codex: func(Launch) string { return "features.memories=false" },
		Pi:    func(Launch) string { return "" },
	}
	for h, homeVar := range map[Harness]string{
		ClaudeCode: "CLAUDE_CONFIG_DIR",
		Codex:      "CODEX_HOME",
		Pi:         "PI_CODING_AGENT_DIR",
	} {
		t.Run(string(h), func(t *testing.T) {
			state := fakeharness.Use(t, fakeBin, fakeharness.Script{Invocations: []fakeharness.Invocation{
				{ExitAtStart: &fakeharness.Exit{Code: 1, Stderr: "scripted exit"}},
			}})
			t.Setenv("PADDOCK_TEST_BASE", "base")
			t.Setenv("PADDOCK_TEST_SESSION", "another")
			l := launch(t)
			l.Memory, l.Env = t.TempDir(), map[string]string{"PADDOCK_TEST_SESSION": "ses_1"}
			if a, _, err := Open(ctx(t), h, l, adapter.Options{Report: func(adapter.Event) {}}, &corev1.Config{}, &corev1.Config{}); a != nil || err == nil || !strings.Contains(err.Error(), "scripted exit") {
				t.Errorf("Open = %v, %v; want the harness's last words", a, err)
			}
			info := waitInfo(t, state)
			if info.Dir != l.WorkDir || info.Env[homeVar] != l.Home || info.Env["PADDOCK_TEST_BASE"] != "base" {
				t.Errorf("%s ran in %s with %s %q and PADDOCK_TEST_BASE %q; want %s, %s, base",
					h, info.Dir, homeVar, info.Env[homeVar], info.Env["PADDOCK_TEST_BASE"], l.WorkDir, l.Home)
			}
			if got := info.Env["PADDOCK_TEST_SESSION"]; got != "ses_1" {
				t.Errorf("%s ran with PADDOCK_TEST_SESSION %q", h, got)
			}
			if want := memory[h](l); want != "" && !slices.Contains(info.Args, want) {
				t.Errorf("%s ran with %q, without %s", h, info.Args, want)
			}
		})
	}
}

// The values of the variable are what Claude Code 2.1.352 takes for yes, and
// what it does not.
func TestLoadsMemory(t *testing.T) {
	const off = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"
	for _, h := range All {
		if got := LoadsMemory(h, map[string]string{off: "0"}); got != (h == ClaudeCode) {
			t.Errorf("LoadsMemory(%s) = %v", h, got)
		}
	}
	if !LoadsMemory(ClaudeCode, nil) {
		t.Error("Claude Code does not load its memory without the variable")
	}
	for want, values := range map[bool][]string{
		false: {"1", "true", "TRUE", "yes", "Yes", "on", " 1 ", " ON "},
		true:  {"", " ", "0", "false", "no", "off", "2", "y", "enabled"},
	} {
		for _, v := range values {
			if got := LoadsMemory(ClaudeCode, map[string]string{off: v}); got != want {
				t.Errorf("LoadsMemory with %s=%q = %v", off, v, got)
			}
		}
	}
}

// waitInfo waits for the first harness process to record how it started.
func waitInfo(t *testing.T, state fakeharness.State) fakeharness.Info {
	t.Helper()
	path := filepath.Join(state.Dir, "info-1.json")
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil && json.Valid(data) {
			break
		}
	}
	return state.Info(t, 1)
}

func TestOpenModelEndpoint(t *testing.T) {
	m := &adapter.ModelEndpoint{BaseURL: "http://127.0.0.1:9/models", Token: "sandbox-credential", ProviderProtocols: map[string]string{"anthropic": "anthropic"}}
	readJSON := func(t *testing.T, path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	start := func(t *testing.T, h Harness, first fakeharness.Invocation, model string) (Launch, fakeharness.Info) {
		t.Helper()
		state := fakeharness.Use(t, fakeBin, fakeharness.Script{Invocations: []fakeharness.Invocation{first}})
		l, now := launch(t), &corev1.Config{}
		l.Model = m
		if model != "" {
			now.Model = &model
		}
		if a, _, err := Open(ctx(t), h, l, adapter.Options{Report: func(adapter.Event) {}}, now, &corev1.Config{}); err == nil {
			a.Close()
		}
		return l, waitInfo(t, state)
	}
	exit := fakeharness.Invocation{ExitAtStart: &fakeharness.Exit{Code: 1, Stderr: "scripted exit"}}
	t.Run("claude-code", func(t *testing.T) {
		_, info := start(t, ClaudeCode, exit, "")
		if info.Env["ANTHROPIC_BASE_URL"] != m.BaseURL {
			t.Errorf("ANTHROPIC_BASE_URL = %q, want the endpoint", info.Env["ANTHROPIC_BASE_URL"])
		}
		if info.Env["ANTHROPIC_AUTH_TOKEN"] != m.Token {
			t.Errorf("ANTHROPIC_AUTH_TOKEN = %q, want the token", info.Env["ANTHROPIC_AUTH_TOKEN"])
		}
	})
	t.Run("codex", func(t *testing.T) {
		_, info := start(t, Codex, exit, "")
		want := []string{`model_provider="paddock"`, `model_providers.paddock={name="paddock",base_url="http://127.0.0.1:9/models/v1",env_key="PADDOCK_MODEL_TOKEN",wire_api="responses"}`}
		for _, w := range want {
			if !slices.Contains(info.Args, w) {
				t.Errorf("codex args %q lack %s", info.Args, w)
			}
		}
		if info.Env["PADDOCK_MODEL_TOKEN"] != m.Token {
			t.Errorf("PADDOCK_MODEL_TOKEN = %q, want the token", info.Env["PADDOCK_MODEL_TOKEN"])
		}
	})
	t.Run("pi", func(t *testing.T) {
		l, info := start(t, Pi, fakeharness.Invocation{Answers: map[string]json.RawMessage{
			"get_state":         json.RawMessage(`{"model":{"id":"anthropic/claude-x","provider":"paddock"}}`),
			"get_session_stats": json.RawMessage(`{}`), "get_commands": json.RawMessage(`{}`), "prompt": json.RawMessage(`{"disposition":"handled"}`),
		}}, "anthropic/claude-x")
		providers, _ := readJSON(t, filepath.Join(l.Home, "models.json"))["providers"].(map[string]any)
		p, _ := providers["paddock"].(map[string]any)
		models, _ := p["models"].([]any)
		if p["baseUrl"] != m.BaseURL || p["apiKey"] != "$PADDOCK_MODEL_TOKEN" || p["authHeader"] != true || p["api"] != "anthropic-messages" || len(models) != 1 {
			t.Errorf("models.json paddock provider = %v, want the endpoint with the token from the environment and the model over Messages", p)
		}
		if !slices.Contains(info.Args, "--provider") {
			t.Errorf("pi args %q lack --provider paddock", info.Args)
		}
		if info.Env["PADDOCK_MODEL_TOKEN"] != m.Token {
			t.Errorf("PADDOCK_MODEL_TOKEN = %q, want the token", info.Env["PADDOCK_MODEL_TOKEN"])
		}
	})
}
