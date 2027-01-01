// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestTheDaemonDiesBetweenAnyTwoStepsOfAPush(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"asked/1", "taken/1", "loaded/1", "decided/1", "judged/1", "answered/1", "live/2", "imported/2", "exported/2", "tidied/2"} {
		for _, moved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, moved on %v", strings.ReplaceAll(at, "/", " "), moved), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.gw.SetDirectory(firstFiles)
				died := e.bootProcess(at)
				e.created()
				e.write("AGENTS.md", "Mine\n")
				e.git("add", "-A")
				type printed struct {
					out string
					err error
				}
				done := make(chan printed, 1)
				go func() {
					out, err := e.try(e.copy(""), "git", "commit", "-qm", "Mine")
					done <- printed{out, err}
				}()
				died()
				first := e.gw.LiveCommit()
				accepted := len(e.gw.History()) == 2
				if moved {
					e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
				}
				e.bootProcess("")
				p := <-done
				mine := strings.TrimSpace(e.git("log", "-1", "--author=agent", "--format=%H"))
				if p.err != nil {
					t.Fatalf("git commit: %v\n%s", p.err, p.out)
				}
				want := []string{"Live: " + mine[:7]}
				if moved && !accepted {
					want = []string{theirsIsLive(e.gw.LiveCommit()), nothingChanged}
				}
				if got := lines(p.out); !slices.Equal(got, want) {
					t.Errorf("git commit printed %q, want %q", got, want)
				}
				if moved && !accepted {
					if got := lines(e.git("pull", "-q")); len(got) != 1 || !strings.HasPrefix(got[0], "Live: ") {
						t.Errorf("git pull printed %q", got)
					}
				} else if accepted && first != mine {
					t.Errorf("live was %s, the commit is %s", first, mine)
				}
				e.settled()
				if !slices.Contains(strings.Fields(e.git("rev-list", "HEAD")), mine) || e.read("AGENTS.md") != "Mine\n" || moved && e.read("theirs") != "1\n" {
					t.Errorf("the copy ends at\n%s", e.git("log", "--oneline", "--graph"))
				}
				if left, err := os.ReadDir(e.copy(".git/paddock")); err != nil || len(left) != 0 {
					t.Errorf("left in pushes: %v %v", left, err)
				}
			})
		}
	}
}

func TestTwoCommitsBeginBeforeEitherIsLive(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.stop()
	one, two := e.hooked("One"), e.hooked("Two")
	e.boot()
	one.printsLive()
	two.printsLive()
	e.settled()
}

func TestACommitRightAfterOneWhoseHookDied(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.stop()
	dead := e.hooked("One")
	dead.kill()
	e.boot()
	e.gw.Wait(func() bool { return e.gw.LiveCommit() == dead.id })
	e.hooked("Two").printsLive()
	e.settled()
}

func TestTheDaemonDiesBeforeGitMovesMainOn(t *testing.T) {
	t.Parallel()
	for _, hook := range []string{"waits", "died"} {
		t.Run("the hook "+hook, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.gw.SetDirectory(firstFiles)
			e.bootProcess("")
			e.created()
			e.stop()
			one, two := e.hooked("One"), e.hooked("Two")
			e.bootProcess("judged/2")()
			one.printsLive()
			if e.gw.LiveCommit() != two.id {
				t.Fatalf("live is %s", e.gw.LiveCommit())
			}
			if got := e.git("pull"); !strings.HasSuffix(got, "Already up to date.\n") || e.id("main") != two.id {
				t.Errorf("git pull printed %q and left main at %s, want %s", got, e.id("main"), two.id)
			}
			if hook == "died" {
				two.kill()
			}
			e.bootProcess("")
			if hook == "waits" {
				two.printsLive()
			}
			e.settled()
		})
	}
}

func TestTheDaemonDiesWhileItMakesTheDirectory(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"live/1", "imported/1", "exported/1", "tidied/1"} {
		t.Run(strings.ReplaceAll(at, "/", " "), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.gw.SetDirectory(firstFiles)
			e.bootProcess(at)()
			e.bootProcess("")
			e.gw.Wait(func() bool { return len(e.gw.Hellos()) == 2 })
			e.created()
			for name, want := range firstFiles {
				if got := e.read(name); got != want {
					t.Errorf("%s = %q", name, got)
				}
			}
			e.write("AGENTS.md", "Mine\n")
			if got := e.commit("Mine"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
				t.Errorf("git commit printed %q", got)
			}
		})
	}
}

// bootBefore starts a daemon whose git runs the script before the command. The script has the real git in $git.
func (e *env) bootBefore(command, script string) (wait func()) {
	e.t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		e.t.Fatal(err)
	}
	bin := e.t.TempDir()
	script = `#!/bin/sh
git='` + real + `'
case " $* " in *" ` + command + ` "*)
	` + script + `
esac
exec "$git" "$@"
`
	if err := errors.Join(os.Chmod(filepath.Dir(bin), 0o755), os.Chmod(bin, 0o755), os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755)); err != nil {
		e.t.Fatal(err)
	}
	return e.bootProcess("", "PATH="+bin+":"+os.Getenv("PATH"))
}

// cutAt starts a daemon whose git runs the script in place of the command. The script has the version that is written in
// $live, and die, which ends the daemon and then the script.
func (e *env) cutAt(command, script string) {
	e.t.Helper()
	cut := filepath.Join(e.root, "home/user/cut")
	wait := e.bootBefore(command, `die() { echo $PPID $$ $1 > '`+cut+`'; exec sleep 60; }
	for live; do :; done
	`+script+`
	die failed`)
	var daemon, git int
	var failed string
	e.eventually("git "+command+" is cut", func() bool {
		b, _ := os.ReadFile(cut)
		n, _ := fmt.Sscan(string(b), &daemon, &git, &failed)
		return n > 1
	})
	for _, pid := range []int{daemon, git} {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			e.t.Fatal(err)
		}
	}
	wait()
	if err := os.Remove(cut); err != nil || failed != "" {
		e.t.Fatalf("the daemon was not cut as the test means it: %v\n%s", err, script)
	}
}

func (e *env) files() map[string]string {
	e.t.Helper()
	got := map[string]string{}
	for _, name := range strings.Fields(e.git("ls-files", "--cached", "--others", "--exclude-standard")) {
		if target, err := os.Readlink(e.copy(name)); err == nil {
			got[name] = target
		} else if _, err := os.Lstat(e.copy(name)); err == nil {
			got[name] = e.read(name)
		}
	}
	return got
}

// holds says that the working copy has these files, and that git status prints the lines.
func (e *env) holds(want map[string]string, status ...string) {
	e.t.Helper()
	if got := e.git("status", "--porcelain"); got != strings.Join(append(status, ""), "\n") || !maps.Equal(e.files(), want) {
		e.t.Errorf("git status prints %q, want %q; the files are %q, want %q", got, status, e.files(), want)
	}
}

func (e *env) healed() {
	e.t.Helper()
	e.eventually("the move is taken back", func() bool {
		_, err := os.Lstat(e.copy(".git/" + moving))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestAMoveOfTheWorkingCopyIsCut(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a line of a long file\n", 1000)
	before := map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n", "CLAUDE.md": "-> AGENTS.md", "bin/run": "#!/bin/sh\necho run\n",
		"gone/x.md": "x\n", "late.md": "old\n", "long.md": "old\n" + long, "notes.md": "notes\n", "one": "a file\n", "two/x.md": "x\n"}
	next := map[string]string{"AGENTS.md": "Be kind.\n", "CLAUDE.md": "-> notes.md", "bin/run": "#!/bin/sh\necho walk\n",
		"late.md": "new\n", "long.md": "new\n" + long, "new/[y]*.md": "y\n", "one/x.md": "x\n", "two": "a file\n"}
	gone := []string{"gone/x.md", "one", "two/x.md"}
	files := `cp .git/index .git/half && GIT_INDEX_FILE=.git/half "$git" "$@" && `
	locked := `read -r _; read -r _ _ new old; read -r _; echo start: ok; echo prepare: ok; read -r _ && `
	for _, cut := range []struct{ name, at, script string }{
		{"before the first file", "read-tree -m -u", `die`},
		{"while a file is made", "read-tree -m -u", files + `"$git" show HEAD:late.md > late.md && : > bin/run && rm new/* CLAUDE.md && mv .git/half "$GIT_INDEX_FILE.lock" && die`},
		{"while a file is written", "read-tree -m -u", files + `"$git" show HEAD:late.md > late.md && head -c 5000 long.md > half && cat half > long.md && rm half .git/half && die`},
		{"between the files and the index", "read-tree -m -u", `"$git" "$@" && die`},
		{"before the index", "update-ref -m", `die`},
		{"between the index and the log", "update-ref -m", locked + `die`},
		{"while git has the branch locked", "update-ref -m", `mkfifo .git/pipe; "$git" "$@" < .git/pipe & exec 3> .git/pipe
	for _ in 1 2 3; do read -r line; echo "$line" >&3; done; read -r _ && kill -9 $! && test -e .git/HEAD.lock && test -e .git/refs/heads/main.lock && die`},
		{"between the log and the branch", "update-ref -m", locked + `echo "$old $new a <a@a> $(date +%s) +0000	paddock: Fast-forward" >> .git/logs/refs/heads/main && die`},
		{"after the branch", "update-ref -m", `"$git" "$@" && die`},
	} {
		t.Run(cut.name, func(t *testing.T) {
			t.Parallel()
			begin := func(t *testing.T) (e *env, live string, stands map[string]string) {
				t.Parallel()
				e = newEnv(t)
				stands = e.gw.Files(e.gw.SetDirectory(before))
				e.boot()
				e.created()
				e.stop()
				live = e.gw.Commit("The developer's", next, gone...)
				e.cutAt(cut.at, cut.script)
				if e.id("main") == live {
					stands = e.gw.Files(live)
				}
				os.Remove(e.copy(".git/index.lock"))
				return e, live, stands
			}
			t.Run("and nothing else happens", func(t *testing.T) {
				e, live, _ := begin(t)
				e.bootProcess("")
				e.settled()
				e.holds(e.gw.Files(live))
			})
			t.Run("and a fork takes the home along", func(t *testing.T) {
				e, live, _ := begin(t)
				if err := os.RemoveAll(e.state("")); err != nil {
					t.Fatal(err)
				}
				e.bootProcess("")
				e.settled()
				e.holds(e.gw.Files(live))
			})
			t.Run("and the developer goes back", func(t *testing.T) {
				e, _, _ := begin(t)
				e.write("notes.md", "mine\n")
				live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Be brief.\n", "gone/x.md": "x\n", "one": "a file\n", "two/x.md": "x\n"}, "bin/run", "one/x.md", "two")
				e.bootProcess("")
				e.settled()
				want := e.gw.Files(live)
				want["notes.md"] = "mine\n"
				e.holds(want, " M notes.md")
			})
			t.Run("and the agent edits", func(t *testing.T) {
				e, _, want := begin(t)
				for name, text := range map[string]string{"AGENTS.md": e.read("AGENTS.md") + "Mine.\n", "notes.md": "mine\n", "own.md": "own\n"} {
					e.write(name, text)
					want[name] = text
				}
				e.bootProcess("")
				e.settledOrigin()
				e.healed()
				e.holds(want, " M AGENTS.md", " M notes.md", "?? own.md")
			})
			t.Run("and the agent commits", func(t *testing.T) {
				e, _, want := begin(t)
				os.Remove(e.copy(".git/HEAD.lock"))
				os.Remove(e.copy(".git/refs/heads/main.lock"))
				for name, text := range map[string]string{"AGENTS.md": e.read("AGENTS.md") + "Mine.\n", "notes.md": "mine\n"} {
					e.write(name, text)
					want[name] = text
					e.git("-c", "core.hooksPath=/dev/null", "commit", "-qm", name, "--", name)
				}
				mine := e.id("HEAD")
				e.bootProcess("")
				e.settledOrigin()
				e.healed()
				if e.holds(want); e.id("HEAD") != mine {
					t.Errorf("HEAD is at %s, the agent's commit is %s", e.id("HEAD"), mine)
				}
			})
		})
	}
}

func TestTakingBackAMoveIsCut(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a line of a long file\n", 1000)
	e := newEnv(t)
	e.gw.SetDirectory(map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n", "gone.md": "x\n", "long.md": "old\n" + long})
	e.boot()
	e.created()
	e.stop()
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Be kind.\n", "long.md": "new\n" + long, "new/y.md": "y\n"}, "gone.md")
	e.cutAt("read-tree -m -u", `"$git" "$@" && die`)
	e.cutAt("restore", `"$git" "$@" && die`)
	e.cutAt("--diff-filter=a", `"$git" show HEAD:long.md | head -c 5000 > long.md && : > AGENTS.md && die`)
	e.bootProcess("")
	e.settled()
	e.holds(e.gw.Files(live))
}

func TestTheFirstWorkingCopyIsCut(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"before the first file": `die`,
		"while a file is made":  `"$git" "$@" && : > AGENTS.md && rm bin/run && touch .git.new/.git/index.lock && die`,
		"while one is written":  `"$git" "$@" && printf '#!/bin/' > bin/run && die`,
		"after the last file":   `"$git" "$@" && die`,
	} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another version %v", name, again), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.gw.SetDirectory(firstFiles)
				e.write("own.md", "own\n")
				e.cutAt("checkout-index", script)
				e.write("skills/a/x.md", "mine\n")
				if again {
					e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Be kind.\n", "skills/b/y.md": "y\n"}, "bin/run")
				}
				e.bootProcess("")
				e.created()
				want := e.gw.Files(e.gw.LiveCommit())
				want["own.md"], want["skills/a/x.md"] = "own\n", "mine\n"
				e.holds(want, " M skills/a/x.md", "?? own.md")
			})
		}
	}
}

func TestAMoveThatFailsHalfwayIsTakenBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	old := e.gw.SetDirectory(map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n", "closed/x.md": "x\n"})
	e.boot()
	e.created()
	e.as(func() error { return os.Chmod(e.copy("closed"), 0o555) })
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Be kind.\n", "closed/x.md": "y\n", "new/y.md": "y\n"})
	e.uses(live)
	e.tidy()
	e.holds(e.gw.Files(old))
	e.as(func() error { return os.Chmod(e.copy("closed"), 0o755) })
	e.dir.Tidy()
	e.settled()
	e.holds(e.gw.Files(live))
}

func TestTheAgentCommitsAtEveryStepOfAMove(t *testing.T) {
	t.Parallel()
	before := map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n", "both.md": "old\n", "closed/x.md": "x\n"}
	next := map[string]string{"both.md": "theirs\n", "closed/x.md": "y\n", "theirs.md": "theirs\n"}
	for _, step := range []struct {
		before         string
		locked, closed bool // the closed directory makes git fail halfway
	}{
		{before: "add --refresh ."}, {before: "read-tree -n -m -u"}, {before: "read-tree -m -u", locked: true}, {before: "update-ref -m", locked: true},
		{"rev-parse --verify HEAD", true, true}, {"reset", true, true}, {"restore", true, true}, {"--diff-filter=a", true, true},
	} {
		for _, name := range []string{"both.md", "own.md"} {
			t.Run(step.before+", "+name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				e.gw.SetDirectory(before)
				e.boot()
				e.created()
				e.stop()
				if step.closed {
					e.as(func() error { return os.Chmod(e.copy("closed"), 0o555) })
				}
				e.gw.Commit("The developer's", next)
				began, ended := filepath.Join(e.root, "home/user/began"), filepath.Join(e.root, "home/user/ended")
				e.bootBefore(step.before, `if mkdir '`+began+`'; then
		env -i PATH="$PATH" HOME="$HOME" sh -c 'echo mine > `+name+`; git add -A && git -c core.hooksPath=/dev/null commit -qm Mine' > '`+began+`/out' 2>&1
		mv '`+began+`/out' '`+ended+`'
	fi 2> /dev/null`)
				var out []byte
				e.eventually("the agent commits", func() (done bool) {
					var err error
					out, err = os.ReadFile(ended)
					return err == nil
				})
				if refused := strings.Contains(string(out), ".git/index.lock': File exists."); refused != step.locked || !refused && len(out) > 0 {
					t.Errorf("git add and git commit print %q", out)
				}
				e.eventually("the agent commits when the lock is gone", func() bool {
					_, err := e.try(e.copy(""), "sh", "-c", "git add -A && test -z \"$(git status --porcelain)\" || git commit -qm Mine")
					return err == nil
				})
				e.as(func() error { return os.Chmod(e.copy("closed"), 0o755) })
				mine := e.id("main^{/^Mine}")
				if got, has := e.git("show", "--format=", "--name-only", mine), e.git("show", mine+":"+name); got != name+"\n" || has != "mine\n" {
					t.Errorf("the agent's commit changes %q, and %s is %q", got, name, has)
				}
				if out, err := e.try(e.copy(""), "git", "pull", "-q", "--no-edit"); err != nil {
					if e.write(name, "mine\n"); !strings.Contains(out, "CONFLICT") || name == "own.md" {
						t.Errorf("git pull: %v\n%s", err, out)
					}
					e.git("commit", "-qam", "Both")
				}
				e.settled()
				want := maps.Clone(before)
				maps.Copy(want, next)
				want[name] = "mine\n"
				e.holds(want)
			})
		}
	}
}

func TestAVersionLeavesTheOrigHeadOfTheAgent(t *testing.T) {
	t.Parallel()
	for file, waits := range map[string]bool{"theirs.md": false, "AGENTS.md": true} {
		t.Run(fmt.Sprintf("the version waits: %v", waits), func(t *testing.T) {
			t.Parallel()
			e := start(t)
			first := e.id("HEAD")
			e.write("AGENTS.md", "One.\n")
			e.commit("One")
			e.settled()
			e.git("reset", "-q", "--hard", first)
			e.git("merge", "-q", "--ff-only", "origin/main")
			e.write("AGENTS.md", "Mine.\n")
			live := e.gw.Commit("The developer's", map[string]string{file: "Theirs.\n"})
			e.uses(live)
			e.settledOrigin()
			e.tidy()
			if moved, orig := e.id("main") == live, e.id("ORIG_HEAD"); moved == waits || orig != first {
				t.Errorf("the copy moved: %v; ORIG_HEAD is %s, the agent's git made it %s", moved, orig, first)
			}
		})
	}
}

func TestTheDaemonIsStoppedWhileItMovesTheWorkingCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	exported := make(chan struct{}, 100)
	e.onStep = func(name string) {
		if name == "exported" {
			exported <- struct{}{}
		}
	}
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	cut := 0
	for i := range 25 {
		for len(exported) > 0 {
			<-exported
		}
		files := map[string]string{}
		for j := range 8 {
			files[fmt.Sprintf("skills/s%d/SKILL.md", j)] = fmt.Sprintf("Version %d.\n", i)
		}
		live := e.gw.Commit("The developer's", files)
		<-exported
		for _, name := range []string{".git/" + moving, ".git/" + ownIndex + ".lock"} {
			for end := time.Now().Add(time.Second); time.Now().Before(end); {
				if _, err := os.Lstat(e.copy(name)); err == nil {
					break
				}
			}
		}
		time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond)
		e.stop()
		if e.id("main") != live && e.git("status", "--porcelain") != "" {
			cut++
		}
		e.boot()
		e.settled()
		if e.holds(e.gw.Files(live)); t.Failed() {
			t.Fatalf("round %d", i)
		}
	}
	t.Logf("%d of 25 stops cut the move", cut)
}

func TestAVersionMeetsAGitThatHasTheBranch(t *testing.T) {
	t.Parallel()
	for name, stopped := range map[string]bool{"and waits": false, "and the daemon is stopped": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			stands := e.gw.Files(e.gw.SetDirectory(firstFiles))
			e.boot()
			e.created()
			lock := e.copy(".git/refs/heads/main.lock")
			e.as(func() error { return os.WriteFile(lock, nil, 0o644) })
			live := e.gw.Commit("The developer's", map[string]string{"theirs.md": "theirs\n"})
			e.eventually("paddockd has the lock on HEAD", func() bool {
				_, err := os.Lstat(e.copy(".git/HEAD.lock"))
				return err == nil
			})
			if stopped {
				e.stop()
				e.boot()
			} else {
				e.healed()
				e.holds(stands)
				os.Remove(lock)
				live = e.gw.Commit("Another", map[string]string{"theirs.md": "theirs again\n"})
			}
			e.settled()
			e.holds(e.gw.Files(live))
		})
	}
}

func TestAMergeThatTheAgentHasNotCommittedStays(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "Mine.\n")
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs.\n"}, "bin/run")
	e.uses(live)
	e.settledOrigin()
	e.tidy()
	e.git("checkout", "-q", "AGENTS.md")
	e.git("merge", "-q", "--no-ff", "--no-commit", live)
	e.tidy()
	e.holds(e.gw.Files(live), "M  AGENTS.md", "D  bin/run")
}

func TestARefusedMoveTakesNoLock(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"AGENTS.md", "uv.lock"} {
		t.Run(name, func(t *testing.T) { // the home's path has the name in it, too
			t.Parallel()
			e := newEnv(t)
			want := map[string]string{"paddock.yaml": "instructions: AGENTS.md\n", "AGENTS.md": "Be brief.\n", name: "First.\n"}
			e.gw.SetDirectory(want)
			e.boot()
			e.created()
			e.write(name, "Mine.\n")
			e.quiet()
			e.as(func() error { return os.WriteFile(e.copy(".git/index.lock"), nil, 0o644) })
			live := e.gw.Commit("The developer's", map[string]string{name: "Theirs.\n"})
			e.uses(live)
			e.settledOrigin()
			e.tidy()
			if log := e.log.String(); strings.Contains(log, ".lock") {
				t.Errorf("the refused move waits for a lock: %s", log)
			}
			e.as(func() error { return os.Remove(e.copy(".git/index.lock")) })
			want[name] = "Mine.\n"
			if e.holds(want, " M "+name); e.id("origin/main") != live {
				t.Errorf("origin/main is at %s, live is %s", e.id("origin/main"), live)
			}
		})
	}
}

func TestAMoveWaitsForALongCommitOfTheAgent(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.quiet()
	e.as(func() error { return os.WriteFile(e.copy(".git/index.lock"), nil, 0o644) })
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs.\n"}, "bin/run")
	e.uses(live)
	e.settledOrigin()
	e.eventually("the daemon gives up", func() bool { return strings.Contains(e.log.String(), "index.lock") })
	want := maps.Clone(firstFiles)
	want["AGENTS.md"] = ""
	e.write("AGENTS.md", "")
	e.as(func() error { return os.Remove(e.copy(".git/index.lock")) })
	e.tidy()
	e.holds(want, " M AGENTS.md")
}

func TestAVersionLeavesWhatTheAgentHasStaged(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "Mine.\n")
	e.git("add", "AGENTS.md")
	e.write("skills/a/x.md", "x2\n")
	live := e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs.\n", "skills/a/x.md": "x2\n"})
	e.uses(live)
	e.settledOrigin()
	e.tidy()
	if status := e.git("status", "--porcelain"); status != "M  AGENTS.md\n M skills/a/x.md\n" || e.read("AGENTS.md") != "Mine.\n" {
		t.Errorf("git status prints %q", status)
	}
}

func TestLocksThatKilledGitsLeftAreDropped(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.quiet()
	e.stop()
	locks := []string{e.state("agt_1.git/config.lock")}
	if err := os.WriteFile(locks[0], nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.lock", "HEAD.lock", "objects/maintenance.lock", "refs/heads/main.lock", "refs/remotes/origin/main.lock", originRef + ".lock", "packed-refs.lock"} {
		lock := filepath.Join(e.copy(".git"), name)
		locks = append(locks, lock)
		e.as(func() error { return os.WriteFile(lock, nil, 0o644) })
	}
	running, soon := filepath.Join(e.copy(".git"), "refs/tags/v1.lock"), time.Now().Add(time.Minute)
	expired := e.copy(".git/logs/refs/heads/mine")
	e.as(func() error {
		return errors.Join(os.WriteFile(running, nil, 0o644), os.Chtimes(running, soon, soon), os.WriteFile(expired, nil, 0o644))
	})
	e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
	e.boot()
	e.uses(e.gw.LiveCommit())
	e.settled()
	e.write("AGENTS.md", "More.\n")
	if got := e.commit("More"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("git commit printed %q", got)
	}
	e.settled()
	for _, name := range locks {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Lstat(running); err != nil {
		t.Errorf("the lock of a git that began after paddockd: %v", err)
	}
	if _, err := os.Lstat(expired); err != nil {
		t.Errorf("a log without an entry: %v", err)
	}
}

func TestWhatAKilledWriteLeftIsRemoved(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.stop()
	left := []string{e.state("agt_1.git/.kept.json-1"), e.state("agt_1.git/objects/pack/tmp_pack_1"), e.state(".told-22"), e.state(".setup.json-333")}
	for _, name := range left {
		if err := os.WriteFile(name, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	live := e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
	e.boot()
	e.uses(live)
	for _, name := range left {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestALockThatAGitLeavesWhileTheDaemonRunsIsDropped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.age = time.Hour
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	e.write("AGENTS.md", "Mine.\n")
	lock := e.copy(".git/index.lock")
	cmd := exec.Command("git", "-c", "core.editor=sleep 60; false", "commit", "-qaem", "Mine")
	cmd.Dir, cmd.SysProcAttr = e.copy(""), &syscall.SysProcAttr{}
	e.user.Cmd(cmd)
	cmd.SysProcAttr.Setpgid = true
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	e.eventually("git commit has its lock", func() bool { _, err := os.Lstat(lock); return err == nil })
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Wait()
	before := time.Now().Add(-2 * staleLock)
	e.as(func() error { return os.Chtimes(lock, before, before) })
	want := e.gw.Files(e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"}))
	e.settled()
	want["AGENTS.md"] = "Mine.\n"
	e.holds(want, " M AGENTS.md")
}

func TestNothingWaitsWhileTheStoreIsRepacked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	for i := range maxPacks {
		e.gw.Commit(fmt.Sprint("Version ", i), map[string]string{"n": fmt.Sprint(i, "\n")})
	}
	began, end := filepath.Join(e.root, "began"), filepath.Join(e.root, "end")
	e.bootBefore("repack", "touch '"+began+"'; while [ ! -e '"+end+"' ]; do sleep 0.1; done")
	e.created()
	e.eventually("the store is repacked", func() bool { _, err := os.Stat(began); return err == nil })
	e.write("AGENTS.md", "Mine.\n")
	if got := e.commit("Mine"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("git commit printed %q", got)
	}
	theirs := e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
	e.eventually("both versions are in use", func() bool {
		return strings.Contains(e.log.String(), "in use: "+e.id("HEAD~1")) && strings.Contains(e.log.String(), "in use: "+theirs)
	})
	if err := os.WriteFile(end, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.eventually("there is one pack of many", func() bool {
		packs, _ := filepath.Glob(e.state("agt_1.git/objects/pack/*.pack"))
		return len(packs) < maxPacks
	})
	e.settled()
}

func TestADamagedStoreIsMadeWhole(t *testing.T) {
	t.Parallel()
	for what, damage := range map[string]string{
		"HEAD is empty":            ": > HEAD",
		"the settings are empty":   ": > config",
		"the settings are zeros":   "head -c 99 /dev/zero > config",
		"the attributes are empty": ": > info/attributes",
		"last is empty":            ": > last",
		"the first index is empty": ": > $(ls -tr objects/pack/*.idx | head -1)",
		"the first pack is cut":    "truncate -s 99 $(ls -tr objects/pack/*.pack | head -1)",
		"the tree of bin is overwritten": "p=$(ls -tr objects/pack/*.pack | head -1); " +
			"at=$(git verify-pack -v $p | awk '$2 == \"tree\" && ++n == 2 {print $5}'); " +
			"printf '\\0\\0\\0\\0' | dd of=$p bs=1 seek=$((at + 2)) conv=notrunc",
		"the second pack is gone":  "rm $(ls -t objects/pack/*.pack | head -1)",
		"the objects are gone":     "rm -r objects",
		"nothing of git's is left": "rm -r HEAD config info objects refs",
	} {
		for _, newer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a newer version %t", what, newer), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				first := e.gw.SetDirectory(firstFiles)
				e.boot()
				e.created()
				os.Remove(e.copy("bin/run"))
				e.gw.Commit("The developer's", map[string]string{"skills/a/x.md": "x2\n", ".gitattributes": "* export-ignore\n"})
				e.settled()
				e.quiet()
				e.stop()
				e.inUse.Store(nil)
				cmd := exec.Command("sh", "-c", "chmod -R u+w objects; "+damage)
				cmd.Dir = e.state("agt_1.git")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				if newer {
					e.gw.Commit("The next", map[string]string{"skills/a/x.md": "x3\n"})
				}
				e.boot()
				live := e.gw.LiveCommit()
				want := e.gw.Files(live)
				for name := range want {
					if got, err := os.ReadFile(filepath.Join(e.uses(live).Dir, name)); err != nil || string(got) != want[name] {
						t.Errorf("the version has %s with %q, %v, want %q", name, got, err, want[name])
					}
				}
				e.settled()
				delete(want, "bin/run")
				e.holds(want, " D bin/run")
				if got := e.git("log", "--format=%H"); !strings.HasSuffix(got, first+"\n") {
					t.Errorf("the history is %q", got)
				}
				e.git("checkout", "-q", "bin/run")
				e.write("AGENTS.md", "Mine\n")
				if got := e.commit("Mine"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
					t.Errorf("git commit printed %q", got)
				}
			})
		}
	}
}

func TestAConnectionThatBreaksInsideAPackIsNoDamage(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.quiet()
	e.gw.CutPacks(status.Error(codes.Unavailable, "gone"))
	e.uses(e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"}))
	if log := e.log.String(); !strings.Contains(log, "gone") || strings.Contains(log, "comes anew") {
		t.Error("the pack was not cut, or every pack came again")
	}
}

// A power cut leaves the files empty that were not on the disk yet: those of git that are new, and those of the copy.
func TestThePowerGoesRightAfter(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		last func(e *env)
		then func(e *env)
	}{
		"the first copy": {nil, func(e *env) {
			e.wantNotLive(tells("## main", " M AGENTS.md", " D bin/run", " M paddock.yaml", " M skills/a/x.md", "?? new.md"))
			e.git("checkout", "-q", ".")
			want := maps.Clone(firstFiles)
			want["new.md"] = "mine\n"
			e.holds(want, "?? new.md")
		}},
		"a version that the copy could not take": {func(e *env) {
			e.gw.Commit("The developer's", map[string]string{"new.md": "theirs\n"})
		}, func(e *env) {
			e.git("rev-parse", "mine")
			e.as(func() error { return os.Remove(e.copy("new.md")) })
			e.git("pull", "-q")
		}},
		"a version of the template": {func(e *env) {
			e.gw.AddTemplate("acme", 2, map[string]string{"theirs.md": "theirs\n"})
		}, func(e *env) {
			e.git("rev-parse", "mine", "template-2^{tree}")
			e.git("pull", "-q")
		}},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.gw.SetDirectory(firstFiles)
			e.gw.AddTemplate("acme", 1, firstFiles)
			e.boot()
			e.created()
			e.quiet()
			e.git("branch", "mine")
			e.write("new.md", "mine\n")
			e.as(func() error { return os.Remove(e.copy("bin/run")) })
			const written = "find .git/HEAD .git/objects .git/refs .git/logs AGENTS.md paddock.yaml skills -type f | sort"
			on := ""
			if c.last != nil {
				on, _ = e.try(e.copy(""), "sh", "-c", written)
				c.last(e)
				e.settledOrigin()
				e.quiet()
			}
			e.stop()
			e.inUse.Store(nil)
			names, _ := e.try(e.copy(""), "sh", "-c", written)
			for name := range strings.Lines(names) {
				if !strings.Contains(on, name) {
					name = e.copy(strings.TrimSpace(name))
					e.as(func() error { return errors.Join(os.Chmod(name, 0o644), os.Truncate(name, 0)) })
				}
			}
			e.boot()
			e.uses(e.gw.LiveCommit())
			e.settledOrigin()
			e.quiet()
			c.then(e)
			e.write("AGENTS.md", "Mine\n")
			if got := e.commit("Mine"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
				t.Errorf("git commit printed %q", got)
			}
			e.settled()
		})
	}
}

func TestWhatTheAgentCommitsIsOnTheDisk(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "Mine\n")
	trace := filepath.Join(e.root, "home/user/trace")
	if out, err := e.try(e.copy(""), "env", "GIT_TRACE2_EVENT="+trace, "git", "commit", "-qam", "Mine"); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, err := os.ReadFile(trace)
	if err != nil || !bytes.Contains(b, []byte("writeout-only")) || !bytes.Contains(b, []byte("hardware-flush")) {
		t.Errorf("git does not count that it synced the objects, the index and the branch: %v\n%s", err, b)
	}
}

func TestAGitThatStillRunsKeepsItsLock(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.quiet()
	e.stop()
	lock := filepath.Join(e.copy(".git"), "index.lock")
	e.as(func() error { return os.WriteFile(lock, nil, 0o644) })
	e.gitRuns.Store(true)
	e.onStep = func(step string) {
		if step != "tidied" || !e.gitRuns.Load() {
			return
		}
		if _, err := os.Lstat(lock); err != nil || !strings.Contains(e.log.String(), "index.lock") {
			t.Errorf("the lock of a git that runs: %v", err)
		}
		e.gitRuns.Store(false)
	}
	e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
	e.boot()
	e.uses(e.gw.LiveCommit())
	e.settled()
	if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the lock of a git that is over: %v", err)
	}
}

func TestACommitIsLiveWhileAnotherGitMovesItsTrackingRef(t *testing.T) {
	t.Parallel()
	e := start(t)
	lock := filepath.Join(e.copy(".git"), "refs/remotes/origin/main.lock")
	e.as(func() error { return os.WriteFile(lock, nil, 0o644) })
	e.write("AGENTS.md", "More.\n")
	if got := e.commit("More"); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
		t.Errorf("git commit printed %q", got)
	}
	e.as(func() error { return os.Remove(lock) })
	e.settled()
}

func TestACheckThatIsKilledRebuildsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	bin, kill := t.TempDir(), filepath.Join(e.root, "kill")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ -e '` + kill + `' ]; then
	case "$*" in
	*"/.paddock/.git/config --null --list") kill -9 $$ ;;
	esac
fi
exec '` + real + `' "$@"
`
	if err := errors.Join(os.Chmod(bin, 0o755), os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755)); err != nil {
		t.Fatal(err)
	}
	e.bootProcess("", "PATH="+bin+":"+os.Getenv("PATH"))
	e.created()
	later := e.later()
	mark := e.copy(".git/mark")
	for _, name := range []string{kill, mark} {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"one", "two"} {
		e.write("AGENTS.md", text+"\n")
		if got := e.commit(text); !slices.Equal(got, []string{"Live: " + e.id("HEAD")[:7]}) {
			t.Errorf("git commit printed %q", got)
		}
		time.Sleep(time.Second)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Errorf(".git was made anew: %v", err)
	}
	if got, err := e.try(e.copy(""), "git", "rev-parse", "later"); strings.TrimSpace(got) != later {
		t.Errorf("the branch that was not pushed is at %q, %v, want %s", got, err, later)
	}
	if err := os.Remove(kill); err != nil {
		t.Fatal(err)
	}
	e.settled()
}

// later is a commit on a branch that is not pushed.
func (e *env) later() string {
	e.t.Helper()
	e.git("switch", "-qc", "later")
	e.write("later", "1\n")
	e.commit("For later")
	defer e.git("switch", "-q", "main")
	return e.id("later")
}

func (e *env) getsBack(later, why string) {
	e.t.Helper()
	if got := e.log.String(); !strings.Contains(got, why) {
		e.t.Errorf("the log does not say %q", why)
	}
	e.git("fetch", "-q", ".git/broken.git", "later:later")
	if got := e.id("later"); got != later {
		e.t.Errorf("the branch is at %s, not at %s", got, later)
	}
}

func TestTheRepositoryIsMadeAnewOnlyIfItIsBroken(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		script       string
		runs, broken bool
		why          string
	}{
		"the agent begins a branch":        {script: "git branch -m main mine && git switch -q --orphan fresh"},
		"a git is changing the settings":   {script: "git config --unset user.name && touch .git/config.lock"},
		"a git moves main at this moment":  {script: "rm .git/refs/heads/main", runs: true},
		"main is gone":                     {script: "rm .git/refs/heads/main", broken: true, why: "Not a valid object name refs/heads/main"},
		"a line of the settings is broken": {script: `printf '[alias\n' >> .git/config`, broken: true, why: "bad config line"},
		"the daemon was cut meanwhile":     {script: "mkdir -p .git.new/.git && mv .git .git.new/.git/broken.git", broken: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := start(t)
			later := e.later()
			e.quiet()
			e.gitRuns.Store(test.runs)
			if out, err := e.try(e.copy(""), "sh", "-c", test.script); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			e.tidy()
			if _, err := e.try(e.copy(""), "git", "rev-parse", "--verify", "later"); (err != nil) != test.broken {
				t.Errorf("a branch that only the copy has: %v", err)
			}
			if test.broken {
				e.getsBack(later, test.why)
			}
		})
	}
}

func TestAGitWithoutMemoryCostsNoBranch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.gw.SetDirectory(firstFiles)
	full := filepath.Join(e.root, "home/user/full")
	e.bootBefore("config", `case "$*" in *"/.paddock/.git/config --null --list")
		test -e '`+full+`' && test ! -e .git/broken.git && echo 'fatal: Out of memory, malloc failed' >&2 && exit 128 ;;
	esac`)
	e.created()
	later := e.later()
	e.as(func() error { return os.WriteFile(full, nil, 0o644) })
	e.gw.Commit("The developer's", map[string]string{"theirs": "1\n"})
	e.eventually("the repository is made anew", func() bool {
		_, err := e.try(e.copy(""), "git", "rev-parse", "--verify", "later")
		return err != nil
	})
	e.settled()
	e.getsBack(later, "Out of memory")
}

func TestABrokenRepositoryIsKeptForAWhile(t *testing.T) {
	t.Parallel()
	e := start(t)
	age := func(name string, days int) {
		at := time.Now().AddDate(0, 0, -days)
		e.as(func() error { return os.Chtimes(e.copy(name), at, at) })
	}
	for _, breaks := range []struct{ branch, script string }{{"first", "echo '[broken' > .git/config"}, {"second", "chmod 000 .git"}} {
		e.git("branch", breaks.branch)
		e.quiet()
		age(".git", 40)
		if out, err := e.try(e.copy(""), "sh", "-c", breaks.script); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		e.tidy()
	}
	if got := e.git("--git-dir=.git/broken.git", "branch", "--format=%(refname:short)"); got != "main\nsecond\n" {
		t.Errorf("the repository that is kept has the branches %q", got)
	}
	for _, name := range []string{".git/broken.git/broken.git", ".git.new"} {
		if _, err := os.Lstat(e.copy(name)); err == nil {
			t.Errorf("%s is there", name)
		}
	}
	for _, days := range []int{29, 31} {
		age(".git/broken.git", days)
		e.tidy()
		if _, err := os.Lstat(e.copy(".git/broken.git")); (err == nil) != (days < 30) {
			t.Errorf("after %d days: %v", days, err)
		}
	}
}

func TestTheWaitForALockIsAsLongWithEveryGit(t *testing.T) {
	for _, itself := range []time.Duration{time.Second, 0} { // git 2.56 waits for a lock itself
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			err := locked(t.Context(), func() error { time.Sleep(itself); return fs.ErrExist })
			if took := time.Since(began); err == nil || took < lockWait || took > lockWait+2*time.Second {
				t.Errorf("a git that waits %s: %v after %s", itself, err, took)
			}
		})
	}
}

func TestMainIsNotGoneWhileAGitRenamesIt(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]func(e *env){
		"the developer commits": func(e *env) {
			e.renameMain()
			e.gw.Commit("Theirs", map[string]string{"theirs": "1\n"})
			e.settled()
		},
		"a push that was kept is sent": func(e *env) {
			e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
			e.write("AGENTS.md", "Mine\n")
			e.commit("Mine")
			mine := e.id("HEAD")
			e.renameMain()
			e.gw.FailCalls(nil)
			e.eventually("the push is decided", func() bool { return e.decided.Load() == 1 })
			if live := e.gw.LiveCommit(); live != mine {
				e.t.Errorf("%.7s is live, not %.7s", live, mine)
			}
		},
		"the agent is told what is not live": func(e *env) {
			e.refuse()
			e.write("AGENTS.md", "Mine\n")
			e.commit("Mine")
			want := tells("## main", e.id("HEAD")[:7]+" Mine")
			e.renameMain()
			e.wantNotLive(want)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := start(t)
			test(e)
			if e.renames.Load() {
				t.Error("nobody has asked whether a git runs")
			}
		})
	}
}

func TestBothSidesCommitAtOnce(t *testing.T) {
	t.Parallel()
	e := start(t)
	const rounds = 25
	theirs := make(chan struct{})
	go func() {
		defer close(theirs)
		for i := range rounds {
			e.gw.Commit(fmt.Sprint("theirs ", i), map[string]string{fmt.Sprint("theirs-", i): "1\n", "shared": fmt.Sprintf("theirs %d\n", i)})
			time.Sleep(time.Duration(rand.IntN(120)) * time.Millisecond)
		}
	}()
	live := func(out string) bool {
		return slices.ContainsFunc(lines(out), func(l string) bool { return strings.HasPrefix(l, "Live: ") })
	}
	git := func(args ...string) (out string, conflict bool) { // the agent tries again while another git has a lock
		e.eventually("git "+args[0], func() (done bool) {
			var err error
			out, err = e.try(e.copy(""), append([]string{"git"}, args...)...)
			conflict = strings.Contains(out, "CONFLICT")
			if done = err == nil || conflict; !done && !strings.Contains(out, "cannot lock ref") && !strings.Contains(out, ".lock") {
				t.Fatalf("git %q: %v\n%s", args, err, out)
			}
			return done
		})
		return out, conflict
	}
	merge := func() string {
		out, conflict := git("pull", "-q", "--no-edit")
		if conflict {
			e.write("shared", fmt.Sprintf("both %d\n", rand.Int()))
			git("add", "shared")
			out, _ = git("commit", "-q", "--no-edit")
		}
		return out
	}
	pulls := 0
	for i := range rounds {
		e.write(fmt.Sprint("mine-", i), "1\n")
		e.write("shared", fmt.Sprintf("mine %d\n", i))
		git("add", "-A")
		out, _ := git("commit", "-qm", fmt.Sprint("mine ", i))
		for n := 0; !live(out); n++ {
			if n == 100 {
				t.Fatalf("never live: %s", out)
			}
			if got := lines(out); len(got) > 0 && !strings.HasPrefix(got[0], "Rejected: your copy is behind") {
				t.Fatalf("round %d printed %q", i, got)
			}
			pulls++
			out = merge()
			if out == "" && e.id("HEAD") == e.gw.LiveCommit() {
				break
			}
		}
	}
	<-theirs
	e.settledOrigin()
	if merge(); e.gw.LiveCommit() != e.id("HEAD") {
		t.Errorf("after git pull the copy is at %s, live is %s", e.id("HEAD"), e.gw.LiveCommit())
	}
	e.settled()
	files := e.gw.Files(e.gw.LiveCommit())
	for i := range rounds {
		for _, side := range []string{"mine-", "theirs-"} {
			if name := fmt.Sprint(side, i); files[name] != "1\n" || e.read(name) != "1\n" {
				t.Errorf("%s is lost", name)
			}
		}
	}
	if got := e.git("status", "--porcelain", "--branch"); got != "## main...origin/main\n" {
		t.Errorf("git status = %q", got)
	}
	t.Logf("%d pulls", pulls)
}

func TestAPushHoldsTheSandboxWhileItCanBeSent(t *testing.T) {
	t.Parallel()
	e := start(t)
	if e.dir.Sending() {
		t.Error("nothing is pushed, and it holds")
	}
	e.gw.SetDown(true)
	e.eventually("the link is down", func() bool { return !e.gw.Connected() })
	offline := e.hooked("Offline")
	e.eventually("a push that is being decided holds", e.dir.Sending)
	<-offline.done
	e.eventually("a push that is kept holds once it is due", e.dir.Sending)
	e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
	e.gw.SetDown(false)
	e.eventually("between two tries it does not hold", func() bool { return e.gw.Connected() && !e.dir.Sending() })
	e.gw.FailCalls(nil)
	e.eventually("the commit is live", func() bool { return e.gw.LiveCommit() == offline.id })
	e.eventually("a push that is decided does not hold", func() bool { return !e.dir.Sending() })
}

func TestTheLinkIsDown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var waited atomic.Int64
	e.onStep = func(step string) {
		switch step {
		case "asked":
			waited.Store(-e.looks.Load())
		case "judged":
			waited.Add(e.looks.Load())
		}
	}
	e.gw.SetDirectory(firstFiles)
	e.boot()
	e.created()
	e.gw.SetDown(true)
	e.eventually("the link is down", func() bool { return !e.gw.Connected() })
	e.write("AGENTS.md", "Offline\n")
	if got := e.commit("Offline"); !slices.Equal(got, []string{notLiveYet}) {
		t.Errorf("git commit printed %q", got)
	}
	if n := waited.Load(); n == 0 || n > int64(offlineWait/pollEvery)+1 {
		t.Errorf("the push waited for %d looks at the link", n)
	}
	offline := e.id("HEAD")
	e.gw.SetDown(false)
	e.eventually("the commit is live", func() bool { return e.gw.LiveCommit() == offline })
	e.settled()
	e.nothingKept()
}
