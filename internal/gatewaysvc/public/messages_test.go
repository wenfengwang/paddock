// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestSendAndStop(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{"externalId":"thread_1","cwd":"work"}`).session()
	msg := ids.New("msg")
	send := `{"message":{"messageId":"` + msg + `","text":"Fix the login bug","metadata":{"draft":"d1"}}}`
	head := e.head()
	r := e.do("POST", "/v1/sessions/"+s+"/messages", send)
	e.want(r, 200, "")
	if r.str("messageId") != msg || r.str("sessionId") != s || len(r.body) != 2 {
		t.Fatalf("receipt %s", r.raw)
	}
	var types []string
	for _, ev := range e.events()[head:] {
		types = append(types, ev.Type)
	}
	if fmt.Sprint(types) != "[message.queued]" {
		t.Fatalf("the send appended %v", types)
	}
	r = e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"text":"And the tests"}}`)
	e.want(r, 200, "")
	if r.str("sessionId") != s || !ids.Valid("msg", r.str("messageId")) {
		t.Fatalf("a send without an id %s", r.raw)
	}
	head = e.head()
	again := e.do("POST", "/v1/sessions/"+s+"/messages", send)
	if again.status != 200 || string(again.raw) != `{"messageId":"`+msg+`","sessionId":"`+s+`"}` {
		t.Fatalf("a repeated message id %d %s", again.status, again.raw)
	}
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"messageId":"`+msg+`","text":"Other"}}`), 409, "conflict(message_id_exists)")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"session":{"key":"thread_1"},"message":{"text":"x"}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+ids.New("ses")+"/messages", `{"message":{"text":"x"}}`), 404, "not_found")
	e.want(e.do("POST", "/v1/agents/"+e.agent+"/messages", `{"session":{"key":"thread_1"},"message":{"text":"x"}}`), 404, "not_found")
	if e.head() != head {
		t.Fatal("a refused or repeated send appended")
	}

	stop := ids.New("msg")
	r = e.do("POST", "/v1/sessions/"+s+"/stop", `{"messageId":"`+stop+`"}`)
	e.want(r, 200, "")
	if r.str("messageId") != stop || r.str("sessionId") != s {
		t.Fatalf("stop %s", r.raw)
	}
	last := e.events()[len(e.events())-1]
	if last.Type != "message.queued" || !strings.Contains(storetest.JSON(last.Data), `"user.stop"`) {
		t.Fatalf("the stop queued %s %s", last.Type, last.Data)
	}
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", ""), 200, "")

	compact := ids.New("msg")
	r = e.do("POST", "/v1/sessions/"+s+"/compact", `{"messageId":"`+compact+`"}`)
	e.want(r, 200, "")
	if r.str("messageId") != compact || r.str("sessionId") != s {
		t.Fatalf("compact %s", r.raw)
	}
	last = e.events()[len(e.events())-1]
	if last.Type != "message.queued" || !strings.Contains(storetest.JSON(last.Data), `"kind":"user.compact"`) {
		t.Fatalf("the compact queued %s %s", last.Type, last.Data)
	}
	e.want(e.do("POST", "/v1/sessions/"+s+"/compact", ""), 200, "")
	e.want(e.do("POST", "/v1/sessions/"+ids.New("ses")+"/compact", ""), 404, "not_found")
}

func TestStopThreadAndTask(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	for _, c := range []struct{ target, content string }{
		{`{"threadId":"thr-a"}`, `"threadId":"thr-a","taskId":null,"cancelQueued":false`},
		{`{"taskId":"bg 1"}`, `"threadId":null,"taskId":"bg 1","cancelQueued":false`},
	} {
		stop := ids.New("msg")
		body := `{"messageId":"` + stop + `","target":` + c.target + `}`
		r := e.do("POST", "/v1/sessions/"+s+"/stop", body)
		e.want(r, 200, "")
		if r.str("messageId") != stop || r.str("sessionId") != s {
			t.Fatalf("%s: receipt %s", c.target, r.raw)
		}
		head := e.head()
		last := e.events()[len(e.events())-1]
		if last.Type != "message.queued" || !strings.Contains(storetest.JSON(last.Data), `"kind":"user.stop",`+c.content) {
			t.Fatalf("%s: queued %s %s", c.target, last.Type, last.Data)
		}
		again := e.do("POST", "/v1/sessions/"+s+"/stop", body)
		if again.status != 200 || string(again.raw) != string(r.raw) || e.head() != head {
			t.Fatalf("%s: retry = %d %s", c.target, again.status, again.raw)
		}
	}
	head := e.head()
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"threadId":"main"}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"threadId":"a","taskId":"b"}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"target":{"taskId":"`+strings.Repeat("t", 256)+`"}}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+ids.New("ses")+"/stop", `{"target":{"threadId":"thr-a"}}`), 404, "not_found")
	if e.head() != head {
		t.Fatal("a refused stop appended")
	}
}

func TestCreateWithAnExternalIDAndAFirstMessage(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	msg := ids.New("msg")
	body := `{"externalId":"thread_7f3","harness":"claude-code","cwd":"app","systemPrompt":"Be brief.","message":{"messageId":"` + msg + `","text":"Fix the login bug"}}`
	create := func(b string, opts ...opt) resp {
		return e.do("POST", "/v1/agents/"+e.agent+"/sessions", b, opts...)
	}
	head := e.head()
	first := create(body, idem("K"))
	e.want(first, 200, "")
	s := first.body["session"].(map[string]any)["id"].(string)
	if first.body["created"] != true || first.str("messageId") != msg || !ids.Valid("ses", s) {
		t.Fatalf("the create %s", first.raw)
	}
	var types []string
	for _, ev := range e.events()[head:] {
		types = append(types, ev.Type)
	}
	if fmt.Sprint(types) != "[session.lifecycle.created message.queued]" {
		t.Fatalf("the create appended %v", types)
	}
	if got := e.row(`SELECT system_prompt FROM gw_sessions WHERE session_id = $1`, s); got != "Be brief." {
		t.Fatalf("system prompt %q", got)
	}
	head = e.head()
	for _, again := range []resp{create(body), create(body, idem("K"))} {
		if again.status != 200 || again.header.Get("Idempotent-Replayed") != "" || again.body["created"] != false ||
			again.body["session"].(map[string]any)["id"] != s || again.str("messageId") != msg {
			t.Fatalf("a retry = %d %s", again.status, again.raw)
		}
	}
	if e.head() != head {
		t.Fatal("a retry appended")
	}
	if n := e.row(`SELECT count(*)::text FROM gw_receipts`); n != "0" {
		t.Fatalf("a create with a message stored %s receipts", n)
	}

	bare := ids.New("msg")
	noKey := create(`{"message":{"messageId":"` + bare + `","text":"hi"}}`)
	e.want(noKey, 200, "")
	head = e.head()
	if r := create(`{"message":{"messageId":"` + bare + `","text":"hi"}}`); r.status != 200 || r.body["session"].(map[string]any)["id"] != noKey.body["session"].(map[string]any)["id"] {
		t.Fatalf("a retried create without an external id = %d %s", r.status, r.raw)
	}
	if e.head() != head {
		t.Fatal("a retried create without an external id appended")
	}

	other := ids.New("msg")
	found := create(`{"externalId":"thread_7f3","harness":"codex","cwd":"/srv/elsewhere","metadata":{"x":"y"},"message":{"messageId":"` + other + `","text":"And the tests"}}`)
	e.want(found, 200, "")
	session := found.body["session"].(map[string]any)
	if found.body["created"] != false || session["id"] != s || session["harness"] != "claude-code" || session["cwd"] != "app" || found.str("messageId") != other {
		t.Fatalf("a create with a taken key %s", found.raw)
	}
	queued := 0
	for _, ev := range e.events() {
		if ev.Type == "message.queued" && ev.SessionId != nil && *ev.SessionId == s {
			queued++
		}
	}
	if queued != 2 {
		t.Fatalf("%d messages queued in the session, want 2", queued)
	}
	if r := create(`{"externalId":"thread_7f3"}`); r.body["created"] != false || r.body["session"].(map[string]any)["id"] != s || r.body["messageId"] != nil {
		t.Fatalf("a create with a taken key and no message %s", r.raw)
	}

	head = e.head()
	e.want(create(`{"externalId":"fresh","cwd":"/srv/repo","message":{"messageId":"`+msg+`","text":"Fix the login bug"}}`), 409, "conflict(message_id_exists)")
	e.want(create(`{"message":{"messageId":"`+msg+`","text":"Something else"}}`), 409, "conflict(message_id_exists)")
	if e.head() != head {
		t.Fatal("a create whose message was refused appended")
	}
	if r := e.do("GET", "/v1/projects/"+testProject+"/sessions", ""); len(r.list()) != 2 {
		t.Fatalf("%d sessions, want 2: %s", len(r.list()), r.raw)
	}
}

func TestEveryWriteReplaysItsReceipt(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	writes := []struct{ method, path, body, other string }{
		{"POST", "/v1/agents/" + e.agent + "/sessions", `{"externalId":"k1"}`, `{"externalId":"k2"}`},
		{"PATCH", "/v1/sessions/" + s, `{"metadata":{"a":1}}`, `{"metadata":{"a":2}}`},
		{"PATCH", "/v1/sessions/" + s + "/config", `{"model":"m1"}`, `{"model":"m2"}`},
		{"DELETE", "/v1/sessions/" + s, ``, ``},
	}
	for i, w := range writes {
		k := fmt.Sprintf("key-%d", i)
		first := e.do(w.method, w.path, w.body, idem(k))
		if first.status >= 300 {
			t.Fatalf("%s %s = %d %s", w.method, w.path, first.status, first.raw)
		}
		head := e.head()
		again := e.do(w.method, w.path, w.body, idem(k))
		if again.status != first.status || string(again.raw) != string(first.raw) || again.header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("%s %s retried = %d %s, first %d %s", w.method, w.path, again.status, again.raw, first.status, first.raw)
		}
		if e.head() != head {
			t.Errorf("%s %s retried appended", w.method, w.path)
		}
		if w.method != "DELETE" {
			e.want(e.do(w.method, w.path, w.other, idem(k)), 409, "conflict(idempotency_key_reused)")
		}
	}
	refused := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":3}}`, idem("refused"))
	e.want(refused, 404, "not_found")
	again := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":3}}`, idem("refused"))
	if again.status != 404 || again.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("a refused write retried = %d %v", again.status, again.header)
	}
	e.want(e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"a":3}}`, idem(strings.Repeat("k", 256))), 400, "invalid_request")
}

func TestRefusalsAreStored(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	for i, w := range []struct{ method, path, refused, valid string }{
		{"PATCH", "/v1/sessions/" + s + "/config", `{"resetSessions":{}}`, `{"model":"m1"}`},
		{"PATCH", "/v1/sessions/" + s + "/config", `{"nope":1}`, `{"model":"m1"}`},
		{"PATCH", "/v1/sessions/" + s, `{"metadata":`, `{"metadata":{"a":1}}`},
		{"PATCH", "/v1/sessions/" + s, `{"metadata":{"a":1},"author":{"kind":"service","id":"x","name":"y"}}`, `{"metadata":{"a":1}}`},
	} {
		k := fmt.Sprintf("refused-%d", i)
		first := e.do(w.method, w.path, w.refused, idem(k))
		if first.status/100 != 4 {
			t.Fatalf("%s %s %s = %d %s", w.method, w.path, w.refused, first.status, first.raw)
		}
		again := e.do(w.method, w.path, w.refused, idem(k))
		if again.status != first.status || string(again.raw) != string(first.raw) || again.header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("%s %s %s retried = %d %s %v", w.method, w.path, w.refused, again.status, again.raw, again.header)
		}
		head := e.head()
		e.want(e.do(w.method, w.path, w.valid, idem(k)), 409, "conflict(idempotency_key_reused)")
		if e.head() != head {
			t.Errorf("%s %s with a refused key appended", w.method, w.path)
		}
	}
}

func TestMessageWritesAreRetriedByMessageID(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.startTurn(s, "trn_1")
	q1, q2 := e.ask(s, "trn_1"), e.ask(s, "trn_1")
	answer := ids.New("msg")
	writes := []struct{ path, body string }{
		{"/v1/sessions/" + s + "/messages", `{"message":{"messageId":"` + ids.New("msg") + `","text":"hi"}}`},
		{"/v1/sessions/" + s + "/questions/" + q1 + "/answer", `{"messageId":"` + answer + `","answers":{"q1":{"optionIds":["my"]}}}`},
		{"/v1/sessions/" + s + "/compact", `{"messageId":"` + ids.New("msg") + `"}`},
		{"/v1/sessions/" + s + "/stop", `{"messageId":"` + ids.New("msg") + `"}`},
	}
	for _, w := range writes {
		first := e.do("POST", w.path, w.body, idem("ignored"))
		e.want(first, 200, "")
		if first.header.Get("Idempotent-Replayed") != "" || len(first.body) != 2 || first.str("sessionId") != s || !ids.Valid("msg", first.str("messageId")) {
			t.Fatalf("POST %s = %s", w.path, first.raw)
		}
		head := e.head()
		again := e.do("POST", w.path, w.body)
		if again.status != 200 || string(again.raw) != string(first.raw) || again.header.Get("Idempotent-Replayed") != "" {
			t.Errorf("POST %s again = %d %s, first %s", w.path, again.status, again.raw, first.raw)
		}
		if e.head() != head {
			t.Errorf("POST %s with the same message id appended", w.path)
		}
	}
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+q2+"/answer", `{"messageId":"`+answer+`","dismiss":true}`), 409, "conflict(message_id_exists)")
	e.want(e.do("POST", "/v1/sessions/"+s+"/messages", `{"message":{"messageId":"`+answer+`","text":"hi"}}`), 409, "conflict(message_id_exists)")
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+q1+"/answer", `{"dismiss":true}`), 409, "conflict(question_not_pending)")
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+q2+"/answer", `{"messageId":"nope","dismiss":true}`), 400, "invalid_request")
}

func TestStopCancelQueued(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	for _, c := range []struct {
		body string
		want bool
	}{
		{`{}`, true},
		{`{"cancelQueued":true}`, true},
		{`{"cancelQueued":false}`, false},
		{`{"target":{"taskId":"bg1"}}`, false},
		{`{"target":{"taskId":"bg1"},"cancelQueued":false}`, false},
		{`{"target":{"taskId":"bg1"},"cancelQueued":true}`, true},
	} {
		e.want(e.do("POST", "/v1/sessions/"+s+"/stop", c.body), 200, "")
		last := e.events()[len(e.events())-1]
		if got := strings.Contains(storetest.JSON(last.Data), `"cancelQueued":true`); last.Type != "message.queued" || got != c.want {
			t.Fatalf("%s: queued %s %s, want cancelQueued %v", c.body, last.Type, last.Data, c.want)
		}
	}
	stop := ids.New("msg")
	first := e.do("POST", "/v1/sessions/"+s+"/stop", `{"messageId":"`+stop+`"}`)
	e.want(first, 200, "")
	head := e.head()
	again := e.do("POST", "/v1/sessions/"+s+"/stop", `{"messageId":"`+stop+`","cancelQueued":true}`)
	if again.status != 200 || string(again.raw) != string(first.raw) || e.head() != head {
		t.Fatalf("a retry naming the default = %d %s", again.status, again.raw)
	}
	e.want(e.do("POST", "/v1/sessions/"+s+"/stop", `{"messageId":"`+stop+`","cancelQueued":false}`), 409, "conflict(message_id_exists)")
}
