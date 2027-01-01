// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var exits = &corev1.HarnessError{Type: "harness_failed", Message: "Error: Cannot find module '/no/such.js'"}

func (e *env) report(session, commit string, failure *corev1.HarnessError) error {
	return e.svc.ReportVersion(e.ctx, e.agent, &linkv1.ReportVersionRequest{Commit: commit, SessionId: session, Error: failure})
}

// runs reports that a session got a reply on the version.
func (e *env) runs(session string, v *directory.Version) {
	e.t.Helper()
	if err := e.report(session, v.CommitID, nil); err != nil {
		e.t.Fatalf("report that %q is good: %v", v.Message, err)
	}
}

// fails reports that a session got a reply only on the last good version.
func (e *env) fails(session string, v *directory.Version) {
	e.t.Helper()
	if err := e.report(session, v.CommitID, exits); err != nil {
		e.t.Fatalf("report that %q does not start: %v", v.Message, err)
	}
}

// good is the last good version the daemon is told of.
func (e *env) good() string {
	e.t.Helper()
	live, err := e.svc.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return live.GetLastGood().GetCommit()
}

func (e *env) isGood(when string, want *directory.Version) {
	e.t.Helper()
	if got := e.good(); got != want.CommitID {
		e.t.Errorf("%s: the last good version is %q, want %q (%s)", when, got, want.CommitID, want.Message)
	}
}

func model(name string) files {
	return files{"paddock.yaml": "instructions: AGENTS.md\nconfig:\n  model: " + name + "\n"}
}

func TestAVersionTheModelRepliedOnIsGood(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	second := e.develop("Use sonnet", model("claude-sonnet-5-6"))
	if got := e.good(); got != "" {
		t.Errorf("%s is good before a session has run", got)
	}
	events := len(e.log())
	e.runs(session, second)
	e.isGood("after its first reply", second)
	e.runs(session, second)
	e.runs(session, first)
	e.isGood("after a report on an older version", second)
	third := e.develop("Use opus", model("claude-opus-5-6"))
	e.isGood("while a newer version is on trial", second)
	e.runs(session, third)
	e.isGood("once that one has a reply", third)
	if n := len(e.log()); n != events+1 {
		t.Errorf("%d events in the log, want %d: proving a version is none", n, events+1)
	}
}

func TestTheDaemonIsToldThatAVersionIsGood(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	told := e.store.Log(e.agent).AgentSignal(e.ctx)
	e.runs(session, first)
	select {
	case <-told:
	case <-time.After(time.Minute):
		t.Error("no link is told")
	}
}

func TestAProvedVersionProvesTheLaterOnesThatStartTheSame(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	proved := e.develop("Use opus", model("claude-opus-5-6"))
	notes := e.develop("Take notes", files{"notes.md": "a\n"})
	other := e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	e.runs(session, proved)
	e.isGood("the version with notes starts as the proved one does", notes)
	e.fails(session, other)
	if got := e.read("AGENTS.md") + e.read("notes.md"); got != "a\n" {
		t.Errorf("rolled back to %q, want the version with notes", got)
	}
}

func TestAVersionThatDoesNotStartIsRolledBack(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", "d1")}}
	}
	good := e.develop("Handle GitHub events\n\nAll of them.", files{"paddock.yaml": github, "inbox/github.ts": "export default () => {}\n", "notes.md": "a\n"})
	address := e.url("github")
	e.runs(session, good)
	loads := e.sandbox.loads()
	c := e.clone()
	c.Write("paddock.yaml", "harness: claude-code\ninstructions: AGENTS.md\nconfig:\n  mcp_servers:\n    - name: docs\n      kind: stdio\n      command: node\n      args: [/no/such.js]\n")
	c.Write("AGENTS.md", "Read the docs.\n")
	c.Git("rm", "--quiet", "notes.md")
	c.Commit("Add the docs")
	e.pushed(c, from(session), loaded())
	failed := e.live()
	asked := e.api.questions()

	e.fails(session, failed)
	back := e.live()
	if back.Previous != failed.CommitID || back.Author != "paddock" || back.SessionID != "" || back.Message != "Roll back to "+good.CommitID[:7]+": Handle GitHub events" {
		t.Errorf("rolling back made %+v", back)
	}
	same(t, "files", back.Files, []string{"AGENTS.md", "notes.md", "paddock.yaml"})
	if got := e.read("paddock.yaml") + e.read("AGENTS.md") + e.read("notes.md"); got != github+"a\n" {
		t.Errorf("the live version has %q", got)
	}
	e.isGood("after rolling back", back)
	statuses := map[string]string{}
	for _, v := range e.versions() {
		statuses[v.CommitID] = v.Status
	}
	if statuses[failed.CommitID] != "rolled_back" || statuses[good.CommitID] != "replaced" || statuses[back.CommitID] != "live" {
		t.Errorf("the statuses are %v", statuses)
	}
	if e.url("github") != address || e.api.questions() != asked || e.sandbox.loads() != loads {
		t.Errorf("the entry is back at %s, want %s, after %d questions to the api and %d loads", e.url("github"), address, e.api.questions()-asked, e.sandbox.loads()-loads)
	}

	events := e.log("agent.commit.accepted", "agent.commit.rolled_back")
	accepted, rolled := events[len(events)-2], events[len(events)-1]
	if accepted.Actor != "system" || accepted.Data["commit"] != back.CommitID || fmt.Sprint(accepted.Data["author"]) != "map[kind:paddock sessionId:<nil>]" {
		t.Errorf("the log has %+v", accepted)
	}
	want := map[string]any{"commit": back.CommitID, "from": failed.CommitID, "to": good.CommitID, "sessionId": session,
		"error": map[string]any{"type": exits.Type, "message": exits.Message, "httpStatus": nil}}
	if rolled.Type != "agent.commit.rolled_back" || rolled.Actor != "system" || rolled.Cause != accepted.ID || fmt.Sprint(rolled.Data) != fmt.Sprint(want) {
		t.Errorf("the log has %+v, want %v", rolled, want)
	}

	c.Fetch()
	if got := c.Git("log", "--format=%s", "origin/main"); !strings.HasPrefix(got, back.Message+"\nAdd the docs\nHandle GitHub events\n") {
		t.Errorf("the agent's history is\n%s", got)
	}
	again := e.develop("Add the docs again", files{"AGENTS.md": "Read the docs.\n"})
	e.fails(session, again)
	if m := e.live().Message; m != "Roll back to "+back.CommitID[:7]+": Handle GitHub events" {
		t.Errorf("the next rollback says %q", m)
	}
	for _, v := range e.versions() {
		if v.CommitID == failed.CommitID && v.Status != "rolled_back" {
			t.Errorf("later commits made the version that failed %s", v.Status)
		}
	}
}

func TestAReportThatChangesNothing(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	session, other := e.session(&corev1.LayerConfig{}), e.session(&corev1.LayerConfig{})
	second := e.develop("Use opus", model("claude-opus-5-6"))
	unchanged := func(what string, live *directory.Version) {
		t.Helper()
		if v := e.live(); v.CommitID != live.CommitID || len(e.log("agent.commit.rolled_back")) != 0 {
			t.Errorf("%s: %q is live, want %q", what, v.Message, live.Message)
		}
	}
	e.fails(session, second)
	unchanged("without a version that is good", second)
	e.runs(session, first)
	e.runs(other, second)
	e.fails(session, second)
	unchanged("when another session gets replies", second)
	third := e.develop("Use sonnet", model("claude-sonnet-5-6"))
	fourth := e.develop("Take notes", files{"notes.md": "a\n"})
	e.fails(session, third)
	unchanged("after a newer commit", fourth)
	e.isGood("after a newer commit", second)
}

// commits is a commit of the agent's, made in the session.
func (e *env) commits(session, message string, f files) *directory.Version {
	e.t.Helper()
	c := e.clone()
	for path, text := range f {
		c.Write(path, text)
	}
	c.Commit(message)
	e.pushed(c, from(session))
	return e.live()
}

// notices are what the agent was told of rollbacks, each after the session that got it.
func (e *env) notices() []string {
	e.t.Helper()
	back := map[string]bool{}
	var out []string
	for _, l := range e.log("agent.commit.rolled_back", "message.queued") {
		if back[l.ID] = l.Type == "agent.commit.rolled_back"; back[l.ID] {
			continue
		}
		m := l.Data["message"].(map[string]any)
		if m["kind"] != "system" || l.Actor != "system" || m["reason"] != "version_start_failed" || !back[l.Cause] {
			e.t.Errorf("the log has %+v", l)
		}
		out = append(out, l.Session+" "+m["text"].(string))
	}
	return out
}

func TestTheAgentIsToldThatItsCommitWasRolledBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(e *env, first, last string) *directory.Version
		told   func(first, last, other string) string
		text   string
	}{
		{"its own", func(e *env, first, last string) *directory.Version {
			e.commits(first, "Take notes", files{"AGENTS.md": "Take notes.\n"})
			return e.commits(last, "Use opus\n\nIt is better.", model("claude-opus-5-6"))
		}, func(_, last, _ string) string { return last }, `[Your change FAILED "Use opus" did not start, so paddock went back to GOOD, the last version that did]
Error: Cannot find module '/no/such.js'
All of GOOD..FAILED is rolled back: fix it and commit again.
See what it changed: git -C ~/.paddock log -p GOOD..FAILED`},
		{"the developer's, made after its own", func(e *env, first, _ string) *directory.Version {
			e.commits(first, "Take notes", files{"AGENTS.md": "Take notes.\n"})
			return e.develop("Use opus", model("claude-opus-5-6"))
		}, func(first, _, _ string) string { return first }, `[The developer's change FAILED "Use opus" did not start, so paddock went back to GOOD, the last version that did]
Error: Cannot find module '/no/such.js'
All of GOOD..FAILED is rolled back, your commits in it too: commit those again, without what caused the error.
See what it changed: git -C ~/.paddock log -p GOOD..FAILED`},
		{"its own, of a session that is deleted", func(e *env, first, last string) *directory.Version {
			e.commits(first, "Take notes", files{"AGENTS.md": "Take notes.\n"})
			v := e.commits(last, "Use opus", model("claude-opus-5-6"))
			if _, err := e.ctl.DeleteSession(e.ctx, e.agent, last, ids.New("evt"), developer); err != nil {
				e.t.Fatal(err)
			}
			return v
		}, func(first, _, _ string) string { return first }, ""},
		{"its own, and no session of those that committed is left", func(e *env, first, _ string) *directory.Version {
			v := e.commits(first, "Use opus", model("claude-opus-5-6"))
			if _, err := e.ctl.DeleteSession(e.ctx, e.agent, first, ids.New("evt"), developer); err != nil {
				e.t.Fatal(err)
			}
			return v
		}, func(_, _, other string) string { return other }, ""},
		{"only the developer's", func(e *env, _, _ string) *directory.Version {
			return e.develop("Use opus", model("claude-opus-5-6"))
		}, nil, ""},
		{"its own, before the last good one", func(e *env, first, last string) *directory.Version {
			e.runs(last, e.commits(first, "Take notes", files{"AGENTS.md": "Take notes.\n"}))
			return e.develop("Use opus", model("claude-opus-5-6"))
		}, nil, ""},
		{"its own, while it may not change itself any more", func(e *env, first, _ string) *directory.Version {
			v := e.commits(first, "Use opus", model("claude-opus-5-6"))
			e.selfEdit(false)
			return v
		}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			good := e.create(nil)
			first, last, other := e.session(&corev1.LayerConfig{}), e.session(&corev1.LayerConfig{}), e.session(&corev1.LayerConfig{})
			e.runs(other, good)
			failed := tc.change(e, first, last)
			e.fails(other, failed)
			if v := e.live(); v.Previous != failed.CommitID || v.Author != "paddock" {
				t.Fatalf("%q by %s is live", v.Message, v.Author)
			}
			told := e.notices()
			if tc.told == nil {
				if len(told) != 0 {
					t.Fatalf("the agent is told %q", told)
				}
				return
			}
			to, text, _ := strings.Cut(strings.Join(told, "\n\n"), " ")
			want := strings.NewReplacer("GOOD", good.CommitID[:7], "FAILED", failed.CommitID[:7]).Replace(tc.text)
			if len(told) != 1 || to != tc.told(first, last, other) || tc.text != "" && text != want {
				t.Errorf("%s is told\n%s\nwant %s to be told\n%s", to, text, tc.told(first, last, other), want)
			}
		})
	}
}

func TestARollbackThatIsCutIsMadeByTheNextReport(t *testing.T) {
	e := newEnv(t)
	good := e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	e.runs(session, good)
	failed := e.commits(session, "Use opus", model("claude-opus-5-6"))
	pool, cut := e.db.CutPool(t)
	db, other := *e.db, *e
	db.Pool, other.db = pool, &db
	other.ctl = control.New(control.Options{Store: db.Store(eventstore.Options{}, projection.Apply), Pool: pool})
	other.svc = other.instance()
	for n, through := 0, false; !through; n++ {
		cut.After(n)
		err := other.report(session, failed.CommitID, exits)
		if through = !cut.Off(); through && err != nil {
			t.Fatal(err)
		}
		want := 0
		if e.live().Author == "paddock" {
			want = 1
		}
		if back, told := len(e.log("agent.commit.rolled_back")), len(e.notices()); back != want || told != want || want == 0 && err == nil {
			t.Fatalf("cut before statement %d, a report (%v) has %d of %d rollbacks in the log and %d notices", n, err, back, want, told)
		}
	}
}

func TestReportsMadeAtOnceRollBackOnce(t *testing.T) {
	e := newEnv(t)
	good := e.create(nil)
	sessions := []string{e.session(&corev1.LayerConfig{}), e.session(&corev1.LayerConfig{}), e.session(&corev1.LayerConfig{})}
	e.runs(sessions[0], good)
	failed := e.commits(sessions[1], "Use opus", model("claude-opus-5-6"))
	var wg sync.WaitGroup
	for _, session := range sessions {
		svc := e.instance()
		wg.Go(func() {
			if err := svc.ReportVersion(e.ctx, e.agent, &linkv1.ReportVersionRequest{Commit: failed.CommitID, SessionId: session, Error: exits}); err != nil {
				t.Errorf("report from %s: %v", session, err)
			}
		})
	}
	wg.Wait()
	if v := e.live(); v.Previous != failed.CommitID || v.Author != "paddock" || len(e.log("agent.commit.rolled_back")) != 1 || len(e.notices()) != 1 {
		t.Errorf("%d rollbacks, %d notices, and %q is live", len(e.log("agent.commit.rolled_back")), len(e.notices()), v.Message)
	}
}

func TestAFileThatWasNotListedComesBackSo(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", "d1")}}
	}
	e.develop("Handle GitHub events", files{"paddock.yaml": github, "inbox/github.ts": "export default () => {}\n"})
	paused := e.develop("Pause them", files{"paddock.yaml": "instructions: AGENTS.md\n"})
	e.runs(session, paused)
	failed := e.develop("Clean up", files{"inbox/github.ts": gone, "AGENTS.md": "Be brief.\n"})
	e.fails(session, failed)
	if got := e.read("inbox/github.ts"); got != "export default () => {}\n" {
		t.Errorf("the paused function has %q", got)
	}
	if n := e.count(`SELECT count(*) FROM gw_inbox_entries WHERE agent_id = $1 AND status = 'open'`, e.agent); n != 0 {
		t.Errorf("rolling back opened %d entries", n)
	}
}

func TestReportsThatNameNothingAreAnswered(t *testing.T) {
	e := newEnv(t)
	v := e.create(nil)
	session := e.session(&corev1.LayerConfig{})
	other := *e
	other.agent = ids.New("agt")
	other.create(nil)
	for what, c := range map[string]struct {
		session, commit string
		want            codes.Code
	}{
		"no session":                {"", v.CommitID, codes.InvalidArgument},
		"another agent's session":   {other.session(&corev1.LayerConfig{}), v.CommitID, codes.InvalidArgument},
		"the start of an id":        {session, v.CommitID[:7], codes.InvalidArgument},
		"a commit no one has heard": {session, strings.Repeat("0", 40), codes.NotFound},
	} {
		if err := e.report(c.session, c.commit, nil); status.Code(err) != c.want {
			t.Errorf("%s: %v, want %s", what, err, c.want)
		}
	}
	if got := e.good(); got != "" || slices.Contains(e.types(), "agent.commit.rolled_back") {
		t.Errorf("%s is good", got)
	}
}
