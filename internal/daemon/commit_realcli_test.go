// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var realModels = map[harnesses.Harness]string{
	harnesses.ClaudeCode: "claude-sonnet-5-5",
	harnesses.Codex:      "gpt-5.5",
	harnesses.Pi:         "claude-sonnet-5-5",
	harnesses.Native:     "gpt-5.5",
}

func newRealRunEnv(t *testing.T, files map[string]string) (*runEnv, *fakeModel) {
	t.Helper()
	isolateHarnesses(t)
	stub := newFakeModel(t)
	e := newRunEnv(t)
	e.real = true
	if err := os.MkdirAll(e.paths.UserHome(), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", e.paths.UserHome())
	e.gw.SetDirectory(files)
	endpoints := map[string]*linkv1.ModelEndpoint{}
	for h := range realModels {
		endpoints[string(h)] = testEndpoint(t, stub.srv.URL)
	}
	e.gw.SetModelEndpoints(endpoints)
	return e, stub
}

func (e *runEnv) realSession(sid string, h harnesses.Harness, mode string) {
	e.gw.OpenHarnessSession(sid, string(h), "")
	e.gw.SetSessionSettings(sid, &corev1.Config{Model: proto.String(realModels[h]), PermissionMode: proto.String(mode)})
}

func (e *runEnv) ask(sid, text string) string {
	e.t.Helper()
	n := 1
	for _, l := range e.gw.SessionLog(sid) {
		if strings.HasPrefix(l, "session.turn.ended") {
			n++
		}
	}
	e.gw.UserText(sid, text)
	return e.turnEnds(sid, n)
}

// turnEnds waits for the end of a turn, and before it for two trials of at most three minutes each.
func (e *runEnv) turnEnds(sid string, n int) string {
	e.t.Helper()
	for end := time.Now().Add(7 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		var ends []string
		for _, l := range e.gw.SessionLog(sid) {
			if strings.HasPrefix(l, "session.turn.ended") {
				ends = append(ends, l)
			}
		}
		if len(ends) >= n {
			return ends[n-1]
		}
		if time.Now().After(end) {
			e.t.Fatalf("turn %d did not end; log:\n%s", n, strings.Join(e.gw.SessionLog(sid), "\n"))
		}
	}
}

func requireSandbox(t *testing.T) {
	t.Helper()
	if out, err := exec.Command("bwrap", "--unshare-user", "--unshare-net", "--ro-bind", "/", "/", "--dev", "/dev", "true").CombinedOutput(); err != nil {
		t.Skipf("this machine cannot run a harness's own sandbox: %v: %s", err, out)
	}
}

func TestACommitGoesLiveInEveryModeRealCLI(t *testing.T) {
	const question = "Be kind from now on."
	for _, c := range []struct {
		harness harnesses.Harness
		mode    string
	}{
		{harnesses.ClaudeCode, "bypass"}, {harnesses.ClaudeCode, "workspace"},
		{harnesses.Codex, "bypass"}, {harnesses.Codex, "workspace"}, {harnesses.Codex, "auto"},
		{harnesses.Pi, "bypass"},
		{harnesses.Native, "bypass"},
	} {
		t.Run(string(c.harness)+" "+c.mode, func(t *testing.T) {
			if c.mode != "bypass" {
				requireSandbox(t)
			}
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n"})
			results := make(chan string, 10)
			stub.script(func(m modelCall) modelAnswer {
				switch name, _ := m.shell(""); {
				case name == "" || !strings.Contains(m.body, question):
					return modelAnswer{text: "ok"}
				case m.result == nil:
					return modelAnswer{command: "cd ~/.paddock && echo 'Be kind.' > AGENTS.md && git commit -qam 'Be kind'; git pull"}
				default:
					results <- *m.result
					return modelAnswer{text: "done"}
				}
			})
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.waitFile("AGENTS.md", "Be brief.\n")
			e.waitFile(agentdir.ReadmeName, agentdir.Readme)
			e.realSession("ses_1", c.harness, c.mode)
			end := e.ask("ses_1", question)
			var printed string
			select {
			case printed = <-results:
			default:
			}
			live := e.gw.LiveCommit()
			if !strings.Contains(end, " completed") || !strings.Contains(printed, "Live: "+live[:7]+"\n") || !strings.Contains(printed, "Already up to date.") || e.gw.Files(live)["AGENTS.md"] != "Be kind.\n" {
				t.Errorf("the turn ended %q, and the command printed\n%s", end, printed)
			}
			if p := e.gw.Pushes(); len(p) != 1 || p[0].GetSessionId() != "ses_1" {
				t.Errorf("pushes: %v, want one that names the session", p)
			}
		})
	}
}

// An agent may change in its home what the settings brought there. That is told with the next settings, not before each
// turn.
func TestTurnsOnTheSameSettingsTellNothingRealCLI(t *testing.T) {
	for _, h := range []harnesses.Harness{harnesses.ClaudeCode, harnesses.Codex, harnesses.Pi} {
		t.Run(string(h), func(t *testing.T) {
			e, _ := newRealRunEnv(t, map[string]string{
				"paddock.yaml":          realYAML(h, realModels[h], "  skills:\n    - name: greet\n      path: skills/greet\n"),
				"AGENTS.md":             "Be brief.\n",
				"skills/greet/SKILL.md": "---\nname: greet\ndescription: Greets a person\n---\nGreet.\n",
			})
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.gw.OpenHarnessSession("ses_1", string(h), "")
			for turn := range 3 {
				if end := e.ask("ses_1", "And now?"); !strings.Contains(end, " completed") {
					t.Fatalf("turn %d ended %q", turn+1, end)
				}
				all := e.launches()
				notes := filepath.Join(all[len(all)-1].Home, "skills", "greet", "notes.md")
				if err := os.WriteFile(notes, []byte("Ada likes tea.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if told := e.logged("session.config.applied"); len(told) != 1 {
				t.Errorf("the settings are told %d times, want once: %v", len(told), told)
			}
		})
	}
}
