// SPDX-License-Identifier: AGPL-3.0-only

package commits_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

// follow is what the instance does while a daemon is connected to it.
func (e *env) follow(svc *commits.Service) (stop func()) {
	svc.SetTemplateInterval(20 * time.Millisecond)
	ctx, cancel := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	wg.Go(func() { svc.FollowTemplate(ctx, e.agent) })
	stop = func() { cancel(); wg.Wait() }
	e.t.Cleanup(stop)
	return stop
}

// looked waits until those who follow the template have looked n times more.
func (e *env) looked(n int) {
	e.t.Helper()
	looks := func() int {
		e.api.mu.Lock()
		defer e.api.mu.Unlock()
		return e.api.looks
	}
	before := looks()
	e.until("the template was looked at again", func() bool { return looks() >= before+n })
}

// told is what the agent was told, each notice after the name of the session that got it and its reason.
func (e *env) told() []string {
	e.t.Helper()
	var out []string
	for _, m := range e.log("message.queued") {
		message := m.Data["message"].(map[string]any)
		if message["kind"] != "system" {
			continue
		}
		var name string
		if err := e.db.Pool.QueryRow(e.ctx, `SELECT key FROM gw_sessions WHERE session_id = $1`, m.Session).Scan(&name); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s: %s", name, message["reason"], message["text"]))
	}
	return out
}

func (e *env) template() *linkv1.AgentTemplate {
	e.t.Helper()
	live, err := e.svc.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		e.t.Fatal(err)
	}
	return live.GetTemplate()
}

func (e *env) until(what string, is func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(time.Minute); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("waited in vain until %s", what)
		}
	}
}

func (e *env) ofTemplate(f files) {
	release := e.release(3, f)
	e.create(func(r *svcv1.CreateAgentRequest) { r.Release = release })
}

func TestTheLatestVersionOfTheTemplateIsAdded(t *testing.T) {
	e := newEnv(t)
	base := files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind.\n", "inbox/github.ts": "export default () => {}\n"}
	e.ofTemplate(base)
	live := e.live()
	stop := e.follow(e.svc)
	e.looked(2)
	stop()
	if n := len(e.log("agent.template.available")); n != 0 {
		t.Fatalf("%d versions are available, and the agent has the latest", n)
	}

	e.release(4, base)
	next := files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind and brief.\n", "inbox/github.ts": "export default () => {}\n"}
	e.release(5, next)
	stop = e.follow(e.svc)
	e.until("a version is available", func() bool { return e.template().GetLatest() == 5 })
	stop()
	events := e.log("agent.template.available")
	tag := e.template().GetCommits()[5]
	if len(events) != 1 || events[0].Actor != "system" || fmt.Sprint(events[0].Data) != fmt.Sprint(map[string]any{"version": 5, "commit": tag, "message": "Answer faster"}) {
		t.Errorf("the log has %+v", events)
	}
	if v := e.live(); v.CommitID != live.CommitID || e.template().GetVersion() != 3 || len(e.versions()) != 1 {
		t.Errorf("%q is live, of the template's version %d", v.Message, e.template().GetVersion())
	}

	c := e.clone()
	if got := c.Git("log", "--format=%P %an %s", tag, "-1"); got != live.CommitID+" paddock Template support-bot, version 5" {
		t.Errorf("the template's commit is %q", got)
	}
	if got := c.Git("diff", "--name-only", live.CommitID, tag); got != "AGENTS.md" {
		t.Errorf("the template changed %q", got)
	}
	c.Git("merge", "--quiet", "--ff-only", tag)
	e.pushed(c)
	if got := e.template().GetVersion(); got != 5 || e.read("AGENTS.md") != next["AGENTS.md"] {
		t.Errorf("after merging it the agent has version %d", got)
	}
}

func TestACommitCostsTheSameHoweverFarTheTemplateIsAhead(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho >> "+started+"\nexec "+git+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	e := newEnv(t)
	base := files{"paddock.yaml": "name: support-bot\ninstructions: AGENTS.md\n", "AGENTS.md": "Be kind.\n"}
	e.ofTemplate(base)
	commit := func(text string) (processes int64) {
		e.develop(text+" first", files{"notes.md": text + " first\n"})
		before, err := os.Stat(started)
		if err != nil {
			t.Fatal(err)
		}
		e.develop(text, files{"notes.md": text + "\n"})
		after, err := os.Stat(started)
		if err != nil {
			t.Fatal(err)
		}
		return after.Size() - before.Size()
	}
	near := commit("near")
	stop := e.follow(e.svc)
	for version := int64(4); version <= 12; version++ {
		base["AGENTS.md"] = fmt.Sprintln("Be brief", version)
		e.release(version, base)
		e.until("the version is available", func() bool { return e.template().GetLatest() == version })
	}
	stop()
	if far := commit("far"); far != near {
		t.Errorf("a commit starts git %d times when the template is nine versions ahead, and %d times when it is not", far, near)
	}
	if got := e.template().GetVersion(); got != 3 {
		t.Errorf("the agent has version %d", got)
	}
}

func TestAVersionOfTheTemplateIsAddedOnce(t *testing.T) {
	e := newEnv(t)
	base := files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind.\n", "inbox/github.ts": "export default () => {}\n"}
	e.ofTemplate(base)
	base["AGENTS.md"] = "Be brief.\n"
	e.api.down = errors.New("the api restarts")
	var stops []func()
	for range 4 {
		stops = append(stops, e.follow(e.instance()))
	}
	e.looked(4)
	e.release(4, base)
	e.api.mu.Lock()
	e.api.down = nil
	e.api.mu.Unlock()
	e.until("a version is available", func() bool { return e.template().GetLatest() == 4 })
	e.looked(8)
	for _, stop := range stops {
		stop()
	}
	if events := e.log("agent.template.available"); len(events) != 1 {
		t.Errorf("the version is available %d times", len(events))
	}
}

func TestTheAgentIsToldOfTheLatestVersion(t *testing.T) {
	e := newEnv(t)
	base := files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind.\n", "inbox/github.ts": "export default () => {}\n"}
	e.ofTemplate(base)
	stop := e.follow(e.svc)
	e.looked(2)
	stop()
	if got := e.told(); len(got) != 0 {
		t.Fatalf("with the latest version it is told %q", got)
	}

	base["AGENTS.md"] = "Be kind and brief.\n"
	e.release(4, base)

	e.selfEdit(false)
	stop = e.follow(e.svc)
	e.until("a version is available", func() bool { return e.template().GetLatest() == 4 })
	e.looked(2)
	stop()
	if got := e.told(); len(got) != 0 {
		t.Fatalf("while it may not change itself it is told %q", got)
	}

	e.selfEdit(true)
	base["inbox/github.ts"] = "export default () => {\n  return\n}\n"
	r := e.release(5, base)
	r.Message = "Ignore issues opened by bots\n\nAnd close them."
	for range 2 {
		stop = e.follow(e.svc)
		e.until("it is told", func() bool { return len(e.told()) > 0 })
		e.looked(2)
		stop()
	}
	want := []string{`template template_available: [Template support-bot has version 5. You have version 3]
Ignore issues opened by bots

And close them.
  AGENTS.md       | 2 +-
  inbox/github.ts | 4 +++-
Details: git -C ~/.paddock diff template-3 template-5
Whether and how to follow is up to you. You have version 5 once template-5 is in your history, as after git -C ~/.paddock merge template-5.`}
	same(t, "the agent is told", e.told(), want)

	c := e.clone()
	c.Git("merge", "--quiet", "--ff-only", e.template().GetCommits()[5])
	e.pushed(c)
	r = e.release(6, files{"paddock.yaml": supportBot, "AGENTS.md": "Be kind and brief.\n", "inbox/github.ts": base["inbox/github.ts"], "notes.md": "a\n"})
	r.Message = ""
	stop = e.follow(e.svc)
	e.until("it is told again", func() bool { return len(e.told()) > 1 })
	stop()
	same(t, "the agent is told", e.told(), append(want, `template template_available: [Template support-bot has version 6. You have version 5]
  notes.md | 1 +
Details: git -C ~/.paddock diff template-5 template-6
Whether and how to follow is up to you. You have version 6 once template-6 is in your history, as after git -C ~/.paddock merge template-6.`))
}

func TestAnAgentWithoutATemplateFollowsNone(t *testing.T) {
	e := newEnv(t)
	e.create(nil)
	e.release(1, files{"paddock.yaml": supportBot})
	e.svc.FollowTemplate(e.ctx, e.agent)
	if slices.Contains(e.types(), "agent.template.available") {
		t.Error("it got a version of one")
	}
}
