// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestE2EQuestionPlanCommands(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	if err := e.a.SetPermissionMode(types.PermissionWorkspace); err != nil {
		t.Fatalf("SetPermissionMode(workspace): %v", err)
	}
	cmds := e.a.Live().Commands.GetValues()
	if !slices.ContainsFunc(cmds, func(c *corev1.Command) bool { return c.Name == "compact" }) {
		t.Errorf("Commands = %+v, want compact among them", cmds)
	}
	prompt := "Use the AskUserQuestion tool to ask me one question, 'Which color?', with exactly the options red and blue. " +
		"After I answer, reply with only the color I chose."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	asked, i := e.waitFor("QuestionAsked", 0, e2eTurnTimeout, on[questionAsked](""))
	q := asked.Data.(questionAsked)
	if asked.ThreadID != types.MainThreadID || len(q.Questions) != 1 || q.Questions[0].Id != "1" || len(q.Questions[0].Options) < 2 {
		e.dump()
		t.Fatalf("QuestionAsked = %+v", q)
	}
	var blue string
	for _, o := range q.Questions[0].Options {
		if strings.Contains(strings.ToLower(o.Label), "blue") {
			blue = o.Id
		}
	}
	if blue == "" {
		t.Fatalf("no blue option in %+v", q.Questions[0].Options)
	}
	if err := e.a.AnswerQuestion(ctx, asked.Request, map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{blue}}}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	ended, _ := e.mainEnd(i, e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded = %+v, want completed", ended)
	}
	evs := e.a.All()
	if res := lastResult(evs); res == nil || !strings.Contains(strings.ToLower(msgText(res)), "blue") {
		e.dump()
		t.Errorf("the reply after the answer does not name blue: %+v", res)
	}
}

func TestE2EPlan(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Use the TaskCreate tool to create a task with the subject 'Pick a color', then use the TaskUpdate tool to mark it completed. Then reply with only ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if ended, _ := e.mainEnd(0, e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded = %+v, want completed", ended)
	}
	var plan *corev1.PlanContent
	for _, m := range adaptertest.OfType[created](e.a.All()) {
		if p := m.Message.GetPlan(); p != nil {
			plan = p
		}
	}
	if plan == nil || string(mustJSON(plan)) != `{"items":[{"text":"Pick a color","status":"completed"}]}` {
		e.dump()
		t.Errorf("the last assistant.plan = %+v, want the task completed", plan)
	}
}
