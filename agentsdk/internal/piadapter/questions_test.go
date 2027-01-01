// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func TestAskUserAnswerAndOtherDialogs(t *testing.T) {
	env := newPiEnv(t)
	var tr traffic
	tr.prompt()
	tr.runStart()
	tr.recv(`{"type":"extension_ui_request","id":"ui-0","method":"confirm","title":"Allow?","message":"x"}`)
	tr.send(`{"type":"extension_ui_response"}`)
	tr.askUser()
	tr.send(`{"type":"extension_ui_response"}`)
	tr.askResult("answered")
	tr.reply(3000, "Thanks")
	tr.settled(false)
	a, state := env.open(t, invocation(t, tr))
	a.give("m1")
	request := a.Next("question", func(ev adapter.Event) bool { return ev.Request != "" }).Request
	if request != "call-ask" {
		t.Errorf("Request = %q, want the ask_user call id", request)
	}
	if err := a.AnswerQuestion(ctx(t), request, map[string]*corev1.QuestionAnswer{"lib": {OptionIds: []string{"df"}}, "name": {Text: ptr("Ada")}}); err != nil {
		t.Fatal(err)
	}
	untilTurnEnded(t, a)
	got := map[string]map[string]any{}
	for _, raw := range state.Received(t, 1) {
		var l map[string]any
		json.Unmarshal(raw, &l)
		if l["type"] == "extension_ui_response" {
			got[l["id"].(string)] = l
		}
	}
	if got["ui-0"]["cancelled"] != true {
		t.Errorf("the confirm dialog was answered %v, want cancelled", got["ui-0"])
	}
	if v := got["ui-1"]["value"]; v != `{"lib":{"optionIds":["df"],"text":null},"name":{"optionIds":null,"text":"Ada"}}` {
		t.Errorf("the ask_user dialog was answered %v", got["ui-1"])
	}
}

func TestAskUserRejectsQuestionsThatBreakTheContract(t *testing.T) {
	for name, qs := range map[string]string{
		"repeated question id": `[{"id":"a","prompt":"A?","freeText":true},{"id":"a","prompt":"B?","freeText":true}]`,
		"repeated option id":   `[{"id":"a","prompt":"A?","options":[{"id":"x","label":"X"},{"id":"x","label":"Y"}]}]`,
		"empty option id":      `[{"id":"a","prompt":"A?","options":[{"id":"","label":"X"}]}]`,
	} {
		placeholder, _ := json.Marshal(`{"toolCallId":"call-ask","questions":` + qs + `}`)
		var tr traffic
		tr.prompt()
		tr.runStart()
		tr.recv(`{"type":"extension_ui_request","id":"ui-1","method":"input","title":"paddock.ask_user","placeholder":` + string(placeholder) + `}`)
		tr.send(`{"type":"extension_ui_response"}`)
		tr.settled(false)
		a, state := newPiEnv(t).open(t, invocation(t, tr))
		a.give("m1")
		if asked := ofType[*corev1.SessionQuestionAskedData](untilTurnEnded(t, a)); len(asked) != 0 {
			t.Errorf("%s: asked %v", name, asked)
		}
		if got := fmt.Sprintf("%s", state.Received(t, 1)); !strings.Contains(got, `"cancelled":true`) {
			t.Errorf("%s: Pi still waits for an answer", name)
		}
	}
}
