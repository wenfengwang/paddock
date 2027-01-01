// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestTheAgentAndTheDeveloperCommitInTurn(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "", "paddock.yaml": "instructions: AGENTS.md\n"})
	second := g.develop("agt_1", "Answer in Spanish", map[string]string{"AGENTS.md": "Answer in Spanish.\n"})
	s := g.sandbox("agt_1")
	s.Write("inbox/github.ts", "export default () => {}\n")
	s.Write("AGENTS.md", "Answer in Spanish and be brief.\n")
	s.Commit("Handle GitHub events")
	third, err := s.push()
	if err != nil {
		t.Fatal(err)
	}

	if want := map[string]string{"AGENTS.md": "Answer in Spanish and be brief.\n", "paddock.yaml": "instructions: AGENTS.md\n", "inbox/github.ts": "export default () => {}\n"}; !maps.Equal(g.read(g.cache, "agt_1", ""), want) {
		t.Errorf("live files = %v, want %v", g.read(g.cache, "agt_1", ""), want)
	}
	if got := g.read(g.cache, "agt_1", second.CommitID)["AGENTS.md"]; got != "Answer in Spanish.\n" {
		t.Errorf("AGENTS.md of the version before = %q", got)
	}
	list, err := directory.List(t.Context(), g.db.Pool, "agt_1", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		commit, previous, message, author, status string
		files                                     string
	}
	var rows []row
	for _, v := range list {
		rows = append(rows, row{v.CommitID, v.Previous, v.Message, v.Author, v.Status, strings.Join(v.Files, " ")})
	}
	want := []row{
		{third.CommitID, second.CommitID, "Handle GitHub events", "agent", "live", "AGENTS.md inbox/github.ts"},
		{second.CommitID, first.CommitID, "Answer in Spanish", "developer", "replaced", "AGENTS.md"},
		{first.CommitID, "", "A new agent", "paddock", "replaced", "AGENTS.md paddock.yaml"},
	}
	if !slices.Equal(rows, want) {
		t.Errorf("commits:\n%v\nwant\n%v", rows, want)
	}
	older, err := directory.List(t.Context(), g.db.Pool, "agt_1", list[0].Number, 1)
	if err != nil || len(older) != 1 || older[0].CommitID != second.CommitID {
		t.Errorf("the page after %s = %v, %v", third.CommitID, older, err)
	}
	if state, err := g.state("agt_1"); err != nil || state.LiveCommit != third.CommitID || state.GoodCommit != first.CommitID || !state.SelfEdit {
		t.Errorf("state = %+v, %v", state, err)
	}
}

func (g *gateway) state(agentID string) (*directory.State, error) {
	var state *directory.State
	err := g.cache.Do(g.t.Context(), agentID, func(r *directory.Repo) error {
		state = r.State
		return nil
	})
	return state, err
}

func TestSeveralCommitsOfAPushAreOneVersion(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("notes.md", "a\n")
	middle := s.Commit("Take notes")
	s.Write("AGENTS.md", "two\n")
	last := s.Commit("Change the instructions\n\nThey were too short.")
	v, err := s.push()
	if err != nil {
		t.Fatal(err)
	}
	if v.CommitID != last || v.Previous != first.CommitID || v.Message != "Change the instructions\n\nThey were too short." || !slices.Equal(v.Files, []string{"AGENTS.md", "notes.md"}) {
		t.Errorf("version = %+v", v)
	}
	if _, err := directory.Find(t.Context(), g.db.Pool, "agt_1", middle); !errors.Is(err, directory.ErrNotFound) {
		t.Errorf("the commit under it: err = %v, want not found", err)
	}
	if got := g.read(g.cache, "agt_1", middle)["AGENTS.md"]; got != "one\n" {
		t.Errorf("the commit under it holds %q", got)
	}
}

func TestOneOfTwoCommitsMadeAtOnceIsLive(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n", "paddock.yaml": "instructions: AGENTS.md\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "from the agent\n")
	s.Commit("From the agent")

	other, _ := g.instance()
	made := make(chan struct{})
	taken := make(chan error, 1)
	go func() {
		<-made
		_, err := s.push()
		taken <- err
	}()
	waited := false
	_, err := g.commit(other, "agt_1", directory.ByDeveloper, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		c, err := edit(directory.ByDeveloper, "From the developer", map[string]string{"paddock.yaml": "instructions: AGENTS.md\nname: ada\n"})(ctx, r)
		if !waited {
			waited = true
			close(made)
			if err := <-taken; err != nil {
				t.Errorf("the agent's push: %v", err)
			}
		}
		return c, err
	})
	if !errors.Is(err, directory.ErrStale) {
		t.Fatalf("the developer's commit: err = %v, want stale", err)
	}
	if got := g.live("agt_1").Message; got != "From the agent" {
		t.Fatalf("live = %q", got)
	}
	g.must(g.commit(other, "agt_1", directory.ByDeveloper, edit(directory.ByDeveloper, "From the developer", map[string]string{"paddock.yaml": "instructions: AGENTS.md\nname: ada\n"})))
	if want := map[string]string{"AGENTS.md": "from the agent\n", "paddock.yaml": "instructions: AGENTS.md\nname: ada\n"}; !maps.Equal(g.read(g.cache, "agt_1", ""), want) {
		t.Errorf("live files = %v, want both changes", g.read(g.cache, "agt_1", ""))
	}
	s.Write("AGENTS.md", "again\n")
	s.Commit("Behind")
	if _, err := s.push(); !errors.Is(err, errBehind) {
		t.Errorf("a push that is behind: err = %v", err)
	}
	s.Fetch()
	s.Git("merge", "--quiet", "--no-edit", "origin/main")
	if _, err := s.push(); err != nil {
		t.Errorf("the push after a merge: %v", err)
	}
}

func TestAVersionIsProvedWhileACommitIsMade(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	second := g.develop("agt_1", "Two", map[string]string{"AGENTS.md": "two\n"})
	prove := func(live string, commits ...string) error {
		return pgx.BeginFunc(t.Context(), g.db.Pool, func(tx pgx.Tx) error { return directory.Prove(t.Context(), tx, "agt_1", live, commits) })
	}
	third := func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		return edit(directory.ByDeveloper, "Three", map[string]string{"notes.md": "a\n"})(ctx, r)
	}
	if _, err := g.commit(g.cache, "agt_1", directory.ByDeveloper, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		c, err := third(ctx, r)
		return c, errors.Join(err, prove(second.CommitID, second.CommitID))
	}); !errors.Is(err, directory.ErrStale) {
		t.Fatalf("a commit that was compared with the good version before: err = %v, want stale", err)
	}
	live := g.must(g.commit(g.cache, "agt_1", directory.ByDeveloper, third))
	if err := prove(second.CommitID, first.CommitID, second.CommitID); !errors.Is(err, directory.ErrStale) {
		t.Fatalf("a proof that has not seen the live version: err = %v, want stale", err)
	}
	good := func(want string) {
		t.Helper()
		if s, err := directory.ReadState(t.Context(), g.db.Pool, "agt_1"); err != nil || s.GoodCommit != want {
			t.Errorf("the last good version is %s, want %s: %v", s.GoodCommit, want, err)
		}
	}
	good(second.CommitID)
	if err := prove(live.CommitID, first.CommitID); err != nil {
		t.Fatal(err)
	}
	good(second.CommitID)
	if err := prove(live.CommitID, live.CommitID); err != nil {
		t.Fatal(err)
	}
	good(live.CommitID)
}

func TestARepeatedPushFindsItsAnswer(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "two\n")
	id := s.Commit("Two")
	if _, err := s.push(); err != nil {
		t.Fatal(err)
	}
	g.develop("agt_1", "Three", map[string]string{"AGENTS.md": "three\n"})
	v, err := directory.Find(t.Context(), g.db.Pool, "agt_1", id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != directory.StatusReplaced || !v.Answer.GetLive() || len(v.Answer.GetLines()) != 1 {
		t.Errorf("version = %+v", v)
	}
}

func TestACommitIsNamedByItsFirstCharacters(t *testing.T) {
	g := newGateway(t)
	v := g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	g.create("agt_2", map[string]string{"AGENTS.md": "one\n"})
	for name, want := range map[string]error{
		v.CommitID:              nil,
		v.CommitID[:7]:          nil,
		v.CommitID[:6]:          directory.ErrNotFound,
		"0000000":               directory.ErrNotFound,
		v.CommitID[:7] + "%":    directory.ErrNotFound,
		"%%%%%%%":               directory.ErrNotFound,
		v.CommitID + v.CommitID: directory.ErrNotFound,
		strings.Repeat("z", 7):  directory.ErrNotFound,
	} {
		got, err := directory.Find(t.Context(), g.db.Pool, "agt_1", name)
		if !errors.Is(err, want) || want == nil && got.CommitID != v.CommitID {
			t.Errorf("Find(%q) = %v, %v, want %v", name, got, err, want)
		}
	}
	if _, err := g.db.Pool.Exec(t.Context(), `INSERT INTO gw_agent_commits SELECT agent_id, number + 1, left(commit_id, 7) || repeat('0', 33), previous, message, author, session_id, files, 'replaced', proved, accepted_at, template_version, definition, digests, answer FROM gw_agent_commits WHERE agent_id = 'agt_1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := directory.Find(t.Context(), g.db.Pool, "agt_1", v.CommitID[:7]); !errors.Is(err, directory.ErrAmbiguous) {
		t.Errorf("a name of two commits: err = %v", err)
	}
}

func TestNothingIsKeptBeforeItIsAccepted(t *testing.T) {
	g := newGateway(t)
	first := g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "two\n")
	id := s.Commit("Two")
	pack := s.Pack(id, "origin/main")
	stop := errors.New("the process dies")
	_, err := g.commit(g.cache, "agt_1", directory.ByAgent, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		c, err := g.taking(id, bytes.NewReader(pack))(ctx, r)
		if err != nil {
			return nil, err
		}
		if _, err := r.Pack(ctx, c.ID); err != nil {
			return nil, err
		}
		return nil, stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if got := g.live("agt_1").CommitID; got != first.CommitID {
		t.Errorf("live = %s, want %s", got, first.CommitID)
	}
	err = g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		_, err := r.Commit(t.Context(), id)
		return err
	})
	if err == nil {
		t.Error("the commit that was not accepted is in the repository")
	}
	if _, err := s.push(); err != nil {
		t.Errorf("the same push again: %v", err)
	}
}

func TestADefinitionIsReadAsItWasStored(t *testing.T) {
	g := newGateway(t)
	want := &linkv1.Definition{
		Name: "support-bot", Description: "Answers <b>customers</b>\x00", Harness: "claude-code", Instructions: "AGENTS.md", Setup: "setup.sh",
		Config: &corev1.Config{
			Model: proto.String("claude-opus-5-6"), Rules: &corev1.Rules{Allow: []string{"Bash(ls:*)"}}, Env: map[string]string{"LEVEL": "debug"},
			McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: "http", Url: "https://example.com/mcp", Headers: &corev1.StringMap{Values: map[string]string{"X-Team": "a"}}, Enabled: true}},
			Skills:     []*corev1.SkillConfig{{Name: "triage", Enabled: true}},
		},
		SkillPaths: map[string]string{"triage": "skills/triage"}, Secrets: []*linkv1.Secret{{Name: "STRIPE_KEY", Description: "for refunds"}},
		Inbox: map[string]string{"github": "inbox/github.ts"},
	}
	for fields, i := want.ProtoReflect().Descriptor().Fields(), 0; i < fields.Len(); i++ {
		if !want.ProtoReflect().Has(fields.Get(i)) {
			t.Fatalf("the test leaves %s empty", fields.Get(i).Name())
		}
	}
	for agent, d := range map[string]*linkv1.Definition{"agt_full": want, "agt_bare": {Config: &corev1.Config{}}} {
		directorytest.Accept(t, g.db.Pool, agent, d)
		if _, err := g.db.Pool.Exec(t.Context(), `UPDATE gw_agent_commits SET definition = definition || '{"outbox": []}' WHERE agent_id = $1`, agent); err != nil {
			t.Fatal(err)
		}
		live, err := directory.Live(t.Context(), g.db.Pool, agent)
		if err != nil {
			t.Fatal(err)
		}
		d.Description = strings.ReplaceAll(d.Description, "\x00", "\uFFFD")
		if !proto.Equal(live.Definition, d) {
			t.Errorf("%s: read %v, stored %v", agent, live.Definition, d)
		}
	}
}
