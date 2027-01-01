// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
)

func (e *env) cold() {
	e.t.Helper()
	e.srv.Close()
	e.srv = httptest.NewServer(public.New(e.opts))
}

func (e *env) listed() map[string]map[string]any {
	e.t.Helper()
	r := e.do("GET", "/v1/agents/"+e.agent+"/sessions?order=lastActivityAt", "")
	e.want(r, 200, "")
	out := map[string]map[string]any{}
	for _, row := range r.list() {
		s := row.(map[string]any)
		out[s["id"].(string)] = s["summary"].(map[string]any)
	}
	return out
}

func backgroundJSON(sum map[string]any) string {
	b, _ := json.Marshal(sum["background"])
	return string(b)
}

func unknown(sum map[string]any) bool {
	for _, work := range sum["background"].([]any) {
		if w := work.(map[string]any); w["running"] != nil || w["total"] != 0.0 {
			return false
		}
	}
	return len(sum["background"].([]any)) == 6 && sum["running"] == false && sum["lastTurn"] == nil && sum["lastActivityAt"] != ""
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) shownOf(session string) string {
	e.t.Helper()
	r := e.do("GET", "/v1/sessions/"+session+"/view?turns=50", "")
	e.want(r, 200, "")
	delete(r.body, "cursor")
	b, _ := json.Marshal([]any{r.body, e.listed()[session]})
	return string(b)
}

func TestASessionWhoseStateCannotBeReadIsFoldedFromItsLog(t *testing.T) {
	for name, spoil := range map[string][]string{
		"its state does not decode":           {`UPDATE gw_sessions SET state = '\xff' WHERE session_id = $1`},
		"a turn of it does not decode":        {`UPDATE gw_view_objects SET data = '\xff' WHERE session_id = $1 AND kind = 'turn'`},
		"another version of the fold made it": {`UPDATE gw_sessions SET fold = fold + 1, state = '\xff' WHERE session_id = $1`, `UPDATE gw_view_objects SET kind = 'old', parent = 'x', open = false WHERE session_id = $1`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.createAgent(false)
			s, other := e.session(`{}`), e.session(`{}`)
			e.startTurn(s, "trn_1")
			e.seedMessages(s, "main", "trn_1", 1200, 20)
			e.childEvent(s, "main", ptr("trn_1"), "message.created", `{"state":"complete","message":{"id":"msg_call","kind":"assistant.tool_call","tool":"agent","rawName":"Task","input":{},"replyTo":null,"metadata":{}}}`)
			e.childEvent(s, "sub_1", ptr("trn_1"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","spawnedBy":{"turnId":"trn_1","messageId":"msg_call"},"background":false}`)
			e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.started", `{"triggers":[]}`)
			e.task(s, "trn_1", "bash_1", false)
			e.ask(s, "trn_1")
			e.startTurn(other, "trn_o")
			want := e.shownOf(s)
			for _, sql := range spoil {
				e.exec(sql, s)
			}
			e.cold()
			if got := e.shownOf(s); got != want {
				t.Fatalf("a read shows\n%s\nwant\n%s", got, want)
			}
			e.want(e.do("GET", "/v1/sessions/"+s, ""), 200, "")

			e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.ended", `{"outcome":"completed","reason":null}`)
			e.endTurn(s, "trn_1")
			if n := e.row(`SELECT count(*) FROM gw_view_objects WHERE session_id = $1 AND kind = 'old'`, s); n != "0" {
				t.Fatalf("an append left %s rows it did not write", n)
			}
			appended := e.shownOf(s)
			e.refold()
			e.cold()
			if got := e.shownOf(s); got != appended {
				t.Fatalf("after an append the session shows\n%s\nfolded anew\n%s", appended, got)
			}
		})
	}
}

func TestOneSessionWhoseLogCannotBeReadHidesNoOther(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	bad, good := e.session(`{}`), e.session(`{}`)
	e.startTurn(bad, "trn_bad")
	e.startTurn(good, "trn_good")
	whole := e.row(`SELECT encode(event, 'hex') FROM gw_events WHERE session_id = $1 AND type = 'session.turn.started'`, bad)
	set := func(event string) {
		e.exec(`UPDATE gw_sessions SET fold = fold + 1 WHERE agent_id = $1`, e.agent)
		e.exec(`UPDATE gw_events SET event = decode($2, 'hex') WHERE session_id = $1 AND type = 'session.turn.started'`, bad, event)
	}
	set("ff")
	e.cold()
	sums := e.listed()
	if !unknown(sums[bad]) || sums[good]["running"] != true {
		t.Fatalf("a list with a session whose log cannot be read: %v", sums)
	}
	r := e.do("GET", "/v1/sessions/"+bad, "")
	e.want(r, 200, "")
	if !unknown(r.body["summary"].(map[string]any)) {
		t.Fatalf("the session itself: %s", r.raw)
	}
	e.want(e.do("GET", "/v1/sessions/"+bad+"/view", ""), 500, "internal")
	e.endTurn(good, "trn_good")

	set(whole)
	if s := e.listed()[bad]; s["running"] != true {
		t.Fatalf("once its log can be read again: %v", s)
	}
	e.want(e.do("GET", "/v1/sessions/"+bad+"/view", ""), 200, "")
}

func TestBuiltViewsMatchTheStoredOnes(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s, other := e.session(`{}`), e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "main", ptr("trn_m"), "message.created", `{"state":"complete","message":{"id":"msg_call","kind":"assistant.tool_call","tool":"agent","rawName":"Task","input":{},"replyTo":null,"metadata":{}}}`)
	e.childEvent(s, "sub_1", ptr("trn_m"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","spawnedBy":{"turnId":"trn_m","messageId":"msg_call"},"background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s1"), "session.turn.started", `{"triggers":[]}`)
	e.childEvent(s, "sub_2", nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":true}`)
	e.task(s, "trn_m", "bash_1", false)
	e.task(s, "trn_m", "bash_2", true)
	e.ask(s, "trn_m")
	e.startTurn(other, "trn_o")
	e.endTurn(other, "trn_o")
	e.cold()
	want := e.listed()
	wantView := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
	e.want(wantView, 200, "")

	e.refold()
	e.cold()
	got := e.listed()
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Fatalf("built summaries\n%s\nwant\n%s", a, b)
	}
	gotView := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
	e.want(gotView, 200, "")
	delete(gotView.body, "cursor")
	delete(wantView.body, "cursor")
	a, _ = json.Marshal(gotView.body)
	b, _ = json.Marshal(wantView.body)
	if string(a) != string(b) {
		t.Fatalf("built view\n%s\nwant\n%s", a, b)
	}
	if want[s]["running"] != true || backgroundJSON(want[s]) != `[{"direct":true,"kind":"subagent","running":2,"total":2},{"direct":true,"kind":"shell","running":1,"total":2}]` ||
		len(want[s]["pendingQuestions"].([]any)) != 1 {
		t.Fatalf("the stored summary: %v", want[s])
	}
}

func TestAWarmViewNeverHidesLaterFacts(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.childEvent(s, "sub_1", ptr("trn_m"), "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
	e.childEvent(s, "sub_1", ptr("trn_s"), "session.turn.started", `{"triggers":[]}`)
	e.want(e.do("GET", "/v1/sessions/"+s+"/view", ""), 200, "")
	if bg := backgroundJSON(e.listed()[s]); bg != `[{"direct":true,"kind":"subagent","running":1,"total":1}]` {
		t.Fatalf("the warm summary: %s", bg)
	}

	before := e.listed()[s]["lastActivityAt"]
	e.clock.add(time.Minute)
	e.decide(s, "sub_1", "trn_s")
	listed := e.listed()[s]
	if bg := backgroundJSON(listed); bg != `[{"direct":true,"kind":"subagent","running":0,"total":1}]` {
		t.Fatalf("a kill recorded after the view was read: %s", bg)
	}
	if listed["lastActivityAt"] != before {
		t.Fatalf("a kill moved lastActivityAt from %v to %v", before, listed["lastActivityAt"])
	}

	e.clock.add(time.Second)
	e.childEvent(s, "main", ptr("trn_m"), "message.created", `{"state":"complete","message":{"id":"msg_t","kind":"assistant.text","text":"hi","replyTo":null,"metadata":{}}}`)
	want := e.last(s).RecordedAt
	if got := e.listed()[s]["lastActivityAt"]; got != want {
		t.Fatalf("the list's lastActivityAt %v, want %s", got, want)
	}
	r := e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if got := r.body["summary"].(map[string]any)["lastActivityAt"]; got != want {
		t.Fatalf("the session's lastActivityAt %v, want %s", got, want)
	}

}

func TestAWarmViewNeverHidesLaterActivity(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_m")
	e.want(e.do("GET", "/v1/sessions/"+s+"/view", ""), 200, "")
	e.clock.add(time.Second)
	e.childEvent(s, "main", ptr("trn_m"), "message.created", `{"state":"complete","message":{"id":"msg_t","kind":"assistant.text","text":"hi","replyTo":null,"metadata":{}}}`)
	want := e.last(s).RecordedAt
	if got := e.listed()[s]["lastActivityAt"]; got != want {
		t.Fatalf("the list's lastActivityAt %v, want %s", got, want)
	}
	r := e.do("GET", "/v1/sessions/"+s, "")
	e.want(r, 200, "")
	if got := r.body["summary"].(map[string]any)["lastActivityAt"]; got != want {
		t.Fatalf("the session's lastActivityAt %v, want %s", got, want)
	}
}
