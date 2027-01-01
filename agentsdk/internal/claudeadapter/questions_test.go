// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func controlResponses(t *testing.T, e *env) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, l := range received(t, e, 1) {
		if l["type"] != "control_response" {
			continue
		}
		r := l["response"].(map[string]any)
		out[r["request_id"].(string)] = r["response"].(map[string]any)
	}
	return out
}

func TestQuestionAnswersAndDeniedPermissions(t *testing.T) {
	e := newEnv(t)
	var tr traffic
	tr.sendUser("m1")
	tr.init()
	tr.echo("m1")
	tr.recv(`{"type":"control_request","request_id":"perm-0","request":{"subtype":"can_use_tool","tool_name":"Write","input":{"file_path":"/etc/x"},"tool_use_id":"toolu_W"}}`)
	tr.send(`{"type":"control_response"}`)
	tr.recv(`{"type":"assistant","uuid":"a0","parent_tool_use_id":null,"message":{"id":"msg_0","content":[{"type":"text","text":"Let me ask."}]}}`)
	tr.askQuestion()
	tr.send(`{"type":"control_response"}`)
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_A","name":"Agent","input":{"prompt":"ask"}}]}}`)
	tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","tool_use_id":"toolu_A","description":"ask","task_type":"local_agent","prompt":"ask"}`)
	tr.recv(`{"type":"control_request","request_id":"perm-2","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Ok?","header":"","options":[{"label":"yes","description":""},{"label":"no","description":""}],"multiSelect":false}]},"tool_use_id":"toolu_S","agent_id":"agent-1"}}`)
	tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"completed"}}`)
	tr.result("success", "m1")
	e.process(tr, fakeharness.Invocation{})
	a := e.open(adapter.Launch{})
	if err := a.StartTurn(text("m1", "go")); err != nil {
		t.Fatal(err)
	}
	q := a.Wait("the main thread's question", on[questionAsked](types.MainThreadID))
	evs := a.All()
	if m, ok := evs[len(evs)-2].Data.(created); !ok || m.Message.Kind != string(types.KindAssistantToolCall) || m.Message.Id != "toolu_Q" {
		t.Errorf("the question follows %+v, want its AskUserQuestion call", evs[len(evs)-2])
	}
	if err := a.AnswerQuestion(ctx(t), q.Request, map[string]*corev1.QuestionAnswer{
		"1": {OptionIds: []string{"moment"}},
		"2": {OptionIds: []string{"a", "b"}, Text: ptr("Something else")},
	}); err != nil {
		t.Fatal(err)
	}
	sub := a.Wait("the subagent's question", on[questionAsked]("agent-1"))
	a.Wait("the turn's end", mainTurnEnded)
	if err := a.AnswerQuestion(ctx(t), sub.Request, map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"yes"}}}); err == nil {
		t.Error("AnswerQuestion after the subagent's turn ended returned nil")
	}
	got := controlResponses(t, e)
	if deny := got["perm-0"]; deny["behavior"] != "deny" {
		t.Errorf("the Write permission request was answered %v, want deny", deny)
	}
	allow := got["perm-1"]
	if allow["behavior"] != "allow" {
		t.Fatalf("the question was answered %v, want allow", allow)
	}
	in := allow["updatedInput"].(map[string]any)
	answers, _ := json.Marshal(in["answers"])
	if string(answers) != `{"Which features?":"a, b, Something else","Which library?":"moment"}` {
		t.Errorf("answers = %s", answers)
	}
	if qs, ok := in["questions"].([]any); !ok || len(qs) != 2 {
		t.Errorf("updatedInput lost the questions: %v", in)
	}
	if _, answered := got["perm-2"]; answered {
		t.Error("the subagent's question was answered although nobody answered it")
	}
}

func TestTheChecklistIsClaudeCodesOwn(t *testing.T) {
	for _, list := range []string{"conversation", "the-repo-s-list"} {
		t.Run(list, func(t *testing.T) {
			e := newEnv(t)
			for _, f := range [][3]string{{"an-older-list", "1", "First"}, {list, "2", "Second"}, {list, "10", "Tenth"}} {
				path := filepath.Join(e.home, "tasks", f[0], f[1]+".json")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, mustJSON(map[string]string{"id": f[1], "subject": f[2], "status": "pending"}), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e.writeTranscript("conversation", `{}`)
			var tr traffic
			tr.sendUser("m1")
			tr.init()
			tr.echo("m1")
			tr.taskFile(e.home, list, 2, "Second", "completed")
			tr.planCall(1, "TaskUpdate", `{"taskId":"2","status":"completed"}`, "Updated task #2 status")
			tr.result("success", "m1")
			e.process(tr, fakeharness.Invocation{})
			a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: ptr("conversation")}, &corev1.Config{})
			if err := a.StartTurn(text("m1", "go on")); err != nil {
				t.Fatal(err)
			}
			a.Wait("the turn's end", mainTurnEnded)
			var plan string
			for _, m := range adaptertest.OfType[created](a.All()) {
				if p := m.Message.GetPlan(); p != nil {
					plan += string(mustJSON(p))
				}
			}
			if want := `{"items":[{"text":"Second","status":"completed"},{"text":"Tenth","status":"pending"}]}`; plan != want {
				t.Errorf("the checklist is %s, want %s", plan, want)
			}
		})
	}
}
