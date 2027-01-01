// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (f *fakeModel) asked(question string) string {
	for _, c := range slices.Backward(f.seen()) {
		if c.Stream && strings.Contains(c.body, question) {
			return c.body
		}
	}
	return ""
}

func TestAConversationReadsTheNewInstructionsRealCLI(t *testing.T) {
	for _, h := range slices.Sorted(maps.Keys(realModels)) {
		t.Run(string(h), func(t *testing.T) {
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "The word is apple.\n"})
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.realSession("ses_1", h, "bypass")
			if end := e.ask("ses_1", "The first question."); !strings.Contains(end, " completed") {
				t.Fatalf("the first turn ended %q", end)
			}
			if body := stub.asked("The first question."); !strings.Contains(body, "The word is apple.") || !strings.Contains(body, "~/.paddock/README.md") {
				t.Fatalf("the model was not told about the agent:\n%s", body)
			}
			next := e.gw.Commit("Another word", map[string]string{"AGENTS.md": "The word is pear.\n"})
			e.gw.Wait(func() bool {
				evs := e.logged("session.config.applied")
				return evs[len(evs)-1].GetData().GetSessionConfigApplied().GetCommit() == next
			})
			if end := e.ask("ses_1", "The second question."); !strings.Contains(end, " completed") {
				t.Fatalf("the second turn ended %q", end)
			}
			if body := stub.asked("The second question."); !strings.Contains(body, "The word is pear.") || !strings.Contains(body, "The first question.") {
				t.Errorf("the second turn lacks the new instructions or the conversation:\n%s", body)
			}
		})
	}
}

func TestEverySessionReadsWhatOneRemembersRealCLI(t *testing.T) {
	e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "config: {}\n"})
	note := func(h harnesses.Harness) string { return fmt.Sprintf("- What %s learned.", h) }
	stub.script(func(m modelCall) modelAnswer {
		for h := range realModels {
			if name, _ := m.shell(""); name != "" && m.result == nil && strings.Contains(m.body, "Remember, "+string(h)+".") {
				return modelAnswer{command: "echo '" + note(h) + "' >> ~/.paddock/memory/MEMORY.md"}
			}
		}
		return modelAnswer{text: "ok"}
	})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	for h := range realModels {
		e.realSession("ses_writer_"+string(h), h, "bypass")
		if end := e.ask("ses_writer_"+string(h), "Remember, "+string(h)+"."); !strings.Contains(end, " completed") {
			t.Fatalf("%s: the turn ended %q", h, end)
		}
	}
	for h := range realModels {
		question := "What do you know, " + string(h) + "?"
		e.realSession("ses_reader_"+string(h), h, "bypass")
		e.ask("ses_reader_"+string(h), question)
		body := stub.asked(question)
		for writer := range realModels {
			if !strings.Contains(body, note(writer)) {
				t.Errorf("a session of %s does not know %q", h, note(writer))
			}
		}
	}
}

func TestClaudeCodeKnowsTheIndexWhoeverReadsItRealCLI(t *testing.T) {
	e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "config: {}\n"})
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	turnOff := func(path string) {
		t.Helper()
		doc := map[string]any{}
		if data, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
		}
		env, _ := doc["env"].(map[string]any)
		if env == nil {
			env = map[string]any{}
		}
		env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
		doc["autoMemoryEnabled"], doc["env"] = false, env
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		write(path, string(data))
	}
	set := func(sid string, env map[string]string) {
		e.gw.SetSessionSettings(sid, &corev1.Config{Model: proto.String(realModels[harnesses.ClaudeCode]), PermissionMode: proto.String("bypass"), Env: env})
	}
	n := 0
	knows := func(sid, when string) {
		t.Helper()
		n++
		note, question := fmt.Sprintf("- Note number %d.", n), fmt.Sprintf("Question number %d.", n)
		write(filepath.Join(e.paths.Memory(), "MEMORY.md"), note+"\n")
		if end := e.ask(sid, question); !strings.Contains(end, " completed") {
			t.Fatalf("%s: the turn ended %q", when, end)
		}
		if got := strings.Count(stub.asked(question), note); got != 1 {
			t.Errorf("%s: the model got the index %d times, want once", when, got)
		}
	}
	off := map[string]string{"CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1"}
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	turnOff(filepath.Join(e.paths.Workspace(), ".claude", "settings.json"))

	e.gw.OpenHarnessSession("ses_1", string(harnesses.ClaudeCode), "")
	set("ses_1", nil)
	knows("ses_1", "in a repository whose settings turn it off")
	set("ses_1", off)
	knows("ses_1", "at the next turn after the variable came")
	e.boot(linkv1.Start_START_RESTART, "")
	knows("ses_1", "at the next start with the variable")
	set("ses_1", nil)
	knows("ses_1", "at the next turn after the variable went")
	turnOff(filepath.Join(e.paths.Sessions(), "ses_1", "settings.json"))
	e.boot(linkv1.Start_START_RESTART, "")
	knows("ses_1", "at the next start after a hand turned it off in the session's own settings")

	e.gw.OpenHarnessSession("ses_2", string(harnesses.ClaudeCode), "")
	set("ses_2", off)
	knows("ses_2", "at the first turn of a session with the variable")

	t.Setenv("CLAUDE_CODE_DISABLE_AUTO_MEMORY", "1")
	e.gw.OpenHarnessSession("ses_3", string(harnesses.ClaudeCode), "")
	set("ses_3", nil)
	knows("ses_3", "in a sandbox whose environment turns it off")
}
