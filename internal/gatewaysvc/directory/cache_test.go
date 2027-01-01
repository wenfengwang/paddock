// SPDX-License-Identifier: AGPL-3.0-only

package directory_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

func TestEveryInstanceSeesEveryCommit(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	other, _ := g.instance()
	for i := range 5 {
		cache := g.cache
		if i%2 == 0 {
			cache = other
		}
		text := fmt.Sprintf("%d\n", i)
		g.must(g.commit(cache, "agt_1", directory.ByDeveloper, edit(directory.ByDeveloper, "Change", map[string]string{"AGENTS.md": text})))
		for name, cache := range map[string]*directory.Cache{"one": g.cache, "the other": other} {
			if got := g.read(cache, "agt_1", "")["AGENTS.md"]; got != text {
				t.Fatalf("after commit %d, %s instance reads %q", i, name, got)
			}
		}
	}
}

func TestTheLocalCopyMayBeLost(t *testing.T) {
	want := map[string]string{"AGENTS.md": "two\n", "paddock.yaml": "instructions: AGENTS.md\n"}
	for name, lose := range map[string]func(g *gateway) []string{
		"everything":             func(g *gateway) []string { return g.glob("") },
		"the directory it is in": func(g *gateway) []string { return []string{g.dir} },
		"the repository":         func(g *gateway) []string { return g.glob("agent-*") },
		"its HEAD":               func(g *gateway) []string { return g.glob("agent-*/HEAD") },
		"its references":         func(g *gateway) []string { return g.glob("agent-*/refs") },
		"its objects":            func(g *gateway) []string { return g.glob("agent-*/objects") },
		"a pack":                 func(g *gateway) []string { return g.glob("agent-*/objects/pack/*.pack")[:1] },
		"every index":            func(g *gateway) []string { return g.glob("agent-*/objects/pack/*.idx") },
		"what is being worked":   func(g *gateway) []string { return g.glob("work-*") },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateway(t)
			g.create("agt_1", map[string]string{"AGENTS.md": "one\n", "paddock.yaml": "instructions: AGENTS.md\n"})
			g.develop("agt_1", "Two", map[string]string{"AGENTS.md": "two\n"})
			remove := func() {
				t.Helper()
				paths := lose(g)
				if len(paths) == 0 {
					t.Fatal("there is nothing to lose")
				}
				for _, path := range paths {
					if err := os.RemoveAll(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			runs := 0
			err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
				if runs++; runs == 1 {
					remove()
				}
				tree, err := r.Tree(t.Context(), r.State.LiveCommit)
				if err != nil {
					return err
				}
				got := map[string]string{}
				for _, f := range tree.Files() {
					b, err := tree.Read(f.Path)
					if err != nil {
						return err
					}
					got[f.Path] = string(b)
				}
				if !maps.Equal(got, want) {
					t.Errorf("files = %v, want %v", got, want)
				}
				return nil
			})
			if err != nil {
				t.Errorf("lost while it is used: %v", err)
			}
			if name == "what is being worked" {
				return
			}
			remove()
			if got := g.read(g.cache, "agt_1", ""); !maps.Equal(got, want) {
				t.Errorf("lost between two uses: files = %v, want %v", got, want)
			}
			s := g.sandbox("agt_1")
			s.Write("AGENTS.md", "three\n")
			s.Commit("Three")
			remove()
			if _, err := s.push(); err != nil {
				t.Errorf("lost before a push: %v", err)
			}
		})
	}
}

func TestALossDoesNotRefuseACommit(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	s := g.sandbox("agt_1")
	s.Write("AGENTS.md", "two\n")
	id := s.Commit("Two")
	pack := s.Pack(id, "origin/main")
	runs := 0
	v, err := g.commit(g.cache, "agt_1", directory.ByAgent, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		if runs++; runs == 1 {
			for _, path := range g.glob("agent-*/objects/pack/*") {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
		}
		return g.taking(id, bytes.NewReader(pack))(ctx, r)
	})
	if err != nil || v.CommitID != id || runs != 2 {
		t.Errorf("version = %+v, %v after %d runs", v, err, runs)
	}
	runs = 0
	_, err = g.commit(g.cache, "agt_1", directory.ByAgent, func(ctx context.Context, r *directory.Repo) (*directory.Commit, error) {
		runs++
		return g.taking(strings.Repeat("a", 40), bytes.NewReader(pack))(ctx, r)
	})
	var refusal *directory.Refusal
	if !errors.As(err, &refusal) || runs != 1 {
		t.Errorf("a commit that the pack does not have: %v after %d runs, want a refusal after one", err, runs)
	}
}

func TestManyUseOneRepository(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "0\n"})
	other, _ := g.instance()
	var wg sync.WaitGroup
	for i := range 8 {
		cache := g.cache
		if i%2 == 0 {
			cache = other
		}
		wg.Go(func() {
			for {
				_, err := g.commit(cache, "agt_1", directory.ByDeveloper, edit(directory.ByDeveloper, fmt.Sprint("Commit ", i), map[string]string{fmt.Sprintf("notes/%d.md", i): "x\n"}))
				if errors.Is(err, directory.ErrStale) {
					continue
				}
				if err != nil {
					t.Errorf("commit %d: %v", i, err)
				}
				return
			}
		})
	}
	wg.Wait()
	if files := g.read(g.cache, "agt_1", ""); len(files) != 9 {
		t.Errorf("live files = %v, want all eight notes", files)
	}
}

func TestPacksAreMerged(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "0\n"})
	behind := g.sandbox("agt_1")
	other, otherDir := g.instance()
	g.read(other, "agt_1", "")
	for i := 1; i < 64; i++ {
		g.develop("agt_1", fmt.Sprint("Commit ", i), map[string]string{"AGENTS.md": fmt.Sprintln(i), fmt.Sprintf("notes/%02d.md", i): strings.Repeat("a note\n", i)})
		if i == 40 {
			g.read(other, "agt_1", "")
		}
	}
	halfway := g.sandbox("agt_1")
	if got := g.packs("agt_1"); len(got) != 64 {
		t.Fatalf("after 64 commits the packs are %v", got)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	waits, goesOn := filepath.Join(bin, "waits"), filepath.Join(bin, "goes-on")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *index-pack*) touch %s; while [ ! -e %s ]; do sleep 0.02; done;; esac\nexec %s \"$@\"\n", waits, goesOn, git)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	slow, _ := g.instance()
	var wg sync.WaitGroup
	read := func(who string, cache *directory.Cache, first func()) {
		wg.Go(func() {
			err := cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
				first()
				tree, err := r.Tree(t.Context(), r.State.LiveCommit)
				if err != nil {
					return err
				}
				_, err = tree.Read("AGENTS.md")
				return err
			})
			if err != nil {
				t.Errorf("%s: %v", who, err)
			}
		})
	}
	reading, ends := make(chan struct{}), make(chan struct{})
	read("a reader during the merge", other, func() { close(reading); <-ends })
	read("an instance that has the first of the packs when they are merged", slow, func() {})
	<-reading
	for _, err := os.Stat(waits); err != nil; _, err = os.Stat(waits) {
		time.Sleep(10 * time.Millisecond)
	}
	last := g.develop("agt_1", "Commit 64", map[string]string{"AGENTS.md": "64\n"})
	g.read(other, "agt_1", "")
	if err := os.WriteFile(goesOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	close(ends)
	wg.Wait()
	if got := fmt.Sprint(g.packs("agt_1")); got != "[64 65]" {
		t.Errorf("after 65 commits the packs are %v, want 64 and 65", got)
	}
	for name, dir := range map[string]string{"this instance": g.dir, "the other": otherDir} {
		g.read(g.cache, "agt_1", "")
		packs, err := filepath.Glob(filepath.Join(dir, "paddock-directory-*/agent-*/objects/pack/*.pack"))
		if err != nil || len(packs) != 2 {
			t.Errorf("%s keeps %d packs, want 2 (%v)", name, len(packs), err)
		}
	}
	fresh, _ := g.instance()
	want := g.read(g.cache, "agt_1", "")
	if got := g.read(fresh, "agt_1", ""); len(got) != 64 || !maps.Equal(got, want) {
		t.Errorf("a new instance reads %d files, want 64", len(got))
	}
	for name, s := range map[string]*sandbox{"a daemon that has the first pack": behind, "a daemon that has 64 packs": halfway, "a new daemon": g.sandbox("agt_1")} {
		s.Fetch()
		if got := s.Git("rev-list", "--count", "origin/main"); got != "65" {
			t.Errorf("%s has %s commits, want 65", name, got)
		}
		if got := s.Git("rev-parse", "origin/main"); got != last.CommitID {
			t.Errorf("%s has %s, want %s", name, got, last.CommitID)
		}
		s.Git("fsck", "--strict", "--connectivity-only")
	}
}

func (g *gateway) packs(agentID string) []int64 {
	g.t.Helper()
	rows, err := g.db.Pool.Query(g.t.Context(), `SELECT number FROM gw_agent_packs WHERE agent_id = $1 ORDER BY number`, agentID)
	if err != nil {
		g.t.Fatal(err)
	}
	numbers, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		g.t.Fatal(err)
	}
	return numbers
}

func TestPacksAreSentInParts(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	g.create("agt_2", map[string]string{"AGENTS.md": "another agent's\n"})
	s := g.sandbox("agt_1")
	var big strings.Builder
	for i := range 400_000 {
		fmt.Fprintf(&big, "%x ", i*2654435761)
	}
	s.Write("data.txt", big.String())
	s.Commit("Add data")
	if _, err := s.push(); err != nil {
		t.Fatal(err)
	}
	type sent struct {
		number int64
		bytes  int
		last   bool
	}
	collect := func(after int64) []sent {
		var parts []sent
		err := directory.SendPacks(t.Context(), g.db.Pool, "agt_1", after, func(number int64, part []byte, last bool) error {
			parts = append(parts, sent{number, len(part), last})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return parts
	}
	all := collect(0)
	if len(all) < 3 || all[0].number != 1 || !all[0].last {
		t.Fatalf("parts = %v", all)
	}
	for i, part := range all[1:] {
		last := i == len(all)-2
		if part.number != 2 || part.last != last || !last && part.bytes != 1<<20 || part.bytes > 1<<20 {
			t.Errorf("part %d of pack 2 = %+v", i, part)
		}
	}
	if got := collect(1); len(got) != len(all)-1 {
		t.Errorf("after pack 1 come %v", got)
	}
	if got := collect(2); len(got) != 0 {
		t.Errorf("after pack 2 come %v", got)
	}
	stop := errors.New("the daemon is gone")
	if err := directory.SendPacks(t.Context(), g.db.Pool, "agt_1", 0, func(int64, []byte, bool) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("err = %v, want the sender's", err)
	}
}

func TestTheRepositoriesUsedLongestAgoAreDropped(t *testing.T) {
	g := newGateway(t)
	text := func(agentID string) string { return strings.Repeat(agentID+"\n", 100) }
	for i := range 5 {
		id := fmt.Sprint("agt_", i)
		g.create(id, map[string]string{"AGENTS.md": text(id)})
		g.read(g.cache, id, "")
	}
	if got := len(g.glob("agent-*")); got != 5 {
		t.Fatalf("%d repositories are kept, want 5", got)
	}
	g.cache.Limit(3 * 70 << 10)
	g.read(g.cache, "agt_0", "")
	if got := len(g.glob("agent-*")); got != 3 {
		t.Errorf("%d repositories are kept, want 3", got)
	}
	packs := g.glob("agent-*/objects/pack/*.pack")
	g.read(g.cache, "agt_0", "")
	g.read(g.cache, "agt_4", "")
	if got := g.glob("agent-*/objects/pack/*.pack"); !slices.Equal(got, packs) {
		t.Errorf("reading what is kept changed the repositories from %v to %v", packs, got)
	}
	err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		for i := range 5 {
			id := fmt.Sprint("agt_", i)
			if got := g.read(g.cache, id, "")["AGENTS.md"]; got != text(id) {
				t.Errorf("%s reads %q", id, got)
			}
		}
		_, err := r.Tree(t.Context(), r.State.LiveCommit)
		return err
	})
	if err != nil {
		t.Errorf("a repository in use: %v", err)
	}
	if err := g.cache.Close(); err != nil {
		t.Fatal(err)
	}
	if left := g.glob(""); len(left) != 0 {
		t.Errorf("after Close there are %v", left)
	}
	if err := g.cache.Do(t.Context(), "agt_1", func(*directory.Repo) error { return nil }); err == nil {
		t.Error("the repositories work after Close")
	}
}

func TestTheHostDoesNotReachGit(t *testing.T) {
	g := newGateway(t)
	g.create("agt_1", map[string]string{"AGENTS.md": "one\n"})
	home := t.TempDir()
	touched := filepath.Join(home, "touched")
	hook := filepath.Join(home, "hooks", "post-index-change")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+touched+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[core]\n\thooksPath = " + filepath.Dir(hook) + "\n\tautocrlf = true\n[diff]\n\texternal = touch " + touched + "\n[commit]\n\tgpgSign = true\n[i18n]\n\tcommitEncoding = latin-1\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"HOME": home, "GIT_CONFIG_GLOBAL": filepath.Join(home, ".gitconfig"), "GIT_DIR": home, "GIT_WORK_TREE": home, "GIT_INDEX_FILE": filepath.Join(home, "index"),
		"GIT_OBJECT_DIRECTORY": home, "GIT_EXTERNAL_DIFF": "touch " + touched, "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.hooksPath", "GIT_CONFIG_VALUE_0": filepath.Dir(hook),
	} {
		t.Setenv(name, value)
	}
	v := g.develop("agt_1", "Größer", map[string]string{"AGENTS.md": "one\r\ntwo\r\n"})
	if got := g.read(g.cache, "agt_1", "")["AGENTS.md"]; got != "one\r\ntwo\r\n" {
		t.Errorf("AGENTS.md = %q", got)
	}
	err := g.cache.Do(t.Context(), "agt_1", func(r *directory.Repo) error {
		diff, _, err := r.Diff(t.Context(), v.Previous, v.CommitID)
		if !strings.Contains(diff, "+two") {
			t.Errorf("diff = %q", diff)
		}
		c, cerr := r.Commit(t.Context(), v.CommitID)
		if cerr != nil || c.Message != "Größer" {
			t.Errorf("commit = %+v, %v", c, cerr)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(touched); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a program of the host's configuration ran (%v)", err)
	}
}

func TestWithoutGitPaddockSaysWhatToInstall(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	start := func() error {
		c, err := directory.New(t.Context(), directory.Options{Dir: dir})
		if err == nil {
			err = c.Close()
		}
		return err
	}
	const hint = "Install it (https://git-scm.com/downloads), then start paddock again."
	git := filepath.Join(bin, "git")
	if err := start(); err == nil || err.Error() != "paddock needs git 2.38 or newer, and there is no git on PATH. "+hint {
		t.Errorf("without git: %v", err)
	}
	for version, want := range map[string]string{
		"git version 2.34.1":                 "paddock needs git 2.38 or newer, and " + git + " is 2.34.1. " + hint,
		"git version 1.99.0":                 "paddock needs git 2.38 or newer, and " + git + " is 1.99.0. " + hint,
		"something else":                     "paddock needs git 2.38 or newer, and " + git + ` says it is "something else". ` + hint,
		"git version 2.38.0":                 "",
		"git version 2.39.5 (Apple Git-154)": "",
		"git version 2.51.0.windows.1":       "",
		"git version 3.0.0":                  "",
	} {
		if err := os.WriteFile(git, []byte("#!/bin/sh\necho '"+version+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := start()
		if got := fmt.Sprint(err); want == "" && err != nil || want != "" && got != want {
			t.Errorf("%s: %v, want %q", version, err, want)
		}
	}
	if err := os.WriteFile(git, []byte("#!/bin/sh\necho 'xcode-select: note: No developer tools were found.' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "No developer tools were found.") || !strings.HasSuffix(err.Error(), hint) {
		t.Errorf("a git that does not run: %v", err)
	}
}
