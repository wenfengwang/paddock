// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// functions runs the agent's inbox functions: a body of "fail" throws, "hang" never returns, any other text is sent to the session ci.
func (e *env) functions() {
	e.t.Helper()
	log := e.store.Log(e.agent)
	epoch := storetest.Raise(e.t, log)
	if err := log.Change(e.ctx, func(tx *eventstore.Tx) error {
		return e.opts.Inbox.Connected(e.ctx, tx, e.agent, nil, false)
	}); err != nil {
		e.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	e.t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		e.opts.Inbox.Serve(ctx, e.agent, epoch, time.Time{}, func(f *linkv1.GatewayFrame) bool {
			ev := f.GetInboxEvent()
			text := string(ev.GetRequest().GetBody())
			if ev == nil || text == "hang" {
				return true
			}
			r := &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(time.Now()), DurationMs: 12}
			if text == "fail" {
				r.Error = &linkv1.InboxError{Message: "TypeError: x\n    at inbox/github.ts:10:43", File: "inbox/github.ts", Line: 10, Column: 43}
			} else {
				r.Response = &linkv1.InboxResponse{Status: 202}
				r.Messages = []*linkv1.InboxMessage{{Session: "ci", Text: "run " + text}}
			}
			if _, err := e.opts.Inbox.FinishRun(ctx, e.agent, r); err != nil && ctx.Err() == nil {
				e.t.Errorf("finish a run: %v", err)
			}
			return true
		})
	}()
}

func (e *env) entries(loaded ...*linkv1.LoadedEntry) string {
	e.t.Helper()
	c := inboxtest.Change(e.agent, 1, loaded...)
	inboxtest.Commit(e.t, e.store, e.opts.Inbox, e.clock.Now(), c)
	return c.Commit
}

func (e *env) post(entry string, bodies ...string) {
	e.t.Helper()
	url := ""
	for _, en := range e.do("GET", "/v1/agents/"+e.agent+"/inbox", "").list() {
		if en := en.(map[string]any); en["name"] == entry {
			url = en["url"].(string)
		}
	}
	for _, body := range bodies {
		w := httptest.NewRecorder()
		e.opts.Inbox.ServeHTTP(w, httptest.NewRequestWithContext(e.ctx, http.MethodPost, url, strings.NewReader(body)))
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted && w.Code != http.StatusRequestEntityTooLarge {
			e.t.Fatalf("a post to %s = %d %s", entry, w.Code, w.Body)
		}
	}
}

// brief is a list of events, such as "3 failed, 1 done".
func (r resp) brief() string {
	var out []string
	for _, ev := range r.list() {
		ev := ev.(map[string]any)
		out = append(out, fmt.Sprintf("%v %v", ev["number"], ev["status"]))
	}
	return strings.Join(out, ", ")
}

func TestInboxEntriesAreListed(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	path := "/v1/agents/" + e.agent + "/inbox"
	if r := e.do("GET", path, ""); r.status != 200 || string(r.raw) != `{"data":[],"nextCursor":null}` {
		t.Fatalf("an agent without entries has %d %s", r.status, r.raw)
	}
	commit := e.entries(inboxtest.Webhook("github", "d1"), inboxtest.Webhook("slack", "d1"),
		inboxtest.Schedule("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"}))
	e.functions()
	e.post("github", "1", "fail", "fail")

	r := e.do("GET", path+"?limit=2", "")
	if len(r.list()) != 2 || r.str("nextCursor") == "" {
		t.Fatalf("the first page is %s", r.raw)
	}
	github := r.list()[0].(map[string]any)
	if u, _ := github["url"].(string); !strings.HasPrefix(u, publicURL+"/v1/inbox/") || github["name"] != "github" || github["file"] != "inbox/github.ts" ||
		github["status"] != "open" || github["commit"] != commit || github["queuedEvents"] != 0.0 || github["failedEvents"] != 2.0 || github["nextRunAt"] != nil {
		t.Errorf("github is %v", github)
	}
	r = e.do("GET", path+"?limit=2&cursor="+r.str("nextCursor"), "")
	if len(r.list()) != 1 || r.body["nextCursor"] != nil {
		t.Fatalf("the second page is %s", r.raw)
	}
	if weekly := r.list()[0].(map[string]any); weekly["name"] != "weekly" || weekly["url"] != nil || !strings.HasSuffix(fmt.Sprint(weekly["nextRunAt"]), "T09:00:00.000Z") {
		t.Errorf("weekly is %v", weekly)
	}
	e.want(e.do("GET", path+"?cursor=x", ""), 400, "invalid_request")
	e.want(e.do("GET", path+"?limit=0", ""), 400, "invalid_request")
}

func TestInboxEventsAreListed(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	commit := e.entries(inboxtest.Webhook("github", "d1"), inboxtest.Webhook("slack", "d1"))
	e.functions()
	e.post("github", "1", "fail", strings.Repeat("x", 5<<20+1), "4", "hang")
	path := "/v1/agents/" + e.agent + "/inbox/github/events"

	all := e.do("GET", path, "")
	if got := all.brief(); got != "5 running, 4 done, 3 dropped, 2 failed, 1 done" {
		t.Fatalf("the events are %q", got)
	}
	events := all.list()
	done, failed, dropped := events[4].(map[string]any), events[3].(map[string]any), events[2].(map[string]any)
	if done["runs"] != 1.0 || done["commit"] != commit || done["durationMs"] != 12.0 || done["httpStatus"] != 202.0 || done["error"] != nil || len(done["sessionIds"].([]any)) != 1 {
		t.Errorf("a done event is %v", done)
	}
	if failed["error"] != "TypeError: x" || failed["httpStatus"] != nil || len(failed["sessionIds"].([]any)) != 0 {
		t.Errorf("a failed event is %v", failed)
	}
	if dropped["runs"] != 0.0 || dropped["commit"] != nil || dropped["durationMs"] != nil {
		t.Errorf("a request over the limit is %v", dropped)
	}

	first := e.do("GET", path+"?limit=3", "")
	if got := first.brief(); got != "5 running, 4 done, 3 dropped" {
		t.Errorf("the first page is %q", got)
	}
	if got := e.do("GET", path+"?limit=3&cursor="+first.str("nextCursor"), ""); got.brief() != "2 failed, 1 done" || got.body["nextCursor"] != nil {
		t.Errorf("the second page is %s", got.raw)
	}
	if got := e.do("GET", path+"?status=done&limit=1", ""); got.brief() != "4 done" || got.str("nextCursor") == "" {
		t.Errorf("the latest done event is %s", got.raw)
	}
	if got := e.do("GET", "/v1/agents/"+e.agent+"/inbox/slack/events", ""); string(got.raw) != `{"data":[],"nextCursor":null}` {
		t.Errorf("an entry without events has %s", got.raw)
	}
	e.want(e.do("GET", path+"?status=lost", ""), 400, "invalid_request")
	r := e.do("GET", "/v1/agents/"+e.agent+"/inbox/gihub/events", "")
	e.want(r, 404, "not_found")
	if !strings.Contains(string(r.raw), "there is no inbox entry gihub. Entries: github, slack") {
		t.Errorf("an unknown entry answers %s", r.raw)
	}
}

func TestInboxEventsRunAgain(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.entries(inboxtest.Webhook("github", "d1"))
	e.functions()
	e.post("github", "fail", "2", "fail", strings.Repeat("x", 5<<20+1))
	events := "/v1/agents/" + e.agent + "/inbox/github/events"
	path := "/v1/agents/" + e.agent + "/inbox/github/rerun"
	settled := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); e.do("GET", events, "").brief() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the events are %q, want %q", e.do("GET", events, "").brief(), want)
			}
		}
	}
	runs := func() string {
		t.Helper()
		var out []string
		for _, ev := range e.do("GET", events, "").list() {
			out = append(out, fmt.Sprint(ev.(map[string]any)["runs"]))
		}
		return strings.Join(out, " ")
	}
	settled("4 dropped, 3 failed, 2 done, 1 failed")

	first := e.do("POST", path, "", idem("k1"))
	if first.status != 200 || first.brief() != "1 queued, 3 queued" {
		t.Fatalf("every failed event again = %d %s", first.status, first.raw)
	}
	settled("4 dropped, 3 failed, 2 done, 1 failed")
	if got := runs(); got != "0 2 1 2" {
		t.Fatalf("the events ran %q times", got)
	}
	again := e.do("POST", path, "", idem("k1"))
	if again.status != 200 || string(again.raw) != string(first.raw) || again.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("the same request once more = %d %s", again.status, again.raw)
	}
	e.want(e.do("POST", path, `{"event":2}`, idem("k1")), 409, "conflict(idempotency_key_reused)")

	if r := e.do("POST", path, `{"event":3}`); r.status != 200 || r.brief() != "3 queued" {
		t.Fatalf("one event again = %d %s", r.status, r.raw)
	}
	settled("4 dropped, 3 failed, 2 done, 1 failed")
	if got := runs(); got != "0 3 1 2" {
		t.Fatalf("the events ran %q times", got)
	}
	if r := e.do("POST", "/v1/agents/"+e.agent+"/inbox/gihub/rerun", ""); r.status != 404 {
		t.Errorf("an unknown entry = %d %s", r.status, r.raw)
	}
	for body, want := range map[string]int{`{"event":9}`: 404, `{"event":4}`: 400, `{"event":0}`: 400, `{"events":[1]}`: 400} {
		if r := e.do("POST", path, body); r.status != want {
			t.Errorf("rerun of %s = %d %s, want %d", body, r.status, r.raw, want)
		}
	}
}

func TestInboxWithNothingToRunAgain(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.entries(inboxtest.Webhook("github", "d1"))
	head := e.head()
	if r := e.do("POST", "/v1/agents/"+e.agent+"/inbox/github/rerun", `{}`); r.status != 200 || string(r.raw) != `{"data":[]}` {
		t.Fatalf("with no failed event = %d %s", r.status, r.raw)
	}
	if e.head() != head {
		t.Error("a rerun of nothing wrote an event")
	}
}

func TestInboxIsNotForClients(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	e.entries(inboxtest.Webhook("github", "d1"))
	token := bearer(e.token("", []string{"sessions:send", "files:read", "files:write", "sessions:manage", "terminal"}, time.Time{}))
	path := "/v1/agents/" + e.agent + "/inbox"
	e.want(e.do("GET", path, "", token), 403, "forbidden")
	e.want(e.do("GET", path+"/github/events", "", token), 403, "forbidden")
	e.want(e.do("POST", path+"/github/rerun", "", token), 403, "forbidden")
}
