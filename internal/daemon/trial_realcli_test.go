// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

const secret, noSuchModel, codexDefault = "ghp_topsecret0123", "no-such-model", "gpt-6.3-astra"

type realTrial struct {
	*runEnv
	t        *testing.T
	harness  harnesses.Harness
	stub     *fakeModel
	good     string
	bad      string
	missing  string
	codeMode bool
	says     string
	repair   func()
}

func newRealTrial(t *testing.T, h harnesses.Harness, model string) *realTrial {
	e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": realYAML(h, model, ""), "AGENTS.md": "Be brief.\n"})
	endpoint := testEndpoint(t, stub.srv.URL)
	for _, id := range []string{noSuchModel, codexDefault, modelWithoutAuto} {
		endpoint.Models[id] = endpoint.Models[realModels[h]]
		endpoint.ProviderModels = append(endpoint.ProviderModels, id)
	}
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{string(h): endpoint})
	secrets := secretenv.Path(e.paths.Root)
	if err := os.MkdirAll(filepath.Dir(secrets), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secrets, []byte(`{"credentials":[],"secrets":[{"name":"GITHUB_TOKEN","value":"`+secret+`","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return &realTrial{runEnv: e, t: t, harness: h, stub: stub}
}

func (e *realTrial) start() {
	e.t.Helper()
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.gw.OpenHarnessSession("ses_1", string(e.harness), "")
	if end := e.ask("ses_1", "The first question."); !strings.Contains(end, " completed") {
		e.t.Fatalf("the first turn ended %q", end)
	}
	e.good = e.gw.LiveCommit()
	e.wantReport(1, "ses_1", e.good, "")
}

func realYAML(h harnesses.Harness, model, config string) string {
	if model != "" {
		config = "  model: " + model + "\n" + config
	}
	return fmt.Sprintf("harness: %s\ninstructions: AGENTS.md\nconfig:\n  permission_mode: bypass\n%s", h, config)
}

func (e *realTrial) change(model, config string) {
	e.bad = e.gw.AgentCommit("Add a launch flag", map[string]string{"paddock.yaml": realYAML(e.harness, model, config)})
}

func (e *realTrial) kill() {
	e.t.Helper()
	dir := e.t.TempDir()
	at := filepath.Join(dir, secret)
	write := func(name, text string, mode os.FileMode) {
		if err := os.WriteFile(name, []byte(text), mode); err != nil {
			e.t.Error(err)
		}
	}
	switch e.harness {
	case harnesses.ClaudeCode:
		write(at, "", 0o644)
		e.repair = func() { os.Remove(at) }
		e.says = "ENOTDIR"
		e.change(realModels[e.harness], "  env:\n    TMPDIR: "+at+"/tmp\n")
	case harnesses.Pi:
		e.repair = func() { write(at+".js", "", 0o644) }
		e.says = "Error: Cannot find module"
		e.change(realModels[e.harness], "  env:\n    NODE_OPTIONS: --require "+at+".js\n")
	case harnesses.Codex:
		real, err := exec.LookPath("codex")
		if err != nil {
			e.t.Fatal(err)
		}
		write(filepath.Join(dir, "codex"), fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = app-server ] && grep -qs 'Exit at once' \"$CODEX_HOME/rules/paddock.rules\" && [ ! -e '%s' ]; then\n\techo \"Error: bad flag $GITHUB_TOKEN\" >&2\n\texit 1\nfi\nexec '%s' \"$@\"\n", at, real), 0o755)
		e.t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		e.repair = func() { write(at, "", 0o644) }
		e.says = "Error: bad flag"
		e.bad = e.gw.AgentCommit("Add a launch flag", map[string]string{
			"paddock.yaml": realYAML(e.harness, realModels[e.harness], "  rules:\n    deny:\n      - prefix_rule(pattern=[\"git\", \"push\"], decision=\"forbidden\", justification=\"Exit at once\")\n"),
			"AGENTS.md":    "Be brief and exact.\n",
		})
	}
}

func (e *realTrial) story() string {
	out := e.gw.SessionLog("ses_1")
	for _, ev := range e.logged("session.error.raised") {
		out = append(out, ev.GetData().GetSessionErrorRaised().GetMessage())
	}
	return strings.Join(out, "\n")
}

func (e *realTrial) failures() []*corev1.AgentCommitStartFailedData {
	var out []*corev1.AgentCommitStartFailedData
	for _, ev := range e.logged("agent.commit.start_failed") {
		out = append(out, ev.GetData().GetAgentCommitStartFailed())
	}
	return out
}

func (e *realTrial) wantFailures(n int, says string) {
	e.t.Helper()
	got := e.failures()
	if len(got) != n {
		e.t.Fatalf("%d failed attempts, want %d: %v", len(got), n, got)
	}
	for i, f := range got {
		if f.GetCommit() != e.bad || f.GetSessionId() != "ses_1" || f.GetAttempt() != int64(i+1) || !strings.Contains(f.GetError().GetMessage(), says) || strings.Contains(f.String(), secret) {
			e.t.Errorf("attempt %d of %.7s: %v, want it to say %q", i+1, e.bad, f, says)
		}
	}
	if n > 0 {
		e.t.Logf("the last attempt: %v", got[n-1].GetError())
	}
}

func (e *realTrial) wantReport(n int, session, commit, says string) {
	e.t.Helper()
	e.gw.Wait(func() bool { return len(e.gw.VersionReports()) >= n })
	all := e.gw.VersionReports()
	r := all[len(all)-1]
	if len(all) != n || r.GetCommit() != commit || r.GetSessionId() != session || (r.GetError() != nil) != (says != "") || !strings.Contains(r.GetError().GetMessage(), says) || strings.Contains(r.String(), secret) {
		e.t.Fatalf("the reports are %v, want %d, the last of %.7s from %s saying %q", all, n, commit, session, says)
	}
}

func (e *realTrial) serverFailed(name string) {
	e.t.Helper()
	var got []serverStatus
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if json.Unmarshal([]byte(fields(e.t, e.status("agent.json"))["mcpServers"]), &got) == nil && len(got) == 1 && got[0].Name == name && got[0].State == "failed" {
			break
		}
	}
	if len(got) != 1 || got[0].State != "failed" || got[0].Error == nil || *got[0].Error == "" {
		e.t.Errorf("status/agent.json says %v, want that %s failed, and why", fields(e.t, e.status("agent.json"))["mcpServers"], name)
	} else {
		e.t.Logf("%s failed: %s", name, *got[0].Error)
	}
	for _, ev := range e.logged("session.config.applied") {
		for _, c := range fakegateway.Changes(ev.GetData().GetSessionConfigApplied()) {
			if c.Change == "mcpServers."+name && c.Error != nil {
				e.t.Errorf("the change of %s failed: %s", name, *c.Error)
			}
		}
	}
}

func (e *realTrial) serverGone(name string) {
	e.t.Helper()
	var last []*corev1.LiveMCPServer
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		reports := e.gw.LiveReports()
		last = reports[len(reports)-1].GetFacts().GetMcpServers().GetValues()
		if !slices.ContainsFunc(last, func(s *corev1.LiveMCPServer) bool { return s.GetName() == name }) {
			return
		}
	}
	e.t.Errorf("the harness still has %s: %v", name, last)
}

func (e *realTrial) remembers(questions ...string) {
	e.t.Helper()
	body := e.stub.asked(questions[len(questions)-1])
	for _, q := range questions {
		if n := strings.Count(body, q); n != 1 {
			e.t.Errorf("the model reads %q %d times:\n%s", q, n, body)
		}
	}
}

// trials are the attempts so far. The other harnesses are the sessions' own.
func (e *realTrial) trials() (n int) {
	for _, l := range e.launches() {
		if filepath.Base(l.Home) == trialHome {
			n++
		}
	}
	return n
}

// nothingLeft waits until neither the home of a trial nor a process that has it is left.
func (e *realTrial) nothingLeft() {
	e.t.Helper()
	home, left := filepath.Join(e.paths.Sessions(), trialHome), []string{}
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		left = left[:0]
		if _, err := os.Stat(home); !errors.Is(err, fs.ErrNotExist) {
			left = append(left, home)
		}
		if left = append(left, processesOf(home)...); len(left) == 0 {
			return
		}
	}
	e.t.Errorf("left of a trial: %v", left)
}

// processesOf are the processes that have a directory in their environment.
func processesOf(dir string) []string {
	all, _ := filepath.Glob("/proc/[0-9]*/environ")
	return slices.DeleteFunc(all, func(p string) bool {
		env, err := os.ReadFile(p)
		return err != nil || !strings.Contains(string(env), dir)
	})
}

func (e *realTrial) rolledBack(says string) {
	e.t.Helper()
	question := "Look at today's issues."
	printed := make(chan string, 1)
	e.stub.script(func(m modelCall) modelAnswer {
		name, _ := m.shell("")
		switch {
		case e.missing != "" && m.Model == e.missing:
			return modelAnswer{status: http.StatusNotFound, message: "model: " + e.missing}
		case name == "" || !strings.Contains(m.body, question):
			return modelAnswer{text: "ok"}
		case m.result == nil:
			return modelAnswer{command: fmt.Sprintf("git -C ~/.paddock log -p %.7s..%.7s", e.good, e.bad)}
		default:
			select {
			case printed <- *m.result:
			default:
			}
			return modelAnswer{text: "done"}
		}
	})
	began := time.Now()
	if end := e.ask("ses_1", question); !strings.Contains(end, " completed") {
		e.t.Fatalf("the turn ended %q:\n%s", end, e.story())
	}
	e.t.Logf("the trial and the turn took %s", time.Since(began).Round(time.Millisecond))
	e.wantFailures(4, says)
	e.wantReport(2, "ses_1", e.bad, says)
	e.nothingLeft()
	e.remembers("The first question.", question)
	select {
	case out := <-printed:
		if !strings.Contains(out, "Add a launch flag") || !strings.Contains(out, "+++ b/paddock.yaml") {
			e.t.Errorf("git log printed %q", out)
		}
	default:
		if !e.codeMode {
			e.t.Error("the model did not get to run git log")
		}
	}
	if live := e.gw.LiveCommit(); live == e.bad || e.gw.Files(live)["paddock.yaml"] != e.gw.Files(e.good)["paddock.yaml"] {
		e.t.Errorf("live is %.7s, %.7s failed", live, e.bad)
	}
	turns := slices.DeleteFunc(e.gw.SessionLog("ses_1"), func(l string) bool { return !strings.HasPrefix(l, "session.turn.started") })
	if len(turns) != 2 {
		e.t.Errorf("%d turns, want 2", len(turns))
	}
	if end := e.ask("ses_1", "And after that?"); !strings.Contains(end, " completed") || len(e.gw.VersionReports()) != 2 {
		e.t.Errorf("the next turn ended %q, the reports are %v", end, e.gw.VersionReports())
	}
	e.remembers("The first question.", question, "And after that?")
	e.boot(linkv1.Start_START_CRASH, "")
	if end := e.ask("ses_1", "And at last?"); !strings.Contains(end, " completed") {
		e.t.Errorf("the turn of the next daemon ended %q", end)
	}
	e.remembers("The first question.", question, "And after that?", "And at last?")
}

func TestATrialRealCLI(t *testing.T) {
	for _, h := range []harnesses.Harness{harnesses.ClaudeCode, harnesses.Codex, harnesses.Pi, harnesses.Native} {
		t.Run(string(h), func(t *testing.T) {
			if h != harnesses.Native {
				t.Run("a setting that ends the process", func(t *testing.T) {
					e := newRealTrial(t, h, realModels[h])
					e.start()
					e.kill()
					e.rolledBack(e.says)
				})
				t.Run("it starts at the third attempt", func(t *testing.T) {
					e := newRealTrial(t, h, realModels[h])
					e.start()
					e.opening = func() {
						if e.trials() == 3 {
							e.repair()
						}
					}
					e.kill()
					if end := e.ask("ses_1", "The second question."); !strings.Contains(end, " completed") {
						t.Fatalf("the turn ended %q:\n%s", end, e.story())
					}
					e.wantFailures(2, e.says)
					e.wantReport(2, "ses_1", e.bad, "")
					e.nothingLeft()
					e.remembers("The first question.", "The second question.")
				})
			}
			noModel := func(name, good, missing string) {
				t.Run(name, func(t *testing.T) {
					e := newRealTrial(t, h, good)
					e.missing, e.codeMode = missing, good == ""
					e.start()
					e.change(missing, "")
					e.rolledBack(missing)
				})
			}
			noModel("no such model", realModels[h], noSuchModel)
			if h == harnesses.Codex {
				noModel("no such model, with another compaction", realModels[h], codexDefault)
				noModel("no such model, after the default", "", realModels[h])
			}
			t.Run("a broken MCP server", func(t *testing.T) {
				e := newRealTrial(t, h, realModels[h])
				e.start()
				e.change(realModels[h], "  mcp_servers:\n    - name: docs\n      kind: stdio\n      command: node\n      args: [/no/such.js]\n")
				if end := e.ask("ses_1", "The second question."); !strings.Contains(end, " completed") {
					t.Fatalf("the turn ended %q:\n%s", end, e.story())
				}
				e.wantFailures(0, "")
				e.wantReport(2, "ses_1", e.bad, "")
				e.serverFailed("docs")
				e.change(realModels[h], "")
				if end := e.ask("ses_1", "The third question."); !strings.Contains(end, " completed") {
					t.Fatalf("the turn ended %q:\n%s", end, e.story())
				}
				e.serverGone("docs")
			})
			t.Run("no version gets an answer", func(t *testing.T) {
				e := newRealTrial(t, h, realModels[h])
				e.start()
				e.stub.script(func(modelCall) modelAnswer {
					return modelAnswer{status: http.StatusForbidden, message: "this key has expired"}
				})
				e.change(realModels[h], "  effort: low\n")
				began := time.Now()
				if end := e.ask("ses_1", "The second question."); !strings.Contains(end, " failed") {
					t.Fatalf("the turn ended %q", end)
				}
				t.Logf("the trial and the turn took %s", time.Since(began).Round(time.Millisecond))
				if got := e.failures(); len(got) < 3 || got[2].GetCommit() != e.bad || got[2].GetAttempt() != 3 {
					t.Errorf("the failed attempts are %v", got)
				}
				if live := e.gw.LiveCommit(); live != e.bad || len(e.gw.VersionReports()) != 1 {
					t.Errorf("live is %.7s, want %.7s; the reports are %v", live, e.bad, e.gw.VersionReports())
				}
				e.stub.script(nil)
				if end := e.ask("ses_1", "The third question."); !strings.Contains(end, " completed") {
					t.Fatalf("the next turn ended %q", end)
				}
				e.wantReport(2, "ses_1", e.bad, "")
				e.nothingLeft()
				e.remembers("The first question.", "The second question.", "The third question.")
			})
		})
	}
}

func TestATrialBeginsAgainAfterACrashRealCLI(t *testing.T) {
	const question = "Look at today's issues."
	e := newRealTrial(t, harnesses.ClaudeCode, realModels[harnesses.ClaudeCode])
	e.start()
	e.stub.script(func(m modelCall) modelAnswer {
		if m.Model == noSuchModel {
			return modelAnswer{status: http.StatusNotFound, message: "model: " + noSuchModel}
		}
		return modelAnswer{text: "ok"}
	})
	e.change(noSuchModel, "")
	e.gw.UserText("ses_1", question)
	e.gw.Wait(func() bool { return len(e.failures()) == 2 })
	e.boot(linkv1.Start_START_CRASH, "")
	if end := e.turnEnds("ses_1", 2); !strings.Contains(end, " completed") {
		t.Fatalf("the turn ended %q:\n%s", end, e.story())
	}
	e.wantReport(2, "ses_1", e.bad, noSuchModel)
	e.nothingLeft()
	e.remembers("The first question.", question)
	if !strings.Contains(e.stub.asked(question), realModels[e.harness]) {
		t.Errorf("the last good version was not asked the question:\n%s", e.stub.asked(question))
	}
}

func TestAnAnswerThatNeverReachedTheLogIsGivenAgainRealCLI(t *testing.T) {
	const question, answer = "Look at today's issues.", "Three issues are open."
	e := newRealTrial(t, harnesses.ClaudeCode, realModels[harnesses.ClaudeCode])
	e.start()
	e.stub.script(func(modelCall) modelAnswer { return modelAnswer{text: answer} })
	e.opening = func() { e.gw.SetDown(true) }
	e.boot(linkv1.Start_START_CRASH, "")
	e.gw.UserText("ses_1", question)
	e.gw.Wait(func() bool {
		files, _ := filepath.Glob(filepath.Join(e.paths.Sessions(), "ses_1", "projects", "*", "*.jsonl"))
		return slices.ContainsFunc(files, func(f string) bool {
			conversation, _ := os.ReadFile(f)
			return strings.Contains(string(conversation), answer)
		})
	})
	e.stop()
	e.opening = nil
	e.gw.SetDown(false)
	if queued := e.gw.Queued("ses_1"); len(queued) != 1 {
		t.Fatalf("%d messages are queued, want the question that the log does not know as accepted", len(queued))
	}
	e.boot(linkv1.Start_START_CRASH, "")
	if end := e.turnEnds("ses_1", 2); !strings.Contains(end, " completed") {
		t.Fatalf("the turn ended %q:\n%s", end, e.story())
	}
	readInOrder(t, e.stub.asked(question), answer, question)
	if n := len(e.logged("message.created")); n != 2 {
		t.Errorf("the log has %d answers, want one to each question:\n%s", n, e.story())
	}
}

func TestCodexKeepsSecretsOutOfItsFilesAndRgOnThePathRealCLI(t *testing.T) {
	const look = `grep -rlF "$GITHUB_TOKEN" ~; echo "$GITHUB_TOKEN" | tr a-z A-Z; command -v rg`
	e := newRealTrial(t, harnesses.Codex, realModels[harnesses.Codex])
	if err := os.WriteFile(filepath.Join(e.paths.UserHome(), ".profile"), []byte("PATH=/usr/bin:/bin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.start()
	for _, dir := range []string{"", "/"} {
		said := "nothing"
		e.stub.script(func(m modelCall) modelAnswer {
			if m.result == nil {
				return modelAnswer{tool: "exec_command", input: object{"cmd": look, "workdir": dir}}
			}
			_, said, _ = strings.Cut(*m.result, "Output:\n")
			return modelAnswer{text: "done"}
		})
		e.ask("ses_1", "Look around.")
		if !strings.HasPrefix(said, strings.ToUpper(secret)+"\n") || !strings.HasSuffix(said, "/codex-path/rg\n") {
			t.Errorf("a command in %q said %q, want no file with the secret, the secret in capitals and Codex's own rg", dir, said)
		}
	}
	noFile := func(when string) {
		if files, _ := exec.Command("grep", "-rlF", secret, e.paths.UserHome()).Output(); len(files) > 0 {
			t.Errorf("%s the secret is in %s", when, files)
		}
	}
	noFile("after the turns")
	if err := exec.Command("pkill", "-KILL", "-P", fmt.Sprint(os.Getpid())).Run(); err != nil {
		t.Fatal(err)
	}
	noFile("after kill -9")
}
