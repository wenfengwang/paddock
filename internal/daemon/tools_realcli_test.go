// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func pinnedCLIs(t *testing.T) string {
	t.Helper()
	if os.Getenv("PADDOCK_HARNESS_E2E") != "1" {
		t.Skip("set PADDOCK_HARNESS_E2E=1 to run the pinned CLIs")
	}
	bin := filepath.Join(repoRoot(t), ".tools", "node_modules", ".bin")
	for _, cli := range []string{"claude", "codex", "pi"} {
		if _, err := os.Stat(filepath.Join(bin, cli)); err != nil {
			t.Fatalf("the pinned CLIs are not installed: %v; run scripts/install-harnesses.sh", err)
		}
	}
	return bin
}

func readEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("no credentials at %s: %v", path, err)
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out
}

func harnessSetup(t *testing.T, h harnesses.Harness, bin, local string) (home string, env map[string]string) {
	t.Helper()
	home = t.TempDir()
	env = map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	switch h {
	case harnesses.ClaudeCode:
		vars := readEnv(t, filepath.Join(local, "claude.env"))
		env["ANTHROPIC_API_KEY"], env["ANTHROPIC_BASE_URL"] = vars["ANTHROPIC_API_KEY"], anthropicURL(vars)
	case harnesses.Codex:
		vars := readEnv(t, filepath.Join(local, "codex.env"))
		config, err := os.ReadFile(filepath.Join(local, "codex-config.toml"))
		if err != nil {
			t.Skip("no codex-config.toml")
		}
		if err := os.WriteFile(filepath.Join(home, "config.toml"), config, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(filepath.Join(bin, "codex"), "login", "--with-api-key")
		cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
		cmd.Stdin = strings.NewReader(vars["OPENAI_API_KEY"] + "\n")
		if err := cmd.Run(); err != nil {
			t.Fatalf("codex login: %v", err)
		}
	case harnesses.Pi:
		vars := readEnv(t, filepath.Join(local, "pi.env"))
		for name, file := range map[string]map[string]any{
			"settings.json": {"defaultProjectTrust": "always", "quietStartup": true, "enableInstallTelemetry": false,
				"defaultProvider": vars["AGENTSDK_PI_PROVIDER"], "defaultModel": vars["AGENTSDK_PI_MODEL"]},
			"models.json": {"providers": map[string]any{"anthropic": map[string]any{"baseUrl": anthropicURL(vars)}}},
		} {
			data, _ := json.Marshal(file)
			if err := os.WriteFile(filepath.Join(home, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for k, v := range vars {
			if !strings.HasPrefix(k, "AGENTSDK_") {
				env[k] = v
			}
		}
	}
	return home, env
}

// realHarness is a harness outside of a daemon.
type realHarness struct {
	adapter.Adapter
	reports chan adapter.Event
}

func openReal(t *testing.T, h harnesses.Harness, l harnesses.Launch, conversation *string, now *corev1.Config) *realHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	r := &realHarness{reports: make(chan adapter.Event, 4096)}
	a, refused, err := harnesses.Open(ctx, h, l, adapter.Options{Conversation: conversation, Report: func(ev adapter.Event) { r.reports <- ev }}, now, &corev1.Config{})
	if err != nil || len(refused) > 0 {
		t.Fatalf("open: %v, refused: %v", err, refused)
	}
	r.Adapter = a
	t.Cleanup(func() { _ = a.Close() })
	return r
}

// turn runs a turn to its end and gives what the harness reported in it.
func (r *realHarness) turn(t *testing.T, text string) []adapter.Event {
	t.Helper()
	m := &corev1.Message{Id: ids.New("msg"), Kind: string(types.KindUserText), Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}}
	if err := r.StartTurn([]adapter.Message{{Message: m}}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	var all []adapter.Event
	for late := time.After(4 * time.Minute); ; {
		select {
		case ev := <-r.reports:
			all = append(all, ev)
			if data, ok := ev.Data.(*corev1.SessionErrorRaisedData); ok {
				t.Logf("error: %v", data)
			}
			if data, ok := ev.Data.(*corev1.SessionTurnEndedData); ok && ev.ThreadID == types.MainThreadID {
				if data.Error != nil || data.Outcome == string(types.OutcomeStopped) {
					t.Fatalf("the turn ended %v", data)
				}
				return all
			}
		case <-late:
			t.Fatal("the turn did not end")
		}
	}
}

func listenOn(t *testing.T, addr string) net.Listener {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func sendPrompt(n int) string {
	return fmt.Sprintf(`Call the "session_send" tool of the "paddock" MCP server exactly once, with name "approvals" and text "%d". Do not do anything else, then reply with the single word done.`, n)
}

func sentNumbers(e *env) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range e.gw.SessionSends() {
		if seen[s.GetEventId()] {
			continue
		}
		seen[s.GetEventId()] = true
		out = append(out, s.GetText())
	}
	return out
}

func testToolServerRestart(t *testing.T, h harnesses.Harness) {
	bin := pinnedCLIs(t)
	isolate(t)
	home, launchEnv := harnessSetup(t, h, bin, filepath.Join(repoRoot(t), ".harness-local"))
	for k, v := range launchEnv {
		t.Setenv(k, v)
	}

	first := listenOn(t, "127.0.0.1:0")
	addr := first.Addr().String()
	e := newEnvOnly(t, fakeadapter.AllCaps)
	listeners := []net.Listener{first}
	e.tools = func() net.Listener {
		ln := listeners[0]
		listeners = listeners[1:]
		return ln
	}
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenHarnessSession("ses_1", string(h), "")
	e.gw.Wait(func() bool { return e.hasSession("ses_1") })
	ts := e.d.toolServerFor("ses_1")

	a := openReal(t, h, harnesses.Launch{WorkDir: t.TempDir(), Home: home, ToolServer: ts}, nil, &corev1.Config{})

	a.turn(t, sendPrompt(1))
	if got := sentNumbers(e); len(got) != 1 || got[0] != "1" {
		t.Fatalf("sends before the restart: %v", got)
	}

	e.stop()
	a.turn(t, `Call the "session_send" tool of the "paddock" MCP server once with name "approvals" and text "0". If it fails, do not retry; reply with the single word failed.`)
	listeners = append(listeners, listenOn(t, addr))
	e.boot(linkv1.Start_START_RESTART)
	e.gw.Wait(func() bool { return e.hasSession("ses_1") })
	if again := e.d.toolServerFor("ses_1"); *again != *ts {
		t.Fatalf("the restarted daemon serves %+v, want %+v", again, ts)
	}
	a.turn(t, sendPrompt(2))
	if got := sentNumbers(e); len(got) != 2 || got[1] != "2" {
		t.Fatalf("sends after the restart: %v", got)
	}
}

func TestToolServerRestartClaudeCodeRealCLI(t *testing.T) {
	testToolServerRestart(t, harnesses.ClaudeCode)
}
func TestToolServerRestartCodexRealCLI(t *testing.T) { testToolServerRestart(t, harnesses.Codex) }
func TestToolServerRestartPiRealCLI(t *testing.T)    { testToolServerRestart(t, harnesses.Pi) }

func (e *env) hasSession(id string) bool {
	got := make(chan bool, 1)
	if !e.d.post(func() { got <- e.d.sessions[id] != nil }) {
		return false
	}
	return <-got
}

func isolate(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"ANTHROPIC_", "OPENAI_", "CLAUDE", "CODEX_", "PI_"} {
			if strings.HasPrefix(k, prefix) {
				t.Setenv(k, "")
				os.Unsetenv(k)
			}
		}
	}
	t.Setenv("HOME", t.TempDir())
}
