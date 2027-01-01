// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

const maxListed = 20

var ErrUndecided = errors.New("a push waits for the connection")

type NotLive struct {
	Text    string
	Changed time.Time
	state   string
}

func (d *Directory) NotLive(ctx context.Context) (n *NotLive, err error) {
	done := make(chan struct{})
	ask := func() {
		defer close(done)
		d.copying.Lock()
		defer d.copying.Unlock()
		n, err = d.notLive(ctx)
	}
	select {
	case d.asks <- ask:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	<-done
	return n, err
}

func (d *Directory) Told(n *NotLive) {
	if err := replaceFile(d.toldFile(), n.state, 0o600); err != nil {
		d.o.Log.Warn("directory: what was told", "err", err)
	}
}

func (d *Directory) toldFile() string { return filepath.Join(d.o.Dir, "told") }

// notLive tells in git's words what has no effect. A copy that only lacks versions has nothing to tell.
func (d *Directory) notLive(ctx context.Context) (*NotLive, error) {
	if d.unsent != nil {
		return nil, ErrUndecided
	}
	g := d.copyReader()
	live, err := d.newestLive(ctx, g)
	if err != nil {
		return nil, err
	}
	head, status, err := d.copy.status(ctx, g)
	if err != nil {
		return nil, err
	}
	first, rest, _ := strings.Cut(status, "\n")
	branch, _, _ := strings.Cut(first, "...")
	commits, err := d.copy.commits(ctx, g, live, head, branch == "## "+agentdir.Branch)
	if err != nil {
		return nil, err
	}
	changes := split(rest, '\n')
	lines := append(commits, changes...)
	if len(lines) == 0 {
		if err := os.Remove(d.toldFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, nil
	}
	n := &NotLive{state: fmt.Sprintf("%x", sha256.Sum256([]byte(head+branch+strings.Join(lines, "\n"))))}
	if told, err := os.ReadFile(d.toldFile()); err == nil && string(told) == n.state {
		return nil, nil
	}
	if more := len(lines) - maxListed; more > 0 {
		lines = append(lines[:maxListed], fmt.Sprintf("and %d more", more))
	}
	lines = append([]string{"~/.paddock has changes that are not live, so they have no effect:", branch}, lines...)
	n.Text = strings.ToValidUTF8(strings.Join(lines, "\n  "), "\uFFFD") +
		"\nTo put them into effect, commit them on main, then git push. It says what is in the way. If you are not done, ignore this."
	n.Changed, err = d.copy.changed(changes, len(commits) > 0)
	return n, err
}

// status is where HEAD is, which is nowhere on a branch without a commit, and what git status prints.
func (c *workCopy) status(ctx context.Context, g git) (head, status string, err error) {
	_, err = c.sure(ctx, func() (bool, error) {
		if head, err = g.run(ctx, "rev-parse", "--verify", "HEAD"); err != nil && !saidNo(err) {
			return false, err
		}
		status, err = g.run(ctx, "status", "--porcelain", "--branch", "--untracked-files=normal", "--no-renames")
		return head != "" && !strings.HasPrefix(status, "## No commits yet"), err
	})
	return head, status, err
}

// commits are the ones that are not live, or what is in the way when main was moved back behind the live one.
func (c *workCopy) commits(ctx context.Context, g git, live, head string, onMain bool) ([]string, error) {
	if head == "" || head == live {
		return nil, nil
	}
	out, err := g.run(ctx, "rev-list", "--oneline", live+".."+head, "--")
	if err != nil || out != "" || !onMain {
		return split(out, '\n'), err
	}
	if wentBack, err := c.held(ctx, live); err != nil || !wentBack {
		return nil, err
	}
	return []string{leftBehind(live)}, nil
}

func (d *Directory) copyReader() git {
	return d.copy.git().with("GIT_OPTIONAL_LOCKS=0", "GIT_ALTERNATE_OBJECT_DIRECTORIES="+d.store.path("objects"))
}

func (d *Directory) newestLive(ctx context.Context, g git) (string, error) {
	d.mu.Lock()
	live, latest := d.live.Load().GetLive().GetCommit(), d.latest.GetLive().GetCommit()
	d.mu.Unlock()
	for _, commit := range []string{d.accepted, latest} {
		if commit == "" {
			continue
		}
		newer, err := g.has(ctx, commit, live)
		if err != nil {
			return "", err
		}
		if newer || live == "" {
			live = commit
		}
	}
	return live, nil
}

// changed is when one of these lines of git status, or the history, last became what it is.
func (c *workCopy) changed(changes []string, history bool) (last time.Time, err error) {
	var names []string
	if history {
		names = append(names, c.inGit("logs/HEAD"))
	}
	for _, line := range changes {
		name := line[3:]
		if name[0] == '"' {
			name, _ = strconv.Unquote(name)
		}
		names = append(names, filepath.Join(c.dir, name))
	}
	err = c.user.Do(func() error {
		for _, name := range names {
			var info unix.Stat_t
			err := unix.Lstat(name, &info)
			for ; err != nil && name != c.dir; err = unix.Lstat(name, &info) {
				name = filepath.Dir(name)
			}
			if err != nil {
				return err
			}
			if at := time.Unix(info.Ctim.Unix()); at.After(last) {
				last = at
			}
		}
		return nil
	})
	return last, err
}
