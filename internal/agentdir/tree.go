// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type index struct {
	Tree
	files []File
	at    map[string]File
	dirs  map[string]bool
}

func indexOf(t Tree) *index {
	if x, ok := t.(*index); ok {
		return x
	}
	x := &index{Tree: t, files: t.Files(), at: map[string]File{}, dirs: map[string]bool{"": true}}
	for _, f := range x.files {
		x.at[f.Path] = f
		for d := parent(f.Path); !x.dirs[d]; d = parent(d) {
			x.dirs[d] = true
		}
	}
	return x
}

func parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return ""
}

type link struct {
	to      string
	outside bool
	through string
}

func (x *index) link(p string) (link, error) {
	b, err := x.Read(p)
	if err != nil {
		return link{}, fmt.Errorf("agentdir: read the link %s: %w", p, err)
	}
	target := string(b)
	if strings.HasPrefix(target, "/") {
		return link{to: target, outside: true}, nil
	}
	at := parent(p)
	l := link{}
	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if at == "" {
				return link{to: target, outside: true}, nil
			}
			at = parent(at)
		default:
			at = path.Join(at, part)
			if x.at[at].Mode == ModeLink && l.through == "" {
				l.through = at
			}
		}
	}
	l.to = at
	return l, nil
}

const maxLinks = 40

func (x *index) trace(p string) (string, []string, bool, error) {
	var via []string
	done, rest := "", strings.Split(p, "/")
	for len(rest) > 0 {
		done, rest = path.Join(done, rest[0]), rest[1:]
		if x.at[done].Mode != ModeLink {
			continue
		}
		l, err := x.link(done)
		if err != nil {
			return "", nil, false, err
		}
		if via = append(via, done); l.outside || len(via) > maxLinks {
			return "", via, false, nil
		}
		done, rest = "", append(strings.Split(l.to, "/"), rest...)
	}
	_, file := x.at[done]
	return done, via, file || x.dirs[done], nil
}

func (x *index) resolve(p string) (string, bool, error) {
	real, _, ok, err := x.trace(p)
	return real, ok, err
}

func (x *index) isFile(p string) (bool, error) {
	real, ok, err := x.resolve(p)
	_, file := x.at[real]
	return ok && file, err
}

func (x *index) open(p string) ([]byte, bool, error) {
	real, ok, err := x.resolve(p)
	if _, file := x.at[real]; err != nil || !ok || !file {
		return nil, false, err
	}
	b, err := x.Read(real)
	if err != nil {
		return nil, false, fmt.Errorf("agentdir: read %s: %w", real, err)
	}
	return b, true, nil
}

func (x *index) under(dir string) []File {
	i, _ := slices.BinarySearchFunc(x.files, dir+"/", func(f File, p string) int { return strings.Compare(f.Path, p) })
	n := i
	for n < len(x.files) && strings.HasPrefix(x.files[n].Path, dir+"/") {
		n++
	}
	return x.files[i:n]
}

var errManyFiles = errors.New("agentdir: too many files behind links")

// walk visits the file at p, or every file of the directory there, and goes where links lead. A link that leads to nothing
// has no real path.
func (x *index) walk(p string, visit func(rel, real string) error) error {
	left := MaxFiles
	var from func(p, rel string) error
	from = func(p, rel string) error {
		real, ok, err := x.resolve(p)
		if err != nil {
			return err
		}
		if !ok {
			return visit(rel, "")
		}
		if _, file := x.at[real]; file {
			return visit(rel, real)
		}
		for _, f := range x.under(real) {
			if left--; left < 0 {
				return errManyFiles
			}
			if err := from(f.Path, path.Join(rel, strings.TrimPrefix(f.Path, real+"/"))); err != nil {
				return err
			}
		}
		return nil
	}
	return from(p, "")
}

func Open(t Tree, path string) ([]byte, bool, error) {
	return indexOf(t).open(path)
}

func Files(t Tree) ([]File, error) {
	x := indexOf(t)
	var files []File
	for _, f := range x.files {
		real, ok, err := x.resolve(f.Path)
		if err != nil {
			return nil, err
		}
		if to, file := x.at[real]; ok && file {
			files = append(files, File{Path: f.Path, Size: to.Size})
		}
	}
	return files, nil
}

func SkillFiles(t Tree, dir string) (map[string][]byte, error) {
	x := indexOf(t)
	files := map[string][]byte{}
	err := x.walk(dir, func(rel, real string) error {
		if real == "" {
			return nil
		}
		b, err := x.Read(real)
		if err != nil {
			return fmt.Errorf("agentdir: read %s: %w", real, err)
		}
		files[rel] = b
		return nil
	})
	return files, err
}

// Digests has a digest of what the definition names by its path: the instructions, the setup script and the directory of
// each skill. It needs a tree whose files have an ID.
func Digests(t Tree, d *linkv1.Definition) (map[string]string, error) {
	x, out := indexOf(t), map[string]string{}
	for _, p := range append(slices.Collect(maps.Values(d.SkillPaths)), d.Instructions, d.Setup) {
		sum := sha256.New()
		if err := x.walk(p, func(rel, real string) error {
			if real != "" {
				fmt.Fprintf(sum, "%s\x00%o %s\n", rel, x.at[real].Mode, x.at[real].ID)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		out[p] = hex.EncodeToString(sum.Sum(nil))
	}
	delete(out, "")
	return out, nil
}
