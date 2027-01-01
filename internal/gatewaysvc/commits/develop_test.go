// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const github = "harness: claude-code\ninstructions: AGENTS.md\ninbox:\n  github: inbox/github.ts\n"

func conflict(t *testing.T, err error, reason string) *apierror.Error {
	t.Helper()
	c, _ := apierror.Of(err)
	if c == nil || c.Status != 409 || c.Reason != reason {
		t.Fatalf("err = %v, want the conflict %s", err, reason)
	}
	return c
}

func TestADevelopersCommit(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	v := e.develop("Take notes\n\nThey help.", files{"notes/a.md": "a\n", "notes/b.md": "b\n", "AGENTS.md": "Answer in Spanish.\n"})
	if v.CommitID != e.live().CommitID || v.Previous != first.CommitID || v.Author != "developer" || v.Message != "Take notes\n\nThey help." || v.SessionID != "" {
		t.Errorf("the version is %+v", v)
	}
	same(t, "files", v.Files, []string{"AGENTS.md", "notes/a.md", "notes/b.md"})
	same(t, "lines", v.Answer.GetLines(), []string{"AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended"})
	events := e.log("agent.commit.accepted")
	if last := events[len(events)-1]; last.Actor != "user" || fmt.Sprint(last.Data["author"]) != "map[kind:developer sessionId:<nil>]" {
		t.Errorf("the log has %+v", last)
	}
	next := e.develop("Drop a note", files{"notes/a.md": gone})
	same(t, "files of a deletion", next.Files, []string{"notes/a.md"})
	if a, b := e.read("notes/a.md"), e.read("notes/b.md"); a != gone || b != "b\n" {
		t.Errorf("after the deletion the notes are %q and %q", a, b)
	}
	if v := e.develop("Again", files{"notes/b.md": "b\n"}); v.CommitID != next.CommitID || len(e.versions()) != 3 {
		t.Errorf("a commit without a change made %s, want the live %s", v.CommitID, next.CommitID)
	}
	parent := commitOf(e, "On the live version", files{"notes/b.md": "c\n"})
	parent.Parent = next.CommitID[:7]
	if _, err := e.svc.Commit(e.ctx, parent); err != nil {
		t.Errorf("a commit on the live version: %v", err)
	}
}

func TestADevelopersCommitThatIsRefused(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	live := e.develop("Take notes", files{"notes.md": "a\n"})
	events := len(e.log())
	for name, c := range map[string]commits.Commit{
		"files":                  {Message: "Nothing"},
		"message":                {Files: files{"a": "b"}.bytes()},
		"revert":                 {Files: files{"a": "b"}.bytes(), Revert: live.CommitID},
		"message (its length)":   {Files: files{"a": "b"}.bytes(), Message: strings.Repeat("x", 16<<10+1)},
		"revert (its length)":    {Revert: live.CommitID[:6]},
		"revert (its form)":      {Revert: "main"},
		"parent (no such one)":   {Files: files{"a": "b"}.bytes(), Message: "m", Parent: strings.Repeat("0", 40)},
		"parent (not live)":      {Files: files{"a": "b"}.bytes(), Message: "m", Parent: first.CommitID},
		"parent (its length)":    {Files: files{"a": "b"}.bytes(), Message: "m", Parent: live.CommitID[:6]},
		"a commit no one made":   {Revert: strings.Repeat("0", 40)},
		"an agent no one made":   {AgentID: ids.New("agt"), Files: files{"a": "b"}.bytes(), Message: "m"},
		"without who asks":       {Files: files{"a": "b"}.bytes(), Message: "m", Requester: control.Requester{Actor: &corev1.Actor{Kind: "agent"}}},
		"a path out of the tree": {Files: files{"../a": "b"}.bytes(), Message: "m"},
	} {
		if c.AgentID == "" {
			c.AgentID = e.agent
		}
		if c.Requester.Actor == nil {
			c.Requester = developer
		}
		_, err := e.svc.Commit(e.ctx, c)
		invalid, ok := apierror.Of(err)
		if !ok {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var no *commits.Refused
		switch {
		case strings.HasPrefix(name, "parent"):
			ok = invalid.Status == 409 && invalid.Reason == "behind" && strings.Contains(invalid.Message, live.CommitID[:7]+" is live")
		case strings.Contains(name, "no one made"):
			ok = invalid.Status == 404
		case name == "a path out of the tree":
			ok = errors.As(err, &no) && strings.HasSuffix(no.Text(), "\nNothing changed. What was running keeps running.")
		case name == "without who asks":
			ok = invalid.Status == 400
		default:
			field, _, _ := strings.Cut(name, " ")
			ok = invalid.Details.GetField() == field || field == "revert" && invalid.Status == 404
		}
		if !ok {
			t.Errorf("%s: %v", name, err)
		}
	}

	_, err := e.commit("Break it", files{"paddock.yaml": "instructions: missing.md\nconfig:\n  model: gpt-9\n"})
	same(t, "reasons", reasons(t, err), []string{
		"paddock.yaml names missing.md as instructions, and the commit does not have that file. Add it with git add, or correct the path.",
		`no provider serves the model "gpt-9".`,
	})
	if v := e.live(); v.CommitID != live.CommitID || len(e.log()) != events {
		t.Errorf("%s is live, and the log has %d events, want %d", v.CommitID, len(e.log()), events)
	}
}

func TestRevert(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	e.develop("Say who you are", files{"AGENTS.md": "You are a support bot.\n", "notes.md": "a\n"})
	second := e.develop("Answer in Spanish", files{"AGENTS.md": "You are a support bot.\nAnswer in Spanish.\n"})
	e.develop("Take notes", files{"notes.md": "b\n"})

	v, err := e.svc.Commit(e.ctx, commits.Commit{AgentID: e.agent, Revert: second.CommitID[:8], Requester: developer})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Revert \"Answer in Spanish\"\n\nThis reverts commit " + second.CommitID + "."; v.Message != want || v.Author != "developer" {
		t.Errorf("the revert is %q by %s", v.Message, v.Author)
	}
	if got := e.read("AGENTS.md") + e.read("notes.md"); got != "You are a support bot.\nb\n" {
		t.Errorf("after the revert the files have %q", got)
	}
	last := e.develop("Another language", files{"AGENTS.md": "You are a support bot.\nAnswer in French.\n"})
	third := e.develop("And another", files{"AGENTS.md": "You are a support bot.\nAnswer in German.\n"})
	_, err = e.svc.Commit(e.ctx, commits.Commit{AgentID: e.agent, Revert: last.CommitID, Message: "Undo it", Requester: developer})
	if c := conflict(t, err, "revert"); !strings.Contains(c.Message, "AGENTS.md") || !strings.Contains(c.Message, last.CommitID[:7]) {
		t.Errorf("the conflict says %q", c.Message)
	}
	if e.live().CommitID != third.CommitID {
		t.Errorf("%s is live after a revert that conflicts", e.live().CommitID)
	}
}

func TestAConfigChangeIsOneCommit(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	yaml := func(want string) {
		t.Helper()
		if got := e.read("paddock.yaml"); got != want {
			t.Errorf("paddock.yaml has\n%s\nwant\n%s", got, want)
		}
	}
	r, err := e.configure(map[string]any{"model": "claude-opus-5-6", "env": map[string]any{"REGION": "eu"}})
	if err != nil {
		t.Fatal(err)
	}
	v := e.live()
	if r.GetCommit() != v.CommitID || v.Author != "developer" || v.Message != "Change env, model" {
		t.Errorf("the answer %v names %+v", r, v)
	}
	yaml("instructions: AGENTS.md\nconfig:\n  model: claude-opus-5-6\n  env:\n    REGION: eu\n")
	if r, err := e.configure(map[string]any{"model": "claude-opus-5-6"}); err != nil || r.GetCommit() != v.CommitID || len(e.versions()) != 2 {
		t.Errorf("a change of nothing answers %v, %v and leaves %d versions", r, err, len(e.versions()))
	}
	if _, err := e.configure(map[string]any{"model": nil, "speed": nil}); err != nil {
		t.Fatal(err)
	}
	yaml("instructions: AGENTS.md\nconfig:\n  env:\n    REGION: eu\n")

	head := e.live().CommitID
	for path, value := range map[string]any{
		"bogus": "x", "systemPrompt": "x", "mcpServers": []any{}, "mcpServers.docs": map[string]any{"kind": "http", "url": "https://mcp.example.com"},
		"plugins": map[string]any{"docs": map[string]any{"name": "other", "source": nil}}, "skills": map[string]any{"docs": map[string]any{"files": map[string]any{}}},
		"env": map[string]any{"A": 1.5}, "env.A": "b", "permissionMode": "anything", "askUserTimeout": "soon",
	} {
		var invalid *apierror.Error
		var no *commits.Refused
		if _, err := e.configure(map[string]any{path: value}); !errors.As(err, &invalid) && !errors.As(err, &no) {
			t.Errorf("%s = %v: %v", path, value, err)
		}
	}
	_, err = e.configure(map[string]any{"mcpServers": map[string]any{"docs": map[string]any{"enabled": false}}})
	if no, ok := apierror.Of(err); !ok || no.Status != 404 {
		t.Errorf("turning off an entry no one defined: %v", err)
	}
	if e.live().CommitID != head {
		t.Error("a refused change made a commit")
	}
}

func TestAConfigChangeClearsTheSessionsOwnValues(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	both := e.session(&corev1.LayerConfig{Model: ptr("claude-haiku-5-5"), Effort: ptr("high")})
	other := e.session(&corev1.LayerConfig{Effort: ptr("low")})
	reset := func(r *svcv1.UpdateAgentConfigRequest) { r.ResetSessions = true }
	own := func(session string) *corev1.LayerConfig {
		t.Helper()
		sess, err := projection.ReadSession(e.ctx, e.db.Pool, session)
		if err != nil {
			t.Fatal(err)
		}
		return sess.Own
	}
	high, low := &corev1.LayerConfig{Effort: ptr("high")}, &corev1.LayerConfig{Effort: ptr("low")}
	if _, err := e.configure(map[string]any{"model": "claude-opus-5-6"}, reset); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(own(both), high) || !proto.Equal(own(other), low) {
		t.Errorf("the sessions keep %s and %s", own(both), own(other))
	}
	events := e.log("agent.commit.accepted", "session.config.updated")
	cleared, accepted := events[len(events)-1], events[len(events)-2]
	if cleared.Type != "session.config.updated" || cleared.Session != both || cleared.Cause != accepted.ID || cleared.Actor != "user" {
		t.Errorf("after %+v the log has %+v", accepted, cleared)
	}

	if _, err := e.ctl.UpdateSessionConfig(e.ctx, e.agent, other, ids.New("evt"), map[string]json.RawMessage{"model": json.RawMessage(`"claude-haiku-5-5"`)}, developer); err != nil {
		t.Fatal(err)
	}
	versions, log := len(e.versions()), len(e.log("session.config.updated"))
	if _, err := e.configure(map[string]any{"model": "claude-opus-5-6"}, reset); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(own(other), low) || len(e.versions()) != versions || len(e.log("session.config.updated")) != log+1 {
		t.Errorf("clearing without a commit leaves %s, %d versions and %d events", own(other), len(e.versions()), len(e.log("session.config.updated")))
	}
	if _, err := e.configure(map[string]any{"model": "claude-opus-5-6"}, reset); err != nil || len(e.log("session.config.updated")) != log+1 {
		t.Errorf("clearing what is clear: %v, %d events", err, len(e.log("session.config.updated")))
	}
}

func TestARetriedConfigChangeIsAppliedOnce(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	id := ids.New("evt")
	again := func(r *svcv1.UpdateAgentConfigRequest) { r.EventId = id }
	first, err := e.configure(map[string]any{"model": "claude-opus-5-6"}, again)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.configure(map[string]any{"model": "claude-sonnet-5-6"})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.configure(map[string]any{"model": "claude-opus-5-6"}, again); err != nil || r.GetCommit() != first.GetCommit() || first.GetCommit() == second.GetCommit() {
		t.Errorf("the retried change answers %v, %v, want the version that it made", r, err)
	}
	if got := e.read("paddock.yaml"); !strings.Contains(got, "claude-sonnet-5-6") || len(e.versions()) != 3 {
		t.Errorf("after the retry %d versions, and paddock.yaml has\n%s", len(e.versions()), got)
	}
}

func TestEveryConfigChangeMadeAtOnceIsKept(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	other := *e
	other.svc = e.instance()
	var wg sync.WaitGroup
	for i := range 6 {
		by := e
		if i%2 == 1 {
			by = &other
		}
		wg.Go(func() {
			name := fmt.Sprintf("s%d", i)
			server := map[string]any{"kind": "http", "url": "https://mcp.example.com"}
			if _, err := by.configure(map[string]any{"mcpServers": map[string]any{name: server}}); err != nil {
				t.Errorf("change %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	if servers := e.live().Definition.Config.GetMcpServers(); len(servers) != 6 || len(e.versions()) != 7 {
		t.Errorf("%d versions with %v", len(e.versions()), servers)
	}
}

func TestADevelopersFunctionIsLoadedInTheSandbox(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", "d1")}}
	}
	v := e.develop("Handle GitHub events", files{"paddock.yaml": github, "inbox/github.ts": "export default () => {}\n"})
	same(t, "lines", v.Answer.GetLines(), []string{"inbox github: " + e.url("github"), "harness: new conversations use claude-code"})
	same(t, "wakes", e.sandbox.wakes, []string{"commit"})
	check := e.sandbox.checks[0]
	c := e.clone()
	c.Git("update-ref", "-d", "refs/remotes/origin/main")
	c.Input(strings.NewReader(string(check.GetPack())), "index-pack", "--stdin", "--strict")
	if got := c.Git("cat-file", "-t", check.GetCommit()); check.GetCommit() != v.CommitID || got != "commit" {
		t.Errorf("the sandbox checked %s, a %s", check.GetCommit(), got)
	}

	e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	if n := e.sandbox.loads(); n != 1 {
		t.Errorf("a commit that leaves the function alone loaded it again, %d times in all", n)
	}
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{{Name: "github", File: "inbox/github.ts", Error: `inbox/github.ts:1:1 Unexpected "}"`}}}
	}
	_, err := e.commit("Break it", files{"inbox/github.ts": "}\n"})
	same(t, "reasons", reasons(t, err), []string{`inbox github: inbox/github.ts:1:1 Unexpected "}"`})
}

func TestAFunctionThatCannotBeLoaded(t *testing.T) {
	e := newEnv(t)
	live := e.create(nil)
	e.sandbox.deaf = true
	change := files{"paddock.yaml": github, "inbox/github.ts": "export default () => {}\n"}
	for limit := 700 * time.Millisecond; len(e.sandbox.wakes) == 0; limit *= 2 {
		if limit > time.Minute {
			t.Fatal("the sandbox was not woken")
		}
		e.svc.SetLoadLimit(limit)
		_, err := e.commit("Handle GitHub events", change)
		if late, _ := apierror.Of(err); late == nil || late.Status != 503 || late.Reason != "sandbox" {
			t.Fatalf("a sandbox that does not answer: %v", err)
		}
	}
	wakes := len(e.sandbox.wakes)

	storetest.Append(t, e.store.Log(e.agent), &corev1.Event{Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{}}}})
	e.svc.SetLoadLimit(time.Minute)
	_, err := e.commit("Handle GitHub events", change)
	conflict(t, err, "sandbox_lost")
	if len(e.sandbox.wakes) != wakes {
		t.Error("a lost sandbox was waited for")
	}
	if v := e.live(); v.CommitID != live.CommitID {
		t.Errorf("%s is live", v.CommitID)
	}
	e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
}

// serve runs the agent's functions: every event fails, until fixed.
func (e *env) serve(fixed *atomic.Bool) (handled *atomic.Int64) {
	e.t.Helper()
	log := e.store.Log(e.agent)
	epoch := storetest.Raise(e.t, log)
	if err := log.Change(e.ctx, func(tx *eventstore.Tx) error {
		return e.inbox.Connected(e.ctx, tx, e.agent, nil, false)
	}); err != nil {
		e.t.Fatal(err)
	}
	handled = &atomic.Int64{}
	ctx, cancel := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	e.t.Cleanup(func() { cancel(); wg.Wait() })
	wg.Go(func() {
		e.inbox.Serve(ctx, e.agent, epoch, time.Time{}, func(f *linkv1.GatewayFrame) bool {
			ev := f.GetInboxEvent()
			if ev == nil {
				return true
			}
			wg.Go(func() {
				r := &linkv1.FinishInboxRunRequest{Ref: ev.GetRef(), Commit: ev.GetCommit(), StartedAt: corejson.FormatTime(time.Now()), DurationMs: 1}
				if fixed.Load() {
					r.Response = &linkv1.InboxResponse{Status: 202}
				} else {
					r.Error = &linkv1.InboxError{Message: "TypeError: x\n    at inbox/github.ts:1:1", File: "inbox/github.ts", Line: 1, Column: 1}
				}
				if _, err := e.inbox.FinishRun(ctx, e.agent, r); err == nil {
					handled.Add(1)
				}
			})
			return true
		})
	})
	return handled
}

func TestACommitRepairsAnEntryWhoseEventsKeepFailing(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	digest := atomic.Int64{}
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", fmt.Sprintf("d%d", digest.Add(1)))}}
	}
	e.develop("Handle GitHub events", files{"paddock.yaml": github, "inbox/github.ts": "throw 1\n"})
	var fixed atomic.Bool
	handled := e.serve(&fixed)

	path := strings.TrimPrefix(e.url("github"), publicURL)
	senders, stop := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for senders.Err() == nil {
				req := httptest.NewRequestWithContext(senders, http.MethodPost, path, strings.NewReader(`{"action":"opened"}`))
				req.Header.Set("Content-Type", "application/json")
				e.inbox.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
	defer func() { stop(); wg.Wait() }()
	for deadline := time.Now().Add(time.Minute); handled.Load() < 10; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the events do not arrive")
		}
	}

	loads := e.sandbox.loads()
	v := e.develop("Repair it", files{"inbox/github.ts": "export default () => {}\n"})
	if n := e.sandbox.loads() - loads; n != 1 {
		t.Errorf("the commit was tried %d times", n)
	}
	if len(v.Answer.GetReruns()) == 0 || v.CommitID != e.live().CommitID {
		t.Errorf("the repair answers %v", v.Answer)
	}

	c := e.clone()
	c.Write("inbox/github.ts", "export default () => { return }\n")
	head := c.Commit("Repair it again")
	before := e.api.questions()
	e.pushed(c, loaded(inboxtest.Webhook("github", "dx")))
	if e.live().CommitID != head || e.api.questions() != before {
		t.Errorf("the agent's repair left %s live", e.live().CommitID)
	}
}

func TestAStoredVersionKeepsWhatItAnswered(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	v := e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	found, err := e.svc.Find(e.ctx, e.agent, "commit", v.CommitID[:7])
	if err != nil || found.CommitID != v.CommitID || !slices.Equal(found.Answer.GetLines(), v.Answer.GetLines()) || found.Status != directory.StatusLive {
		t.Errorf("%+v, %v", found, err)
	}
}

func TestAVersionThatStartsAsTheLastGoodOneIsGood(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	e.develop("A skill", files{"paddock.yaml": "instructions: AGENTS.md\nconfig:\n  skills:\n    - name: release\n      path: skills/release\n",
		"skills/release/SKILL.md": "---\nname: release\ndescription: How to release.\n---\n", "skills/release/steps.md": "1\n"})
	good := func() string {
		t.Helper()
		live, err := e.svc.Live(e.ctx, e.db.Pool, e.agent)
		if err != nil {
			t.Fatal(err)
		}
		return live.GetLastGood().GetCommit()
	}
	if got := good(); got != "" {
		t.Errorf("%s is good before a session has run", got)
	}
	if _, err := e.db.Pool.Exec(e.ctx, `UPDATE gw_agent_directory SET good_commit = live_commit WHERE agent_id = $1`, e.agent); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what string
		f    files
		good bool
	}{
		{"notes", files{"notes.md": "a\n"}, true},
		{"a harness for new conversations", files{"paddock.yaml": "harness: codex\n" + e.read("paddock.yaml")}, true},
		{"the instructions", files{"AGENTS.md": "Be brief.\n"}, false},
		{"the instructions as they were", files{"AGENTS.md": ""}, true},
		{"a skill's file", files{"skills/release/steps.md": "2\n"}, false},
	} {
		before := good()
		v := e.develop(c.what, c.f)
		want := before
		if c.good {
			want = v.CommitID
		}
		if got := good(); got != want {
			t.Errorf("after %s %s is the last good version, want %s", c.what, got, want)
		}
	}
}
