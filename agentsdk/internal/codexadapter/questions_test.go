// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/proto"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestQuestionAnswersAndRefusedRequests(t *testing.T) {
	s := newScript()
	s.started().
		recv(`{'id':'srv-0','method':'item/commandExecution/requestApproval','params':{'threadId':'thr-main','turnId':'t1','itemId':'c1'}}`).
		askUser().
		answered().
		agentReply("thanks").
		turnCompleted(mainThread, "t1", "completed")
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	request := a.Next("question", on[questionAsked](types.MainThreadID)).Request
	answers := map[string]*corev1.QuestionAnswer{"lib": {OptionIds: []string{"moment"}}, "name": {Text: proto.String("Ada")}}
	if err := a.AnswerQuestion(ctx(t), request, answers); err != nil {
		t.Fatal(err)
	}
	a.end()
	got := map[string]string{}
	for _, l := range received(t, state, 1) {
		if _, isRequest := l["method"]; isRequest {
			continue
		}
		var id string
		json.Unmarshal(l["id"], &id)
		if l["error"] != nil {
			got[id] = "error"
		} else {
			got[id] = string(l["result"])
		}
	}
	if got["srv-0"] != "error" {
		t.Errorf("the approval request was answered %q, want an error", got["srv-0"])
	}
	if got["srv-1"] != `{"answers":{"lib":{"answers":["moment"]},"name":{"answers":["Ada"]}}}` {
		t.Errorf("the question was answered %s", got["srv-1"])
	}
}
