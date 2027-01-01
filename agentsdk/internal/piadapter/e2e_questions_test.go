// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func untilQuestion(t *testing.T, a *session) []adapter.Event {
	t.Helper()
	return a.Until("question", func(ev adapter.Event) bool { return ev.Request != "" || turnEnds(ev) })
}

func TestE2EAskUser(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	prompt := "Call the ask_user tool with one question: id 'color', prompt 'Which color?', options red (id 'r') and blue (id 'b'). " +
		"After the tool returns, reply with only the color I chose."
	if err := a.StartTurn(userMsg("u1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilQuestion(t, a)
	request := evs[len(evs)-1].Request
	q, ok := evs[len(evs)-1].Data.(*corev1.SessionQuestionAskedData)
	if !ok || len(q.Questions) != 1 || len(q.Questions[0].Options) != 2 {
		t.Fatalf("no question with two options; events %s", adaptertest.Describe(evs))
	}
	var blue string
	for _, o := range q.Questions[0].Options {
		if strings.Contains(strings.ToLower(o.Label), "blue") {
			blue = o.Id
		}
	}
	if err := a.AnswerQuestion(ctx(t), request, map[string]*corev1.QuestionAnswer{q.Questions[0].Id: {OptionIds: []string{blue}}}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	evs = append(evs, untilTurnEnded(t, a)...)
	if end := ended(t, evs); adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", end, adaptertest.Describe(evs))
	}
	if reply := lastText(evs); !strings.Contains(strings.ToLower(reply), "blue") {
		t.Errorf("reply %q, want blue; events %s", reply, adaptertest.Describe(evs))
	}
	t.Logf("commands %+v", a.Live().Commands)
}

func TestE2EAskUserStopped(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	prompt := "Call the ask_user tool with one question: id 'color', prompt 'Which color?', options red (id 'r') and blue (id 'b')."
	if err := a.StartTurn(userMsg("u1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilQuestion(t, a)
	request := evs[len(evs)-1].Request
	if request == "" {
		t.Fatalf("no question; events %s", adaptertest.Describe(evs))
	}
	a.StopTurn()
	evs = append(evs, untilTurnEnded(t, a)...)
	if end := ended(t, evs); adaptertest.EndOf(end) != types.OutcomeStopped || end.Data.(turnEnded).Summary == nil {
		t.Fatalf("TurnEnded = %+v, want stopped by the harness; events %s", end, adaptertest.Describe(evs))
	}
	if err := a.AnswerQuestion(ctx(t), request, nil); err == nil {
		t.Error("AnswerQuestion after the stop returned nil")
	}
}
