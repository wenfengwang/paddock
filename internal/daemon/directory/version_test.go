// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func withSkill(v *linkv1.Version) {
	v.Definition.Config = &corev1.Config{Skills: []*corev1.SkillConfig{{Name: "a", Enabled: true}}}
	v.Definition.SkillPaths = map[string]string{"a": "skills/a"}
	v.Definition.Instructions = "AGENTS.md"
	v.Definition.Setup = "bin/run"
}

func TestAVersionComesWithItsFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	e.gw.EditVersion(withSkill)
	var ready []string
	e.onUse = func(u *InUse) {
		out, _ := e.try(e.copy(""), "git", "rev-parse", "main")
		if _, err := os.Stat(e.copy("README.md")); err == nil && strings.TrimSpace(out) == u.Live.Commit {
			ready = append(ready, u.Live.Commit)
		}
	}
	e.boot()
	first := e.gw.LiveCommit()
	v := e.uses(first)
	if got := v.Config.GetSkills()[0].GetFiles(); len(got) != 1 || string(got["x.md"]) != "x\n" {
		t.Errorf("the skill's files are %q", got)
	}
	if v.Instructions != "Be brief.\n" || v.Setup != "bin/run" {
		t.Errorf("instructions %q, setup %q", v.Instructions, v.Setup)
	}
	if b, err := os.ReadFile(filepath.Join(v.Dir, v.Setup)); err != nil || string(b) != firstFiles["bin/run"] {
		t.Errorf("the setup script is %q, %v", b, err)
	}
	if !slices.Contains(ready, first) {
		t.Errorf("the version was in use before the working copy showed it")
	}
	if e.inUse.Load().Frame.GetLive().GetDefinition().GetConfig().GetSkills()[0].GetFiles() != nil {
		t.Error("the frame's own config was changed")
	}

	if e.inUse.Load().Good != nil {
		t.Errorf("%s is good before a session has run", e.inUse.Load().Good.Commit)
	}
	e.gw.SetGood(first)
	e.eventually("the first version is good", func() bool { u := e.inUse.Load(); return u.Good != nil && u.Good == u.Live })

	e.write("notes/rules.md", "Be kind.\n")
	e.as(func() error { return os.Remove(e.copy("AGENTS.md")) })
	e.as(func() error { return os.Symlink("notes/rules.md", e.copy("AGENTS.md")) })
	e.write("skills/a/x.md", "x2\n")
	e.commit("The rules are elsewhere")
	v = e.uses(e.id("HEAD"))
	if v.Instructions != "Be kind.\n" || string(v.Config.GetSkills()[0].GetFiles()["x.md"]) != "x2\n" || v.Message != "The rules are elsewhere" {
		t.Errorf("after the agent's commit: instructions %q, skill %q, message %q", v.Instructions, v.Config.GetSkills()[0].GetFiles(), v.Message)
	}
	good := e.inUse.Load().Good
	if good == nil || good.Commit != first || good.Instructions != "Be brief.\n" || string(good.Config.GetSkills()[0].GetFiles()["x.md"]) != "x\n" {
		t.Errorf("the last good version is %+v", good)
	}
}

func TestInstructionsStayInsideTheVersion(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	e.gw.EditVersion(withSkill)
	e.boot()
	e.created()
	first := e.gw.LiveCommit()
	e.uses(first)
	if err := os.WriteFile(e.state("secret"), []byte("not the agent's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"mkdir", "-p", "d1/d2"},
		{"ln", "-s", "../..", "d1/d2/y"},
		{"ln", "-s", "y/../../secret", "d1/d2/x"},
		{"ln", "-sf", "d1/d2/x", "AGENTS.md"},
	} {
		if out, err := e.try(e.copy(""), args...); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	if got := e.commit("Out of the directory"); len(got) != 1 || !strings.HasPrefix(got[0], "Live: ") {
		t.Fatalf("git commit printed %q", got)
	}
	e.eventually("the version cannot be used", func() bool { return e.failed.Load() != nil })
	f := e.failed.Load()
	if b, err := os.ReadFile(filepath.Join(e.dir.exports(), e.id("HEAD"), "AGENTS.md")); err != nil || string(b) != "not the agent's\n" {
		t.Errorf("the link leads to %q, %v", b, err)
	}
	if f.frame.GetLive().GetCommit() != e.id("HEAD") || !strings.Contains(f.err.Error(), "instructions") {
		t.Errorf("failed with %v for %s", f.err, f.frame.GetLive().GetCommit())
	}
	if got := e.inUse.Load().Live; got.Commit != first || got.Instructions != "Be brief.\n" {
		t.Errorf("in use is %s with the instructions %q", got.Commit, got.Instructions)
	}
}

func TestAVersionThatCannotBeUsedLeavesTheOneBefore(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	e.gw.EditVersion(withSkill)
	e.boot()
	first := e.uses(e.gw.LiveCommit())
	broken := e.gw.Commit("The instructions are gone", nil, "AGENTS.md")
	e.eventually("the version cannot be used", func() bool { return e.failed.Load() != nil })
	if f := e.failed.Load(); f.frame.GetLive().GetCommit() != broken || !strings.Contains(f.err.Error(), "the instructions") {
		t.Errorf("failed with %v for %s, want the instructions of %s", f.err, f.frame.GetLive().GetCommit(), broken)
	}
	if got := e.inUse.Load().Live.Commit; got != first.Commit {
		t.Errorf("in use is %s, want %s", got, first.Commit)
	}
	e.uses(e.gw.Commit("The instructions are back", map[string]string{"AGENTS.md": "Be kind.\n"}))
}

func TestAKeptVersionStays(t *testing.T) {
	t.Parallel()
	e := start(t)
	commit := func(text string) *Version {
		return e.uses(e.gw.Commit(text, map[string]string{"AGENTS.md": text + "\n"}))
	}
	there := func(v *Version) bool {
		_, err := os.Stat(filepath.Join(v.Dir, "AGENTS.md"))
		return err == nil
	}
	first := e.uses(e.gw.LiveCommit())
	if !e.dir.Keep(first.Dir) {
		t.Fatal("the version in use cannot be kept")
	}
	second := commit("two")
	commit("three")
	e.eventually("the version nobody keeps is gone", func() bool { return !there(second) })
	if !there(first) {
		t.Error("the kept version is gone")
	}
	if e.dir.Keep(second.Dir) {
		t.Error("a version that is gone was kept")
	}
	commit("four")
	e.eventually("the version that was kept is gone", func() bool { return !there(first) })
}

func TestAPushIsAnsweredBeforeAHarnessGivesUp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var came, seen time.Time
	e.onStep = func(step string) {
		if step != "asked" {
			return
		}
		seen = time.Now()
		if requests, _ := filepath.Glob(e.copy(".git/paddock/*" + requestFile)); len(requests) == 1 {
			if info, err := os.Stat(requests[0]); err == nil {
				came = info.ModTime()
			}
		}
	}
	limits := map[string]time.Time{}
	wantLimit := func(what string, since time.Time, want time.Duration) {
		t.Helper()
		if got := limits[what].Sub(since); got < want || got > want+5*time.Second {
			t.Errorf("%s may take until %s, want %s", what, got, want)
		}
	}
	fns := &fakeFunctions{loading: func(ctx context.Context) { limits["loading"], _ = ctx.Deadline() }}
	fns.settling = func(ctx context.Context, commit string) {
		limits["settling"], _ = ctx.Deadline()
		for end := time.Now().Add(time.Minute); e.inUse.Load() == nil || e.inUse.Load().Live.Commit != commit; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Error("the sessions wait for the push that made their version")
				return
			}
		}
	}
	e.fns = fns
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	e.write("paddock.yaml", "instructions: AGENTS.md\ninbox:\n  github: inbox/github.ts\n")
	e.write("inbox/github.ts", "export default () => {}\n")
	e.commit("take GitHub's events")
	wantLimit("loading", came, 75*time.Second)
	wantLimit("settling", came, 110*time.Second)

	e.stop()
	e.write("inbox/github.ts", "export default () => 1\n")
	e.git("add", "-A")
	done := make(chan string, 1)
	go func() {
		out, _ := e.try(e.copy(""), "git", "commit", "-qm", "Behind another push")
		done <- out
	}()
	var asked []string
	e.eventually("the push waits", func() bool {
		select {
		case out := <-done:
			t.Fatalf("git commit did not wait: %s", out)
		default:
		}
		asked, _ = filepath.Glob(e.copy(".git/paddock/*" + requestFile))
		return len(asked) == 1
	})
	before := time.Now().Add(-70 * time.Second)
	if err := os.Chtimes(asked[0], before, before); err != nil {
		t.Fatal(err)
	}
	e.boot()
	if got := lines(<-done); len(got) == 0 || !strings.HasPrefix(got[0], "Live: ") {
		t.Errorf("git commit printed %q", got)
	}
	wantLimit("loading", seen, 10*time.Second)
}
