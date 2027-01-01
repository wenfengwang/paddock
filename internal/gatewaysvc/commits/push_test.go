// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// behind is the refusal of a commit without the developer's, which is live.
func behind(live *directory.Version) string {
	return "your copy is behind: " + live.CommitID[:7] + ` "` + live.Message + `" went live after it, by the developer. ` +
		"Run git pull, then commit again; what you change of theirs is replaced for everybody."
}

func hasLost(live string) string {
	return live[:7] + " is live, and your history no longer has it. Run git reset --soft " + live[:7] + ", then commit again."
}

func TestAPushMakesTheCommitLive(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	session := e.session(&corev1.LayerConfig{Model: ptr("claude-sonnet-5-6")})
	c := e.clone()
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	c.Write("notes/a.md", "a\n")
	c.Commit("Half of it")
	c.Write("paddock.yaml", "harness: claude-code\ninstructions: AGENTS.md\nconfig:\n  model: claude-opus-5-6\nsecrets:\n  - name: STRIPE_KEY\n  - name: GITHUB_TOKEN\n")
	head := c.Commit("Answer in Spanish")

	r := e.pushed(c, from(session))
	same(t, "lines", r.GetLines(), []string{
		"AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended",
		"model: every conversation uses claude-opus-5-6 from its next turn. This conversation keeps claude-sonnet-5-6, set for it alone",
		"harness: new conversations use claude-code",
		"secret GITHUB_TOKEN: has a value",
		"secret STRIPE_KEY: has no value yet. Only the developer can set it",
	})
	v := e.live()
	if v.CommitID != head || v.Previous != first.CommitID || v.Author != "agent" || v.SessionID != session || v.Message != "Answer in Spanish" || v.Definition.Harness != "claude-code" {
		t.Errorf("the live version is %+v", v)
	}
	same(t, "files", v.Files, []string{"AGENTS.md", "notes/a.md", "paddock.yaml"})
	events := e.log("agent.commit.accepted")
	last := events[len(events)-1]
	want := map[string]any{"commit": head, "previous": first.CommitID, "message": "Answer in Spanish", "files": []any{"AGENTS.md", "notes/a.md", "paddock.yaml"},
		"author": map[string]any{"kind": "agent", "sessionId": session}}
	if len(events) != 2 || last.Actor != "agent" || fmt.Sprint(last.Data) != fmt.Sprint(want) {
		t.Errorf("the log has %+v, want %v", events, want)
	}
	if q := e.api.asked; len(q) != 1 || !slices.Equal(q[0].GetModels(), []string{"claude-opus-5-6"}) || !slices.Equal(q[0].GetSecrets(), []string{"STRIPE_KEY", "GITHUB_TOKEN"}) {
		t.Errorf("the api was asked %v", q)
	}

	c.Fetch()
	c.Write("notes/a.md", "b\n")
	c.Commit("Take notes")
	if r := e.pushed(c, from(session)); len(r.GetLines()) != 0 || e.api.questions() != 1 {
		t.Errorf("a commit that changes nothing that runs answers %v after %d questions", r.GetLines(), e.api.questions())
	}
}

func TestAPushIsAnsweredTheSameHoweverOftenItComes(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	c.Commit("Answer in Spanish")
	first := e.pushed(c)
	accepted := len(e.log("agent.commit.accepted"))

	again := func(when string) {
		t.Helper()
		r := e.pushed(c)
		same(t, "lines "+when, r.GetLines(), first.GetLines())
		if n := len(e.log("agent.commit.accepted", "agent.commit.rejected")); n != accepted {
			t.Errorf("%s: %d events, want %d", when, n, accepted)
		}
	}
	again("while it is live")
	e.svc = e.instance()
	again("on another instance")
	live := e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	accepted++
	again("after the developer's next commit")

	back := func(want string) {
		t.Helper()
		r, err := e.push(c, func(p *linkv1.PushCommit) { p.Rewound = live.CommitID })
		if err != nil || r.GetLive() {
			t.Fatalf("a history moved back = %v %v", r, err)
		}
		same(t, "a history moved back", r.GetLines(), []string{want})
	}
	back(hasLost(live.CommitID))
	back(behind(e.develop("Be kind", files{"AGENTS.md": "Be kind.\n"})))
}

func TestAPushThatIsBehindIsRefused(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	live := e.develop("Take notes", files{"notes.md": "a\n"})
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	head := c.Commit("Answer in Spanish")
	for range 2 {
		r, err := e.push(c)
		if err != nil || r.GetLive() {
			t.Fatalf("a push that is behind = %v %v", r, err)
		}
		same(t, "the refusal", r.GetLines(), []string{behind(live)})
	}
	rejected := e.log("agent.commit.rejected")
	if len(rejected) != 1 || rejected[0].Actor != "agent" || rejected[0].Data["commit"] != head || fmt.Sprint(rejected[0].Data["reasons"]) != "["+behind(live)+"]" {
		t.Errorf("the log has %+v, want one agent.commit.rejected", rejected)
	}
	if v := e.live(); v.CommitID != live.CommitID {
		t.Errorf("%s is live, want %s", v.CommitID, live.CommitID)
	}

	c.Fetch()
	c.Git("merge", "--quiet", "--no-edit", "origin/main")
	e.pushed(c)
	if got := e.read("AGENTS.md") + e.read("notes.md"); got != "Answer in Spanish.\na\n" {
		t.Errorf("the merged version has %q", got)
	}

	c.Fetch()
	live = e.live()
	c.Git("reset", "--quiet", "--soft", "origin/main~1")
	c.Commit("Amended")
	amended := func(p *linkv1.PushCommit) { p.Rewound = live.CommitID }
	r, err := e.push(c, amended)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "a history without the live commit", r.GetLines(), []string{hasLost(live.CommitID)})

	more := e.develop("Take more notes", files{"notes.md": "a\nb\n"})
	if r, err = e.push(c, amended); err != nil {
		t.Fatal(err)
	}
	same(t, "a history without the live commit of before", r.GetLines(), []string{behind(more)})
}

func TestARefusalSaysWhoseCommitIsLive(t *testing.T) {
	for name, c := range map[string]struct {
		live func(e *env)
		want string
	}{
		"the developer's": {
			func(e *env) {
				e.develop("Take notes", files{"notes.md": "a\n"})
				e.develop(strings.Repeat("Customers get an answer within a day. ", 3)+"\n\nAll of them.", files{"AGENTS.md": "Within a day.\n"})
			},
			`"Customers get an answer within a day. Customers get an answer within a…" went live after it, by the developer. ` +
				"Run git pull, then commit again; what you change of theirs is replaced for everybody.",
		},
		"Paddock's": {
			func(e *env) {
				session := e.session(&corev1.LayerConfig{})
				e.runs(session, e.live())
				e.fails(session, e.develop("Use opus", model("claude-opus-5-6")))
			},
			`"Roll back to GOOD: An agent without a template" went live after it. Run git pull, then commit again.`,
		},
		"the agent's own": {
			func(e *env) {
				c := e.clone()
				c.Write("notes.md", "a\n")
				c.Commit(`Say "hi"`)
				e.pushed(c)
			},
			`"Say \"hi\"" went live after it. Run git pull, then commit again.`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			good := e.create(nil)
			mine := e.clone()
			mine.Write("AGENTS.md", "Within a week.\n")
			mine.Commit("Within a week")
			c.live(e)
			r, err := e.push(mine)
			if err != nil {
				t.Fatal(err)
			}
			same(t, "the refusal", r.GetLines(), []string{"your copy is behind: " + e.live().CommitID[:7] + " " + strings.ReplaceAll(c.want, "GOOD", good.CommitID[:7])})
		})
	}
}

func TestSelfChangesAreTurnedOff(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	c.Commit("Answer in Spanish")
	e.selfEdit(false)
	r, err := e.push(c)
	if err != nil || r.GetLive() {
		t.Fatalf("a push with the switch off = %v %v", r, err)
	}
	same(t, "the refusal", r.GetLines(), []string{"the developer has turned off self-changes for this agent."})
	if n := e.count(`SELECT count(*) FROM gw_agent_packs WHERE agent_id = $1`, e.agent); n != 1 {
		t.Errorf("%d packs are stored, want the first commit's", n)
	}
	e.selfEdit(true)
	e.pushed(c)

	e.selfEdit(false)
	e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	if _, err := e.configure(map[string]any{"model": "claude-opus-5-6"}); err != nil {
		t.Errorf("a config change of the developer's with the switch off: %v", err)
	}
}

func TestEveryProblemOfAPushIsToldAtOnce(t *testing.T) {
	e := newEnv(t)
	live := e.create(nil)
	c := e.clone()
	c.Write("paddock.yaml", "harness: claude-code\ninstructions: AGENTS.md\nmodle: x\nconfig:\n  model: gpt-9\nenvironment:\n  setup: setup.sh\ninbox:\n  github: inbox/github.ts\n")
	c.Write("inbox/github.ts", "export default () => {}\n")
	c.Write("inbox/gh.ts", "export default () => {}\n")
	c.Write("skills/release/SKILL.md", "---\nname: release\ndescription: How to release.\n---\n")
	c.Commit("Handle GitHub events")
	broken := inboxtest.Webhook("github", "d1")
	broken.Error = "npm ci failed: npm error code E404"
	r, err := e.push(c, loaded(broken))
	if err != nil || r.GetLive() {
		t.Fatalf("the push = %v %v", r, err)
	}
	for _, want := range []string{`no field "modle"`, `setup.sh`, `"gpt-9"`, `inbox/gh.ts is new and not listed`, `skills/release/SKILL.md is new and not listed`, `inbox github: npm ci failed`} {
		if !strings.Contains(strings.Join(r.GetLines(), "\n"), want) {
			t.Errorf("the answer does not name %s:\n%s", want, strings.Join(r.GetLines(), "\n"))
		}
	}
	if v := e.live(); v.CommitID != live.CommitID || len(e.log("agent.commit.accepted")) != 1 || len(e.log("agent.commit.rejected")) != 1 {
		t.Errorf("%s is live after a refusal; the log has %v", v.CommitID, e.log())
	}
}

func TestASessionOfAnotherAgentIsNotTheAuthor(t *testing.T) {
	e := newEnv(t)
	other := *e
	other.agent = ids.New("agt")
	other.create(nil)
	foreign := other.session(nil)
	e.create(nil)
	c := e.clone()
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	c.Commit("Answer in Spanish")
	e.pushed(c, from(foreign))
	if v := e.live(); v.SessionID != "" || v.Author != "agent" {
		t.Errorf("the author is %s of %q", v.Author, v.SessionID)
	}
}

// decided says whether the daemon takes the answer for a decision and does
// not push the commit again.
func decided(r *linkv1.PushCommitResponse, err error) bool {
	return err == nil && !r.GetLive() || status.Code(err) == codes.InvalidArgument
}

func TestWhatPushingAgainDoesNotChangeIsDecided(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	live := c.Git("rev-parse", "origin/main")
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	good := c.Commit("Answer in Spanish")
	pack := c.Pack(good, "origin/main")

	blob := strings.TrimSpace(c.Input(strings.NewReader("a blob"), "hash-object", "-w", "--stdin"))
	c.Write("big.bin", string(noise(26<<20)))
	big := c.Commit("A big file")
	c.Git("reset", "--quiet", "--hard", good)
	for i := range 10_001 {
		c.Write(fmt.Sprintf("many/%d", i), "x")
	}
	many := c.Commit("Many files")
	c.Git("reset", "--quiet", "--hard", good)

	push := func(commit string, pack []byte) (*linkv1.PushCommitResponse, error) {
		return e.svc.Push(e.ctx, e.agent, &linkv1.PushCommit{Commit: commit}, bytes.NewReader(pack))
	}
	huge := slices.Concat([]byte("PACK"), binary.BigEndian.AppendUint32(nil, 2), binary.BigEndian.AppendUint32(nil, 1), noise(65<<20))
	for name, p := range map[string]struct {
		commit string
		pack   []byte
	}{
		"a pack over the limit":       {good, huge},
		"a pack git cannot read":      {good, []byte("not a pack")},
		"a pack that is cut off":      {good, pack[:len(pack)/2]},
		"a pack without an object":    {good, c.Pack(good, good+"^{tree}", live)},
		"a pack without the commit":   {strings.Repeat("a", 40), pack},
		"a commit that is no commit":  {blob, []byte(c.Input(strings.NewReader(blob+"\n"), "pack-objects", "--stdout", "--quiet"))},
		"a commit that is too large":  {big, c.Pack(big, live)},
		"too many files":              {many, c.Pack(many, live)},
		"a name that is no commit id": {"main", pack},
	} {
		if r, err := push(p.commit, p.pack); !decided(r, err) {
			t.Errorf("%s = %v, %v, which the daemon pushes again", name, r, err)
		} else if err == nil && (len(r.GetLines()) == 0 || slices.Contains(r.GetLines(), "")) {
			t.Errorf("%s has no line the agent can act on: %v", name, r)
		}
	}
	if v := e.live(); v.CommitID != live {
		t.Fatalf("%s is live", v.CommitID)
	}

	if _, err := e.ctl.DeleteAgent(e.ctx, e.agent, ids.New("evt"), developer); err != nil {
		t.Fatal(err)
	}
	if r, err := push(good, pack); !decided(r, err) {
		t.Errorf("a push of a deleted agent = %v, %v", r, err)
	}
	e.agent = ids.New("agt")
	if r, err := push(good, pack); !decided(r, err) {
		t.Errorf("a push of an unknown agent = %v, %v", r, err)
	}
}

func noise(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestWhatPushingAgainMayChangeIsNotDecided(t *testing.T) {
	e := newEnv(t)
	live := e.create(nil)
	c := e.clone()
	c.Write("paddock.yaml", "instructions: AGENTS.md\nconfig:\n  model: claude-opus-5-6\n")
	head := c.Commit("Use another model")
	pack := c.Pack(head, "origin/main")
	push := func(ctx context.Context) (*linkv1.PushCommitResponse, error) {
		return e.svc.Push(ctx, e.agent, &linkv1.PushCommit{Commit: head}, bytes.NewReader(pack))
	}
	undecided := func(name string, ctx context.Context) {
		t.Helper()
		if r, err := push(ctx); err == nil || decided(r, err) {
			t.Errorf("%s = %v, %v, which the daemon takes for a decision", name, r, err)
		}
		if v := e.live(); v.CommitID != live.CommitID {
			t.Errorf("%s: %s is live", name, v.CommitID)
		}
	}
	e.api.down = status.Error(codes.InvalidArgument, "the api is an older one")
	undecided("an api that does not answer", e.ctx)
	e.api.down = nil
	stopping, stop := context.WithCancel(e.ctx)
	stop()
	undecided("a gateway that stops", stopping)
	e.exec(`CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'the database is gone'; END $$`)
	e.exec(`CREATE CONSTRAINT TRIGGER broken AFTER INSERT ON gw_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION broken()`)
	undecided("a transaction that fails at its end", e.ctx)
	if n := e.count(`SELECT count(*) FROM gw_agent_commits WHERE agent_id = $1`, e.agent); n != 1 {
		t.Errorf("%d versions are stored after failures", n)
	}
	if events := e.log("agent.commit.accepted", "agent.commit.rejected"); len(events) != 1 {
		t.Errorf("the log has %v after failures", events)
	}
	e.exec(`DROP TRIGGER broken ON gw_events`)
	if r, err := push(e.ctx); err != nil || !r.GetLive() {
		t.Errorf("the push after the failures = %v %v", r, err)
	}
}

func TestTheAgentAndTheDeveloperCommitAtOnce(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	other := e.instance()
	want := map[string]string{}
	for i := range 6 {
		c := e.clone()
		mine, theirs := fmt.Sprintf("agent-%d.md", i), fmt.Sprintf("developer-%d.md", i)
		c.Write(mine, "from the agent\n")
		c.Commit("From the agent")
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := other.Commit(e.ctx, commitOf(e, "From the developer", files{theirs: "from the developer\n"})); err != nil {
				t.Errorf("the developer's commit: %v", err)
			}
		})
		r, err := e.push(c)
		wg.Wait()
		switch {
		case err != nil:
			t.Fatalf("the agent's commit: %v", err)
		case r.GetLive():
			want[mine] = "from the agent\n"
		default:
			same(t, "the refusal", r.GetLines(), []string{behind(e.live())})
			c.Fetch()
			c.Git("merge", "--quiet", "--no-edit", "origin/main")
			e.pushed(c)
			want[mine] = "from the agent\n"
		}
		want[theirs] = "from the developer\n"
	}
	for _, path := range slices.Sorted(maps.Keys(want)) {
		if got := e.read(path); got != want[path] {
			t.Errorf("%s has %q, want %q", path, got, want[path])
		}
	}
	previous := ""
	for _, v := range slices.Backward(e.versions()) {
		if v.Previous != previous {
			t.Errorf("%s follows %q, want %q", v.CommitID, v.Previous, previous)
		}
		previous = v.CommitID
	}
}

func TestAPushOpensAndClosesEntries(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	c.Write("paddock.yaml", "harness: claude-code\ninstructions: AGENTS.md\ninbox:\n  github: inbox/github.ts\n")
	c.Write("inbox/github.ts", "export default () => {}\n")
	c.Commit("Handle GitHub events")
	r := e.pushed(c, loaded(inboxtest.Webhook("github", "d1")))
	same(t, "lines", r.GetLines(), []string{"inbox github: " + e.url("github"), "harness: new conversations use claude-code"})
	events := e.log("agent.commit.accepted", "agent.inbox.opened")
	accepted, opened := events[len(events)-2], events[len(events)-1]
	if opened.Type != "agent.inbox.opened" || opened.Cause != accepted.ID || opened.Actor != "agent" || opened.Data["name"] != "github" || opened.Data["commit"] != accepted.Data["commit"] {
		t.Errorf("after %+v the log has %+v", accepted, opened)
	}
	live, err := e.svc.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil || len(live.GetLive().GetInbox()) != 1 || live.GetLive().GetInbox()[0].GetUrl() != e.url("github") {
		t.Errorf("the daemon is told %v, %v", live, err)
	}

	c.Fetch()
	c.Write("paddock.yaml", "harness: claude-code\ninstructions: AGENTS.md\n")
	c.Commit("Pause GitHub")
	r = e.pushed(c, loaded())
	same(t, "lines of closing", r.GetLines(), []string{"inbox github: closed. Listing it again within 30 days brings back its address"})
	if events := e.log("agent.inbox.closed"); len(events) != 1 {
		t.Errorf("the log has %v, want one agent.inbox.closed", events)
	}
	if v := e.live(); v.Author != directory.ByAgent {
		t.Errorf("the author is %s", v.Author)
	}
}

func TestAFailureThatGitCommitPrintedIsNotToldAgain(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	e.sandbox.load = func(*linkv1.CheckCommit) *linkv1.LoadedEntries {
		return &linkv1.LoadedEntries{Entries: []*linkv1.LoadedEntry{inboxtest.Webhook("github", ids.New("evt"))}}
	}
	e.develop("Handle GitHub events", files{"paddock.yaml": github, "inbox/github.ts": "throw 1\n"})
	handled := e.serve(&atomic.Bool{})
	told := func(runs int64) int {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); handled.Load() < runs; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d functions ran, want %d", handled.Load(), runs)
			}
		}
		if err := e.inbox.Tell(e.ctx); err != nil {
			t.Fatal(err)
		}
		return len(e.log("message.queued"))
	}
	e.inbox.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(e.ctx, http.MethodPost, strings.TrimPrefix(e.url("github"), publicURL), strings.NewReader("{}")))
	if got := told(1); got != 1 {
		t.Fatalf("after an event failed the agent has %d messages, want one", got)
	}
	c := e.clone()
	c.Write("inbox/github.ts", "throw 2\n")
	c.Commit("Try to repair it")
	e.pushed(c, loaded(inboxtest.Webhook("github", "dx")))
	if got := told(2); got != 1 {
		t.Errorf("what the agent's own commit printed is told as well: %d messages", got)
	}
	e.develop("Repair it", files{"inbox/github.ts": "throw 3\n"})
	if got := told(3); got != 2 {
		t.Errorf("after the developer's commit failed as well the agent has %d messages, want two", got)
	}
}

func TestThePacksOfAPushReachTheNextSandbox(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	c := e.clone()
	c.Write("AGENTS.md", "Answer in Spanish.\n")
	head := c.Commit("Answer in Spanish")
	e.pushed(c)
	e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	next := directorytest.NewClone(t, e.db.Pool, e.agent)
	if got := next.Git("rev-parse", "origin/main~1"); got != head {
		t.Errorf("the next sandbox has %s before the live version, want %s", got, head)
	}
}
