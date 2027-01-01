// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/program"
)

const (
	gitTimeout = time.Minute
	lockWait   = 5 * time.Second
	lockPause  = 100 * time.Millisecond
)

var (
	fullID     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	errHalfway = errors.New("the working copy's repository looks broken, and a git runs")
)

func short(commit string) string { return commit[:min(7, len(commit))] }

func oneLine(err error) string { return strings.Join(strings.Fields(err.Error()), " ") }

type git struct {
	dir     string
	user    *account.User
	global  bool
	env     []string
	args    []string
	timeout time.Duration
}

func (g git) with(env ...string) git {
	g.env = append(slices.Clone(g.env), env...)
	return g
}

// gitError is the answer of a git that ran to its end. Any other error of a git says nothing about the repository.
type gitError struct{ command, text string }

func (e *gitError) Error() string { return "git " + e.command + ": " + e.text }

func saidNo(err error) bool { return errors.As(err, new(*gitError)) }

func refused(err error) bool { return saidNo(err) && !lockHeld(err) }

// lockHeld looks for the lock as git quotes it, because the name of a file or of the home can have .lock in it.
func lockHeld(err error) bool {
	return errors.Is(err, fs.ErrExist) || err == errHalfway || strings.Contains(err.Error(), ".lock': ") || strings.Contains(err.Error(), "could not lock config file ")
}

// locked tries again while a git has the lock. It counts no attempts, because a git can wait for a lock itself.
func locked(ctx context.Context, fn func() error) error {
	err := fn()
	for end := time.Now().Add(lockWait); err != nil && lockHeld(err) && time.Now().Before(end) && sleep(ctx, lockPause); {
		err = fn()
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func (g git) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat([]string{
		"-c", "safe.directory=*", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false",
		"-c", "core.bigFileThreshold=16m", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "submodule.recurse=false",
		"-c", "core.quotePath=false",
	}, g.args, args)...)
	cmd.Dir = g.dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"}
	if !g.global {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1")
	}
	cmd.Env = append(cmd.Env, g.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if g.user != nil {
		g.user.Cmd(cmd)
	}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// output is what git prints, with its error at the end. Closing it early ends git.
func (g git) output(ctx context.Context, stdin io.Reader, args ...string) io.ReadCloser {
	r, w := io.Pipe()
	go func() {
		ctx, cancel := context.WithTimeout(ctx, cmp.Or(g.timeout, gitTimeout))
		defer cancel()
		stderr := &program.Tail{Limit: 2048}
		cmd := g.command(ctx, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, w, stderr
		err := cmd.Run()
		if err != nil {
			text := cmp.Or(strings.TrimSpace(stderr.String()), err.Error())
			if exit := (*exec.ExitError)(nil); ctx.Err() == nil && errors.As(err, &exit) && exit.Exited() {
				err = &gitError{args[0], text}
			} else {
				err = fmt.Errorf("git %s did not run to its end: %w: %s", args[0], err, text)
			}
		}
		w.CloseWithError(err)
	}()
	return r
}

func (g git) input(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	out, err := io.ReadAll(g.output(ctx, stdin, args...))
	return strings.TrimRight(string(out), "\n"), err
}

func (g git) run(ctx context.Context, args ...string) (string, error) {
	return g.input(ctx, nil, args...)
}

func (g git) works(ctx context.Context, args ...string) (bool, error) {
	_, err := g.run(ctx, args...)
	if saidNo(err) {
		return false, nil
	}
	return err == nil, err
}

func (g git) has(ctx context.Context, commit, ancestor string) (bool, error) {
	if commit == ancestor {
		return true, nil
	}
	return g.works(ctx, "merge-base", "--is-ancestor", ancestor, commit)
}

func (g git) ref(ctx context.Context, name string) (string, error) {
	out, err := g.run(ctx, "for-each-ref", "--format=%(objectname)", name)
	if err == nil && out != "" && !fullID.MatchString(out) {
		return "", &gitError{"for-each-ref", name + " names more than one ref"}
	}
	return out, err
}

// configure sets these values and leaves the others.
func (g git) configure(ctx context.Context, file string, want map[string][]string) error {
	list, err := g.run(ctx, "config", "--file", file, "--null", "--list")
	if err != nil {
		return err
	}
	have := map[string][]string{}
	for rec := range strings.SplitSeq(list, "\x00") {
		k, v, _ := strings.Cut(rec, "\n")
		have[k] = append(have[k], v)
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if slices.Equal(have[k], want[k]) {
			continue
		}
		for i, v := range want[k] {
			if _, err := g.run(ctx, "config", "--file", file, []string{"--replace-all", "--add"}[min(i, 1)], k, v); err != nil {
				return err
			}
		}
	}
	return nil
}
