// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestTheWorkingCopyIsMade(t *testing.T) {
	t.Parallel()
	e := start(t)
	for name, want := range firstFiles {
		if got := e.read(name); got != want {
			t.Errorf("%s = %q", name, got)
		}
	}
	if info, err := os.Stat(e.copy("bin/run")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("bin/run: %v %v", info.Mode(), err)
	}
	if got := e.read("README.md"); got != agentdir.Readme {
		t.Errorf("README.md = %q", got)
	}
	if got := e.read("sessions/ses_1/log"); got != "a conversation\n" {
		t.Errorf("the session = %q", got)
	}
	if got := e.git("status", "--porcelain", "--branch"); got != "## main...origin/main\n" {
		t.Errorf("git status = %q", got)
	}
	live := e.gw.LiveCommit()
	if b, err := os.ReadFile(e.state("live/" + live + "/AGENTS.md")); err != nil || string(b) != "Be brief.\n" {
		t.Errorf("the export's AGENTS.md = %q, %v", b, err)
	}
	if info, err := os.Stat(e.state("live/" + live + "/bin/run")); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("the export's bin/run: %v %v", info, err)
	}
}

func TestACommitGoesLive(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.gw.Judge(func(p *linkv1.PushCommit, files map[string]string) ([]string, []string) {
		if p.GetSessionId() != "ses_1" || p.GetRewound() != "" || p.GetLoaded() == nil {
			t.Errorf("the push is %v", p)
		}
		return []string{"AGENTS.md: every conversation reads it from its next turn"}, nil
	})
	e.write("AGENTS.md", "Be very brief.\n")
	out := e.git("commit", "-qam", "Be briefer")
	id := e.id("HEAD")
	if want := "Live: " + id[:7] + "\n  AGENTS.md: every conversation reads it from its next turn\n"; out != want {
		t.Errorf("git commit printed\n%q, want\n%q", out, want)
	}
	if e.gw.LiveCommit() != id || e.gw.Author(id) != "agent" || e.gw.Files(id)["AGENTS.md"] != "Be very brief.\n" {
		t.Errorf("live is %s", e.gw.LiveCommit())
	}
	if got := e.git("status", "--porcelain", "--branch"); got != "## main...origin/main\n" {
		t.Errorf("git status right after the commit = %q", got)
	}
	if got := strings.TrimSpace(e.git("log", "-1", "--format=%an <%ae>")); got != "agent <agent@paddock>" {
		t.Errorf("the author is %q", got)
	}
	e.settled()
	if _, err := os.Stat(e.state("live/" + id + "/AGENTS.md")); err != nil {
		t.Error(err)
	}
}

func TestARefusedCommitChangesNothing(t *testing.T) {
	t.Parallel()
	e := start(t)
	live := e.gw.LiveCommit()
	e.gw.Judge(func(_ *linkv1.PushCommit, files map[string]string) ([]string, []string) {
		if files["paddock.yaml"] != "instructions: AGENTS.md\n" {
			return nil, []string{`paddock.yaml has no field "modle".`, "inbox/gh.ts is new and not listed in paddock.yaml, so it would do nothing."}
		}
		return nil, nil
	})
	e.write("paddock.yaml", "modle: x\n")
	e.write("inbox/gh.ts", "export default () => {}\n")
	e.git("add", "-A")
	out := e.git("commit", "-qm", "a mistake")
	want := "Rejected: paddock.yaml has no field \"modle\".\nRejected: inbox/gh.ts is new and not listed in paddock.yaml, so it would do nothing.\nNothing changed. What was running keeps running.\n"
	if out != want {
		t.Errorf("git commit printed\n%q, want\n%q", out, want)
	}
	if e.gw.LiveCommit() != live {
		t.Error("the refused commit is live")
	}
	if got := e.git("status", "--porcelain", "--branch"); got != "## main...origin/main [ahead 1]\n" {
		t.Errorf("git status = %q", got)
	}
	e.write("paddock.yaml", "instructions: AGENTS.md\n")
	if got := lines(e.git("commit", "-qam", "fixed")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("the second commit printed %q", got)
	}
	e.settled()
}

func TestEveryWayToCommitPushesOnce(t *testing.T) {
	t.Parallel()
	e := start(t)
	pushed := 0
	expect := func(what string, want int, out string) {
		t.Helper()
		all := e.gw.Pushes()
		if len(all)-pushed != want {
			t.Errorf("%s pushed %d times, want %d; it printed\n%s", what, len(all)-pushed, want, out)
		}
		pushed = len(all)
		if want == 1 {
			head := e.id("main")
			if all[pushed-1].GetCommit() != head || e.gw.LiveCommit() != head {
				t.Errorf("%s: pushed %s, live %s, main %s; it printed\n%s", what, all[pushed-1].GetCommit(), e.gw.LiveCommit(), head, out)
			}
			if got := lines(out); !slices.Contains(got, "Live: "+head[:7]) {
				t.Errorf("%s printed\n%s", what, out)
			}
		}
	}
	commit := func(name, content string) string {
		t.Helper()
		e.write(name, content)
		e.git("add", name)
		return e.git("commit", "-qm", name+"="+content)
	}
	expect("git commit", 1, commit("a", "1"))
	expect("git commit", 1, commit("b", "1"))
	expect("git commit --allow-empty", 1, e.git("commit", "-q", "--allow-empty", "-m", "empty"))
	expect("git revert", 1, e.git("revert", "HEAD~1"))
	expect("git revert of two", 1, e.git("revert", "--no-edit", "HEAD", "HEAD~3"))
	expect("git revert --no-commit", 0, e.git("revert", "--no-commit", "HEAD"))
	expect("git commit of a revert", 1, e.git("commit", "-qm", "a revert"))

	e.git("switch", "-q", "-c", "side")
	for i := range 3 {
		out := commit(fmt.Sprint("s", i), "1")
		expect("git commit on a branch", 0, out)
		if want := "Not live: " + e.id("HEAD")[:7] + " is on the branch side, and Paddock runs main. To put it into effect, git switch main, then git merge side.\n"; out != want {
			t.Errorf("a commit on a branch printed %q, want %q", out, want)
		}
	}
	e.git("switch", "-q", "main")
	expect("git cherry-pick of two", 1, e.git("cherry-pick", "side~2", "side~1"))
	expect("git merge", 1, e.git("merge", "-q", "side"))
	e.git("switch", "-q", "-c", "forward")
	commit("f", "1")
	e.git("switch", "-q", "main")
	expect("a fast-forward", 1, e.git("merge", "-q", "forward"))
	expect("git merge --squash", 0, e.git("merge", "-q", "--squash", "side~1"))

	e.git("switch", "-q", "-c", "clash", "HEAD~1")
	commit("clash", "theirs")
	e.git("switch", "-q", "main")
	expect("git commit", 1, commit("clash", "ours"))
	if out, err := e.try(e.copy(""), "git", "merge", "clash"); err == nil {
		t.Errorf("the merge did not conflict: %s", out)
	}
	e.write("clash", "both")
	e.git("add", "clash")
	expect("git merge --continue", 1, e.git("merge", "--continue"))

	patches := filepath.Join(e.copy(".."), "patches")
	e.git("switch", "-q", "-c", "patches")
	commit("p1", "1")
	commit("p2", "1")
	e.git("format-patch", "-q", "-2", "-o", patches)
	e.git("switch", "-q", "main")
	expect("git am", 1, e.git("am", "-q", filepath.Join(patches, "0001-p1-1.patch"), filepath.Join(patches, "0002-p2-1.patch")))

	for _, backend := range []string{"--merge", "--apply"} {
		live := e.id("main")
		e.git("switch", "-q", "-c", "topic"+backend)
		commit("t1"+backend, "1")
		commit("t2"+backend, "1")
		e.git("switch", "-q", "main")
		expect("git commit", 1, commit("m"+backend, "1"))
		e.git("switch", "-q", "topic"+backend)
		e.git("branch", "-q", "-m", "main", "was-main"+backend)
		e.dir.Tidy()
		e.eventually("the settings of main are back", func() bool {
			out, _ := e.try(e.copy(""), "git", "config", "branch.main.remote")
			return out == "origin\n"
		})
		e.git("branch", "-q", "-m", "main")
		out := e.git("rebase", "-q", backend, "was-main"+backend)
		expect("git rebase "+backend, 1, out)
		if ok, _ := e.dir.store.git.has(t.Context(), e.gw.LiveCommit(), live); !ok {
			t.Errorf("git rebase %s lost the live version", backend)
		}
	}

	e.gw.Commit("the developer's", map[string]string{"dev": "1"})
	e.settled()
	e.git("reset", "-q", "--hard", "HEAD~1")
	if out := e.git("pull", "-q"); out != "" || e.id("main") != e.gw.LiveCommit() {
		t.Errorf("git pull printed %q", out)
	}
	expect("git pull that fast-forwards", 0, "")
	e.write("mine", "1")
	e.git("add", "-A")
	expect("git commit", 1, e.git("commit", "-qm", "mine"))
}

func TestAnInterruptedCherryPickSaysWhyNothingIsPushed(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.git("switch", "-q", "-c", "side")
	for _, name := range []string{"AGENTS.md", "two"} {
		e.write(name, "side\n")
		e.git("add", name)
		e.git("commit", "-qm", name)
	}
	e.git("switch", "-q", "main")
	e.write("AGENTS.md", "main\n")
	e.git("commit", "-qam", "main")
	if _, err := e.try(e.copy(""), "git", "cherry-pick", "side~1", "side"); err == nil {
		t.Fatal("no conflict")
	}
	e.git("reset", "-q", "--hard")
	e.write("three", "3\n")
	e.git("add", "three")
	want := "Not live yet: git cherry-pick has 1 more to go, and the last one is pushed. To stop here, run git cherry-pick --quit, then git push.\n"
	if out := e.git("commit", "-qm", "three"); out != want {
		t.Errorf("git commit printed %q, want %q", out, want)
	}
	e.git("cherry-pick", "--quit")
	out := e.git("push", "-q")
	if want := "remote: Live: " + e.id("HEAD")[:7]; strings.TrimSpace(out) != want {
		t.Errorf("git push printed %q, want %q", out, want)
	}
}

func TestTheDevelopersCommitIsPulled(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "Half finished\n")
	e.write("new.txt", "untracked\n")
	before, err := os.Stat(e.copy("bin/run"))
	if err != nil {
		t.Fatal(err)
	}
	e.gw.Commit("Another skill", map[string]string{"skills/b/y.md": "y\n", "skills/a/x.md": "x2\n"})
	e.settled()
	if got := e.read("skills/b/y.md") + e.read("skills/a/x.md"); got != "y\nx2\n" {
		t.Errorf("the skills read %q", got)
	}
	if got := e.git("status", "--porcelain"); got != " M AGENTS.md\n?? new.txt\n" {
		t.Errorf("git status = %q", got)
	}
	if after, err := os.Stat(e.copy("bin/run")); err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Error("a file the commit did not change was written")
	}
}

func TestBehind(t *testing.T) {
	t.Parallel()
	e := start(t)
	first := e.id("HEAD")
	e.write("AGENTS.md", "Mine\n")
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs\n", "b": "b\n"})
	e.settledOrigin()
	e.eventually("the new version runs", func() bool { return e.dir.live.Load().GetLive().GetCommit() == live })
	if got := e.id("HEAD"); got != first || e.read("AGENTS.md") != "Mine\n" {
		t.Errorf("the copy moved to %s", got)
	}
	if out, err := e.try(e.copy(""), "git", "push"); err == nil || !strings.Contains(out, "remote: Rejected: your copy is behind. Run git pull, then commit again.") {
		t.Errorf("git push printed %q, %v", out, err)
	}
	if got, want := lines(e.git("commit", "-qam", "Mine")), []string{theirsIsLive(live), nothingChanged}; !slices.Equal(got, want) {
		t.Errorf("git commit printed %q, want %q", got, want)
	}
	if out, err := e.try(e.copy(""), "git", "pull"); err == nil || !strings.Contains(out, "CONFLICT (content): Merge conflict in AGENTS.md") {
		t.Errorf("git pull printed %q, %v", out, err)
	}
	if e.read("b") != "b\n" || !strings.Contains(e.read("AGENTS.md"), "<<<<<<<") {
		t.Errorf("after the pull AGENTS.md is %q", e.read("AGENTS.md"))
	}
	e.write("AGENTS.md", "Both\n")
	e.git("add", "AGENTS.md")
	if got := lines(e.git("commit", "-q", "--no-edit")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("the merge printed %q", got)
	}
	if got := e.gw.Files(e.gw.LiveCommit()); got["AGENTS.md"] != "Both\n" || got["b"] != "b\n" {
		t.Errorf("live holds %q", got)
	}
}

func TestPullRightAfterARefusalBringsTheLiveVersion(t *testing.T) {
	t.Parallel()
	e := start(t)
	for i := range 5 {
		e.write(fmt.Sprint("mine", i), "1")
		e.git("add", "-A")
		e.gw.Commit("The developer's", map[string]string{fmt.Sprint("theirs", i): "1"})
		out := e.git("commit", "-qm", "mine")
		if got := lines(out); len(got) == 2 && strings.HasPrefix(got[0], "Rejected: your copy is behind") {
			out = e.git("pull", "-q")
		}
		if got := lines(out); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
			t.Fatalf("round %d printed %q", i, got)
		}
	}
}

func TestARefusalWaitsForTheVersionThatThePullIsToBring(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	var hold atomic.Bool
	here, on := make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(on) })
	defer goOn()
	e.onStep = func(name string) {
		if name == "imported" && hold.CompareAndSwap(true, false) {
			close(here)
			<-on
		}
	}
	e.boot()
	e.created()
	hold.Store(true)
	e.gw.Commit("The developer's", map[string]string{"b": "b\n"})
	<-here
	h := e.hooked("Mine")
	select {
	case <-h.done:
		t.Errorf("git commit prints %q before the developer's version is there", h.out)
	case <-time.After(500 * time.Millisecond):
		goOn()
		if err := <-h.done; err != nil || !strings.HasPrefix(h.out.String(), "Rejected: your copy is behind") {
			t.Errorf("git commit prints %q, %v", h.out, err)
		}
	}
	if got := lines(e.git("pull", "-q", "--no-edit")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("git pull prints %q", got)
	}
}

func theirsIsLive(live string) string {
	return "Rejected: your copy is behind: " + live[:7] + ` "The developer's" went live after it, by the developer. ` +
		"Run git pull, then commit again; what you change of theirs is replaced for everybody."
}

func hasLost(live string) string {
	return "Rejected: " + live[:7] + " is live, and your history no longer has it. Run git reset --soft " + live[:7] + ", then commit again."
}

func TestTheLiveCommitWasAmended(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "One\n")
	e.git("commit", "-qam", "One")
	live := e.id("HEAD")
	e.write("AGENTS.md", "Two\n")
	got, want := lines(e.git("commit", "-qa", "--amend", "-m", "Two")), []string{hasLost(live), nothingChanged}
	if !slices.Equal(got, want) {
		t.Fatalf("the amend printed %q, want %q", got, want)
	}
	e.reset(got[0])
	if got := lines(e.git("commit", "-qm", "Two")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("the second commit printed %q", got)
	}
	if e.id("HEAD~1") != live {
		t.Error("the live version is not in the history")
	}
	e.settled()

	live = e.id("HEAD")
	e.git("reset", "-q", "--hard", "HEAD~1")
	back := e.id("HEAD")
	e.tidy()
	if e.id("HEAD") != back {
		t.Error("the agent's reset was undone")
	}
	out, err := e.try(e.copy(""), "git", "push")
	if err == nil || !strings.Contains(out, "remote: "+hasLost(live)) {
		t.Errorf("pushing an older version printed %q, %v", out, err)
	}
}

func TestACommitWasAmendedBeforeItsVersionIsInUse(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.wait = 100 * time.Millisecond
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	e.gw.HoldLive(true)
	e.write("AGENTS.md", "One\n")
	e.commit("One")
	one := e.id("HEAD")
	e.write("AGENTS.md", "Two\n")
	got, want := lines(e.git("commit", "-qa", "--amend", "-m", "Two")), []string{hasLost(one), nothingChanged}
	if !slices.Equal(got, want) {
		t.Fatalf("the amend printed %q, want %q", got, want)
	}
	e.reset(got[0])
	if got := lines(e.git("commit", "-qm", "Two")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("the second commit printed %q", got)
	}
	e.gw.HoldLive(false)
	e.uses(e.id("HEAD"))
}

func TestAnAmendCrossesTheDevelopersCommit(t *testing.T) {
	for name, late := range map[string]bool{"which is there before the refusal": false, "which is not there yet": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			if late {
				e.wait = 100 * time.Millisecond
			}
			e.gw.SetDirectory(firstFiles)
			e.boot()
			e.created()
			e.write("AGENTS.md", "One\n")
			e.commit("One")
			e.settled()

			e.gw.HoldLive(true)
			theirs := e.gw.Commit("The developer's", map[string]string{"b": "Theirs\n"})
			pushes := len(e.gw.Pushes())
			h := e.hooked("Two", "--amend")
			e.gw.Wait(func() bool { return len(e.gw.Pushes()) > pushes })
			if !late {
				e.gw.HoldLive(false)
			}
			refused := []string{theirsIsLive(theirs), nothingChanged}
			if err := <-h.done; err != nil || !slices.Equal(lines(h.out.String()), refused) {
				t.Fatalf("the amend printed %q, %v, want %q", h.out, err, refused)
			}

			if out, err := e.try(e.copy(""), "git", "pull"); err == nil || !strings.Contains(out, "CONFLICT (content): Merge conflict in AGENTS.md") {
				t.Fatalf("git pull printed %q, %v", out, err)
			}
			e.write("AGENTS.md", "Two\n")
			e.git("add", "AGENTS.md")
			got := lines(e.git("commit", "-q", "--no-edit"))
			if late {
				if !slices.Equal(got, refused) {
					t.Fatalf("the merge printed %q, want %q", got, refused)
				}
				e.gw.HoldLive(false)
				e.eventually("the developer's commit is there", func() bool { return e.id("origin/main") == e.gw.LiveCommit() })
				got = lines(e.git("pull", "-q", "--no-edit"))
			}
			if !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
				t.Errorf("the merge printed %q", got)
			}
			if got := e.gw.Files(e.gw.LiveCommit()); got["AGENTS.md"] != "Two\n" || got["b"] != "Theirs\n" {
				t.Errorf("live holds %q", got)
			}
			e.settled()
		})
	}
}

func TestSelfChangesAreOff(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.gw.SetSelfEdit(false)
	e.write("AGENTS.md", "Mine\n")
	want := []string{"Rejected: the developer has turned off self-changes for this agent.", nothingChanged}
	if got := lines(e.git("commit", "-qam", "Mine")); !slices.Equal(got, want) {
		t.Errorf("git commit printed %q, want %q", got, want)
	}
}

func TestOnlyMainIsPushed(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.git("branch", "feature")
	e.git("tag", "v1")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"push", "origin", "feature"}, "feature is not main, and Paddock runs only main."},
		{[]string{"push", "origin", "v1"}, "v1 is not main, and Paddock runs only main."},
		{[]string{"push", "origin", ":main"}, "main cannot be deleted, because Paddock runs it."},
	} {
		out, err := e.try(e.copy(""), append([]string{"git"}, c.args...)...)
		if err == nil || !strings.Contains(out, "remote: Rejected: "+c.want) || !strings.Contains(out, "remote: "+nothingChanged) {
			t.Errorf("git %s printed %q, %v", strings.Join(c.args, " "), out, err)
		}
	}
	e.git("switch", "-q", "--detach")
	e.write("x", "1")
	e.git("add", "x")
	id := func() string { return e.id("HEAD")[:7] }
	if out := e.git("commit", "-qm", "x"); out != "Not live: "+id()+" is on no branch, and Paddock runs main. To put it into effect, git switch main, then git merge "+id()+".\n" {
		t.Errorf("a commit on no branch printed %q", out)
	}
	if n := len(e.gw.Pushes()); n != 0 {
		t.Errorf("%d pushes reached the gateway", n)
	}
}

func TestTheTemplatesVersionsAreTags(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	e.gw.AddTemplate("bot", 3, map[string]string{"AGENTS.md": "Be brief.\n"})
	e.boot()
	e.created()
	four := e.gw.AddTemplate("bot", 4, map[string]string{"AGENTS.md": "Be brief and kind.\n"})
	e.eventually("template-4", func() bool {
		out, err := e.try(e.copy(""), "git", "rev-parse", "template-4")
		return err == nil && out == four+"\n"
	})
	if out := e.git("diff", "template-3", "template-4"); !strings.Contains(out, "+Be brief and kind.") {
		t.Errorf("git diff printed %q", out)
	}
	out := e.git("merge", "-q", "--allow-unrelated-histories", "-X", "theirs", "template-4")
	if got := lines(out); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) || e.read("AGENTS.md") != "Be brief and kind.\n" {
		t.Errorf("git merge template-4 printed %q", out)
	}
	if n := len(e.gw.Pushes()); n != 1 {
		t.Errorf("%d pushes", n)
	}
}

func TestOfflineCommitsArePushedLater(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
	e.write("AGENTS.md", "One\n")
	if out := e.git("commit", "-qam", "One"); out != notLiveYet+"\n" {
		t.Errorf("git commit printed %q", out)
	}
	e.write("AGENTS.md", "Two\n")
	if out := e.git("commit", "-qam", "Two"); out != notLiveYet+"\n" {
		t.Errorf("git commit printed %q", out)
	}
	two := e.id("HEAD")
	if got := e.git("status", "--porcelain", "--branch"); got != "## main...origin/main [ahead 2]\n" {
		t.Errorf("git status = %q", got)
	}
	e.stop()
	e.gw.FailCalls(nil)
	e.boot()
	e.gw.Wait(func() bool { return e.gw.LiveCommit() == two })
	e.settled()
	for _, p := range e.gw.Pushes() {
		if p.GetCommit() != two || p.GetSessionId() != "ses_1" {
			t.Errorf("the gateway was asked for %v", p)
		}
	}
	e.nothingKept()

	e.gw.FailCalls(status.Error(codes.Unavailable, "again"))
	e.write("AGENTS.md", "Withdrawn\n")
	e.git("commit", "-qam", "Withdrawn")
	e.stop()
	e.git("reset", "-q", "--hard", "HEAD~1")
	e.gw.FailCalls(nil)
	e.boot()
	e.nothingKept()
	if e.gw.LiveCommit() != two {
		t.Error("a commit the agent took back is live")
	}
}

func TestWhatTheAgentBreaksIsPutBack(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e := start(t)
	repaired := func(what string) {
		t.Helper()
		e.tidy()
		hook, _ := os.ReadFile(e.copy(".git/hooks/post-commit"))
		if e.read("README.md") != agentdir.Readme || string(hook) != hookScript(e.hook) ||
			e.git("config", "remote.origin.url") != e.copy(".git")+"\n" || e.git("status", "--porcelain", "--branch") == "" {
			t.Errorf("%s: not put back", what)
		}
		if got := e.read("sessions/ses_1/log"); got != "a conversation\n" {
			t.Errorf("%s: the session reads %q", what, got)
		}
		e.write("AGENTS.md", what+"\n")
		out := e.git("commit", "-qam", what)
		if got := lines(out); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
			t.Errorf("%s: a commit printed %q", what, out)
		}
		e.settled()
	}
	sh := func(script string) string {
		t.Helper()
		e.quiet()
		out, err := e.try(e.copy(""), "sh", "-c", script)
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return out
	}
	e.write("memory/MEMORY.md", "- a fact\n")

	sh("git clean -fdxq")
	repaired("git clean")
	e.write("memory/MEMORY.md", "- a fact\n")
	e.write("AGENTS.md", "stashed\n")
	sh("git stash -a && git stash drop")
	repaired("git stash")
	e.write("AGENTS.md", "gone\n")
	sh("git reset -q --hard")
	repaired("git reset")
	if got := e.read("memory/MEMORY.md"); got != "- a fact\n" {
		t.Errorf("the memory reads %q", got)
	}

	e.write("AGENTS.md", "an edit\n")
	os.Remove(e.copy("bin/run"))
	sh("rm -rf .git")
	e.tidy()
	if got := e.git("status", "--porcelain"); got != " M AGENTS.md\n D bin/run\n" {
		t.Errorf("without .git the files changed: git status = %q", got)
	}
	e.git("checkout", "-q", "bin/run")
	repaired("rm -rf .git")

	sh("rm -f README.md; mkdir -p README.md/x")
	repaired("a directory in place of the README")
	sh("rm -rf .git/hooks .git/info; git config --unset-all remote.origin.url; git config core.hooksPath /nowhere; git config user.name me")
	repaired("the settings")
	sh("git remote remove origin")
	repaired("git remote remove")
	sh("echo '[broken' > .git/config")
	repaired("a broken configuration")
	sh("rm -rf .git/objects/*")
	repaired("no objects")
	sh("chmod -R a-w .; chmod 000 .git/config .git/hooks .git/objects .git")
	e.gw.Commit("while nothing can be written", map[string]string{"skills/a/x.md": "x3\n"})
	e.settledOrigin()
	e.tidy()
	if got := e.read("skills/a/x.md"); got != "x\n" {
		t.Errorf("the skill in a directory without write permission reads %q", got)
	}
	sh("chmod -R u+w . 2>/dev/null || true")
	e.tidy()
	if got := e.read("skills/a/x.md"); got != "x3\n" {
		t.Errorf("the skill reads %q", got)
	}
	repaired("chmod")
	sh("chmod -R u+rwx .git; find .git -depth -exec chmod 000 {} +")
	repaired("chmod of .git")
	sh("rm -rf .git/refs/namespaces .git/paddock")
	repaired("no origin")
	sh("git update-ref " + originRef + " " + e.id("HEAD~2"))
	repaired("a moved origin")
	sh("rm -rf .git/refs/heads/main .git/packed-refs")
	repaired("no main")
	sh("rm -rf memory && echo mine > memory")
	repaired("a file in place of the memory")
	if got := e.read("memory"); got != "mine\n" {
		t.Errorf("the file reads %q", got)
	}
	sh("ln -sfn /nowhere memory")
	repaired("a link in place of the memory")
	sh("git config --global core.hooksPath /nowhere; git config --global user.name me; git config --global init.defaultBranch trunk")
	repaired("the user's own configuration")

	sh("rm -rf * .git")
	e.tidy()
	if got := e.read("skills/a/x.md"); got != "x3\n" {
		t.Errorf("after rm -rf the skill reads %q", got)
	}
	e.write("sessions/ses_1/log", "a conversation\n")
	repaired("rm -rf")
}

func TestAVersionThatComesWhileTheRepositoryIsGone(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("bin/run", "mine\n")
	e.quiet()
	if err := os.RemoveAll(e.copy(".git")); err != nil {
		t.Fatal(err)
	}
	e.uses(e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs\n"}))
	e.settled()
	if got := e.git("status", "--porcelain"); got != " M bin/run\n" || e.read("AGENTS.md") != "Theirs\n" {
		t.Errorf("git status = %q, and AGENTS.md reads %q", got, e.read("AGENTS.md"))
	}
	e.commit("Mine")
	if got := e.gw.Files(e.gw.LiveCommit()); got["AGENTS.md"] != "Theirs\n" || got["bin/run"] != "mine\n" {
		t.Errorf("the live version has %q", got)
	}
}

func TestWhatTheAgentPutsInTheDirectoryRunsNowhereElse(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write(".gitattributes", "[attr]hidden export-ignore\n*.md filter=evil export-ignore ident\n*.txt text eol=crlf\n"+
		"*.v export-subst\n*.u16 working-tree-encoding=UTF-16LE\n*.cfg hidden\n")
	e.write("notes.txt", "a\nb\n")
	e.write("id.md", "$Id$\n")
	e.write("version.v", "$Format:%H$\n")
	e.write("wide.u16", "a\x00\n\x00")
	e.write("a.cfg", "a\n")
	e.as(func() error { return os.Symlink("AGENTS.md", e.copy("CLAUDE.md")) })
	e.git("add", "-A")
	if got := lines(e.git("commit", "-qm", "attributes")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Fatalf("git commit printed %q", got)
	}
	live := e.state("live/" + e.id("HEAD"))
	for name, want := range map[string]string{"notes.txt": "a\nb\n", "id.md": "$Id$\n", "version.v": "$Format:%H$\n", "wide.u16": "a\n", "a.cfg": "a\n",
		"AGENTS.md": "Be brief.\n", "CLAUDE.md": "Be brief.\n"} {
		if b, err := os.ReadFile(filepath.Join(live, name)); err != nil || string(b) != want {
			t.Errorf("the export's %s = %q, %v", name, b, err)
		}
	}
	if err := e.user.Do(func() error { return os.WriteFile(filepath.Join(live, "AGENTS.md"), nil, 0o644) }); err == nil {
		t.Error("the export can be written")
	}

	for name, target := range map[string]string{"out": "../../..", "root": "/"} {
		e.as(func() error { return os.Symlink(target, e.copy(name)) })
		e.git("add", name)
		e.git("commit", "-qm", name)
		if p := e.gw.Pushes(); !strings.Contains(p[len(p)-1].GetLoaded().GetError(), name+" is a link that leaves the directory") {
			t.Errorf("a link to %s was loaded: %v", target, p[len(p)-1])
		}
		e.git("reset", "-q", "--hard", "HEAD~1")
	}
}

func TestABigCommitIsRefusedInTheSandbox(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.as(func() error {
		f, err := os.Create(e.copy("big"))
		if err != nil {
			return err
		}
		_, err = io.CopyN(f, rand.Reader, maxPackBytes+1<<20)
		return errors.Join(err, f.Close())
	})
	e.git("add", "big")
	got := lines(e.git("commit", "-qm", "big"))
	if len(got) != 2 || !strings.HasPrefix(got[0], "Rejected: this commit adds more than 25 MiB, the most one may add.") || got[1] != nothingChanged {
		t.Errorf("git commit printed %q", got)
	}
	if left, _ := os.ReadDir(e.copy(".git/paddock")); len(left) != 0 {
		t.Errorf("the hook left %v", left)
	}
	if n := len(e.gw.Pushes()); n != 0 {
		t.Errorf("%d pushes reached the gateway", n)
	}
	e.git("reset", "-q", "--soft", strings.TrimSpace(e.git("merge-base", "origin/main", "HEAD")))
	e.git("rm", "-q", "--cached", "big")
	e.write("AGENTS.md", "small\n")
	if got := lines(e.git("commit", "-qam", "small")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("without the large file, git commit printed %q", got)
	}
}

func TestForgedRequestsDoNoHarm(t *testing.T) {
	t.Parallel()
	e := start(t)
	pushes := e.copy(".git/paddock")
	secret := filepath.Join(e.root, "secret")
	if err := os.WriteFile(secret, []byte("only the daemon"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := e.id("HEAD")
	put := func(id, req string) {
		e.as(func() error { return os.WriteFile(filepath.Join(pushes, id+".json"), []byte(req), 0o644) })
	}
	good := fmt.Sprintf(`{"commit":%q,"old":%q}`, strings.Repeat("a", 40), live)
	e.as(func() error { return syscall.Mkfifo(filepath.Join(pushes, "1.json"), 0o644) })
	e.as(func() error { return os.Symlink(secret, filepath.Join(pushes, "2.json")) })
	put("3", `{"commit":"--upload-pack=x","old":"-x"}`)
	put("4", "not json")
	put("5", good)
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		e.eventually("request "+id+" is answered", func() bool {
			b, err := os.ReadFile(filepath.Join(pushes, id+".answer"))
			return err == nil && strings.Contains(string(b), "Rejected: Paddock cannot read the ") && !strings.Contains(string(b), "only the daemon")
		})
	}
	e.write("AGENTS.md", "still works\n")
	if got := lines(e.git("commit", "-qam", "still works")); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("a commit after them printed %q", got)
	}
}

// The clock of the files can move in steps of a few milliseconds, as it does before Linux 6.13. A request that comes in
// the step in which the daemon looked leaves the time of the directory as it was.
func TestARequestInTheStepOfALookIsSeen(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var seen atomic.Int64
	e.onStep = func(step string) {
		if step == "asked" {
			seen.Store(e.looks.Load())
		}
	}
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	pushes := e.copy(".git/paddock")
	step := time.Now().Add(time.Second)
	put := func(name, content string) {
		e.as(func() error {
			return errors.Join(os.WriteFile(filepath.Join(pushes, name), []byte(content), 0o644), os.Chtimes(pushes, step, step))
		})
	}
	put("another", "")
	before := e.looks.Load()
	e.eventually("the daemon looks", func() bool { return e.looks.Load() > before+1 })
	put("1.json", fmt.Sprintf(`{"commit":%q,"old":%q}`, strings.Repeat("a", 40), e.id("HEAD")))
	before = e.looks.Load()
	e.eventually("the request is answered", func() bool {
		_, err := os.Stat(filepath.Join(pushes, "1.answer"))
		return err == nil
	})
	if n := seen.Load() - before; n > 1 {
		t.Errorf("the request is seen at look %d after it came", n)
	}
}
