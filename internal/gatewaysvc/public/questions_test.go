// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"sync"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func TestAnswerAndDismiss(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.startTurn(s, "trn_1")
	q := e.ask(s, "trn_1")

	path := "/v1/sessions/" + s + "/questions/" + q + "/answer"
	e.want(e.do("POST", path, `{}`), 400, "invalid_request")
	e.want(e.do("POST", path, `{"dismiss":false}`), 400, "invalid_request")
	e.want(e.do("POST", path, `{"answers":{"q1":{"optionIds":["nope"]}}}`), 400, "invalid_request")
	e.want(e.do("POST", path, `{"answers":{"q1":{"optionIds":["pg"]}},"dismiss":true}`), 400, "invalid_request")
	e.want(e.do("POST", path, `{"messageId":"m1","dismiss":true}`), 400, "invalid_request")
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+ids.New("evt")+"/answer", `{"dismiss":true}`), 404, "not_found")
	head := e.head()

	r := e.do("POST", path, `{"answers":{"q1":{"optionIds":["my"]},"q2":{"text":"Use migrations"}}}`)
	e.want(r, 200, "")
	if len(r.body) != 2 || r.str("sessionId") != s || !ids.Valid("msg", r.str("messageId")) || e.head() != head+1 {
		t.Fatalf("the answer %s", r.raw)
	}
	item := questionItem(t, e, s, q)
	answer := item["answer"].(map[string]any)
	answered := answer["answers"].(map[string]any)
	if item["state"] != "answered" || item["threadId"] != "main" || item["turnId"] != "trn_1" ||
		answered["q1"].(map[string]any)["optionIds"].([]any)[0] != "my" || answer["actor"].(map[string]any)["kind"] != "service" || answer["at"] == nil {
		t.Fatalf("the answered item %v", item)
	}
	if e.life.woken() != 1 {
		t.Fatalf("the answer woke %d times", e.life.woken())
	}
	e.want(e.do("POST", path, `{"dismiss":true}`), 409, "conflict(question_not_pending)")

	q2 := e.ask(s, "trn_1")
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+q2+"/answer", `{"dismiss":true}`), 200, "")
	item = questionItem(t, e, s, q2)
	if item["state"] != "dismissed" || len(item["answer"].(map[string]any)["answers"].(map[string]any)["q1"].(map[string]any)["optionIds"].([]any)) != 0 {
		t.Fatalf("the dismissed item %v", item)
	}

	q3 := e.ask(s, "trn_1")
	e.endTurn(s, "trn_1")
	head = e.head()
	e.want(e.do("POST", "/v1/sessions/"+s+"/questions/"+q3+"/answer", `{"dismiss":true}`), 409, "conflict(question_not_pending)")
	if e.head() != head {
		t.Fatal("an answer after the turn ended appended")
	}
}

func TestConcurrentAnswers(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.startTurn(s, "trn_1")
	q := e.ask(s, "trn_1")
	var wg sync.WaitGroup
	got := make([]resp, 2)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = e.do("POST", "/v1/sessions/"+s+"/questions/"+q+"/answer", `{"dismiss":true}`)
		}()
	}
	wg.Wait()
	if got[0].status+got[1].status != 200+409 {
		t.Fatalf("two answers = %d %s, %d %s", got[0].status, got[0].raw, got[1].status, got[1].raw)
	}
	for _, r := range got {
		if r.status == 200 && !ids.Valid("msg", r.str("messageId")) {
			t.Fatalf("the answer that won %s", r.raw)
		}
		if r.status == 409 && !r.is("conflict(question_not_pending)") {
			t.Fatalf("the answer that lost %s", r.raw)
		}
	}
}

func questionItem(t *testing.T, e *env, s, q string) map[string]any {
	t.Helper()
	r := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(r, 200, "")
	for _, turn := range r.body["turns"].([]any) {
		for _, it := range turn.(map[string]any)["items"].([]any) {
			if item := it.(map[string]any); item["type"] == "session.question.asked" && item["id"] == q {
				return item
			}
		}
	}
	t.Fatalf("no question %s in the view %s", q, r.raw)
	return nil
}
