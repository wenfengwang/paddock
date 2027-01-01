// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestAnEntryRunsOneEventAtATimeInOrder(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	for _, body := range []string{"1", "2", "3"} {
		e.post("github", body)
	}
	d := e.connect()
	for i, results := range [][]result{nil, {fails("TypeError: x")}, nil} {
		ev := d.run()
		if want := fmt.Sprint(i + 1); string(ev.GetRequest().GetBody()) != want || refString(ev.GetRef()) != "github/"+want+"/1" || ev.GetCommit() != e.live {
			t.Fatalf("event %s came as %s with %q", want, refString(ev.GetRef()), ev.GetRequest().GetBody())
		}
		d.idle()
		d.finish(ev, results...)
	}
	if got := e.states("github"); got != "1 done, 2 failed, 3 done" {
		t.Fatalf("the events are %q", got)
	}
}

func TestAnAgentRunsFourFunctionsAtOnce(t *testing.T) {
	e := newAgent(t)
	var loaded []*linkv1.LoadedEntry
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		loaded = append(loaded, webhook(name, "d1"))
	}
	e.commit(e.change(loaded...))
	for _, l := range loaded {
		e.post(l.GetName(), "1")
		e.post(l.GetName(), "2")
		e.clock.add(time.Millisecond)
	}
	d := e.connect()
	evs := d.runs("a/1/1", "b/1/1", "c/1/1", "d/1/1")
	d.idle()

	s := e.sender(e.svc)
	asked, number := make(chan reply, 1), 2
	if r := within(patience, func() reply {
		go func() { asked <- s.do(http.MethodGet, e.url("a")+"?challenge=x", nil, nil) }()
		question := d.run()
		number++
		if !question.GetQuestion() || refString(question.GetRef()) != fmt.Sprintf("a/%d/1", number) {
			t.Fatalf("beside four functions came %v", question)
		}
		d.finish(question, answers(200, "text/plain", "x"))
		return <-asked
	}); r.body != "x" {
		t.Fatalf("the question was answered %d %q", r.status, r.body)
	}
	d.finish(evs[slices.IndexFunc(evs, func(ev *linkv1.InboxEvent) bool { return ev.GetRef().GetName() == "c" })])
	d.runs("c/2/1")
	d.idle()
}

func TestAQuestionIsNeitherRunAgainNorKeptWaiting(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	s := e.sender(e.svc)
	ask := func() chan reply {
		got := make(chan reply, 1)
		go func() { got <- s.do(http.MethodGet, e.url("github"), nil, nil) }()
		return got
	}
	got := ask()
	d.finish(d.run(), fails("TypeError: x"))
	if r := <-got; r.status != 200 || r.body != "" {
		t.Fatalf("a question whose function throws = %d %q", r.status, r.body)
	}
	if en := e.entries()["github"]; en.Failed != 0 || en.Queued != 0 {
		t.Errorf("the entry counts the question: %+v", en)
	}
	if p := e.commit(e.change(webhook("github", "d2"))); len(p.Reruns) != 0 {
		t.Errorf("a fix runs the question again: %v", reruns(p))
	}
	d.idle()
	d.close()

	got = ask()
	if r := <-got; r.status != 200 || r.took < patience {
		t.Fatalf("a question nobody answers = %d after %v", r.status, r.took)
	}
	head := e.head()
	e.clock.add(59 * time.Second)
	e.sweep()
	if got := e.states("github"); got != "1 failed, 2 queued" {
		t.Fatalf("within a minute the events are %q", got)
	}
	e.clock.add(time.Second)
	e.sweep()
	if got := e.states("github"); got != "1 failed, 2 dropped" {
		t.Fatalf("after a minute the events are %q", got)
	}
	if evs := e.since(head); len(evs) != 1 || evs[0].GetData().GetAgentInboxDropped().GetReason() != "expired" {
		t.Fatalf("the sweep wrote %v", types(evs))
	}
	e.connect().idle()
}

func TestNothingIsHandedOutWhileTheSandboxGoesToSleep(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	if err := projection.SetDeliveryPaused(e.ctx, e.db.Pool, e.agent, true); err != nil {
		t.Fatal(err)
	}
	e.post("github", "1")
	d.idle()
	if err := projection.SetDeliveryPaused(e.ctx, e.db.Pool, e.agent, false); err != nil {
		t.Fatal(err)
	}
	if ev := e.connect().run(); refString(ev.GetRef()) != "github/1/1" {
		t.Fatalf("after the wake came %s", refString(ev.GetRef()))
	}
}

func TestALinkThatWasReplacedHandsOutNothing(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	old := e.connect()
	e.raiseEpoch()
	e.post("github", "1")
	select {
	case err := <-old.end:
		if err == nil {
			t.Error("the old link's inbox ended without an error")
		}
		old.end <- err
	case <-time.After(wait):
		t.Fatal("the old link's inbox still runs")
	}
	old.idle()
	e.connectTo(inbox.New(e.opts), false).runs("github/1/1")
}

func TestMessagesOfARunGoOutTogether(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	known := e.createSession(ptr("pr-1"))
	other := e.createSession(nil)
	d := e.connect()
	e.post("github", "1")
	head := e.head()
	resp := d.finish(d.run(), sends("pr-1", "one", ""), sends("pr-2", "two", ""), sends(other, "three", ""), sends("pr-2", "four", ""))
	evs := e.since(head)
	if got, want := types(evs), []string{"agent.inbox.handled", "message.queued", "session.lifecycle.created", "message.queued", "message.queued", "message.queued"}; !slices.Equal(got, want) {
		t.Fatalf("the result wrote %v, want %v", got, want)
	}
	created := *evs[2].SessionId
	mustID(t, "ses", created)
	if got, want := e.messages(head), []string{"pr-1: one", "pr-2: two", other + ": three", "pr-2: four"}; !slices.Equal(got, want) {
		t.Fatalf("the messages are %q, want %q", got, want)
	}
	for i, want := range []string{known, created, other, created} {
		if del := resp.GetDeliveries()[i]; del.GetSessionId() != want || del.GetDuplicate() {
			t.Errorf("message %d went to %v, want %s", i+1, del, want)
		}
	}
	handled := evs[0].GetData().GetAgentInboxHandled()
	if handled.GetName() != "github" || handled.GetNumber() != 1 || handled.GetRun() != 1 || handled.GetCommit() != e.live || handled.GetDurationMs() != 12 ||
		!slices.Equal(handled.GetSessionIds(), []string{known, created, other}) {
		t.Errorf("handled = %v", handled)
	}
	received := ofType(e.events(), "agent.inbox.received")[0]
	if evs[0].Cause == nil || *evs[0].Cause != received.Id || evs[0].GetActor().GetKind() != "system" {
		t.Errorf("handled has the cause %v and the actor %v", evs[0].Cause, evs[0].GetActor())
	}
	for _, ev := range evs[1:] {
		if a := ev.GetActor(); ev.Cause == nil || *ev.Cause != evs[0].Id || a.GetKind() != "external" || a.GetId() != "github" {
			t.Errorf("%s has the cause %v and the actor %v", ev.Type, ev.Cause, a)
		}
	}
	if s, err := projection.ReadSession(e.ctx, e.db.Pool, created); err != nil || s.Harness != "claude-code" {
		t.Errorf("the new session is %+v, %v", s, err)
	}
	if got := e.life.woken; len(got) != 1 || got[0] != "message "+evs[1].Id {
		t.Errorf("woken for %v", got)
	}
	if ev := e.eventsOf("github")[0]; !slices.Equal(ev.SessionIds, []string{known, created, other}) || *ev.DurationMs != 12 || *ev.Commit != e.live || ev.Runs != 1 {
		t.Errorf("the event is %+v", ev)
	}
}

func TestARunThatFailsSendsNothing(t *testing.T) {
	long := strings.Repeat("x", 256<<10+1)
	many := func(r *linkv1.FinishInboxRunRequest) {
		for range 21 {
			sends("pr-1", "x", "")(r)
		}
	}
	missing := ids.New("ses")
	for name, c := range map[string]struct {
		results []result
		want    string
		by      bool
	}{
		"the function threw": {[]result{fails("TypeError: Cannot read properties of undefined (reading 'number')\n    at inbox/github.ts:10:43")},
			"TypeError: Cannot read properties of undefined (reading 'number')", false},
		"an unknown session":    {[]result{sends("pr-1", "x", ""), sends(missing, "x", "")}, "there is no session " + missing, true},
		"an unusable name":      {[]result{sends("pr-1", "x", ""), sends("a\nb", "x", "")}, `"a\nb" is not a session's name: 1 to 500 bytes without control characters`, true},
		"an empty message":      {[]result{sends("pr-1", "x", ""), sends("pr-2", "", "")}, "a message to pr-2 is empty", true},
		"too long a message":    {[]result{sends("pr-1", long, "")}, "the message to pr-1 has 262145 bytes; at most 262144 are allowed", true},
		"too many messages":     {[]result{many}, "the function sent 21 messages; a run sends at most 20", true},
		"a redirect":            {[]result{sends("pr-1", "x", ""), answers(302, "", "")}, "the function's response is a redirect (302), which is not passed on. Return the content or another status", true},
		"a status out of range": {[]result{answers(999, "", "")}, "the function's response has the status 999; a status is 200 to 599", true},
		"too big a response":    {[]result{answers(200, "text/plain", strings.Repeat("x", 1<<20+1))}, "the function's response has 1048577 bytes; at most 1048576 are allowed", true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgent(t)
			e.commit(e.change(webhook("github", "d1")))
			d := e.connect()
			e.post("github", "1")
			head := e.head()
			resp := d.finish(d.run(), c.results...)
			if (resp.GetError() == c.want) != c.by || len(resp.GetDeliveries()) != 0 {
				t.Errorf("the daemon is told %q", resp.GetError())
			}
			evs := e.since(head)
			if got := types(evs); !slices.Equal(got, []string{"agent.inbox.failed"}) {
				t.Fatalf("the result wrote %v", got)
			}
			failed := evs[0].GetData().GetAgentInboxFailed()
			if failed.GetError().GetMessage() != c.want || failed.GetRun() != 1 || failed.GetCommit() != e.live {
				t.Errorf("failed = %v, want %q", failed, c.want)
			}
			if !c.by && (failed.GetError().GetFile() != "inbox/github.ts" || failed.GetError().GetLine() != 10 || failed.GetError().GetColumn() != 43) {
				t.Errorf("the error is at %v", failed.GetError())
			}
			if ev := e.eventsOf("github")[0]; ev.Status != "failed" || *ev.Error != c.want {
				t.Errorf("the event is %+v", ev)
			}
			if len(e.life.woken) != 0 {
				t.Errorf("woken for %v", e.life.woken)
			}
			e.commit(e.change(webhook("github", "d2")))
			if ev := d.run(); string(ev.GetRequest().GetBody()) != "1" || refString(ev.GetRef()) != "github/1/2" {
				t.Errorf("after a fix came %s with %q", refString(ev.GetRef()), ev.GetRequest().GetBody())
			}
		})
	}
}

func TestAnIDIsDeliveredOnce(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	head := e.head()
	handle := func(entry string, results ...result) string {
		t.Helper()
		e.post(entry, "1")
		var out []string
		for _, del := range d.finish(d.run(), results...).GetDeliveries() {
			mustID(t, "ses", del.GetSessionId())
			out = append(out, fmt.Sprint(del.GetDuplicate()))
		}
		return strings.Join(out, " ")
	}
	for i, c := range []struct{ got, want string }{
		{handle("github", sends("pr-1", "a", "x"), sends("pr-1", "b", "x"), sends("pr-2", "c", "x"), sends("pr-1", "d", "")), "false true false false"},
		{handle("github", sends("pr-1", "e", "x"), sends("pr-1", "f", "y")), "true false"},
		{handle("slack", sends("pr-1", "g", "x")), "false"},
		{handle("github", sends("pr-1", "h", "x")), "true"},
		{handle("github", sends("pr-1", "i", "z"), sends("ses_none", "j", "")), ""},
		{handle("github", sends("pr-1", "k", "z")), "false"},
	} {
		if c.got != c.want {
			t.Errorf("run %d delivered with duplicates %q, want %q", i+1, c.got, c.want)
		}
	}
	if got, want := e.messages(head), []string{"pr-1: a", "pr-2: c", "pr-1: d", "pr-1: f", "pr-1: g", "pr-1: k"}; !slices.Equal(got, want) {
		t.Fatalf("the messages are %q, want %q", got, want)
	}
}

func TestAResultThatIsHandedInTwiceCountsOnce(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	ev := d.run()
	first := d.finish(ev, sends("pr-1", "hello", ""), sends("pr-2", "hello", "x"))
	head := e.head()
	if again := d.finish(ev, sends("pr-1", "hello", ""), sends("pr-2", "hello", "x")); !proto.Equal(first, again) || e.head() != head {
		t.Fatalf("handed in again: %v, want %v; the log grew by %d", again, first, e.head()-head)
	}
	if _, err := e.svc.RerunEvents(e.ctx, e.agent, "github", 1); err != nil {
		t.Fatal(err)
	}
	second := d.run()
	if late := d.finish(ev, sends("pr-1", "hello", "")); !late.GetStale() || e.head() != head {
		t.Fatalf("the result of the first run, during the second = %v", late)
	}
	if resp := d.finish(second, sends("pr-1", "again", "")); resp.GetStale() || len(resp.GetDeliveries()) != 1 {
		t.Fatalf("the second run's result = %v", resp)
	}
	if late := d.finish(ev, sends("pr-1", "hello", "")); !late.GetStale() {
		t.Fatalf("the result of the first run, after the second = %v", late)
	}
	unknown := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: "github", Number: 7, Run: 1}}
	if resp := d.finish(unknown); !resp.GetStale() {
		t.Fatalf("the result of an unknown event = %v", resp)
	}
}

func TestALinkIsToldOfAnEventThatRunsAgain(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	d.finish(d.run())
	told := e.store.Log(e.agent).AgentSignal(e.ctx)
	if _, err := e.svc.RerunEvents(e.ctx, e.agent, "github", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-told:
	case <-time.After(wait):
		t.Fatal("no link is told")
	}
}

func TestRunsADaemonLostStartOver(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	e.post("github", "1")
	e.post("github", "2")
	e.post("slack", "1")
	evs := d.runs("github/1/1", "slack/1/1")
	d.close()

	kept := evs[slices.IndexFunc(evs, func(ev *linkv1.InboxEvent) bool { return ev.GetRef().GetName() == "slack" })]
	lost := evs[slices.IndexFunc(evs, func(ev *linkv1.InboxEvent) bool { return ev.GetRef().GetName() == "github" })]
	d = e.connect(kept.GetRef())
	again := d.runs("github/1/2")[0]
	if string(again.GetRequest().GetBody()) != "1" {
		t.Fatalf("the run that starts over has the body %q", again.GetRequest().GetBody())
	}
	if resp := d.finish(lost, sends("pr-1", "x", "")); !resp.GetStale() {
		t.Fatalf("the lost run's result = %v", resp)
	}
	if resp := d.finish(kept, sends("pr-1", "x", "")); resp.GetStale() {
		t.Fatalf("the kept run's result = %v", resp)
	}
	d.finish(again)
	d.runs("github/2/1")
}

func TestTwoRunsAtOnceCreateOneSession(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	for range 5 {
		e.post("github", "1")
		e.post("slack", "1")
		evs := d.runs(refsNow(e)...)
		name := ids.New("evt")
		var wg sync.WaitGroup
		got := make([]string, len(evs))
		for i, ev := range evs {
			wg.Go(func() {
				resp, err := d.svc.FinishRun(e.ctx, e.agent, finished(ev, sends(name, "hello", "")))
				if err != nil {
					t.Error(err)
					return
				}
				got[i] = resp.GetDeliveries()[0].GetSessionId()
			})
		}
		wg.Wait()
		if got[0] != got[1] {
			t.Fatalf("two messages to one new name went to %s and %s", got[0], got[1])
		}
	}
}

// refsNow are the first runs of the latest event of both entries.
func refsNow(e *env) []string {
	var out []string
	for _, name := range []string{"github", "slack"} {
		out = append(out, fmt.Sprintf("%s/%d/1", name, len(e.eventsOf(name))))
	}
	return out
}

func TestRunningEventsAgain(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	for _, fail := range []bool{true, false, true} {
		e.post("github", "x")
		if ev := d.run(); fail {
			d.finish(ev, fails("fetch failed"))
		} else {
			d.finish(ev)
		}
	}
	again := func(request, name string, number int64) string {
		t.Helper()
		resp, err := e.svc.Rerun(e.ctx, e.agent, &linkv1.RerunInboxRequest{RequestId: request, Name: name, Number: number})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range resp.GetReruns() {
			out = append(out, refString(r))
		}
		return strings.Join(out, " ") + resp.GetError()
	}
	for _, c := range []struct {
		name   string
		number int64
		want   string
	}{
		{"gihub", 0, "there is no inbox entry gihub. Entries: github, slack"},
		{"slack", 0, "inbox slack has no failed events"},
		{"github", 7, "inbox github has no event 000007"},
	} {
		if got := again("r0", c.name, c.number); got != c.want {
			t.Errorf("rerun of %s %d = %q, want %q", c.name, c.number, got, c.want)
		}
	}
	if got := again("r1", "github", 0); got != "github/1/2 github/3/2" {
		t.Fatalf("rerun of every failed event = %q", got)
	}
	first := d.run()
	if refString(first.GetRef()) != "github/1/2" || string(first.GetRequest().GetBody()) != "x" {
		t.Fatalf("first came %v", first)
	}
	if got := again("r1", "github", 0); got != "github/1/2 github/3/2" {
		t.Errorf("the same request again = %q", got)
	}
	d.finish(first)
	if ev := d.run(); refString(ev.GetRef()) != "github/3/2" {
		t.Fatalf("then came %s", refString(ev.GetRef()))
	} else {
		d.finish(ev)
	}
	if got := again("r1", "github", 0); got != "github/1/2 github/3/2" {
		t.Errorf("the same request once all is done = %q", got)
	}
	d.idle()

	if got := again("r2", "github", 2); got != "github/2/2" {
		t.Fatalf("rerun of an event that is done = %q", got)
	}
	ev := d.run()
	if refString(ev.GetRef()) != "github/2/2" || ev.GetInput() != nil {
		t.Fatalf("an event that was done runs again as %v, want no request", ev)
	}
	if got := again("r3", "github", 2); got != "github/2/2" {
		t.Errorf("rerun of an event that runs = %q", got)
	}
}

func TestWhatADaemonIsToldOfTheEntries(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"})))
	d := e.connect()
	state := func(want string, find func(*linkv1.InboxState) bool) *linkv1.InboxState {
		t.Helper()
		for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
			for i, st := range d.states {
				if find(st) {
					d.states = d.states[i+1:]
					return st
				}
			}
			d.next(20 * time.Millisecond)
		}
		t.Fatalf("no state came that says %s; got %v", want, d.states)
		return nil
	}
	entry := func(st *linkv1.InboxState, name string) *linkv1.InboxEntryState {
		for _, en := range st.GetEntries() {
			if en.GetName() == name {
				return en
			}
		}
		return nil
	}
	st := state("the entries", func(st *linkv1.InboxState) bool { return len(st.GetEntries()) == 2 })
	if g := entry(st, "github"); g.GetUrl() != e.url("github") || g.GetStatus() != "open" || g.GetFile() != "inbox/github.ts" || g.GetCommit() != e.live || g.Error != nil {
		t.Errorf("github is %v", g)
	}
	if w := entry(st, "weekly"); w.Url != nil || w.GetNextRunAt() != "2026-12-07T09:00:00.000Z" {
		t.Errorf("weekly is %v", w)
	}

	hook := webhook("github", "d1")
	hook.Connects = true
	e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{hook}},
		Connections: []*linkv1.EntryConnection{{Name: "github", Error: "401 Bad credentials\nat open"}}})
	st = state("why github is not connected", func(st *linkv1.InboxState) bool { return entry(st, "github").GetError() != "" })
	if got := entry(st, "github").GetError(); got != "not connected: 401 Bad credentials" {
		t.Errorf("github's error is %q", got)
	}
	failed := ofType(e.events(), "agent.inbox.connect_failed")
	if len(failed) != 1 || failed[0].GetData().GetAgentInboxConnectFailed().GetAction() != "open" || failed[0].GetData().GetAgentInboxConnectFailed().GetMessage() != "401 Bad credentials" {
		t.Errorf("connect_failed = %v", failed)
	}

	e.post("github", "1")
	first := d.run()
	e.post("github", "2")
	st = state("that event 2 waits", func(st *linkv1.InboxState) bool {
		return slices.ContainsFunc(st.GetEvents(), func(ev *linkv1.InboxEventState) bool { return ev.GetNumber() == 2 })
	})
	for _, ev := range st.GetEvents() {
		if ev.GetNumber() == 2 && (ev.GetStatus() != "queued" || ev.GetRequest().GetMethod() != "POST" || ev.GetReceivedAt() == "") {
			t.Errorf("event 2 is %v", ev)
		}
	}
	d.finish(first, fails("TypeError: x"))
	d.run()
	state("that one event failed", func(st *linkv1.InboxState) bool {
		return entry(st, "github").GetFailedEvents() == 1 && entry(st, "github").GetQueuedEvents() == 0
	})
	if r := e.sender(e.svc).do(http.MethodPost, e.url("github"), http.Header{"X-Big": {strings.Repeat("x", 64<<10)}}, nil); r.status != 413 {
		t.Fatal(r.status)
	}
	st = state("that event 3 was refused", func(st *linkv1.InboxState) bool {
		return len(st.GetEvents()) == 1 && st.GetEvents()[0].GetNumber() == 3
	})
	if ev := st.GetEvents()[0]; ev.GetStatus() != "dropped" || ev.GetReason() != "headers_too_large" || ev.GetRequest().GetMethod() != "POST" || len(ev.GetRequest().GetHeaders()) != 0 {
		t.Errorf("event 3 is %v", ev)
	}
	e.post("github", "4")
	e.commit(e.change())
	st = state("that event 4 was dropped", func(st *linkv1.InboxState) bool {
		return slices.ContainsFunc(st.GetEvents(), func(ev *linkv1.InboxEventState) bool { return ev.GetNumber() == 4 && ev.GetStatus() == "dropped" })
	})
	if ev := st.GetEvents()[len(st.GetEvents())-1]; ev.GetReason() != "removed" {
		t.Errorf("event 4 is %v", ev)
	}
}

func TestTheAnswerIsForgottenOnceItWasGiven(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	e.connect().serve(func(*linkv1.InboxEvent) []result { return []result{answers(200, "text/plain", "s3cret")} })
	e.sender(e.svc).do(http.MethodPost, e.url("github"), nil, strings.NewReader("s3cret"))
	left := func() string {
		return e.row(`SELECT (count(*) FILTER (WHERE response IS NOT NULL))::text || ' ' || (count(*) FILTER (WHERE request IS NOT NULL OR body IS NOT NULL))::text FROM gw_inbox_events`)
	}
	if got := left(); got != "1 0" {
		t.Fatalf("right after the answer responses and requests kept are %s", got)
	}
	e.clock.add(10 * time.Second)
	e.sweep()
	if got := left(); got != "0 0" {
		t.Fatalf("after a sweep responses and requests kept are %s", got)
	}
}

func TestOneSessionSendsToAnother(t *testing.T) {
	e := newAgent(t)
	from := e.createSession(nil)
	to := e.createSession(ptr("review"))
	send := func(event, target, text string) *linkv1.SendToSessionResponse {
		t.Helper()
		resp, err := e.svc.SendToSession(e.ctx, e.agent, &linkv1.SendToSessionRequest{EventId: event, SessionId: from, Target: target, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	head := e.head()
	first := evt()
	if resp := send(first, "review", "look at PR 7"); resp.GetSessionId() != to || resp.GetError() != "" {
		t.Fatalf("a send to a name = %v", resp)
	}
	if resp := send(first, "review", "look at PR 7"); resp.GetSessionId() != to || e.head() != head+1 {
		t.Fatalf("repeated, the send = %v and wrote %v", resp, types(e.since(head)))
	}
	fresh := send(evt(), "deploy", "deploy it").GetSessionId()
	mustID(t, "ses", fresh)
	if got := send(evt(), fresh, "now").GetSessionId(); got != fresh {
		t.Errorf("a send to an id went to %s", got)
	}
	evs := e.since(head)
	if evs[0].Id != first || evs[0].Type != "message.queued" {
		t.Errorf("the message is event %s, want the daemon's %s", evs[0].Id, first)
	}
	for _, ev := range evs {
		if a := ev.GetActor(); a.GetKind() != "agent" || a.GetId() != from {
			t.Errorf("%s has the actor %v", ev.Type, a)
		}
	}
	if got, want := e.messages(head), []string{"review: look at PR 7", "deploy: deploy it", "deploy: now"}; !slices.Equal(got, want) {
		t.Errorf("the messages are %q, want %q", got, want)
	}
	head = e.head()
	missing := ids.New("ses")
	for target, want := range map[string]string{missing: "there is no session " + missing, "": `"" is not a session's name: 1 to 500 bytes without control characters`} {
		if resp := send(evt(), target, "x"); resp.GetError() != want || resp.GetSessionId() != "" {
			t.Errorf("a send to %q = %v, want %q", target, resp, want)
		}
	}
	if resp := send(evt(), "review", ""); resp.GetError() != "the text has 0 bytes; a message has 1 to 262144" {
		t.Errorf("an empty send = %v", resp)
	}
	if e.head() != head {
		t.Errorf("refused sends wrote %v", types(e.since(head)))
	}
}
