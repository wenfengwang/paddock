// SPDX-License-Identifier: AGPL-3.0-only

package directorytest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

// Clone is an agent's working copy in its sandbox: a git repository whose
// origin/main is the live version.
type Clone struct {
	Dir string

	t       testing.TB
	home    string
	pool    *pgxpool.Pool
	agentID string
	packs   int64
}

func NewClone(t testing.TB, pool *pgxpool.Pool, agentID string) *Clone {
	t.Helper()
	c := &Clone{Dir: t.TempDir(), t: t, home: t.TempDir(), pool: pool, agentID: agentID}
	c.Git("init", "--quiet", "--initial-branch=main")
	c.Fetch()
	c.Git("reset", "--quiet", "--hard", "origin/main")
	return c
}

func (c *Clone) Fetch() {
	c.t.Helper()
	var pack bytes.Buffer
	if err := directory.SendPacks(c.t.Context(), c.pool, c.agentID, c.packs, func(number int64, part []byte, last bool) error {
		pack.Write(part)
		if last {
			c.Input(&pack, "index-pack", "--stdin", "--strict")
			pack.Reset()
			c.packs = number
		}
		return nil
	}); err != nil {
		c.t.Fatal(err)
	}
	live, err := directory.Live(c.t.Context(), c.pool, c.agentID)
	if err != nil {
		c.t.Fatal(err)
	}
	c.Git("update-ref", "refs/remotes/origin/main", live.CommitID)
}

func (c *Clone) Input(in io.Reader, args ...string) string {
	c.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.compression=1", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = c.Dir
	cmd.Stdin = in
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + c.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=agent", "GIT_AUTHOR_EMAIL=agent@paddock", "GIT_COMMITTER_NAME=agent", "GIT_COMMITTER_EMAIL=agent@paddock",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		c.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String()
}

func (c *Clone) Git(args ...string) string {
	c.t.Helper()
	return strings.TrimSpace(c.Input(nil, args...))
}

func (c *Clone) Write(path, content string) {
	c.t.Helper()
	full := filepath.Join(c.Dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c *Clone) Commit(message string) string {
	c.t.Helper()
	c.Git("add", "--all")
	c.Git("commit", "--quiet", "--message", message)
	return c.Git("rev-parse", "HEAD")
}

// Pack has the commit without what the others have.
func (c *Clone) Pack(commit string, without ...string) []byte {
	c.t.Helper()
	var revisions bytes.Buffer
	fmt.Fprintln(&revisions, commit)
	for _, id := range without {
		fmt.Fprintln(&revisions, "^"+id)
	}
	return []byte(c.Input(&revisions, "pack-objects", "--revs", "--stdout", "--quiet"))
}
