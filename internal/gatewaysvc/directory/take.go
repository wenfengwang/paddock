// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	startOver = "Run git reset --soft $(git merge-base origin/main HEAD), then commit again"
	tooLarge  = "this commit adds more than 25 MiB, the most one may add. git diff --stat origin/main shows what is large. " +
		"Keep large files outside ~/.paddock. " + startOver + " without them."
)

type Upload struct {
	file *os.File
	size int64
}

func (c *Cache) Receive(pack io.Reader) (*Upload, error) {
	file, err := c.tempFile()
	if err != nil {
		return nil, err
	}
	u := &Upload{file: file}
	if u.size, err = io.Copy(file, io.LimitReader(pack, packLimit+1)); err != nil {
		u.Close()
		return nil, fmt.Errorf("directory: receive a pack: %w", err)
	}
	if u.size > packLimit {
		u.Close()
		return nil, refuse(tooLarge)
	}
	return u, nil
}

func (u *Upload) Close() error { return u.file.Close() }

func (r *Repo) Take(ctx context.Context, commit string, u *Upload) (*Commit, error) {
	var inflated int64
	var err error
	if u.size > 0 {
		if inflated, err = r.unpack(ctx, u.file); err != nil {
			return nil, err
		}
	}
	taken, err := r.Commit(ctx, commit)
	if err == nil {
		_, err = r.run(ctx, command{args: []string{"rev-list", "--objects", "--quiet", "--stdin"}, in: revisions(commit, r.stored()...), limit: 1 << 10})
	}
	if err != nil {
		return nil, r.orBroken(ctx, err)
	}
	if inflated > addLimit {
		added, err := r.added(ctx, commit)
		if err != nil {
			return nil, err
		}
		if added > addLimit {
			return nil, refuse(tooLarge)
		}
	}
	return taken, nil
}

func (r *Repo) unpack(ctx context.Context, f *os.File) (int64, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("directory: read a pack: %w", err)
	}
	objects, inflated, err := measure(bufio.NewReaderSize(f, 64<<10))
	if errors.Is(err, errTooLarge) {
		return 0, refuse(tooLarge)
	}
	if err != nil {
		return 0, broken(err.Error())
	}
	if objects == 0 {
		return 0, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("directory: read a pack: %w", err)
	}
	_, err = r.run(ctx, command{args: []string{"index-pack", "--strict", "--stdin", "--max-input-size=" + strconv.Itoa(packLimit)}, in: f, limit: 1 << 10})
	return inflated, r.orBroken(ctx, err)
}

func broken(reason string) error {
	return refuse("this commit is broken: %s. %s.", reason, startOver)
}

// orBroken says that a commit is broken when git says so. What git misses may be missing in the copy that the commit goes on
// from, too: then the copy is at fault.
func (r *Repo) orBroken(ctx context.Context, err error) error {
	var failed *gitError
	if !errors.As(err, &failed) || !failed.aboutContent() {
		return err
	}
	if _, err := r.runStored(ctx, command{args: []string{"rev-list", "--objects", "--quiet", r.State.LiveCommit}, limit: 1 << 10}); err != nil {
		return fmt.Errorf("directory: check the live version: %w", err)
	}
	return broken(failed.reason())
}

func (r *Repo) added(ctx context.Context, commit string) (int64, error) {
	ids, err := r.run(ctx, command{args: []string{"rev-list", "--objects", "--no-object-names", "--stdin"}, in: revisions(commit, r.stored()...), limit: listLimit})
	if err != nil {
		return 0, fmt.Errorf("directory: list what %s adds: %w", commit, err)
	}
	known, err := r.runStored(ctx, command{args: []string{"cat-file", "--batch-check=%(objectname)"}, in: bytes.NewReader(ids), limit: 2 * listLimit})
	if err != nil {
		return 0, fmt.Errorf("directory: compare what %s adds: %w", commit, err)
	}
	var missing bytes.Buffer
	for line := range strings.Lines(string(known)) {
		if id, ok := strings.CutSuffix(line, " missing\n"); ok {
			fmt.Fprintln(&missing, id)
		}
	}
	sizes, err := r.run(ctx, command{args: []string{"cat-file", "--batch-check=%(objecttype) %(objectsize)"}, in: &missing, limit: listLimit})
	if err != nil {
		return 0, fmt.Errorf("directory: measure what %s adds: %w", commit, err)
	}
	var total int64
	for line := range strings.Lines(string(sizes)) {
		if size, ok := strings.CutPrefix(strings.TrimSpace(line), "blob "); ok {
			n, err := strconv.ParseInt(size, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("directory: measure what %s adds: %w", commit, err)
			}
			total += n
		}
	}
	return total, nil
}
