// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	addLimit     = 25 << 20
	packLimit    = 32 << 20
	listLimit    = 16 << 20
	messageLimit = 16 << 10
)

type Refusal struct {
	Problems []string
}

func (r *Refusal) Error() string { return strings.Join(r.Problems, "\n") }

func refuse(format string, args ...any) error {
	return &Refusal{Problems: []string{fmt.Sprintf(format, args...)}}
}

type Repo struct {
	State *State

	c     *Cache
	dir   string
	work  string
	files int
	// lost is the copy not to use again, and fresh says that this one was made just now.
	lost  string
	fresh bool
}

type Commit struct {
	ID      string
	Tree    string
	Message string
}

var objectName = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (r *Repo) home() string { return filepath.Join(r.work, "home") }

func (r *Repo) newFile() string {
	r.files++
	return filepath.Join(r.work, "files", fmt.Sprint(r.files))
}

func (r *Repo) run(ctx context.Context, c command) ([]byte, error) {
	c.env = append([]string{
		"GIT_OBJECT_DIRECTORY=" + filepath.Join(r.work, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + quote(filepath.Join(r.dir, "objects")),
	}, c.env...)
	return r.runStored(ctx, c)
}

func (r *Repo) runStored(ctx context.Context, c command) ([]byte, error) {
	c.home = r.home()
	c.env = append([]string{"GIT_DIR=" + r.dir}, c.env...)
	return r.c.git.run(ctx, c)
}

func quote(path string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}

func (r *Repo) stored() []string {
	return append(slices.Collect(maps.Values(r.State.Templates)), r.State.LiveCommit)
}

func revisions(commit string, without ...string) *bytes.Buffer {
	var b bytes.Buffer
	fmt.Fprintln(&b, commit)
	for _, id := range without {
		if id != "" {
			fmt.Fprintln(&b, "^"+id)
		}
	}
	return &b
}

func (r *Repo) Commit(ctx context.Context, id string) (*Commit, error) {
	if !objectName.MatchString(id) {
		return nil, fmt.Errorf("directory: %q is not a commit's id", id)
	}
	out, err := r.run(ctx, command{args: []string{"log", "-1", "--encoding=UTF-8", "--format=%H%x00%T%x00%B", id, "--"}, limit: 1 << 20})
	if err != nil && !errors.Is(err, errTooLong) {
		return nil, fmt.Errorf("directory: read commit %s: %w", id, err)
	}
	parts := strings.SplitN(string(out), "\x00", 3)
	if len(parts) < 3 || parts[0] != id {
		return nil, fmt.Errorf("directory: read commit %s: %w", id, &gitError{name: "log", code: 1, err: errors.New("the id does not name a commit")})
	}
	return &Commit{ID: id, Tree: parts[1], Message: clean(parts[2])}, nil
}

func clean(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", ""))
	if len(s) <= messageLimit {
		return s
	}
	cut := messageLimit
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (r *Repo) Descends(ctx context.Context, commit, ancestor string) (bool, error) {
	if ancestor == "" {
		return true, nil
	}
	_, err := r.run(ctx, command{args: []string{"merge-base", "--is-ancestor", ancestor, commit}, limit: 1 << 10})
	var ge *gitError
	if errors.As(err, &ge) && ge.code == 1 && ge.stderr == "" {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("directory: compare %s with %s: %w", commit, ancestor, err)
	}
	return true, nil
}
