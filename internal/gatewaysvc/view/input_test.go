// SPDX-License-Identifier: AGPL-3.0-only

package view

import (
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
)

func TestAnInputHasItsMessageAsItWasSent(t *testing.T) {
	b := newLog()
	b.start()
	var sent []string
	for id, content := range map[string]string{
		"msg_text":    `"kind":"user.text","text":"hi","attachments":[{"name":"a.png"}]`,
		"msg_stop":    `"kind":"user.stop","taskId":"bash_1","cancelQueued":true`,
		"msg_compact": `"kind":"user.compact"`,
		"msg_notice":  `"kind":"system","text":"back","reason":"recreated"`,
	} {
		b.ev("message.queued", "main", "", `{"message":{"id":"`+id+`",`+content+`,"replyTo":null,"metadata":{"k":"v"}}}`)
		sent = append(sent, id)
	}
	queue := b.fold().Queue()
	if len(queue) != len(sent) {
		t.Fatalf("%d of %d inputs wait", len(queue), len(sent))
	}
	for i, it := range queue {
		if m := b.events[2+i].GetData().GetMessageQueued().GetMessage(); it.Id != sent[i] || !proto.Equal(it.Message, m) || it.Type != nil {
			t.Errorf("the input is %v, want the message %v", it, m)
		}
	}
}

func TestANoticeStandsInFrontOfTheMessageItWasTakenWith(t *testing.T) {
	b := newLog()
	b.start()
	b.ev("message.queued", "", "", `{"message":{"id":"msg_u","kind":"user.text","text":"go","replyTo":null,"metadata":{}}}`)
	b.ev("session.turn.started", "main", "trn_1", `{"origin":"user","triggers":[]}`)
	b.ev("message.queued", "", "", `{"message":{"id":"msg_n","kind":"system","text":"did not start","reason":"version_start_failed","replyTo":null,"metadata":{}}}`)
	b.ev("message.accepted", "main", "trn_1", `{"messageId":"msg_n"}`)
	b.ev("message.accepted", "main", "trn_1", `{"messageId":"msg_u"}`)
	var got []string
	for _, it := range turnOf(t, b.fold(), "trn_1").Items {
		got = append(got, it.Id)
	}
	if want := []string{"msg_n", "msg_u"}; !slices.Equal(got, want) {
		t.Errorf("the turn begins with %v, want %v", got, want)
	}
}

// TestTheAgentHasNotReactedToWhatItsTurnTook: until the agent says or does something in it. What it took after that is
// new again, and the end of the turn changes nothing as long as nobody has gone on with it.
func TestTheAgentHasNotReactedToWhatItsTurnTook(t *testing.T) {
	b := newLog()
	b.start()
	take := func(turn, msg string) {
		b.ev("message.queued", "main", "", `{"message":{"id":"`+msg+`","kind":"user.text","text":"and","replyTo":null,"metadata":{}}}`)
		b.ev("message.accepted", "main", turn, `{"messageId":"`+msg+`"}`)
	}
	created := func(thread, turn, message string) {
		b.ev("message.created", thread, turn, `{"state":"complete","message":{"id":"msg_x",`+message+`,"replyTo":null,"metadata":{}}}`)
	}
	want := func(when string, acted bool, msgs ...string) {
		t.Helper()
		facts := b.fold().Facts()
		var got []string
		for _, seq := range facts.Taken {
			got = append(got, b.events[seq-1].GetData().GetMessageQueued().GetMessage().GetId())
		}
		if !slices.Equal(got, msgs) || facts.State.GetMainTurn().GetActed() != acted {
			t.Errorf("%s: %v wait for the agent, and it has acted %t; want %v, %t", when, got, facts.State.GetMainTurn().GetActed(), msgs, acted)
		}
	}
	want("before the first turn", false)
	for i, act := range []func(turn string){
		func(turn string) { created("main", turn, `"kind":"assistant.text","text":"hi"`) },
		func(turn string) { b.call(turn, "msg_c") },
		func(turn string) { b.ev("session.question.asked", "main", turn, asks) },
		func(turn string) {
			created("main", turn, `"kind":"assistant.plan","items":[{"text":"look","status":"pending"}]`)
		},
	} {
		turn := fmt.Sprintf("trn_%d", i)
		b.mainTurn(turn, "msg_first"+turn)
		take(turn, "msg_second"+turn)
		b.ev("session.error.raised", "main", turn, `{"type":"rate_limited","message":"slow down","retrying":true}`)
		want(turn+" has begun", false, "msg_first"+turn, "msg_second"+turn)
		act(turn)
		want(turn+" has an act of the agent", true)
		b.ev("session.thread.started", "sub", turn, `{"kind":"subagent","parentThreadId":"main"}`)
		b.ev("session.turn.started", "sub", "sub_"+turn, `{"triggers":[]}`)
		take(turn, "msg_more"+turn)
		created("main", turn, `"kind":"assistant.tool_result","tool":"agent","output":"ok","isError":false`)
		created("sub", "sub_"+turn, `"kind":"assistant.text","text":"hi"`)
		want(turn+" has taken more", true, "msg_more"+turn)
		end := b.ev("session.turn.ended", "main", turn, `{"outcome":"interrupted","reason":"daemon_hung"}`)
		want(turn+" was cut off", true, "msg_more"+turn)
		b.evCause("message.queued", "main", "", end.GetId(), `{"message":{"id":"msg_n`+turn+`","kind":"system","text":"go on","reason":"interrupted","replyTo":null,"metadata":{}}}`)
		want(turn+" goes on", true)
	}
	b.mainTurn("trn_done", "msg_done")
	b.ev("session.turn.ended", "main", "trn_done", `{"outcome":"failed","reason":"harness_failed"}`)
	want("the turn has failed", false)
}
