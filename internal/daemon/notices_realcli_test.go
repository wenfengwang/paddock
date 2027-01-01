// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/harnesses"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestClaudeCodeIsToldWhatAnInterruptionStoppedRealCLI(t *testing.T) {
	const question, task = "Watch the build and go on.", "Count the files."
	h := harnesses.ClaudeCode
	for start, named := range map[linkv1.Start]bool{linkv1.Start_START_CRASH: false, linkv1.Start_START_RESTART: true, linkv1.Start_START_REBOOT: false} {
		t.Run(start.String(), func(t *testing.T) {
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": realYAML(h, realModels[h], ""), "AGENTS.md": "Be brief.\n"})
			waits := make(chan struct{}, 2)
			stub.script(func(m modelCall) modelAnswer {
				name, _ := m.shell("")
				results := strings.Count(m.body, `"type":"tool_result"`)
				switch {
				case name == "" || strings.Contains(m.body, "was interrupted by"):
					return modelAnswer{text: "ok"}
				case strings.Contains(m.body, question) && results == 0:
					return modelAnswer{tool: "Bash", input: object{"command": "sleep 600", "run_in_background": true}}
				case strings.Contains(m.body, question) && results == 1:
					return modelAnswer{tool: "Agent", input: object{"description": "count", "subagent_type": "general-purpose", "prompt": task, "run_in_background": true}}
				}
				select {
				case waits <- struct{}{}:
				default:
				}
				return modelAnswer{command: "sleep 600"}
			})
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.gw.OpenHarnessSession("ses_1", string(h), "")
			e.gw.UserText("ses_1", question)
			for range 2 {
				select {
				case <-waits:
				case <-time.After(time.Minute):
					t.Fatalf("the turn did not come to wait:\n%s", strings.Join(e.gw.SessionLog("ses_1"), "\n"))
				}
			}
			e.gw.Wait(func() bool {
				return len(e.logged("session.task.started")) == 1 && len(e.logged("session.turn.started")) == 2
			})
			shell := e.logged("session.task.started")[0].GetData().GetSessionTaskStarted().GetTaskId()
			subagent := e.logged("session.turn.started")[1].GetThreadId()

			switch start {
			case linkv1.Start_START_RESTART:
				e.restart <- syscall.SIGHUP
				if err := <-e.errc; ExitCode(err) != ExitRestart {
					t.Fatalf("Run after a restart request = %v", err)
				}
				e.errc <- nil
			case linkv1.Start_START_REBOOT:
				e.stop()
				e.gw.Reboot("cold_boot")
			}
			e.boot(start, "")
			if end := e.turnEnds("ses_1", 2); !strings.Contains(end, " completed") {
				t.Fatalf("the continuation ended %q", end)
			}
			var notice string
			for _, ev := range e.logged("message.queued") {
				if s := ev.GetData().GetMessageQueued().GetMessage().GetSystem(); s != nil {
					notice = s.GetText()
				}
			}
			if gone := fmt.Sprintf("Background subagent %s and background shell %s are no longer running.", subagent, shell); strings.Contains(notice, gone) != named || !named && strings.Contains(notice, "no longer running") {
				t.Errorf("the notice is %q", notice)
			}
			body := stub.asked("was interrupted by")
			at := strings.Index(body, "Your previous turn")
			for _, id := range []string{subagent, shell} {
				if told := strings.Index(body, `<task-id>`+id+`</task-id>`); told < 0 || told > at {
					t.Errorf("Claude Code did not tell the model in front of the notice that %s did not finish:\n%s", id, body)
				}
			}
		})
	}
}
