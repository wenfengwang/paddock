// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) get(url string) int {
	w := httptest.NewRecorder()
	e.svc.ServeHTTP(w, httptest.NewRequest(http.MethodHead, url, nil))
	return w.Code
}

func reruns(p *inbox.Plan) []string {
	var out []string
	for _, r := range p.Reruns {
		out = append(out, refString(r))
	}
	return out
}

func TestAnAddressStaysWithItsName(t *testing.T) {
	e := newAgent(t)
	p := e.commit(e.change(webhook("github", "d1")))
	address := e.url("github")
	if !regexp.MustCompile(`^https://paddock\.example\.com/v1/inbox/[a-z2-7]{26}$`).MatchString(address) {
		t.Fatalf("the address is %q", address)
	}
	if want := []string{"inbox github: " + address}; !slices.Equal(p.Lines, want) {
		t.Errorf("the output says %q, want %q", p.Lines, want)
	}
	opened := ofType(e.events(), "agent.inbox.opened")
	if len(opened) != 1 || opened[0].GetData().GetAgentInboxOpened().GetKind() != "webhook" || opened[0].GetData().GetAgentInboxOpened().GetCommit() != e.live {
		t.Fatalf("opened = %v", opened)
	}

	first := e.live
	if p := e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1"))); len(p.Lines) != 1 || !strings.HasPrefix(p.Lines[0], "inbox slack: ") {
		t.Errorf("a commit that adds slack says %q", p.Lines)
	}
	if got := e.entries()["github"].Commit; got != first {
		t.Errorf("github was last changed by %s, want %s", got, first)
	}
	if p := e.commit(e.change(webhook("github", "d2"), webhook("slack", "d1"))); !slices.Equal(p.Lines, []string{"inbox github: " + address}) {
		t.Errorf("a commit that changes github says %q", p.Lines)
	}
	if got := e.entries()["github"].Commit; got != e.live {
		t.Errorf("github was last changed by %s, want %s", got, e.live)
	}
	if code := e.get(address); code != http.StatusOK {
		t.Errorf("the address answers %d", code)
	}

	p = e.commit(e.change(webhook("slack", "d1")))
	if want := []string{"inbox github: closed. Listing it again within 30 days brings back its address"}; !slices.Equal(p.Lines, want) {
		t.Errorf("a commit that takes github out says %q, want %q", p.Lines, want)
	}
	if closed := ofType(e.events(), "agent.inbox.closed"); len(closed) != 1 || closed[0].GetData().GetAgentInboxClosed().GetReason() != "removed" {
		t.Errorf("closed = %v", closed)
	}
	if code := e.get(address); code != http.StatusNotFound {
		t.Errorf("the address of an entry taken out answers %d", code)
	}
	if _, listed := e.entries()["github"]; listed {
		t.Error("an entry taken out is listed")
	}

	e.clock.add(30*24*time.Hour - time.Second)
	e.commit(e.change(webhook("github", "d2")))
	if got := e.url("github"); got != address {
		t.Errorf("listed again within 30 days, github has %s, want %s", got, address)
	}
	e.commit(e.change())
	e.clock.add(30 * 24 * time.Hour)
	e.commit(e.change(webhook("github", "d2")))
	if got := e.url("github"); got == address {
		t.Error("listed again after 30 days, github has its old address")
	}
}

func TestAnAddressOnlyThisMachineCanReach(t *testing.T) {
	e := newAgent(t)
	for url, local := range map[string]bool{
		"http://localhost:8080": true, "http://127.0.0.1:8080": true, "http://192.168.1.4": true, "http://[::1]:8080": true,
		"https://paddock.example.com": false, "https://8.8.8.8": false,
	} {
		opts := e.opts
		opts.PublicURL = url
		p, err := inbox.New(opts).Plan(e.ctx, e.db.Pool, e.change(webhook("github", "d1")))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(p.Lines[0], "inbox github: "+url+"/v1/inbox/") || strings.HasSuffix(p.Lines[0], " (only this machine can reach it)") != local {
			t.Errorf("at %s the output says %q", url, p.Lines[0])
		}
	}
}

func TestAScheduleHasATimeAndNoAddress(t *testing.T) {
	e := newAgent(t)
	p := e.commit(e.change(
		scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "America/New_York"}),
		scheduled("once", "d1", &linkv1.EntrySchedule{At: "2026-12-05T09:00:00-05:00"})))
	if want := []string{"inbox once: next run 2026-12-05 09:00 -05:00", "inbox weekly: next run 2026-12-07 09:00 America/New_York"}; !slices.Equal(p.Lines, want) {
		t.Fatalf("the output says %q, want %q", p.Lines, want)
	}
	weekly := e.entries()["weekly"]
	if weekly.URL != "" || weekly.NextRunAt == nil || !weekly.NextRunAt.Equal(time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)) {
		t.Fatalf("weekly = %+v", weekly)
	}
	opened := ofType(e.events(), "agent.inbox.opened")
	if d := opened[1].GetData().GetAgentInboxOpened(); d.GetKind() != "schedule" || d.GetNextRunAt() != "2026-12-07T14:00:00.000Z" {
		t.Fatalf("opened = %v", d)
	}
	e.clock.add(24 * time.Hour)
	c := e.change(scheduled("weekly", "d2", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "America/New_York"}),
		scheduled("once", "d1", &linkv1.EntrySchedule{At: "2026-12-05T09:00:00-05:00"}))
	if p := e.commit(c); !slices.Equal(p.Lines, []string{"inbox weekly: next run 2026-12-07 09:00 America/New_York"}) {
		t.Errorf("after a change of its code the output says %q", p.Lines)
	}
	if p := e.commit(e.change()); !slices.Equal(p.Lines, []string{"inbox once: closed", "inbox weekly: closed"}) {
		t.Errorf("taking schedules out says %q", p.Lines)
	}
}

func TestWhatMakesACommitRefused(t *testing.T) {
	broken := func(name, digest, problem string) *linkv1.LoadedEntry {
		l := webhook(name, digest)
		l.Error = problem
		return l
	}
	for name, c := range map[string]struct {
		before, after []*linkv1.LoadedEntry
		all           string
		want          []string
	}{
		"nothing could be loaded": {after: []*linkv1.LoadedEntry{webhook("github", "")}, all: "no space left on device", want: []string{"no space left on device"}},
		"a function does not bundle": {after: []*linkv1.LoadedEntry{broken("github", "", "inbox/github.ts:3:32 Expected \")\" but found \"{\"")},
			want: []string{"inbox github: inbox/github.ts:3:32 Expected \")\" but found \"{\""}},
		"its packages cannot be installed": {before: []*linkv1.LoadedEntry{webhook("github", "d1")},
			after: []*linkv1.LoadedEntry{broken("github", "d2", "npm ci failed: npm error code E404\nnpm error 404 Not Found - GET https://registry.npmjs.org/octocat")},
			want:  []string{"inbox github: npm ci failed: npm error code E404\nnpm error 404 Not Found - GET https://registry.npmjs.org/octocat"}},
		"every problem at once": {after: []*linkv1.LoadedEntry{broken("b", "", "x"), webhook("ok", "d1"), broken("a", "", "y")},
			want: []string{"inbox a: y", "inbox b: x"}},
		"a changed function breaks": {before: []*linkv1.LoadedEntry{webhook("github", "d1")}, after: []*linkv1.LoadedEntry{broken("github", "d2", "x")},
			want: []string{"inbox github: x"}},
		"no time zone": {after: []*linkv1.LoadedEntry{scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1"})},
			want: []string{"inbox weekly: inbox/weekly.ts: a cron needs a timezone, an IANA name such as Europe/Berlin"}},
		"no cron": {after: []*linkv1.LoadedEntry{scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "every day", Timezone: "UTC"})},
			want: []string{`inbox weekly: inbox/weekly.ts: cron "every day" must have five fields: minute, hour, day of month, month, day of week`}},
		"a new moment that has passed": {before: []*linkv1.LoadedEntry{scheduled("once", "d1", &linkv1.EntrySchedule{At: "2026-12-05T09:00:00Z"})},
			after: []*linkv1.LoadedEntry{scheduled("once", "d2", &linkv1.EntrySchedule{At: "2026-12-01T09:00:00Z"})},
			want:  []string{`inbox once: inbox/once.ts: at "2026-12-01T09:00:00Z" has passed. Give a moment in the future`}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgent(t)
			if c.before != nil {
				e.commit(e.change(c.before...))
			}
			ch := e.change(c.after...)
			ch.Loaded.Error = c.all
			if p := e.plan(ch); !slices.Equal(p.Problems, c.want) || p.Apply != nil {
				t.Fatalf("refused for %q, want %q", p.Problems, c.want)
			}
		})
	}
}

func TestACommitIsNotHeldUpByAFunctionItDoesNotChange(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	e.connectTo(e.svc, true).close()
	broken := webhook("github", "d1")
	broken.Error = "Cannot find package 'octokit'"
	e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{broken}}})
	if got := e.entries()["github"].Error; got != "Cannot find package 'octokit'" {
		t.Fatalf("the entry's error is %q", got)
	}
	e.commit(e.change(broken, webhook("slack", "d1")))
	broken.Digest = "d2"
	if p := e.plan(e.change(broken, webhook("slack", "d1"))); !slices.Equal(p.Problems, []string{"inbox github: Cannot find package 'octokit'"}) {
		t.Fatalf("a commit that changes the broken function is refused for %q", p.Problems)
	}
	e.commit(e.change(webhook("github", "d3"), webhook("slack", "d1")))
	if got := e.entries()["github"].Error; got != "" {
		t.Fatalf("after the fix the entry's error is %q", got)
	}
}

func TestAnEntryThatDoesNotLoadCanBeTakenOut(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	broken := webhook("github", "d1")
	broken.Error = "Cannot find package 'octokit'"
	e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{broken}}})
	p := e.plan(e.change(webhook("slack", "d1")))
	if want := []string{"inbox github: closed. Listing it again within 30 days brings back its address"}; len(p.Problems) != 0 || !slices.Equal(p.Lines, want) {
		t.Fatalf("taking out an entry that does not load says %q and is refused for %q", p.Lines, p.Problems)
	}
}

func TestAFixRunsFailedEventsAgainFirst(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	for _, body := range []string{"1", "2", "3"} {
		e.post("github", body)
		if ev := d.run(); body == "2" {
			d.finish(ev)
		} else {
			d.finish(ev, fails("TypeError: x"))
		}
	}
	e.post("slack", "1")
	d.finish(d.run(), fails("TypeError: y"))
	if got := e.entries()["github"]; got.Failed != 2 || got.Queued != 0 {
		t.Fatalf("github = %+v", got)
	}
	d.close()
	e.post("github", "4")

	p := e.commit(e.change(webhook("github", "d2"), webhook("slack", "d1")))
	if want := []string{"github/1/2", "github/3/2"}; !slices.Equal(reruns(p), want) {
		t.Fatalf("the commit runs %v again, want %v", reruns(p), want)
	}
	d = e.connect()
	for _, want := range []string{"github/1/2 1", "github/3/2 3", "github/4/1 4"} {
		ev := d.run()
		if got := refString(ev.GetRef()) + " " + string(ev.GetRequest().GetBody()); got != want || ev.GetCommit() != e.live {
			t.Fatalf("ran %q on %s, want %q on %s", got, ev.GetCommit(), want, e.live)
		}
		d.finish(ev)
	}
	if got := e.states("slack"); got != "1 failed" {
		t.Errorf("a commit that does not change slack leaves its events as %q", got)
	}
}

func TestEventsOfAnEntryThatDidNotLoadRunOnceItLoads(t *testing.T) {
	const why = "npm ci failed: request to https://registry.npmjs.org/octokit failed"
	report := func(e *env, problem string) {
		github, status := webhook("github", "d1"), scheduled("status", "d1", every("*/10 * * * *"))
		github.Error, status.Error = problem, problem
		e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{github, status}}})
	}
	for name, loads := range map[string]func(e *env){
		"when the daemon tries again": func(e *env) { report(e, "") },
		"with a commit that changes neither": func(e *env) {
			p := e.commit(e.change(webhook("github", "d1"), scheduled("status", "d1", every("*/10 * * * *"))))
			if want := []string{"github/1/2", "github/2/2", "status/2/2"}; !slices.Equal(reruns(p), want) {
				e.t.Errorf("the commit runs %v again, want %v", reruns(p), want)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgent(t)
			e.commit(e.change(webhook("github", "d1"), scheduled("status", "d1", every("*/10 * * * *"))))
			d := e.connectTo(e.svc, true)
			report(e, why)
			for range 2 {
				e.post("github", "{}")
				d.finish(d.run(), fails(why))
			}
			for _, minute := range []int{10, 20} {
				e.at(10, minute)
				e.tick()
				d.finish(d.run(), fails(why))
			}
			loads(e)
			for _, ev := range d.runs("github/1/2", "status/2/2") {
				d.finish(ev)
			}
			d.finish(d.runs("github/2/2")[0], fails("TypeError: x"))
			report(e, "")
			d.idle()
			if got := e.states("github") + "; " + e.states("status"); got != "1 done, 2 failed; 1 dropped, 2 done" {
				t.Errorf("the events are %q", got)
			}
		})
	}
}

func TestAFixGoesLiveWhileEventsKeepArrivingAndFailing(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	broken, address := e.live, e.url("github")
	d := e.connect()
	const senders, each = 8, 10
	var busy sync.WaitGroup
	for range senders {
		busy.Go(func() {
			for range each {
				w := httptest.NewRecorder()
				e.svc.ServeHTTP(w, httptest.NewRequestWithContext(e.ctx, http.MethodPost, address, strings.NewReader("{}")))
				if w.Code != http.StatusOK {
					t.Errorf("a post while the fix goes live = %d", w.Code)
				}
			}
		})
	}
	var failed atomic.Int64
	busy.Go(func() {
		for handled := 0; handled < senders*each; {
			ev := d.next(wait)
			if ev == nil {
				t.Errorf("after %d events nothing more came", handled)
				return
			}
			r := finished(ev, sends("ci", fmt.Sprint(ev.GetRef().GetNumber()), ""))
			if ev.GetCommit() == broken {
				r = finished(ev, fails("TypeError: x"))
				failed.Add(1)
			} else {
				handled++
			}
			if _, err := e.svc.FinishRun(e.ctx, e.agent, r); err != nil {
				t.Error(err)
			}
		}
	})
	for deadline := time.Now().Add(wait); failed.Load() < 10; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d events failed", failed.Load())
		}
	}
	p := e.commit(e.change(webhook("github", "d2")))
	busy.Wait()
	if len(p.Reruns) < 9 || len(p.Reruns) > int(failed.Load()) {
		t.Errorf("the fix runs %d events again; %d failed", len(p.Reruns), failed.Load())
	}
	for _, ev := range e.eventsOf("github") {
		if ev.Status != "done" {
			t.Errorf("event %d is %s after %d runs", ev.Number, ev.Status, ev.Runs)
		}
	}
	got := e.messages(0)
	slices.Sort(got)
	if len(got) != senders*each || len(slices.Compact(got)) != senders*each {
		t.Errorf("%d events sent %d messages", senders*each, len(got))
	}
}

func TestAnEventThatFailsOnAReplacedVersionRunsAgain(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	e.post("github", "1")
	ev := d.run()
	e.post("github", "2")
	if p := e.commit(e.change(webhook("github", "d2"), webhook("slack", "d1"))); len(p.Reruns) != 0 {
		t.Fatalf("while its event runs, the commit runs %v again", reruns(p))
	}
	d.finish(ev, fails("TypeError: x"))
	ev = d.run()
	if refString(ev.GetRef()) != "github/1/2" || ev.GetCommit() != e.live || string(ev.GetRequest().GetBody()) != "1" {
		t.Fatalf("after the failure on the old version came %v on %s", ev, ev.GetCommit())
	}
	d.finish(ev, fails("TypeError: y"))
	ev = d.run()
	if refString(ev.GetRef()) != "github/2/1" {
		t.Fatalf("after the failure on the live version came %s", refString(ev.GetRef()))
	}

	e.commit(e.change(webhook("github", "d2"), webhook("slack", "d2")))
	d.finish(ev, fails("TypeError: y"))
	d.idle()
	if got := e.states("github"); got != "1 failed, 2 failed" {
		t.Fatalf("a commit that does not change github leaves %q", got)
	}

	e.post("github", "3")
	ev = d.run()
	e.commit(e.change(webhook("github", "d3"), webhook("slack", "d2")))
	late := finished(ev, fails("TypeError: z"))
	late.Commit = e.live
	if _, err := e.svc.FinishRun(e.ctx, e.agent, late); err != nil {
		t.Fatal(err)
	}
	d.runs("github/1/3")
	if got := e.states("github"); got != "1 running, 2 queued, 3 failed" {
		t.Fatalf("a run that was handed out before the commit and ran after it: %q", got)
	}
}

func TestAFailureCountsUnlessItsEntryWasReplaced(t *testing.T) {
	for name, c := range map[string]struct {
		before, during []string
		replaced       bool
	}{
		"nothing goes live":                                 {nil, nil, false},
		"another entry changes":                             {nil, []string{"slack"}, false},
		"another entry changes, as before the run":          {[]string{"slack"}, []string{"slack"}, false},
		"another entry changes twice, as before the run":    {[]string{"slack"}, []string{"slack", "slack"}, false},
		"it changes":                                        {nil, []string{"all"}, true},
		"it changes, and another did before the run":        {[]string{"slack"}, []string{"all"}, true},
		"it changes, then another":                          {[]string{"slack"}, []string{"all", "slack"}, true},
		"another changes, then it":                          {[]string{"slack"}, []string{"slack", "all"}, true},
		"another changes after both changed before the run": {[]string{"all", "slack"}, []string{"slack"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgent(t)
			all, slack := 0, 0
			commit := func(changes ...string) {
				for _, what := range changes {
					if what == "all" {
						all++
					} else {
						slack++
					}
					digest := fmt.Sprint("d", all)
					e.commit(e.change(webhook("github", digest), scheduled("daily", digest, every("10 10 * * *")), scheduled("often", digest, every("*/10 * * * *")),
						webhook("slack", fmt.Sprint("d", slack))))
				}
			}
			commit("all")
			commit(c.before...)
			d := e.connect()
			e.post("github", "1")
			e.at(10, 10)
			e.tick()
			running := d.runs("github/1/1", "daily/1/1", "often/1/1")
			e.at(10, 20)
			e.tick()
			commit(c.during...)
			for _, ev := range running {
				d.finish(ev, fails(typeError))
			}

			want := map[string]string{"github": "1 failed", "daily": "1 failed", "often": "1 failed, 2 running"}
			runs, told := []string{"often/2/1"}, []string{"daily", "github", "often"}
			if c.replaced {
				want = map[string]string{"github": "1 running", "daily": "1 running", "often": "1 dropped, 2 running"}
				runs, told = []string{"daily/1/2", "github/1/2", "often/2/1"}, nil
			}
			var ran, notices []string
			for range runs {
				ran = append(ran, refString(d.run().GetRef()))
			}
			d.idle()
			slices.Sort(ran)
			if !slices.Equal(ran, runs) {
				t.Errorf("after the failures ran %q, want %q", ran, runs)
			}
			for entry, want := range want {
				if got := e.states(entry); got != want {
					t.Errorf("%s has %q, want %q", entry, got, want)
				}
			}
			for _, notice := range e.told() {
				entry, _, _ := strings.Cut(strings.TrimPrefix(notice, "inbox-"), " inbox_failed: ")
				notices = append(notices, entry)
			}
			slices.Sort(notices)
			if !slices.Equal(notices, told) {
				t.Errorf("the agent is told of %q, want %q", notices, told)
			}
		})
	}
}

func TestAnEntryTakenOutGivesUpItsEvents(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	d.finish(d.run(), fails("TypeError: x"))
	e.post("github", "2")
	running := d.run()
	e.post("github", "3")
	head := e.head()
	e.commit(e.change())
	dropped := ofType(e.since(head), "agent.inbox.dropped")
	if len(dropped) != 1 {
		t.Fatalf("dropped = %v", dropped)
	}
	if got := dropped[0].GetData().GetAgentInboxDropped(); got.GetName() != "github" || got.GetCount() != 2 || got.GetReason() != "removed" {
		t.Fatalf("dropped = %v", got)
	}
	if resp := d.finish(running, sends("pr-1", "hello", "")); len(resp.GetDeliveries()) != 1 {
		t.Fatalf("the run that was on when the entry went = %v", resp)
	}
	d.idle()

	e.commit(e.change(webhook("github", "d1")))
	if got := e.states("github"); got != "1 dropped, 2 done, 3 dropped" {
		t.Fatalf("listed again, github has %q", got)
	}
	if n := e.post("github", "4"); n != 4 {
		t.Fatalf("the next event has the number %d", n)
	}
}

func TestARunThatFailsAfterItsEntryWasTakenOutIsGivenUp(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	ev := d.run()
	e.commit(e.change())
	d.finish(ev, fails("TypeError: x"))
	head := e.head()
	e.clock.add(time.Second)
	e.sweep()
	dropped := ofType(e.since(head), "agent.inbox.dropped")
	if len(dropped) != 1 || dropped[0].GetData().GetAgentInboxDropped().GetReason() != "removed" {
		t.Fatalf("after a sweep, dropped = %v", dropped)
	}
	head = e.head()
	e.sweep()
	if evs := e.since(head); len(evs) != 0 {
		t.Fatalf("a second sweep wrote %v", types(evs))
	}
}

func TestAnEntryTakesEventsBeforeItsFunctionIsLoaded(t *testing.T) {
	e := newAgent(t)
	c := e.change(webhook("github", ""), webhook("weekly", ""))
	c.Loaded = nil
	p := e.commit(c)
	if want := []string{"inbox github: " + e.url("github"), "inbox weekly: " + e.url("weekly")}; !slices.Equal(p.Lines, want) {
		t.Fatalf("the output says %q, want %q", p.Lines, want)
	}
	if got := ofType(e.events(), "agent.inbox.opened"); len(got) != 0 {
		t.Fatalf("opened before anything was loaded: %v", got)
	}
	e.post("github", "1")
	e.post("weekly", "1")
	d := e.connectTo(e.svc, true)
	d.idle()

	head := e.head()
	e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{
		webhook("github", "d1"), scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"})}}})
	if ev := d.run(); refString(ev.GetRef()) != "github/1/1" {
		t.Fatalf("ran %s", refString(ev.GetRef()))
	}
	d.idle()
	if got := e.states("weekly"); got != "1 dropped" {
		t.Fatalf("what was posted to an entry that is a schedule: %q", got)
	}
	if weekly := e.entries()["weekly"]; weekly.URL != "" || weekly.NextRunAt == nil {
		t.Fatalf("weekly = %+v", weekly)
	}
	if got := types(e.since(head)); !slices.Equal(got, []string{"agent.inbox.opened", "agent.inbox.dropped", "agent.inbox.opened"}) {
		t.Fatalf("the report wrote %v", got)
	}
}

func TestWhenACommitNeedsItsFunctionsLoaded(t *testing.T) {
	e := newAgent(t)
	github := webhook("github", "d1")
	github.Inputs = append(github.Inputs, "inbox/lib/sign.ts", "package-lock.json", "vendor/own")
	e.commit(e.change(github))
	entries := map[string]string{"github": "inbox/github.ts"}
	for name, c := range map[string]struct {
		entries map[string]string
		files   []string
		want    bool
	}{
		"instructions":          {entries, []string{"AGENTS.md", "paddock.yaml"}, false},
		"the function":          {entries, []string{"inbox/github.ts"}, true},
		"a file it imports":     {entries, []string{"inbox/lib/sign.ts"}, true},
		"another file beside":   {entries, []string{"inbox/lib/other.ts"}, false},
		"its packages":          {entries, []string{"package-lock.json"}, true},
		"a package of its own":  {entries, []string{"vendor/own/lib/new.js"}, true},
		"another file for it":   {map[string]string{"github": "inbox/gh.ts"}, []string{"paddock.yaml"}, true},
		"a new entry":           {map[string]string{"github": "inbox/github.ts", "slack": "inbox/slack.ts"}, []string{"paddock.yaml"}, true},
		"an entry is taken out": {map[string]string{}, []string{"paddock.yaml"}, false},
	} {
		got, err := e.svc.NeedsLoading(e.ctx, e.db.Pool, e.agent, c.entries, c.files)
		if err != nil || got != c.want {
			t.Errorf("%s: %v, %v, want %v", name, got, err, c.want)
		}
	}
}

func TestAVersionNamesItsEntries(t *testing.T) {
	e := newAgent(t)
	hook := webhook("github", "d1")
	hook.Connects = true
	e.commit(e.change(hook, webhook("plain", "d1"), scheduled("weekly", "d1", &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "UTC"})))
	version := func() map[string]*linkv1.VersionEntry {
		list, err := e.svc.VersionEntries(e.ctx, e.db.Pool, e.agent)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*linkv1.VersionEntry{}
		for _, v := range list {
			out[v.GetName()] = v
		}
		return out
	}
	v := version()
	if len(v) != 3 || v["github"].GetUrl() != e.url("github") || v["github"].GetDigest() != "d1" || v["github"].GetConnected() ||
		!v["plain"].GetConnected() || v["weekly"].GetUrl() != "" || !v["weekly"].GetConnected() {
		t.Fatalf("the version has %v", v)
	}
	e.report(&linkv1.ReportInboxEntriesRequest{Connections: []*linkv1.EntryConnection{{Name: "github"}}})
	if !version()["github"].GetConnected() {
		t.Error("github is not connected after its source opened")
	}
	e.commit(e.change(hook))
	if !version()["github"].GetConnected() {
		t.Error("a commit that does not change github disconnects it")
	}
	hook.Digest = "d2"
	e.commit(e.change(hook))
	if version()["github"].GetConnected() {
		t.Error("a changed source counts as connected before it opened again")
	}
	e.report(&linkv1.ReportInboxEntriesRequest{Connections: []*linkv1.EntryConnection{{Name: "github"}}})
	e.connectTo(e.svc, true)
	if g := version()["github"]; g.GetDigest() != "" || g.GetConnected() {
		t.Errorf("in a new sandbox github is %v, want it loaded and opened again", g)
	}
}
