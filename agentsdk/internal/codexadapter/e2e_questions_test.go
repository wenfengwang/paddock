// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestE2EQuestion(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Call request_user_input with one question, id 'color', header 'Color', question 'Which color?', options red and blue. "+
		"After the answer, reply with only the color chosen.")
	ev := e.wait(e2eTurnTimeout, "QuestionAsked", func(ev adapter.Event) bool {
		return on[questionAsked]("")(ev) || on[turnEnded](types.MainThreadID)(ev)
	})
	q, _ := ev.Data.(questionAsked)
	if ev.ThreadID != types.MainThreadID || len(q.GetQuestions()) != 1 {
		t.Fatalf("no question on the main thread; events %s", e.dump())
	}
	var blue string
	for _, o := range q.Questions[0].Options {
		if strings.Contains(strings.ToLower(o.Label), "blue") {
			blue = o.Id
		}
	}
	if blue == "" {
		t.Fatalf("no blue option in %+v", q.Questions[0])
	}
	if err := e.a.AnswerQuestion(e.ctx(e2eTurnTimeout), ev.Request, map[string]*corev1.QuestionAnswer{q.Questions[0].Id: {OptionIds: []string{blue}}}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	if r := e.results(); len(r) == 0 || !strings.Contains(normalized(r[len(r)-1]), "blue") {
		t.Errorf("results %q, want blue", r)
	}
}

func TestE2EPlan(t *testing.T) {
	e := openE2E(t, "[tools.update_plan]\nenabled = true\n")
	e.startTurn("m1", "Call the update_plan tool once with exactly two steps: 'Write code' with status completed, and 'Test code' with status in_progress. "+
		"Then reply with only the word done.")
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	var plan *corev1.PlanContent
	for _, ev := range e.a.All() {
		if m, _ := ev.Data.(created); ev.ThreadID == types.MainThreadID && m.GetMessage().GetPlan() != nil {
			plan = m.Message.GetPlan()
		}
	}
	want := &corev1.PlanContent{Items: []*corev1.PlanItem{{Text: "Write code", Status: string(types.PlanCompleted)}, {Text: "Test code", Status: string(types.PlanInProgress)}}}
	if !proto.Equal(plan, want) {
		t.Fatalf("the last assistant.plan = %+v; events %s", plan, e.dump())
	}
}
