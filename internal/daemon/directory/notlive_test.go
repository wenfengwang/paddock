// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (e *env) notLive() *NotLive {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	n, err := e.dir.NotLive(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) wantNotLive(want string) *NotLive {
	e.t.Helper()
	n := e.notLive()
	if n == nil {
		e.t.Fatalf("everything is live, want\n%s", want)
	}
	if n.Text != want {
		e.t.Fatalf("the text is\n%s\nwant\n%s", n.Text, want)
	}
	return n
}

// tells is the notice that has these lines of git's.
func tells(lines ...string) string {
	return "~/.paddock has changes that are not live, so they have no effect:\n  " + strings.Join(lines, "\n  ") +
		"\nTo put them into effect, commit them on main, then git push. It says what is in the way. If you are not done, ignore this."
}

func (e *env) refuse() {
	e.gw.Judge(func(*linkv1.PushCommit, map[string]string) ([]string, []string) { return nil, []string{"no."} })
}

func TestWhatIsNotLive(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(e *env)
		want    func(e *env) string
	}{
		"nothing": {func(e *env) { e.write("AGENTS.md", "One\n"); e.commit("One") }, nil},
		"changes": {
			func(e *env) {
				e.write("AGENTS.md", "One\n")
				e.write("scripts/x.ts", "1\n")
				e.write("a\nb", "1\n")
				e.write("说明.md", "1\n")
				e.write("\xff.md", "1\n")
				e.git("rm", "-q", "bin/run")
				e.git("add", "AGENTS.md")
			},
			func(*env) string {
				return tells("## main", "M  AGENTS.md", "D  bin/run", `?? "a\nb"`, "?? scripts/", "?? 说明.md", "?? \uFFFD.md")
			},
		},
		"many changes": {
			func(e *env) {
				for i := range 25 {
					e.write(fmt.Sprintf("f%02d", i), "1\n")
				}
			},
			func(*env) string {
				lines := []string{"## main"}
				for i := range 20 {
					lines = append(lines, fmt.Sprintf("?? f%02d", i))
				}
				return tells(append(lines, "and 5 more")...)
			},
		},
		"refused commits": {
			func(e *env) {
				e.refuse()
				e.write("AGENTS.md", "One\n")
				e.commit("One")
				e.write("AGENTS.md", "Two\n")
				e.commit("Two\n\nWith a body")
			},
			func(e *env) string {
				return tells("## main", e.id("HEAD")[:7]+" Two", e.id("HEAD~1")[:7]+" One")
			},
		},
		"a refused commit and a change": {
			func(e *env) {
				e.refuse()
				e.write("AGENTS.md", "One\n")
				e.commit("One")
				e.write("AGENTS.md", "Two\n")
			},
			func(e *env) string {
				return tells("## main", e.id("HEAD")[:7]+" One", " M AGENTS.md")
			},
		},
		"a commit on a branch": {
			func(e *env) {
				e.git("switch", "-qc", "try/it")
				e.write("AGENTS.md", "One\n")
				e.commit("One")
			},
			func(e *env) string {
				return tells("## try/it", e.id("HEAD")[:7]+" One")
			},
		},
		"a commit on no branch": {
			func(e *env) {
				e.git("switch", "-q", "--detach")
				e.write("AGENTS.md", "One\n")
				e.commit("One")
			},
			func(e *env) string {
				return tells("## HEAD (no branch)", e.id("HEAD")[:7]+" One")
			},
		},
		"a branch without a parent": {
			func(e *env) { e.git("switch", "-q", "--orphan", "new"); e.write("AGENTS.md", "One\n") },
			func(*env) string {
				return tells("## No commits yet on new", "?? AGENTS.md")
			},
		},
		"a branch without a commit": {func(e *env) { e.write("AGENTS.md", "One\n"); e.commit("One"); e.git("switch", "-qc", "old", "HEAD~1") }, nil},
		"an older version": {
			func(e *env) {
				e.write("AGENTS.md", "One\n")
				e.commit("One")
				e.git("reset", "-q", "--hard", "HEAD~1")
				e.write("b", "1\n")
			},
			func(e *env) string {
				return tells("## main", leftBehind(e.gw.LiveCommit()), "?? b")
			},
		},
		"the developer's commit does not fit in": {
			func(e *env) {
				e.write("AGENTS.md", "Mine\n")
				e.uses(e.gw.Commit("The developer's", map[string]string{"AGENTS.md": "Theirs\n"}))
			},
			func(*env) string {
				return tells("## main", " M AGENTS.md")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := start(t)
			before := time.Now()
			c.prepare(e)
			if c.want == nil {
				if n := e.notLive(); n != nil {
					t.Fatalf("the text is\n%s", n.Text)
				}
				return
			}
			after := time.Now()
			n := e.wantNotLive(c.want(e))
			if n.Changed.Before(before.Add(-10*time.Millisecond)) || n.Changed.After(after) {
				t.Errorf("changed at %v, not between %v and %v", n.Changed, before, after)
			}
		})
	}
}

func TestWhatItSaysPutsAChangeIntoEffect(t *testing.T) {
	t.Parallel()
	e := start(t)
	for i, how := range []func(text string) string{
		func(string) string { e.git("add", "-A"); return e.git("commit", "-qm", "Mine") },
		func(string) string { e.git("switch", "-q", "main"); return e.git("merge", "-q", "side") },
		func(text string) string { e.reset(text); return e.git("commit", "-qm", "Back") },
	} {
		switch i {
		case 0:
			e.write("AGENTS.md", "One\n")
		case 1:
			e.git("switch", "-qc", "side")
			e.write("AGENTS.md", "Two\n")
			e.commit("Two")
		case 2:
			e.git("reset", "-q", "--hard", "HEAD~1")
		}
		n := e.notLive()
		if n == nil {
			t.Fatalf("case %d: everything is live", i)
		}
		out := how(n.Text)
		if n := e.notLive(); n != nil || len(lines(out)) != 1 || !strings.HasPrefix(out, "Live: ") {
			t.Fatalf("case %d: git printed %q, and still not live: %v", i, out, n)
		}
	}
	if got := e.gw.Files(e.gw.LiveCommit())["AGENTS.md"]; got != "One\n" {
		t.Errorf("AGENTS.md is %q after going back", got)
	}
}

func TestAStateIsToldOnce(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.write("AGENTS.md", "One\n")
	e.dir.Told(e.notLive())
	e.write("AGENTS.md", "Two\n")
	if n := e.notLive(); n != nil {
		t.Fatalf("told again:\n%s", n.Text)
	}
	e.stop()
	e.boot()
	e.eventually("the version is in use", func() bool { return e.dir.live.Load() != nil })
	if n := e.notLive(); n != nil {
		t.Fatalf("told again after a restart:\n%s", n.Text)
	}
	e.write("b", "1\n")
	e.dir.Told(e.notLive())
	e.commit("Both")
	if n := e.notLive(); n != nil {
		t.Fatalf("not live after the commit:\n%s", n.Text)
	}
	e.write("AGENTS.md", "Three\n")
	if e.notLive() == nil {
		t.Fatal("the same file changed again after a commit, and nothing is said")
	}
	e.git("checkout", "-q", "AGENTS.md")
	e.git("reset", "-q", "--hard", "HEAD~1")
	e.dir.Told(e.notLive())
	e.git("merge", "-q", "--ff-only", "origin/main")
	e.notLive()
	e.git("reset", "-q", "--hard", "HEAD~1")
	if e.notLive() == nil {
		t.Fatal("it went back a second time, and nothing is said")
	}
}

func TestAKeptPushIsDecidedHoweverItEnds(t *testing.T) {
	for name, c := range map[string]struct {
		end  func(e *env)
		want func(e *env) string
	}{
		"the agent pushes again": {
			func(e *env) {
				e.gw.FailCalls(nil)
				e.write("AGENTS.md", "Two\n")
				e.commit("Two")
				e.write("b", "1\n")
			},
			func(e *env) string {
				return tells("## main", "?? b")
			},
		},
		"the agent takes it back": {
			func(e *env) {
				e.git("reset", "-q", "HEAD~1")
				e.gw.FailCalls(nil)
			},
			func(e *env) string {
				return tells("## main", " M AGENTS.md")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := start(t)
			e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
			e.write("AGENTS.md", "One\n")
			e.commit("One")
			if n, err := e.dir.NotLive(context.Background()); n != nil || !errors.Is(err, ErrUndecided) {
				t.Fatalf("while the push is kept: %v, %v", n, err)
			}
			c.end(e)
			e.eventually("the push is decided", func() bool { return e.decided.Load() == 1 })
			e.wantNotLive(c.want(e))
		})
	}
}

func TestAKeptPushIsNotToldBeforeItIsDecided(t *testing.T) {
	t.Parallel()
	e := start(t)
	e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
	e.write("AGENTS.md", "One\n")
	e.commit("One")
	if n, err := e.dir.NotLive(context.Background()); n != nil || !errors.Is(err, ErrUndecided) {
		t.Fatalf("while the push is kept: %v, %v", n, err)
	}
	e.refuse()
	e.gw.FailCalls(nil)
	e.eventually("the push is decided", func() bool { return e.decided.Load() == 1 })
	e.wantNotLive(tells("## main", e.id("HEAD")[:7]+" One"))
	if _, err := os.Stat(e.state("agt_1.git/kept.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the push is still kept: %v", err)
	}
}

func TestALiveCommitIsNotToldBeforeItsVersionIsInUse(t *testing.T) {
	commit := func(e *env, want string) {
		e.write("AGENTS.md", "One\n")
		if got := e.commit("One"); len(got) != 1 || !strings.HasPrefix(got[0], want) {
			e.t.Fatalf("git commit printed %q, want %q", got, want)
		}
	}
	heldPacks := func(e *env) { e.gw.HoldPacks(false) }
	for name, c := range map[string]struct {
		back   string
		commit func(e *env)
		arrive func(e *env)
	}{
		"AgentLive is on its way": {
			"Live: ",
			func(e *env) { e.gw.HoldLive(true); commit(e, "Live: ") },
			func(e *env) { e.gw.HoldLive(false) },
		},
		"its packs are on their way": {
			"Live: ",
			func(e *env) { e.gw.HoldPacks(true); commit(e, "Live: ") },
			heldPacks,
		},
		"its push was kept": {
			"Live: ",
			func(e *env) {
				e.gw.FailCalls(status.Error(codes.Unavailable, "the database is down"))
				commit(e, "Not live yet: ")
				e.gw.HoldPacks(true)
				e.gw.FailCalls(nil)
				e.eventually("the push is decided", func() bool { return e.decided.Load() == 1 })
			},
			heldPacks,
		},
		"the daemon has restarted": {
			"Not live yet: ",
			func(e *env) {
				e.gw.HoldPacks(true)
				commit(e, "Live: ")
				e.stop()
				e.boot()
				one := e.id("HEAD")
				e.eventually("the daemon knows the live version", func() bool {
					e.dir.mu.Lock()
					defer e.dir.mu.Unlock()
					return e.dir.latest.GetLive().GetCommit() == one
				})
			},
			heldPacks,
		},
		"it cannot be used here": {
			"Live: ",
			func(e *env) {
				e.gw.EditVersion(func(v *linkv1.Version) {
					if v.GetMessage() == "One" {
						v.Definition.Instructions = "gone.md"
					}
				})
				commit(e, "Live: ")
				e.eventually("the version cannot be used", func() bool { return e.failed.Load() != nil })
			},
			func(e *env) { e.gw.EditVersion(func(*linkv1.Version) {}) },
		},
	} {
		begin := func(t *testing.T) (e *env, first, one string) {
			t.Parallel()
			e = newEnv(t)
			e.wait = 100 * time.Millisecond
			e.gw.SetDirectory(firstFiles)
			e.boot()
			e.created()
			first = e.id("HEAD")
			c.commit(e)
			return e, first, e.id("HEAD")
		}
		t.Run(name, func(t *testing.T) {
			e, _, one := begin(t)
			if n := e.notLive(); n != nil {
				t.Errorf("a live commit is told:\n%s", n.Text)
			}
			e.write("b", "1\n")
			e.dir.Told(e.wantNotLive(tells("## main", "?? b")))
			if e.dir.live.Load().GetLive().GetCommit() == one {
				t.Fatal("the version is in use before it can be")
			}
			c.arrive(e)
			e.uses(one)
			if n := e.notLive(); n != nil {
				t.Errorf("told again once the version is in use:\n%s", n.Text)
			}
		})
		t.Run(name+", and the agent goes back", func(t *testing.T) {
			e, first, one := begin(t)
			e.git("reset", "-q", "--hard", first)
			e.reset(e.wantNotLive(tells("## main", leftBehind(one))).Text)
			if got := e.git("commit", "-qm", "Back"); !strings.HasPrefix(got, c.back) {
				t.Errorf("git commit printed %q, want %q", got, c.back)
			}
			c.arrive(e)
			e.uses(e.id("HEAD"))
			if n := e.notLive(); n != nil || e.id("HEAD~1") != one || e.read("AGENTS.md") != firstFiles["AGENTS.md"] {
				t.Errorf("the older version is not live on top of %s: %v", one[:7], n)
			}
		})
	}
}
