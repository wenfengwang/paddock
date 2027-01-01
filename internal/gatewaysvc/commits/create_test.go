// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox/inboxtest"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func (e *env) types() []string {
	e.t.Helper()
	var out []string
	for _, l := range e.log() {
		out = append(out, l.Type)
	}
	return out
}

func TestAnAgentWithoutATemplate(t *testing.T) {
	e := newEnv(t)
	v := e.create(nil)
	if v.Author != "paddock" || v.Message != "An agent without a template" || v.Previous != "" || v.TemplateVersion != 0 || v.Number != 1 {
		t.Errorf("the first version is %+v", v)
	}
	same(t, "files", v.Files, []string{"AGENTS.md", "paddock.yaml"})
	if e.read("AGENTS.md") != "" || e.read("paddock.yaml") != "instructions: AGENTS.md\n" {
		t.Errorf("the files have %q and %q", e.read("AGENTS.md"), e.read("paddock.yaml"))
	}
	same(t, "the log", e.types(), []string{"agent.lifecycle.created", "agent.commit.accepted"})
	if l := e.log("agent.commit.accepted")[0]; l.Actor != "system" {
		t.Errorf("the first commit is by %s", l.Actor)
	}
	if len(e.sandbox.wakes) != 0 || e.api.questions() != 0 {
		t.Errorf("creating the agent asked for %v and the api %d times", e.sandbox.wakes, e.api.questions())
	}
}

func TestCreatingWithAConfigIsASecondCommit(t *testing.T) {
	e := newEnv(t)
	v := e.create(func(r *svcv1.CreateAgentRequest) {
		r.Config = config(t, `{"model":"claude-opus-5-6","mcpServers":{"docs":{"kind":"http","url":"https://mcp.example.com"}}}`)
		r.SelfEdit = proto.Bool(false)
	})
	versions := e.versions()
	if len(versions) != 2 || v.Author != "developer" || v.Previous != versions[1].CommitID || versions[1].Author != "paddock" || v.Message != "Change mcp_servers docs, model" {
		t.Errorf("the versions are %+v and %+v", v, versions)
	}
	if c := v.Definition.Config; c.GetModel() != "claude-opus-5-6" || len(c.GetMcpServers()) != 1 {
		t.Errorf("the live version has the config %v", c)
	}
	same(t, "the log", e.types(), []string{"agent.lifecycle.created", "agent.commit.accepted", "agent.commit.accepted"})
	if l := e.log("agent.commit.accepted"); l[0].Actor != "system" || l[1].Actor != "user" {
		t.Errorf("the commits are by %s and %s", l[0].Actor, l[1].Actor)
	}
	if e.count(`SELECT count(*) FROM gw_agent_directory WHERE agent_id = $1 AND NOT self_edit`, e.agent) != 1 {
		t.Error("the switch is on")
	}

	bad := newEnv(t)
	var invalid *apierror.Error
	if _, err := bad.svc.CreateAgent(bad.ctx, bad.request(func(r *svcv1.CreateAgentRequest) {
		r.Config = config(t, `{"plugins":{"no name":{"source":null}}}`)
	})); !errors.As(err, &invalid) || invalid.Details.GetField() != "config.plugins.no name" {
		t.Errorf("an entry that cannot have its name: %v", err)
	}
	if _, err := bad.svc.CreateAgent(bad.ctx, bad.request(func(r *svcv1.CreateAgentRequest) {
		r.Config = config(t, `{"plugins":{"none":{"enabled":false}}}`)
	})); !errors.As(err, &invalid) || invalid.Status != 404 {
		t.Errorf("an entry the template does not have: %v", err)
	}
	if n := bad.count(`SELECT count(*) FROM gw_agent_commits`); n != 0 {
		t.Errorf("refused creations left %d commits", n)
	}
}

func TestARetriedCreationIsOneAgent(t *testing.T) {
	e := newEnv(t)
	r := e.request(nil)
	first, err := e.svc.CreateAgent(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	e.develop("Be brief", files{"AGENTS.md": "Be brief.\n"})
	e.svc = e.instance()
	if again, err := e.svc.CreateAgent(e.ctx, r); err != nil || again.GetSeq() != first.GetSeq() || len(e.versions()) != 2 {
		t.Errorf("the retried creation answers %v, %v, want seq %d", again, err, first.GetSeq())
	}
}

const supportBot = `name: support-bot
harness: claude-code
instructions: AGENTS.md
config:
  model: claude-opus-5-6
inbox:
  github: inbox/github.ts
`

func TestAnAgentOfATemplate(t *testing.T) {
	e := newEnv(t)
	release := e.release(7, files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind.\n", "inbox/github.ts": "export default () => {}\n", "notes/faq.md": "faq\n"})
	from := func(r *svcv1.CreateAgentRequest) { r.Release = release }
	v := e.create(from)
	if v.Author != "paddock" || v.TemplateVersion != 7 || v.Message != "Template support-bot, version 7\n\nAnswer faster" || v.Definition.Harness != "claude-code" {
		t.Errorf("the first version is %+v", v)
	}
	if e.read("notes/faq.md") != "faq\n" {
		t.Errorf("notes/faq.md has %q", e.read("notes/faq.md"))
	}
	live, err := e.svc.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		t.Fatal(err)
	}
	if got := live.GetTemplate(); got.GetName() != "support-bot" || got.GetVersion() != 7 || got.GetLatest() != 7 || got.GetCommits()[7] != v.CommitID {
		t.Errorf("the daemon is told of the template %v", got)
	}
	same(t, "the log", e.types(), []string{"agent.lifecycle.created", "agent.commit.accepted"})
	same(t, "wakes", e.sandbox.wakes, []string{"inbox"})
	if n := e.sandbox.loads(); n != 0 || e.url("github") == "" {
		t.Errorf("creating the agent loaded its function %d times", n)
	}

	other := *e
	other.agent = ids.New("agt")
	configured := other.create(func(r *svcv1.CreateAgentRequest) {
		from(r)
		r.Config = config(t, `{"model":"claude-haiku-5-5"}`)
	})
	if configured.Previous != v.CommitID || configured.TemplateVersion != 7 || configured.Definition.Config.GetModel() != "claude-haiku-5-5" {
		t.Errorf("another agent of the template has %+v on %s, want %s", configured, configured.Previous, v.CommitID)
	}
	if other.url("github") == e.url("github") {
		t.Error("two agents have the same address")
	}

	third := *e
	third.agent = ids.New("agt")
	lost := &svcv1.TemplateRelease{Name: "support-bot", Version: 8, Digest: "sha256:none", CreatedAt: release.CreatedAt}
	if _, err := third.svc.CreateAgent(e.ctx, third.request(func(r *svcv1.CreateAgentRequest) { r.Release = lost })); err == nil {
		t.Error("an agent was made of a bundle no one has")
	}
	if n := third.count(`SELECT count(*) FROM gw_agent_directory WHERE agent_id = $1`, third.agent); n != 0 {
		t.Error("the failed creation left a directory")
	}
}

func TestWhatIsPublishedMakesAnAgent(t *testing.T) {
	const skill = "---\nname: triage\n---\nSort the issues.\n"
	for name, dir := range map[string]struct{ files, links files }{
		"the instructions are a link": {
			files{"paddock.yaml": "name: bot\nharness: pi\ninstructions: CLAUDE.md\n", "AGENTS.md": "Be kind.\n"}, files{"CLAUDE.md": "AGENTS.md"}},
		"a skill is behind a link": {
			files{"paddock.yaml": "name: bot\nharness: pi\nconfig:\n  skills:\n    - {name: triage, path: .claude/skills/triage}\n", "skills/triage/SKILL.md": skill}, files{".claude/skills": "../skills"}},
		"a function imports a skill": {
			files{"paddock.yaml": "name: bot\nharness: pi\ninbox:\n  github: inbox/github.ts\n", "skills/triage/SKILL.md": skill,
				"inbox/github.ts": "import text from \"../skills/triage/SKILL.md\";\nexport default () => text;\n"}, nil},
		"a function imports the instructions of others": {
			files{"paddock.yaml": "name: bot\nharness: pi\ninstructions: ABOUT.md\ninbox:\n  github: inbox/github.ts\n", "ABOUT.md": "Be kind.\n", "AGENTS.md": "For others.\n",
				"inbox/github.ts": "import text from \"../AGENTS.md\";\nexport default () => text;\n"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			write := func(root string) {
				t.Helper()
				for path, content := range dir.files {
					err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755)
					if err := errors.Join(err, os.WriteFile(filepath.Join(root, path), []byte(content), 0o644)); err != nil {
						t.Fatal(err)
					}
				}
				for path, to := range dir.links {
					err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755)
					if err := errors.Join(err, os.Symlink(to, filepath.Join(root, path))); err != nil {
						t.Fatal(err)
					}
				}
			}
			root := t.TempDir()
			write(root)
			tree, err := agentdir.Dir(root)
			if err != nil {
				t.Fatal(err)
			}
			d, unread, err := agentdir.Read(tree)
			if err != nil {
				t.Fatal(err)
			}
			if problems, err := agentdir.CheckTemplate(tree, d); len(unread)+len(problems) > 0 || err != nil {
				t.Fatalf("it cannot be published: %v %v %v", unread, problems, err)
			}
			release := e.publish(3, tree)
			e.create(func(r *svcv1.CreateAgentRequest) { r.Release = release })

			e.agent = ids.New("agt")
			e.create(nil)
			c := e.clone()
			c.Git("rm", "--quiet", "AGENTS.md")
			write(c.Dir)
			c.Commit("Do as the template does")
			var entries []*linkv1.LoadedEntry
			for entry, file := range d.Inbox {
				m, problems, err := agentdir.Bundle(tree, file)
				if err != nil || m == nil {
					t.Fatalf("%v %v", problems, err)
				}
				loaded := inboxtest.Webhook(entry, m.Digest)
				loaded.Inputs = m.Inputs
				entries = append(entries, loaded)
			}
			e.pushed(c, loaded(entries...))
		})
	}
}

func TestTheVersionsOfAnAgentAreListedNewestFirst(t *testing.T) {
	e := newEnv(t)
	first := e.create(nil)
	second := e.develop("Take notes", files{"notes.md": "a\n"})
	third := e.develop("More notes", files{"notes.md": "a\nb\n"})
	var got []string
	for before := int64(0); ; {
		list, err := e.svc.List(e.ctx, e.agent, before, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) == 0 {
			break
		}
		for _, v := range list {
			got, before = append(got, v.CommitID), v.Number
		}
	}
	if !slices.Equal(got, []string{third.CommitID, second.CommitID, first.CommitID}) {
		t.Errorf("the versions are %v", got)
	}
}
