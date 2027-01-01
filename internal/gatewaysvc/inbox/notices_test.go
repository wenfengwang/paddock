// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const typeError = "TypeError: Cannot read properties of undefined (reading 'number')\n    at inbox/github.ts:10:43"

func (e *env) tell() {
	e.t.Helper()
	if err := e.svc.Tell(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// told runs the loop of the notices and returns those it sent, each after the session that got it and its reason.
func (e *env) told() []string {
	e.t.Helper()
	head := e.head()
	e.tell()
	return e.notices(head)
}

func (e *env) notices(seq int64) []string {
	e.t.Helper()
	var out []string
	for _, ev := range ofType(e.since(seq), "message.queued") {
		m := ev.GetData().GetMessageQueued().GetMessage()
		if m.GetKind() != "system" {
			continue
		}
		name := e.row(`SELECT coalesce(key, session_id) FROM gw_sessions WHERE session_id = $1`, *ev.SessionId)
		out = append(out, name+" "+m.GetSystem().GetReason()+": "+m.GetSystem().GetText())
	}
	return out
}

func (e *env) failing(name string) *daemon {
	e.t.Helper()
	d := e.connect()
	e.post(name, "1")
	d.finish(d.run(), fails(typeError))
	return d
}

func (e *env) selfEdit(on bool) {
	e.t.Helper()
	e.exec(`UPDATE gw_agent_directory SET self_edit = $2 WHERE agent_id = $1`, e.agent, on)
}

func failedOn(number string) string {
	return "inbox-github inbox_failed: The inbox entry github failed on event " + number + ". No message was sent.\n" +
		"  TypeError: Cannot read properties of undefined (reading 'number')\n" +
		"  code    ~/.paddock/inbox/github.ts:10\n" +
		"  record  ~/.paddock/status/inbox/github/" + number + ".json\n" +
		"Fix it and commit. The event then runs again by itself."
}

func TestAFailedEventIsToldInASessionOfItsOwn(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	e.failing("github")
	head := e.head()
	e.tell()
	if got := e.notices(head); !slices.Equal(got, []string{failedOn("000001")}) {
		t.Fatalf("the agent is told %q", got)
	}
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"session.lifecycle.created", "message.queued"}) {
		t.Fatalf("a notice wrote %v", got)
	}
	failed := ofType(e.events(), "agent.inbox.failed")[0]
	for _, ev := range evs {
		if ev.Cause == nil || *ev.Cause != failed.Id || ev.GetActor().GetKind() != "system" {
			t.Errorf("%s has the cause %v and the actor %v", ev.Type, ev.Cause, ev.GetActor())
		}
	}
	if d := evs[0].GetData().GetSessionLifecycleCreated(); d.GetExternalId() != "inbox-github" || d.GetHarness() != "claude-code" {
		t.Errorf("the session is %v", d)
	}
	if got := e.life.woken; !slices.Equal(got, []string{"message " + evs[1].Id}) {
		t.Errorf("woken for %q", got)
	}
}

func TestAFailureIsToldOncePerVersionAndThenDaily(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.failing("github")
	if got := e.told(); len(got) != 1 {
		t.Fatalf("the agent is told %q", got)
	}
	e.clock.add(time.Hour)
	e.post("github", "2")
	d.finish(d.run(), fails(typeError))
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d2")))
	if got := e.told(); len(got) != 0 {
		t.Fatalf("a second failure of the same version is told as well: %q", got)
	}
	e.clock.add(23*time.Hour - time.Minute)
	if got := e.told(); len(got) != 0 {
		t.Fatalf("within a day the agent is told again: %q", got)
	}
	for day := 1; day < 30; day++ {
		e.clock.add(24 * time.Hour)
		if got := e.told(); !slices.Equal(got, []string{failedOn("000002")}) {
			t.Fatalf("on day %d the agent is told %q", day, got)
		}
		if got := e.told(); len(got) != 0 {
			t.Fatalf("on day %d the agent is told twice: %q", day, got)
		}
	}
	for day := 30; day < 33; day++ {
		e.clock.add(24 * time.Hour)
		if got := e.told(); len(got) != 0 {
			t.Fatalf("on day %d the agent is still told %q", day, got)
		}
	}

	e.commit(e.change(webhook("github", "d2"), webhook("slack", "d2")))
	for range 2 {
		d.finish(d.run(), fails(typeError))
	}
	if got := e.told(); !slices.Equal(got, []string{failedOn("000002")}) {
		t.Fatalf("when a fix does not help the agent is told %q", got)
	}
}

func TestAFailureIsNewOnceNothingFailedForADay(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.failing("github")
	e.told()
	if _, err := e.svc.RerunEvents(e.ctx, e.agent, "github", 0); err != nil {
		t.Fatal(err)
	}
	d.finish(d.run())
	e.clock.add(25 * time.Hour)
	if got := e.told(); len(got) != 0 {
		t.Fatalf("though nothing fails any more the agent is told %q", got)
	}
	e.clock.add(60 * 24 * time.Hour)
	e.post("github", "2")
	d.finish(d.run(), fails(typeError))
	if got := e.told(); !slices.Equal(got, []string{failedOn("000002")}) {
		t.Fatalf("two months later the agent is told %q", got)
	}
	e.clock.add(24 * time.Hour)
	if got := e.told(); len(got) != 1 {
		t.Fatalf("and a day after that %q", got)
	}
}

func TestWhatACommitPrintedIsNotToldAgain(t *testing.T) {
	for name, c := range map[string]struct {
		author string
		took   time.Duration
		told   bool
	}{
		"a commit of the agent":                      {directory.ByAgent, 29 * time.Second, false},
		"a commit of the agent that stopped waiting": {directory.ByAgent, 30 * time.Second, true},
		"a commit of the developer":                  {directory.ByDeveloper, time.Second, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAgent(t)
			e.commit(e.change(webhook("github", "d1")))
			d := e.failing("github")
			e.told()
			c1 := e.change(webhook("github", "d2"))
			c1.Author = c.author
			e.commit(c1)
			e.clock.add(c.took)
			d.finish(d.run(), fails(typeError))
			if got := e.told(); (len(got) == 1) != c.told {
				t.Fatalf("after %v the agent is told %q", c.took, got)
			}
			e.post("github", "2")
			d.finish(d.run(), fails(typeError))
			if got := e.told(); len(got) != 0 {
				t.Fatalf("the next failure of a version the agent knows to fail is told: %q", got)
			}
			e.clock.add(24 * time.Hour)
			if got := e.told(); !slices.Equal(got, []string{failedOn("000002")}) {
				t.Fatalf("a day later the agent is told %q", got)
			}
		})
	}
}

func TestWhatTheToolReturnedIsNotToldAgain(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.failing("github")
	e.told()
	e.clock.add(23 * time.Hour)
	if resp, err := e.svc.Rerun(e.ctx, e.agent, &linkv1.RerunInboxRequest{RequestId: "r1", Name: "github"}); err != nil || resp.GetError() != "" {
		t.Fatal(resp, err)
	}
	d.finish(d.run(), fails(typeError))
	e.clock.add(23 * time.Hour)
	if got := e.told(); len(got) != 0 {
		t.Fatalf("less than a day after the tool said it the agent is told %q", got)
	}
	e.clock.add(time.Hour)
	if got := e.told(); !slices.Equal(got, []string{failedOn("000001")}) {
		t.Fatalf("a day after the tool said it the agent is told %q", got)
	}
}

func TestARunThatNobodyCouldWaitForIsTold(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.failing("github")
	c := e.change(webhook("github", "d2"))
	c.Author = directory.ByAgent
	e.commit(c)
	d.run()
	d.close()
	d = e.connect()
	d.finish(d.run(), fails(typeError))
	if got := e.told(); len(got) != 1 {
		t.Fatalf("after a restart of the daemon, which cut the commit's output off, the agent is told %q", got)
	}
}

func TestNothingIsToldWhileTheAgentMayNotChangeItself(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	e.selfEdit(false)
	d := e.failing("github")
	if err := e.svc.Notify(e.ctx, inbox.Notice{AgentID: e.agent, Session: "template", Reason: "template_available", Text: "Version 4", Key: "template 4"}); err != nil {
		t.Fatal(err)
	}
	e.clock.add(48 * time.Hour)
	if got := e.told(); len(got) != 0 || len(e.notices(0)) != 0 {
		t.Fatalf("the agent is told %q, %q", got, e.notices(0))
	}
	e.selfEdit(true)
	if got := e.told(); !slices.Equal(got, []string{failedOn("000001")}) {
		t.Fatalf("once it may change itself again the agent is told %q", got)
	}
	d.close()
}

func TestFailuresThatAreNotTold(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.connect()
	asked := make(chan reply, 1)
	s := e.sender(e.svc)
	go func() { asked <- s.do(http.MethodGet, e.url("github"), nil, nil) }()
	d.finish(d.run(), fails(typeError))
	<-asked
	e.post("slack", "1")
	d.finish(d.run(), fails(typeError))
	e.commit(e.change(webhook("github", "d1")))
	e.clock.add(24 * time.Hour)
	if got := e.told(); len(got) != 0 {
		t.Fatalf("of a question and of an entry that was taken out the agent is told %q", got)
	}
}

func TestAnEntryThatDoesNotLoadIsToldWhenItStaysSo(t *testing.T) {
	const text = "inbox-github inbox_failed: The inbox entry github does not load in this sandbox, so its events fail.\n" +
		"  Cannot find package 'octokit' imported from inbox/github.ts\n" +
		"  code    ~/.paddock/inbox/github.ts\n" +
		"Paddock tries again by itself. If the cause is in your files, fix it and commit. Once the entry loads, its failed events run again."
	load := func(e *env, problem string) {
		l := webhook("github", "d1")
		l.Error = problem
		e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{l}}})
	}
	const missing = "Cannot find package 'octokit' imported from inbox/github.ts\n    at load"
	t.Run("told", func(t *testing.T) {
		e := newAgent(t)
		e.commit(e.change(webhook("github", "d1")))
		e.connectTo(e.svc, true)
		load(e, missing)
		e.clock.add(time.Minute)
		if got := e.told(); len(got) != 0 {
			t.Fatalf("before the daemon tried again the agent is told %q", got)
		}
		load(e, missing)
		e.clock.add(time.Minute)
		if got := e.told(); !slices.Equal(got, []string{text}) {
			t.Fatalf("the agent is told %q", got)
		}
		e.connectTo(e.svc, true)
		load(e, missing+" again")
		e.clock.add(3 * time.Minute)
		if got := e.told(); len(got) != 0 {
			t.Fatalf("in the next sandbox the agent is told of the same version %q", got)
		}
	})
	t.Run("loaded at the second attempt", func(t *testing.T) {
		e := newAgent(t)
		e.commit(e.change(webhook("github", "d1")))
		e.connectTo(e.svc, true)
		load(e, missing)
		e.clock.add(time.Minute)
		load(e, "")
		e.clock.add(48 * time.Hour)
		if got := e.told(); len(got) != 0 {
			t.Fatalf("the agent is told %q", got)
		}
	})
	t.Run("an event failed of it", func(t *testing.T) {
		e := newAgent(t)
		e.commit(e.change(webhook("github", "d1")))
		d := e.connectTo(e.svc, true)
		e.post("github", "1")
		load(e, missing)
		d.finish(d.run(), fails(missing))
		if got := e.told(); !slices.Equal(got, []string{text}) {
			t.Fatalf("the agent is told %q", got)
		}
	})
}

func TestALoadErrorThatACommitFoundFirstIsTold(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	broken := webhook("github", "d1")
	broken.Error = "npm ci failed"
	e.commit(e.change(broken, webhook("slack", "d1")))
	e.report(&linkv1.ReportInboxEntriesRequest{Loaded: &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{broken}}})
	e.clock.add(2 * time.Minute)
	if got := e.told(); len(got) != 1 || !strings.Contains(got[0], "inbox-github inbox_failed: The inbox entry github does not load") {
		t.Fatalf("two minutes after the daemon reported it the agent is told %q", got)
	}
}

func TestANoticeWithoutAPositionNamesTheEntrysFile(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	d.finish(d.run(), sends("pr-1", "", ""))
	if got := e.told(); len(got) != 1 || !strings.Contains(got[0], "\n  a message to pr-1 is empty\n  code    ~/.paddock/inbox/github.ts\n  record  ") {
		t.Fatalf("the agent is told %q", got)
	}
}

func TestANoticeNamesTheFileOfTheError(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.connect()
	e.post("github", "1")
	d.finish(d.run(), func(r *linkv1.FinishInboxRunRequest) {
		r.Error = &linkv1.InboxError{Message: "no", File: "lib/github.ts", Line: 3, Column: 7}
	})
	if got := e.told(); len(got) != 1 || !strings.Contains(got[0], "\n  no\n  code    ~/.paddock/lib/github.ts:3\n  record  ") {
		t.Fatalf("the agent is told %q", got)
	}
}

func TestAnAgentWithoutAHarnessGetsNoNotice(t *testing.T) {
	e := newEnv(t)
	if _, err := e.ctl.CreateAgent(e.ctx, control.CreateAgent{AgentID: e.agent, EventID: evt(), Requester: user,
		Commit: directorytest.Create(&linkv1.Definition{})}); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	e.opts.Log = slog.New(slog.NewTextHandler(&log, nil))
	e.svc = inbox.New(e.opts)
	e.commit(e.change(webhook("github", "d1")))
	e.failing("github").close()
	for range 3 {
		if got := e.told(); len(got) != 0 {
			t.Fatalf("the agent is told %q", got)
		}
	}
	if n := strings.Count(log.String(), "no session can be created for a notice"); n != 1 {
		t.Fatalf("the log says it %d times:\n%s", n, log.String())
	}
}

func TestInstancesTogetherTellOnce(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	d := e.failing("github")
	e.post("slack", "1")
	d.finish(d.run(), fails("fetch failed"))
	head := e.head()
	var all sync.WaitGroup
	for range 4 {
		svc := inbox.New(e.opts)
		all.Go(func() {
			if err := svc.Tell(e.ctx); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if got := e.notices(head); len(got) != 2 {
		t.Fatalf("two failures were told as %q", got)
	}
}

func TestANoticeIsSentOncePerKey(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change())
	head := e.head()
	notify := func(key, text string) {
		t.Helper()
		if err := e.svc.Notify(e.ctx, inbox.Notice{AgentID: e.agent, Session: "template", Reason: "template_available", Text: text, Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	notify("template 3", "Version 3 is available.")
	notify("template 3", "Version 3 is available.")
	notify("template 4", "Version 4 is available.")
	notify("template 3", "Version 3 is available.")
	if got, want := e.notices(head), []string{"template template_available: Version 3 is available.", "template template_available: Version 4 is available."}; !slices.Equal(got, want) {
		t.Fatalf("the agent is told %q, want %q", got, want)
	}
	evs := e.since(head)
	if got := types(evs); !slices.Equal(got, []string{"session.lifecycle.created", "message.queued", "message.queued"}) || *evs[1].SessionId != *evs[2].SessionId {
		t.Errorf("the notices wrote %v", got)
	}
	mustID(t, "msg", evs[1].GetData().GetMessageQueued().GetMessage().GetId())
}
