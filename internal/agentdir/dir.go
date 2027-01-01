// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type directory struct {
	root  string
	files []File
	at    map[string]File
}

func Dir(root string) (Tree, error) {
	d := &directory{root: root, at: map[string]File{}}
	err := filepath.WalkDir(root, func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if path.Base(rel) == ".git" || excluded(rel, e.IsDir()) {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		f := File{Path: rel, Mode: ModeFile}
		switch e.Type() {
		case 0:
			info, err := e.Info()
			if err != nil {
				return err
			}
			if f.Size = info.Size(); info.Mode()&0o100 != 0 {
				f.Mode = ModeExecutable
			}
		case fs.ModeSymlink:
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			f.Mode, f.Size = ModeLink, int64(len(target))
		default:
			return nil
		}
		d.files = append(d.files, f)
		d.at[rel] = f
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("agentdir: read the directory %s: %w", root, err)
	}
	sortFiles(d.files)
	return d, nil
}

func (d *directory) Files() []File { return d.files }

func (d *directory) Read(p string) ([]byte, error) {
	f, ok := d.at[p]
	if !ok {
		return nil, fmt.Errorf("agentdir: no file %s", p)
	}
	if f.Mode == ModeLink {
		target, err := os.Readlink(filepath.Join(d.root, filepath.FromSlash(p)))
		return []byte(filepath.ToSlash(target)), err
	}
	r, err := os.OpenInRoot(d.root, filepath.FromSlash(p))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func excluded(p string, dir bool) bool {
	for _, e := range Excluded {
		name, onlyDir := strings.CutSuffix(e, "/")
		name, top := strings.CutPrefix(name, "/")
		if (dir || !onlyDir) && (p == name || !top && path.Base(p) == name) {
			return true
		}
	}
	return false
}
