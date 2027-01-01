// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

const (
	pathLimit = 1024
	nameLimit = 255
	diffLimit = 1 << 20
	smallFile = 64 << 10
	readAhead = 4 << 20
	emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

type Tree struct {
	ctx     context.Context
	repo    *Repo
	files   []agentdir.File
	content map[string][]byte
	ahead   bool
}

var _ agentdir.Tree = (*Tree)(nil)

func (r *Repo) Tree(ctx context.Context, commit string) (*Tree, error) {
	out, err := r.run(ctx, command{args: []string{"ls-tree", "-r", "-z", "--long", "--full-tree", treeish(commit)}, limit: listLimit})
	// A list that is cut has more files already than agentdir.Check lets through.
	if err != nil && !errors.Is(err, errTooLong) {
		return nil, fmt.Errorf("directory: list the files of %s: %w", commit, err)
	}
	t := &Tree{ctx: ctx, repo: r, content: map[string][]byte{}}
	for record := range strings.SplitSeq(string(out[:bytes.LastIndexByte(out, 0)+1]), "\x00") {
		if record == "" {
			continue
		}
		about, path, _ := strings.Cut(record, "\t")
		if err := checkPath(path); err != nil {
			return nil, err
		}
		f, err := parseFile(about, path)
		if err != nil {
			return nil, fmt.Errorf("directory: list the files of %s: %w", commit, err)
		}
		t.files = append(t.files, f)
	}
	return t, nil
}

func checkPath(path string) error {
	if len(path) > pathLimit || slices.ContainsFunc(strings.Split(path, "/"), func(name string) bool { return len(name) > nameLimit }) {
		return refuse("%s is too long a name: a path has at most 1,024 bytes, and each name in it 255. Rename the file.", shown(path))
	}
	return nil
}

func shown(path string) string {
	if len(path) > 80 {
		return strconv.Quote(path[:80]) + "…"
	}
	return strconv.Quote(path)
}

func parseFile(about, path string) (agentdir.File, error) {
	f := agentdir.File{Path: path}
	fields := strings.Fields(about)
	if len(fields) != 4 {
		return f, fmt.Errorf("git wrote %q", about)
	}
	mode, err := strconv.ParseUint(fields[0], 8, 32)
	if err == nil && fields[3] != "-" {
		f.Size, err = strconv.ParseInt(fields[3], 10, 64)
	}
	if err != nil {
		return f, fmt.Errorf("git wrote %q", about)
	}
	f.Mode, f.ID = uint32(mode), fields[2]
	return f, nil
}

func (t *Tree) Files() []agentdir.File { return t.files }

func (t *Tree) Read(path string) ([]byte, error) {
	i, ok := slices.BinarySearchFunc(t.files, path, func(f agentdir.File, path string) int { return strings.Compare(f.Path, path) })
	if !ok || t.files[i].Mode == agentdir.ModeSubmodule {
		return nil, fmt.Errorf("directory: there is no file %s: %w", path, ErrNotFound)
	}
	asked := t.files[i]
	if b, ok := t.content[asked.ID]; ok {
		return b, nil
	}
	read := []agentdir.File{asked}
	if !t.ahead && asked.Size <= smallFile {
		t.ahead = true
		size := asked.Size
		for _, f := range t.files {
			if f.ID != asked.ID && f.Mode != agentdir.ModeSubmodule && f.Size <= smallFile && size+f.Size <= readAhead {
				size += f.Size
				read = append(read, f)
			}
		}
	}
	if err := t.load(read); err != nil {
		return nil, err
	}
	return t.content[asked.ID], nil
}

func (t *Tree) load(files []agentdir.File) error {
	var ids bytes.Buffer
	limit := 0
	for _, f := range files {
		fmt.Fprintln(&ids, f.ID)
		limit += int(f.Size) + 100
	}
	out, err := t.repo.run(t.ctx, command{args: []string{"cat-file", "--batch"}, in: &ids, limit: limit})
	if err != nil {
		return fmt.Errorf("directory: read files: %w", err)
	}
	for _, f := range files {
		head := fmt.Sprintf("%s blob %d\n", f.ID, f.Size)
		rest, ok := bytes.CutPrefix(out, []byte(head))
		if !ok || int64(len(rest)) < f.Size+1 {
			return fmt.Errorf("directory: read %s: %w", f.Path, &gitError{name: "cat-file", code: 1, err: errors.New(f.ID + " is missing")})
		}
		t.content[f.ID] = rest[:f.Size:f.Size]
		out = rest[f.Size+1:]
	}
	return nil
}

type Change struct {
	Path    string
	Added   bool
	Deleted bool
}

func (t *Tree) Changes(from *Tree) []Change {
	was := make(map[string]agentdir.File, len(from.files))
	for _, f := range from.files {
		was[f.Path] = f
	}
	var changes []Change
	for _, f := range t.files {
		old, ok := was[f.Path]
		if old != f {
			changes = append(changes, Change{Path: f.Path, Added: !ok})
		}
		delete(was, f.Path)
	}
	for path := range was {
		changes = append(changes, Change{Path: path, Deleted: true})
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return changes
}

func treeish(commit string) string {
	if commit == "" {
		return emptyTree
	}
	return commit
}

func (r *Repo) Diff(ctx context.Context, from, to string) (diff string, truncated bool, err error) {
	out, err := r.run(ctx, command{args: []string{"diff-tree", "-r", "-p", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", treeish(from), treeish(to)}, limit: diffLimit})
	truncated = errors.Is(err, errTooLong)
	if err != nil && !truncated {
		return "", false, fmt.Errorf("directory: compare %s with %s: %w", to, from, err)
	}
	diff = strings.ToValidUTF8(string(out), "\uFFFD")
	if len(diff) > diffLimit {
		diff, truncated = diff[:diffLimit], true
	}
	if truncated {
		diff = diff[:strings.LastIndexByte(diff, '\n')+1]
	}
	return diff, truncated, nil
}

const statFiles = 20

// Stat is what git diff --stat prints, a line per file, without the sum.
func (r *Repo) Stat(ctx context.Context, from, to string) ([]string, error) {
	out, err := r.run(ctx, command{args: []string{"diff-tree", "-r", "-M", "--no-color", "--no-ext-diff", "--no-textconv",
		fmt.Sprintf("--stat=100,80,%d", statFiles), from, to}, limit: diffLimit})
	if err != nil {
		return nil, fmt.Errorf("directory: count the changes from %s to %s: %w", from, to, err)
	}
	lines := strings.Split(strings.TrimRight(strings.ToValidUTF8(string(out), "\uFFFD"), "\n"), "\n")
	return lines[:len(lines)-1], nil
}
