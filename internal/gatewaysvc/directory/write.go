// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

const (
	packsLimit = 64
	mergeLimit = 16 << 20
	emptyPack  = 12 + 20
	noObject   = "0000000000000000000000000000000000000000"
)

type Conflict struct {
	Files []string
}

func (c *Conflict) Error() string {
	return "directory: a later version changed the same place in " + strings.Join(c.Files, ", ")
}

type Draft struct {
	Tree    string
	Parent  string
	Message string
	Author  string
	At      time.Time
}

type newEntry struct {
	path    string
	mode    uint32
	content []byte
}

func (r *Repo) Edit(ctx context.Context, base string, files map[string][]byte) (tree string, err error) {
	has := map[string]uint32{}
	if base != "" {
		t, err := r.Tree(ctx, base)
		if err != nil {
			return "", err
		}
		for _, e := range t.files {
			has[e.Path] = e.Mode
		}
	}
	var refused []string
	var deleted []string
	var written []newEntry
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if !fs.ValidPath(path) || path == "." || strings.ContainsRune(path, 0) {
			refused = append(refused, fmt.Sprintf("%s is not a path in the directory. A path starts there, such as inbox/github.ts.", shown(path)))
			continue
		}
		var refusal *Refusal
		if errors.As(checkPath(path), &refusal) {
			refused = append(refused, refusal.Problems...)
			continue
		}
		if files[path] == nil {
			deleted = append(deleted, path)
			continue
		}
		mode := uint32(agentdir.ModeFile)
		if has[path] == agentdir.ModeExecutable {
			mode = agentdir.ModeExecutable
		}
		written = append(written, newEntry{path: path, mode: mode, content: files[path]})
	}
	for _, path := range deleted {
		delete(has, path)
	}
	for _, e := range written {
		has[e.path] = e.mode
	}
	dirs := map[string]bool{}
	for path := range has {
		for dir := range parents(path) {
			dirs[dir] = true
		}
	}
	for _, e := range written {
		if dirs[e.path] {
			refused = append(refused, fmt.Sprintf("%s is a directory, so it cannot be a file. Delete the files in it in the same commit, or choose another name.", e.path))
		}
		for dir := range parents(e.path) {
			if _, ok := has[dir]; ok {
				refused = append(refused, fmt.Sprintf("%s is a file, so %s cannot be in it. Delete %s in the same commit, or choose another name.", dir, e.path, dir))
			}
		}
	}
	if len(refused) > 0 {
		return "", &Refusal{Problems: refused}
	}
	return r.writeTree(ctx, base, deleted, written)
}

func parents(path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := strings.LastIndexByte(path, '/'); i >= 0; i = strings.LastIndexByte(path[:i], '/') {
			if !yield(path[:i]) {
				return
			}
		}
	}
}

func (r *Repo) Import(ctx context.Context, t agentdir.Tree) (tree string, err error) {
	var written []newEntry
	for _, f := range t.Files() {
		content, err := t.Read(f.Path)
		if err != nil {
			return "", fmt.Errorf("directory: read %s: %w", f.Path, err)
		}
		written = append(written, newEntry{path: f.Path, mode: f.Mode, content: content})
	}
	return r.writeTree(ctx, "", nil, written)
}

func (r *Repo) writeTree(ctx context.Context, base string, deleted []string, written []newEntry) (string, error) {
	var paths, index bytes.Buffer
	for _, path := range deleted {
		fmt.Fprintf(&index, "0 %s\t%s\x00", noObject, path)
	}
	var names []string
	for _, e := range written {
		name := r.newFile()
		if err := os.WriteFile(name, e.content, 0o600); err != nil {
			return "", fmt.Errorf("directory: keep a file of a commit: %w", err)
		}
		names = append(names, name)
		fmt.Fprintln(&paths, name)
	}
	if len(written) > 0 {
		out, err := r.run(ctx, command{args: []string{"hash-object", "-w", "--no-filters", "--stdin-paths"}, in: &paths, limit: listLimit})
		if err != nil {
			return "", fmt.Errorf("directory: store the files of a commit: %w", err)
		}
		ids := strings.Fields(string(out))
		if len(ids) != len(written) {
			return "", fmt.Errorf("directory: store the files of a commit: git stored %d of %d", len(ids), len(written))
		}
		for i, e := range written {
			fmt.Fprintf(&index, "%o %s\t%s\x00", e.mode, ids[i], e.path)
		}
	}
	for _, name := range names {
		os.Remove(name)
	}
	env := []string{"GIT_INDEX_FILE=" + r.newFile()}
	if base != "" {
		if _, err := r.run(ctx, command{env: env, args: []string{"read-tree", base}, limit: 1 << 10}); err != nil {
			return "", fmt.Errorf("directory: read the files of %s: %w", base, err)
		}
	}
	var ignored string
	if _, err := r.run(ctx, command{env: env, args: []string{"update-index", "-z", "--index-info"}, in: &index, limit: 1 << 10, stderr: &ignored}); err != nil {
		return "", fmt.Errorf("directory: put the files of a commit together: %w", err)
	}
	if ignored != "" {
		var refused []string
		for line := range strings.Lines(ignored) {
			refused = append(refused, fmt.Sprintf("git keeps the name %s for itself. Choose another.", strings.TrimPrefix(strings.TrimSpace(line), "Ignoring path ")))
		}
		return "", &Refusal{Problems: refused}
	}
	out, err := r.run(ctx, command{env: env, args: []string{"write-tree"}, limit: 1 << 10})
	if err != nil {
		return "", fmt.Errorf("directory: put the files of a commit together: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *Repo) Create(ctx context.Context, d Draft) (*Commit, error) {
	message := clean(d.Message)
	args := []string{"commit-tree", d.Tree, "-F", "-"}
	if d.Parent != "" {
		args = append(args, "-p", d.Parent)
	}
	at := fmt.Sprintf("@%d +0000", d.At.Unix())
	out, err := r.run(ctx, command{args: args, in: strings.NewReader(message + "\n"), limit: 1 << 10, env: []string{
		"GIT_AUTHOR_NAME=" + d.Author, "GIT_AUTHOR_EMAIL=" + d.Author + "@paddock", "GIT_AUTHOR_DATE=" + at,
		"GIT_COMMITTER_NAME=" + d.Author, "GIT_COMMITTER_EMAIL=" + d.Author + "@paddock", "GIT_COMMITTER_DATE=" + at,
	}})
	if err != nil {
		return nil, fmt.Errorf("directory: make a commit: %w", err)
	}
	return &Commit{ID: strings.TrimSpace(string(out)), Tree: d.Tree, Message: message}, nil
}

type Template struct {
	Name    string
	Version int64
	Message string
	At      time.Time
	Files   agentdir.Tree
}

func (r *Repo) Template(ctx context.Context, t Template) (*Commit, error) {
	tree, err := r.Import(ctx, t.Files)
	if err != nil {
		return nil, err
	}
	d := Draft{Tree: tree, Author: ByPaddock, At: t.At, Message: fmt.Sprintf("Template %s, version %d\n\n%s", t.Name, t.Version, t.Message)}
	before := int64(0)
	for n, commit := range r.State.Templates {
		if n < t.Version && n > before {
			before, d.Parent = n, commit
		}
	}
	return r.Create(ctx, d)
}

// TemplateVersion is the latest version of the template in the history of
// commit, which goes on from was.
func (r *Repo) TemplateVersion(ctx context.Context, commit string, was *Version) (int64, error) {
	added, err := r.run(ctx, command{args: []string{"rev-list", "--stdin"}, in: revisions(commit, was.CommitID), limit: listLimit})
	if err != nil {
		return 0, fmt.Errorf("directory: read the history of %s: %w", commit, err)
	}
	version := was.TemplateVersion
	for n, id := range r.State.Templates {
		if n > version && bytes.Contains(added, []byte(id)) {
			version = n
		}
	}
	return version, nil
}

func (r *Repo) Revert(ctx context.Context, version, previous, onto string) (tree string, err error) {
	draft := func(of, parent string) (string, error) {
		tree := emptyTree
		if of != "" {
			tree = of + "^{tree}"
		}
		c, err := r.Create(ctx, Draft{Tree: tree, Parent: parent, Message: "revert", Author: ByPaddock, At: time.Unix(0, 0)})
		if err != nil {
			return "", err
		}
		return c.ID, nil
	}
	base, err := draft(version, "")
	if err != nil {
		return "", err
	}
	ours, err := draft(onto, base)
	if err != nil {
		return "", err
	}
	theirs, err := draft(previous, base)
	if err != nil {
		return "", err
	}
	out, err := r.run(ctx, command{args: []string{"merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", ours, theirs}, limit: listLimit})
	names := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	var ge *gitError
	if errors.As(err, &ge) && ge.code == 1 && len(names) > 1 {
		return "", &Conflict{Files: names[1:]}
	}
	if err != nil {
		return "", fmt.Errorf("directory: revert %s: %w", version, err)
	}
	return names[0], nil
}

func (r *Repo) Pack(ctx context.Context, commit string, without ...string) (*Pack, error) {
	out, err := r.run(ctx, command{args: []string{"pack-objects", "--revs", "--stdout", "--delta-base-offset", "--quiet"}, in: revisions(commit, append(r.stored(), without...)...), limit: 2 * packLimit})
	if err != nil {
		return nil, fmt.Errorf("directory: pack %s: %w", commit, err)
	}
	if len(out) <= emptyPack {
		return nil, nil
	}
	return &Pack{Data: out}, nil
}

func (r *Repo) Merge(ctx context.Context) (*Pack, error) {
	open := r.State.packs
	for i, p := range r.State.packs {
		if p.Size > mergeLimit/2 {
			open = r.State.packs[i+1:]
		}
	}
	if len(open) < packsLimit {
		return nil, nil
	}
	merged := &Pack{Templates: map[int64]string{}}
	var names bytes.Buffer
	var size int64
	for _, p := range open {
		if size += p.Size; size > mergeLimit {
			break
		}
		merged.replaces = append(merged.replaces, p)
		maps.Copy(merged.Templates, p.Templates)
		fmt.Fprintln(&names, p.name()+".pack")
	}
	out, err := r.runStored(ctx, command{args: []string{"pack-objects", "--stdin-packs", "--stdout", "--delta-base-offset", "--quiet"}, in: &names, limit: 2 * mergeLimit})
	if err != nil {
		return nil, fmt.Errorf("directory: merge %d packs: %w", len(merged.replaces), err)
	}
	merged.Data = out
	return merged, nil
}
