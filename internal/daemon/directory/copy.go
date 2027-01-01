// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	mainRef     = "refs/heads/" + agentdir.Branch
	trackingRef = "refs/remotes/origin/" + agentdir.Branch
	emptyTree   = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

	// The working copy's repository is its own origin: the live version is the main of this git namespace in it. So git
	// pull and git push need no other repository and no network.
	namespace = "live"
	originRef = "refs/namespaces/" + namespace + "/" + mainRef

	newGitDir  = ".git.new"
	brokenDir  = "broken.git"
	keepBroken = 30 * 24 * time.Hour
	staleLock  = time.Minute

	// moving is a link to the version whose files are being written into the copy.
	moving = "paddock-moving"
	// ownIndex is the index that paddockd's git works on while it moves the copy.
	ownIndex = "index.paddock"
	// lockOwner is what git's lock on the index links to when it is paddockd's.
	lockOwner = "paddockd"
)

// nothingWritten matches the words in which git refuses to move the files. It looks at all of them before it writes one.
var nothingWritten = regexp.MustCompile(`(?m)(Cannot merge\.|by merge\.|would lose untracked files in it|resolve your current index first)$`)

// neverEmpty matches what git writes beside and renames. One without content was not on the disk when the power went.
var neverEmpty = regexp.MustCompile(`/\.git/(objects/[0-9a-f]{2}|refs)/`)

var pushHooks = []string{"post-commit", "post-merge", "post-rewrite", "post-applypatch"}

var ownRepositories = []string{"sessions", "memory"}

type workCopy struct {
	dir     string
	store   string
	hook    string
	hooks   string
	filled  string
	user    *account.User
	gitRuns func() bool
	began   time.Time
	log     *slog.Logger
}

func (c *workCopy) at(gitDir string) git {
	return git{dir: c.dir, user: c.user, global: true, args: []string{"--git-dir=" + gitDir, "--work-tree=" + c.dir}}
}

func (c *workCopy) gitDir() string { return filepath.Join(c.dir, ".git") }

func (c *workCopy) git() git { return c.at(c.gitDir()) }

func (c *workCopy) settings() map[string][]string {
	return map[string][]string{
		"remote.origin.url":        {c.gitDir()},
		"remote.origin.fetch":      {"+refs/heads/*:refs/remotes/origin/*", "+refs/tags/template-*:refs/tags/template-*"},
		"remote.origin.push":       {"+" + mainRef + ":" + mainRef},
		"remote.origin.uploadpack": {"git --namespace=" + namespace + " upload-pack"},
		"remote.origin.receivepack": {"git -c receive.procReceiveRefs=refs -c receive.denyCurrentBranch=ignore -c core.hooksPath=" + quote(c.hooks) +
			" --namespace=" + namespace + " receive-pack"},
		"branch.main.remote": {"origin"},
		"branch.main.merge":  {mainRef},
		"user.name":          {"agent"},
		"user.email":         {"agent@paddock"},
		"pull.rebase":        {"false"},
		"core.hookspath":     {filepath.Join(c.gitDir(), "hooks")},
		"core.editor":        {"true"},
		"core.fsync":         {"all"},
		"core.fsyncmethod":   {"batch"},
	}
}

// tidy makes the copy whole, has it know the live version, and moves it there if it only has to go forward.
func (c *workCopy) tidy(ctx context.Context, al *linkv1.AgentLive) error {
	return errors.Join(c.dropCut(), c.repair(ctx, al), c.follow(ctx, al))
}

// dropCut removes the locks that killed gits left, and the objects and refs that a power cut left empty. No git runs
// then, and an old one can be of no other.
func (c *workCopy) dropCut() error {
	before := time.Now().Add(-staleLock)
	if before.Before(c.began) {
		before = c.began
	}
	cut := func() (names []string) {
		for _, dir := range []string{c.gitDir(), filepath.Join(c.dir, newGitDir, ".git")} {
			filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
				if err != nil || e.IsDir() {
					return nil
				}
				info, err := e.Info()
				empty := err == nil && info.Size() == 0 && neverEmpty.MatchString(name)
				if err == nil && (empty || filepath.Ext(name) == ".lock") && info.ModTime().Before(before) {
					names = append(names, name)
				}
				return nil
			})
		}
		return names
	}
	if len(cut()) == 0 || c.gitRuns() {
		return nil
	}
	return c.user.Do(func() (err error) {
		for _, name := range cut() {
			err = errors.Join(err, os.Remove(name))
		}
		return err
	})
}

func (c *workCopy) repair(ctx context.Context, al *linkv1.AgentLive) error {
	marked := c.user.Do(c.directories)
	why, err := c.broken(ctx)
	if err == nil && why != nil {
		if !errors.Is(why, fs.ErrNotExist) {
			c.log.Warn("directory: the repository is made anew; the old one goes to .git/"+brokenDir, "err", why)
		}
		err = c.create(ctx, al)
	}
	if err != nil {
		return err
	}
	return errors.Join(marked, putFile(filepath.Join(c.hooks, receiveHook), hookScript(c.hook), 0o755),
		c.user.Do(func() error {
			return errors.Join(c.furnish(c.gitDir()), c.dropBroken(), putFile(filepath.Join(c.dir, agentdir.ReadmeName), agentdir.Readme, 0o444))
		}))
}

func (c *workCopy) dropBroken() error {
	info, err := os.Lstat(c.inGit(brokenDir))
	if err != nil || time.Since(info.ModTime()) < keepBroken {
		return nil
	}
	return removeAll(c.inGit(brokenDir))
}

func (c *workCopy) directories() error {
	if err := openDir(c.dir); err != nil {
		return err
	}
	var errs []error
	for _, name := range ownRepositories {
		dir := filepath.Join(c.dir, name)
		if info, err := os.Stat(dir); err == nil && !info.IsDir() {
			continue
		}
		errs = append(errs, openDir(dir), mark(dir))
	}
	return errors.Join(errs...)
}

func mark(dir string) error {
	git := filepath.Join(dir, ".git")
	err := errors.Join(os.MkdirAll(filepath.Join(git, "objects"), 0o755), os.MkdirAll(filepath.Join(git, "refs"), 0o755))
	if _, serr := os.Stat(filepath.Join(git, "HEAD")); errors.Is(serr, fs.ErrNotExist) {
		err = errors.Join(err, replaceFile(filepath.Join(git, "HEAD"), "ref: "+mainRef+"\n", 0o644))
	}
	return err
}

// broken says why git cannot work with the repository. It never says so while a git runs.
func (c *workCopy) broken(ctx context.Context) (why, err error) {
	if _, err := os.Lstat(c.gitDir()); err != nil {
		return err, nil
	}
	_, err = c.sure(ctx, func() (works bool, err error) {
		why, err = c.refusal(ctx)
		return why == nil, err
	})
	if err == nil && why != nil && c.gitRuns() {
		err = errHalfway
	}
	return why, err
}

// sure asks git about the agent's repository. A git that runs can be halfway through a change, as when it renames main:
// a no counts when none runs, or once it has lasted.
func (c *workCopy) sure(ctx context.Context, ask func() (bool, error)) (yes bool, err error) {
	err = locked(ctx, func() error {
		for range 2 {
			if yes, err = ask(); yes || err != nil {
				return err
			}
			if c.gitRuns() {
				return errHalfway
			}
		}
		return nil
	})
	if err == errHalfway {
		err = nil
	}
	return yes, err
}

// main is where the agent's main is, or nothing when there is none.
func (c *workCopy) main(ctx context.Context) (commit string, err error) {
	_, err = c.sure(ctx, func() (bool, error) {
		commit, err = c.git().ref(ctx, mainRef)
		return commit != "", err
	})
	return commit, err
}

func (c *workCopy) refusal(ctx context.Context) (why, err error) {
	g := c.git()
	if err := g.configure(ctx, filepath.Join(c.gitDir(), "config"), c.settings()); refused(err) {
		return err, nil
	} else if err != nil {
		return nil, err
	}
	for _, rev := range []string{"HEAD", mainRef} { // main can be gone while the agent is on something else
		if _, why = g.run(ctx, "cat-file", "-e", rev+"^{tree}"); !saidNo(why) {
			return nil, why
		}
	}
	branch, err := g.run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if saidNo(err) || branch == mainRef {
		return why, nil
	}
	begun, err := g.ref(ctx, branch)
	if begun == "" {
		why = nil
	}
	return why, err
}

// create makes the repository beside the copy, and writes the files that the copy lacks. It begins with the version that
// the files are of, so that what has changed since then is no change of the agent's.
func (c *workCopy) create(ctx context.Context, al *linkv1.AgentLive) error {
	tmp, live := filepath.Join(c.dir, newGitDir), al.GetLive().GetCommit()
	g, broken := c.at(filepath.Join(tmp, ".git")), filepath.Join(tmp, ".git", brokenDir)
	if to, err := os.Readlink(filepath.Join(tmp, ".git", moving)); err == nil {
		if err := c.undo(ctx, g, emptyTree, to); err != nil && !refused(err) {
			return err
		}
	}
	if err := c.user.Do(func() error {
		os.Rename(broken, c.gitDir())
		return removeAll(tmp)
	}); err != nil {
		return err
	}
	if _, err := (git{dir: c.dir, user: c.user}).run(ctx, "init", "--quiet", "--template=", "--initial-branch="+agentdir.Branch, tmp); err != nil {
		return err
	}
	if err := g.configure(ctx, filepath.Join(tmp, ".git", "config"), c.settings()); err != nil {
		return err
	}
	if err := c.bring(ctx, g, al); err != nil {
		return err
	}
	from := live
	if last, err := os.ReadFile(c.filled); err == nil {
		if is, err := g.has(ctx, live, string(last)); err != nil {
			return err
		} else if is {
			from = string(last)
		}
	}
	if _, err := g.run(ctx, "reset", "--quiet", from); err != nil {
		return err
	}
	unwritten := c.fill(ctx, g, from)
	if unwritten != nil && !refused(unwritten) {
		return unwritten
	}
	return errors.Join(unwritten, c.user.Do(func() error {
		head := replaceFile(filepath.Join(tmp, ".git", "HEAD"), "ref: "+mainRef+"\n", 0o644) // git init does not sync it
		if err := errors.Join(head, c.furnish(filepath.Join(tmp, ".git"))); err != nil {
			return err
		}
		os.Chmod(c.gitDir(), 0o755)
		removeAll(c.inGit(brokenDir))
		if err := os.Rename(c.gitDir(), broken); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		os.Rename(filepath.Join(broken, "config"), filepath.Join(broken, "config.broken"))
		return errors.Join(os.Rename(filepath.Join(tmp, ".git"), c.gitDir()), os.RemoveAll(c.inGit(moving)), os.RemoveAll(tmp))
	}))
}

// fill writes the files that are not there. Once the copy had all of them, one that is not there is one that the agent
// removed, unless none is.
func (c *workCopy) fill(ctx context.Context, g git, live string) error {
	list, err := g.run(ctx, "ls-files", "-z")
	if err != nil {
		return err
	}
	all := split(list, 0)
	var missing []string
	if err := c.user.Do(func() error {
		for _, name := range all {
			if _, err := os.Lstat(filepath.Join(c.dir, name)); errors.Is(err, fs.ErrNotExist) {
				missing = append(missing, name)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if _, err := os.Stat(c.filled); err == nil && len(missing) < len(all) {
		return nil
	}
	if err := errors.Join(os.RemoveAll(c.filled), c.user.Do(func() error {
		return os.Symlink(live, filepath.Join(c.dir, newGitDir, ".git", moving))
	})); err != nil {
		return err
	}
	_, err = g.input(ctx, strings.NewReader(strings.Join(missing, "\x00")), "checkout-index", "-u", "-z", "--stdin")
	return err
}

func split(list string, by rune) []string {
	return strings.FieldsFunc(list, func(r rune) bool { return r == by })
}

func (c *workCopy) furnish(gitDir string) error {
	err := openDir(filepath.Join(gitDir, pushesDir))
	for _, h := range pushHooks {
		err = errors.Join(err, putFile(filepath.Join(gitDir, "hooks", h), hookScript(c.hook), 0o755))
	}
	name, ours := filepath.Join(gitDir, "info", "exclude"), "\n"+strings.Join(agentdir.Excluded, "\n")+"\n"
	b, rerr := os.ReadFile(name)
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return errors.Join(err, rerr)
	}
	if !strings.Contains(string(b), ours) {
		err = errors.Join(err, replaceFile(name, string(b)+ours, 0o644))
	}
	return err
}

// bring puts the live version and the template's versions into the repository, where git pull finds them.
func (c *workCopy) bring(ctx context.Context, g git, al *linkv1.AgentLive) error {
	args := []string{"fetch", "--quiet", "--force", "--no-write-fetch-head", "--no-auto-maintenance", "--no-recurse-submodules", "--no-tags",
		"--upload-pack=git -c safe.directory=* -c uploadpack.allowAnySHA1InWant=true upload-pack", c.store}
	live := al.GetLive().GetCommit()
	args = append(args, live+":"+trackingRef, live+":"+originRef)
	for n, commit := range al.GetTemplate().GetCommits() {
		tag := fmt.Sprintf("refs/tags/template-%d", n)
		args = append(args, commit+":"+tag, commit+":refs/namespaces/"+namespace+"/"+tag)
	}
	return locked(ctx, func() error { _, err := g.run(ctx, args...); return err })
}

func (c *workCopy) follow(ctx context.Context, al *linkv1.AgentLive) error {
	g, live := c.git(), al.GetLive().GetCommit()
	if err := c.bring(ctx, g, al); err != nil {
		return err
	}
	if err := locked(ctx, func() error {
		if err := c.settle(ctx, g); err != nil {
			return err
		}
		if head, _ := g.run(ctx, "symbolic-ref", "--quiet", "HEAD"); head != mainRef {
			return ctx.Err()
		}
		return c.move(ctx, g, live)
	}); err != nil {
		return err
	}
	last, err := g.run(ctx, "merge-base", "HEAD", live)
	if saidNo(err) {
		return nil
	}
	return errors.Join(err, putFile(c.filled, last, 0o644))
}

func (c *workCopy) inGit(name string) string { return filepath.Join(c.gitDir(), name) }

// lock has git's lock on the index while fn runs, and until a move that fn began is over. One that a killed paddockd left
// is taken over.
func (c *workCopy) lock(fn func() error) error {
	if err := c.user.Do(func() error {
		if owner, _ := os.Readlink(c.inGit("index.lock")); owner == lockOwner {
			return nil
		}
		return os.Symlink(lockOwner, c.inGit("index.lock"))
	}); err != nil {
		return err
	}
	return errors.Join(fn(), c.user.Do(func() error {
		if _, err := os.Lstat(c.inGit(moving)); err == nil {
			return nil
		}
		return c.unlock()
	}))
}

func (c *workCopy) unlock() error {
	if owner, _ := os.Readlink(c.inGit("index.lock")); owner != lockOwner {
		return nil
	}
	return os.Remove(c.inGit("index.lock"))
}

// copyIndex makes paddockd's index the same as the agent's, with its time: git compares the times of the files with it.
func (c *workCopy) copyIndex() (index fs.FileInfo, err error) {
	err = c.user.Do(func() error {
		if index, err = os.Lstat(c.inGit("index")); err != nil {
			return err
		}
		b, err := os.ReadFile(c.inGit("index"))
		return errors.Join(err, os.RemoveAll(c.inGit(ownIndex+".lock")), replaceFile(c.inGit(ownIndex), string(b), 0o644),
			os.Chtimes(c.inGit(ownIndex), time.Time{}, index.ModTime()))
	})
	return index, err
}

// move brings main to the live version if it is behind: it writes the files, puts the index in place and moves the
// branch, in this order. Meanwhile paddockd has git's lock on the index, and its git works on an index of its own, so the
// agent's git sees the index of before or the one of after. What git refuses, it refuses before the lock is taken, so that
// a version that has to wait is never in the way of the agent's git.
func (c *workCopy) move(ctx context.Context, g git, to string) error {
	copied, err := c.copyIndex()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer c.user.Do(func() error { return os.Remove(c.inGit(ownIndex)) })
	from, err := c.main(ctx)
	if err != nil || from == to {
		return err
	}
	if behind, err := g.has(ctx, to, from); err != nil || !behind {
		return err
	}
	if held, err := c.held(ctx, to); err != nil || held {
		return err
	}
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD"} {
		if _, err := os.Lstat(c.inGit(name)); err == nil {
			return nil // the agent has not committed it yet
		}
	}
	own := g.with("GIT_INDEX_FILE=" + c.inGit(ownIndex))
	for _, args := range [][]string{{"add", "--refresh", "."}, {"read-tree", "-n", "-m", "-u", from, to}} {
		if _, err := own.run(ctx, args...); refused(err) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return c.lock(func() error {
		if err := c.user.Do(func() error {
			index, err := os.Lstat(c.inGit("index"))
			if err != nil || !os.SameFile(index, copied) || !index.ModTime().Equal(copied.ModTime()) {
				return cmp.Or(err, fs.ErrExist) // the agent's git had the lock since
			}
			return os.Symlink(to, c.inGit(moving))
		}); err != nil {
			return err
		}
		_, err := own.run(ctx, "read-tree", "-m", "-u", from, to)
		if err == nil {
			err = c.advance(ctx, g, from, to)
		}
		if err == nil || nothingWritten.MatchString(err.Error()) {
			return c.user.Do(func() error { return os.Remove(c.inGit(moving)) })
		}
		if serr := c.settle(ctx, g); serr != nil || refused(err) {
			return serr
		}
		return err
	})
}

// advance puts the new index in place, gives the lock on it back and moves the branch. The branch is locked as long as the
// two do not fit, so a commit of the agent cannot take the version's files for its own.
func (c *workCopy) advance(ctx context.Context, g git, from, to string) error {
	commands, send, err := os.Pipe()
	if err != nil {
		return err
	}
	defer commands.Close()
	defer send.Close()
	answers := g.output(ctx, commands, "update-ref", "-m", "paddock: Fast-forward", "--stdin")
	defer answers.Close()
	fmt.Fprintf(send, "start\nupdate HEAD %s %s\nprepare\n", to, from)
	line := bufio.NewReader(answers)
	for range 2 {
		if _, err := line.ReadString('\n'); err != nil {
			return err
		}
	}
	if err := c.user.Do(func() error {
		if err := os.Rename(c.inGit(ownIndex), c.inGit("index")); err != nil {
			return err
		}
		return c.unlock()
	}); err != nil {
		return err
	}
	fmt.Fprintln(send, "commit")
	send.Close()
	_, err = io.Copy(io.Discard, line)
	return err
}

// settle takes back a move that was cut, or that git could not finish. Once the branch has moved, nothing is left to do.
func (c *workCopy) settle(ctx context.Context, g git) error {
	owner, _ := os.Readlink(c.inGit("index.lock"))
	to, _ := os.Readlink(c.inGit(moving))
	if owner != lockOwner && to == "" {
		return nil
	}
	return c.lock(func() error {
		if to == "" {
			return nil
		}
		from, err := g.run(ctx, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return err
		}
		if done, err := g.has(ctx, from, to); err != nil {
			return err
		} else if !done {
			if _, err := c.copyIndex(); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err := c.undo(ctx, g.with("GIT_INDEX_FILE="+c.inGit(ownIndex)), from, to); err != nil {
				return err
			}
			if err := c.user.Do(func() error { return os.Rename(c.inGit(ownIndex), c.inGit("index")) }); err != nil {
				return err
			}
			if newest, err := g.run(ctx, "log", "-1", "--walk-reflogs", "--format=%H", mainRef, "--"); err == nil && newest == to {
				if _, err := g.run(ctx, "reflog", "delete", mainRef+"@{0}"); err != nil {
					return err
				}
			}
		}
		return c.user.Do(func() error { return os.Remove(c.inGit(moving)) })
	})
}

// undo takes back the files that git wrote of another version, and what the index has of them. Such a file goes back to its
// old content, whatever the agent wrote since then stays. The files that the version adds come first: one of them can be in
// the way of an old one.
func (c *workCopy) undo(ctx context.Context, g git, from, to string) error {
	set := func(paths []string, args ...string) error {
		if len(paths) == 0 {
			return nil
		}
		in := strings.NewReader(strings.Join(paths, "\x00"))
		_, err := g.with("GIT_LITERAL_PATHSPECS=1").input(ctx, in, append(args, "--quiet", "--pathspec-from-file=-", "--pathspec-file-nul")...)
		return err
	}
	for _, filter := range []string{"--diff-filter=A", "--diff-filter=a"} {
		list, err := g.run(ctx, "diff-tree", "-r", "-z", "--no-renames", "--name-only", filter, from, to)
		if err != nil {
			return err
		}
		all := split(list, 0)
		if err := set(all, "reset", to); err != nil {
			return err
		}
		var written []string
		for _, p := range all {
			ok, err := c.wrote(ctx, g, p, from, to)
			if err != nil {
				return err
			}
			if ok {
				written = append(written, p)
			}
		}
		if err := errors.Join(set(written, "restore", "--source="+from), set(all, "reset", from)); err != nil {
			return err
		}
	}
	return nil
}

// wrote says that git wrote the file: it is gone, or it holds the new content or a beginning of either, because git
// creates a file before it writes it.
func (c *workCopy) wrote(ctx context.Context, g git, name, from, to string) (bool, error) {
	have, err := c.read(filepath.Join(c.dir, name))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist), nil
	}
	for _, commit := range []string{to, from} {
		content, err := io.ReadAll(g.output(ctx, nil, "cat-file", "--filters", commit+":"+name))
		if err != nil && !saidNo(err) {
			return false, err
		}
		if err == nil && bytes.HasPrefix(content, have) && (commit == to || len(have) < len(content)) {
			return true, nil
		}
	}
	return false, nil
}

// read is what a file holds, or where a link leads. It waits for no pipe that the agent has put there.
func (c *workCopy) read(name string) (content []byte, err error) {
	err = c.user.Do(func() error {
		if target, err := os.Readlink(name); err == nil {
			content = []byte(target)
			return nil
		}
		f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
			return errors.Join(err, fs.ErrInvalid)
		}
		content, err = io.ReadAll(io.LimitReader(f, maxPackBytes))
		return err
	})
	return content, err
}

func (c *workCopy) held(ctx context.Context, commit string) (bool, error) {
	out, err := c.git().run(ctx, "log", "--walk-reflogs", "--format=%H", mainRef, "--")
	return slices.Contains(strings.Split(out, "\n"), commit), err
}

func (c *workCopy) contains(ctx context.Context, commit string) (bool, error) {
	main, err := c.main(ctx)
	if err != nil || main == "" {
		return false, err
	}
	return c.git().has(ctx, main, commit)
}

func (c *workCopy) rewound(ctx context.Context, commit, live string) bool {
	g := c.git()
	main, _ := c.main(ctx)
	head, _ := g.run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	held, _ := c.held(ctx, live)
	has, err := g.has(ctx, commit, live)
	return (commit == main || commit == head) && held && !has && err == nil
}
