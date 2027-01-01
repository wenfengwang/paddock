// SPDX-License-Identifier: AGPL-3.0-only

package sandboxlayout

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// HostPath reads an absolute sandbox path on a machine whose sandbox is root:
// a path inside root, spelled through root as given or through its symlinks
// resolved, is that path, in root's spelling; any other is read inside root.
func HostPath(root, path string) string {
	p := filepath.Clean(path)
	if _, ok := Within(root, p); ok {
		return p
	}
	if real, err := RealPath(p); err == nil {
		if realRoot, err := RealPath(root); err == nil {
			if rel, ok := Within(realRoot, real); ok {
				return filepath.Join(root, rel)
			}
		}
	}
	return filepath.Join(root, p)
}

// Within gives the path as it is inside dir, if it is there.
func Within(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, p)
	return rel, err == nil && filepath.IsLocal(rel)
}

// RealPath follows the links of a path. What is missing at its end stays as it is.
func RealPath(p string) (string, error) { return realPath(p, 40) }

func realPath(p string, links int) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if !errors.Is(err, fs.ErrNotExist) || p == filepath.Dir(p) {
		return real, err
	}
	dir, err := realPath(filepath.Dir(p), links)
	if err != nil {
		return "", err
	}
	p = filepath.Join(dir, filepath.Base(p))
	to, err := os.Readlink(p)
	switch {
	case err != nil:
		return p, nil
	case links == 0:
		return "", fmt.Errorf("%s: too many links", p)
	case !filepath.IsAbs(to):
		to = filepath.Join(dir, to)
	}
	return realPath(to, links-1)
}
