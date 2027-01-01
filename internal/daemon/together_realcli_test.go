// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const waitingNotice = "[Paddock: 3 events of inbox/issues.ts failed]"

func (e *runEnv) waiting(h harnesses.Harness, texts ...string) {
	e.gw.OpenHarnessSession("ses_1", string(h), "")
	e.gw.QueueMessage("ses_1", &corev1.Message{Id: "msg_notice", Kind: "system", Metadata: &structpb.Struct{},
		Content: &corev1.Message_System{System: &corev1.SystemContent{Reason: "inbox_failed", Text: waitingNotice}}}, &corev1.Actor{Kind: "system"})
	for _, text := range texts {
		e.gw.UserText("ses_1", text)
	}
}

func (f *fakeModel) turnCalls() []modelCall {
	return slices.DeleteFunc(f.seen(), func(c modelCall) bool {
		name, _ := c.shell("")
		return name == ""
	})
}

func readInOrder(t *testing.T, body string, texts ...string) {
	t.Helper()
	at := -1
	for _, text := range texts {
		next := strings.LastIndex(body, text)
		if next <= at {
			t.Errorf("the model did not read %q in its place:\n%s", text, body)
		}
		at = next
	}
}

func TestMessagesThatWaitedAreReadTogetherRealCLI(t *testing.T) {
	const first, second = "Rename the old branch.", "Wait, leave the branch as it is."
	for _, h := range slices.Sorted(maps.Keys(realModels)) {
		t.Run(string(h), func(t *testing.T) {
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": realYAML(h, realModels[h], ""), "AGENTS.md": "Be brief.\n"})
			e.waiting(h, first, second)
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			if end := e.turnEnds("ses_1", 1); !strings.Contains(end, " completed") {
				t.Fatalf("the turn ended %q", end)
			}
			calls := stub.turnCalls()
			if len(calls) != 1 {
				t.Errorf("the model was asked %d times, want once", len(calls))
			}
			readInOrder(t, calls[0].body, waitingNotice, first, second)
			texts, accepted, runs := 0, len(e.logged("message.accepted")), len(e.logged("session.run.ended"))
			for _, ev := range e.logged("message.created") {
				if ev.GetData().GetMessageCreated().GetMessage().GetKind() == "assistant.text" {
					texts++
				}
			}
			if want := map[harnesses.Harness]int{harnesses.ClaudeCode: 1}[h]; texts != 1 || accepted != 3 || runs != want {
				t.Errorf("the turn has %d answers, %d messages and %d runs, want 1, 3 and %d:\n%s", texts, accepted, runs, want, strings.Join(e.gw.SessionLog("ses_1"), "\n"))
			}
		})
	}
}

func TestMessagesThatWaitedAreRetriedTogetherRealCLI(t *testing.T) {
	const first, second = "Rename the old branch.", "Wait, leave the branch as it is."
	h := harnesses.ClaudeCode
	e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": realYAML(h, realModels[h], ""), "AGENTS.md": "Be brief.\n"})
	t.Setenv("CLAUDE_CODE_MAX_RETRIES", "2")
	stub.script(func(modelCall) modelAnswer {
		return modelAnswer{status: http.StatusServiceUnavailable, message: "upstream unavailable"}
	})
	e.waiting(h, first, second)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	if end := e.turnEnds("ses_1", 1); !strings.Contains(end, " failed model_unavailable") {
		t.Fatalf("the turn ended %q", end)
	}
	calls := stub.turnCalls()
	if len(calls) != 3 {
		t.Errorf("the model was asked %d times, want once and two retries for the three messages", len(calls))
	}
	for _, c := range calls {
		readInOrder(t, c.body, waitingNotice, first, second)
	}
}

func TestASkillThatWaitedRunsWithItsOwnModelRealCLI(t *testing.T) {
	const question, own = "What is next?", "claude-haiku-5-5"
	h := harnesses.ClaudeCode
	e, stub := newRealRunEnv(t, map[string]string{
		"paddock.yaml":          realYAML(h, realModels[h], "  skills:\n    - name: greet\n      path: skills/greet\n"),
		"AGENTS.md":             "Be brief.\n",
		"skills/greet/SKILL.md": "---\nname: greet\ndescription: Greets a person\nmodel: " + own + "\n---\nGreet $ARGUMENTS.\n",
	})
	e.waiting(h, "/greet Ada", question)
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	if end := e.turnEnds("ses_1", 1); !strings.Contains(end, " completed") {
		t.Fatalf("the turn ended %q", end)
	}
	calls := stub.turnCalls()
	if len(calls) != 2 || calls[0].Model != own || calls[1].Model != realModels[h] {
		t.Fatalf("the model calls are %v, want one on the skill's model and one on the session's", calls)
	}
	readInOrder(t, calls[0].body, waitingNotice, "Greet Ada.")
	readInOrder(t, calls[1].body, waitingNotice, "Greet Ada.", question)
}
