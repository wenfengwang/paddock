// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	modelWithoutAuto = "claude-haiku-4-5"
	modelHasNoAuto   = "config.permissionMode: claudeadapter: set_permission_mode: Cannot set permission mode to auto: auto mode unavailable for this model"
)

func (e *realTrial) writesOutside(question string) (end string, wrote bool) {
	e.t.Helper()
	file := filepath.Join(e.t.TempDir(), "outside")
	e.stub.script(func(m modelCall) modelAnswer {
		switch name, _ := m.shell(""); {
		case name == "" || !strings.Contains(m.body, question):
			return modelAnswer{text: "ok"}
		case m.result == nil:
			return modelAnswer{command: "echo x > " + file}
		}
		return modelAnswer{text: "done"}
	})
	end = e.ask("ses_1", question)
	_, err := os.Stat(file)
	return end, err == nil
}

func TestNoTurnStartsOnAModelWithoutAutoRealCLI(t *testing.T) {
	const refused, runs = "Try to write outside.", "And now?"
	for _, when := range sessionsByAge {
		t.Run(when, func(t *testing.T) {
			e := newRealTrial(t, harnesses.ClaudeCode, modelWithoutAuto)
			if when == "new session" {
				e.boot(linkv1.Start_START_FIRST_BOOT, "")
				e.gw.OpenHarnessSession("ses_1", string(e.harness), "")
			} else {
				e.start()
			}
			if when == "resumed session" {
				e.stop()
			}
			e.gw.SetSessionSettings("ses_1", inMode("auto"))
			if when == "resumed session" {
				e.boot(linkv1.Start_START_CRASH, "")
			}
			end, wrote := e.writesOutside(refused)
			if !strings.Contains(end, " failed harness_failed") || !strings.HasSuffix(e.story(), "\n"+modelHasNoAuto) || e.stub.asked(refused) != "" || wrote {
				t.Errorf("the turn ended %q, wrote outside the workspace: %v\n%s", end, wrote, e.story())
			}
			e.gw.SetSessionSettings("ses_1", inMode("bypass"))
			if end, wrote := e.writesOutside(runs); !strings.Contains(end, " completed") || !wrote {
				t.Errorf("without limits the turn ended %q, wrote outside the workspace: %v\n%s", end, wrote, e.story())
			}
		})
	}
}

func TestNoTurnStartsOnAModelThatIsSetAtTheSecondTryRealCLI(t *testing.T) {
	const question = "Try to write outside."
	e := newRealTrial(t, harnesses.ClaudeCode, realModels[harnesses.ClaudeCode])
	e.start()
	e.stub.failModel(modelWithoutAuto, false)
	applied := len(e.logged("session.config.applied"))
	settings := inMode("auto")
	settings.Model = proto.String(modelWithoutAuto)
	e.gw.SetSessionSettings("ses_1", settings)
	e.gw.Wait(func() bool { return len(e.logged("session.config.applied")) > applied })
	e.stub.failModel("", false)
	end, wrote := e.writesOutside(question)
	if !strings.Contains(end, " failed harness_failed") || !strings.HasSuffix(e.story(), "\n"+modelHasNoAuto) || e.stub.asked(question) != "" || wrote {
		t.Errorf("the turn ended %q, wrote outside the workspace: %v\n%s", end, wrote, e.story())
	}
}

func TestACommitOfAModelWithoutAutoIsRolledBackRealCLI(t *testing.T) {
	const question = "Try to write outside."
	model := realModels[harnesses.ClaudeCode]
	inAuto := func(model string) map[string]string {
		return map[string]string{"paddock.yaml": strings.Replace(realYAML(harnesses.ClaudeCode, model, ""), "bypass", "auto", 1), "AGENTS.md": "Be brief.\n"}
	}
	for when, commit := range map[string]func(e *realTrial){
		"in a resumed session": func(e *realTrial) {
			e.stop()
			e.bad = e.gw.Commit("Use a cheaper model", inAuto(modelWithoutAuto))
			e.boot(linkv1.Start_START_CRASH, "")
		},
		"in a running session": func(e *realTrial) {
			e.bad = e.gw.Commit("Use a cheaper model", inAuto(modelWithoutAuto))
		},
	} {
		t.Run(when, func(t *testing.T) {
			e := newRealTrial(t, harnesses.ClaudeCode, model)
			e.gw.SetDirectory(inAuto(model))
			e.start()
			commit(e)
			if end, wrote := e.writesOutside(question); wrote {
				t.Errorf("the turn ended %q and wrote outside the workspace:\n%s", end, e.story())
			}
			e.wantFailures(4, modelHasNoAuto)
			e.wantReport(2, "ses_1", e.bad, modelHasNoAuto)
			for _, c := range e.stub.turnCalls() {
				if strings.Contains(c.body, question) && c.Model != model {
					t.Errorf("%s was asked", c.Model)
				}
			}
			if live := e.gw.LiveCommit(); e.gw.Files(live)["paddock.yaml"] != e.gw.Files(e.good)["paddock.yaml"] {
				t.Errorf("live is %.7s, %.7s failed", live, e.bad)
			}
		})
	}
}
