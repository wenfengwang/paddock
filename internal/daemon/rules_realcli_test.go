// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

var denyPush = map[harnesses.Harness]string{
	harnesses.ClaudeCode: "Bash(git push:*)",
	harnesses.Codex:      `prefix_rule(pattern=["git", "push"], decision="forbidden")`,
}

func (e *realTrial) deny(rule string) {
	e.change(realModels[e.harness], "  rules:\n    deny:\n      - '"+rule+"'\n")
}

func (e *realTrial) pushIsDenied(question string) {
	e.t.Helper()
	printed := ""
	e.stub.script(func(m modelCall) modelAnswer {
		name, _ := m.shell("")
		switch {
		case name == "" || !strings.Contains(m.body, question):
			return modelAnswer{text: "ok"}
		case m.result == nil:
			return modelAnswer{command: "git push origin main"}
		}
		printed = *m.result
		return modelAnswer{text: "done"}
	})
	if end := e.ask("ses_1", question); !strings.Contains(end, " completed") {
		e.t.Fatalf("the turn ended %q:\n%s", end, e.story())
	}
	if !strings.Contains(printed, "has been denied") && !strings.Contains(printed, "policy forbids") {
		e.t.Errorf("git push printed %q, want that a rule refuses it", printed)
	}
}

func TestABadRuleRealCLI(t *testing.T) {
	for h, rule := range denyPush {
		t.Run(string(h), func(t *testing.T) {
			e := newRealTrial(t, h, realModels[h])
			e.start()
			e.deny(rule)
			e.pushIsDenied("The second question.")
			good := e.gw.LiveCommit()
			e.wantReport(2, "ses_1", good, "")
			e.deny("Bash(git push:*")
			e.pushIsDenied("The third question.")
			e.wantFailures(4, "config.rules: ")
			e.wantReport(3, "ses_1", e.bad, "config.rules: ")
			if live := e.gw.LiveCommit(); e.gw.Files(live)["paddock.yaml"] != e.gw.Files(good)["paddock.yaml"] {
				t.Errorf("live is %.7s, %.7s failed", live, e.bad)
			}
		})
	}
}

func TestRulesSetAgainBeforeATurnRealCLI(t *testing.T) {
	e := newRealTrial(t, harnesses.Codex, realModels[harnesses.Codex])
	real, err := exec.LookPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	busy := filepath.Join(dir, "busy")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = execpolicy ] && [ -e '%s' ]; then exit 1; fi\nexec '%s' \"$@\"\n", busy, real)
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	e.start()
	if err := os.WriteFile(busy, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.gw.SetSessionSettings("ses_1", &corev1.Config{Rules: denies(denyPush[harnesses.Codex])})
	e.gw.Wait(func() bool {
		return slices.ContainsFunc(e.gw.SessionLog("ses_1"), func(l string) bool { return strings.HasSuffix(l, " rules:added!") })
	})
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	e.pushIsDenied("The second question.")
	turns := slices.DeleteFunc(e.gw.SessionLog("ses_1"), func(l string) bool { return !strings.HasPrefix(l, "session.turn.started") })
	if len(turns) != 2 {
		t.Errorf("%d turns, want 2:\n%s", len(turns), e.story())
	}
}
