// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

// export writes a commit's files into a new directory in parent, as they are stored.
func export(ctx context.Context, g git, commit, parent string) (dir string, err error) {
	if dir, err = os.MkdirTemp(parent, "export-"); err != nil {
		return "", err
	}
	archive := g.output(ctx, nil, "archive", "--format=tar", commit)
	defer archive.Close()
	if err = unpack(tar.NewReader(archive), dir); err == nil {
		_, err = io.Copy(io.Discard, archive) // and how git ended
	}
	if err = errors.Join(err, os.Chmod(dir, 0o755)); err != nil {
		return "", errors.Join(err, removeAll(dir))
	}
	return dir, nil
}

func unpack(archive *tar.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	files, size, empty := 0, int64(0), ""
	for {
		h, err := archive.Next()
		if empty != "" && (err == io.EOF || err == nil && !strings.HasPrefix(h.Name, empty)) {
			return fmt.Errorf("%s is a submodule", path.Clean(empty)) // git archives no other directory without a file
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		switch empty = ""; h.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeDir:
			empty = h.Name
			err = errors.Join(root.Mkdir(name, 0o755), root.Chmod(name, 0o755))
		case tar.TypeSymlink:
			if filepath.IsAbs(h.Linkname) || !filepath.IsLocal(path.Join(path.Dir(name), h.Linkname)) {
				return fmt.Errorf("%s is a link that leaves the directory", name)
			}
			files++
			err = root.Symlink(h.Linkname, name)
		default:
			files++
			size += h.Size
			if size > agentdir.MaxBytes {
				return fmt.Errorf("the directory holds more than %d MiB", agentdir.MaxBytes>>20)
			}
			var content []byte
			mode := 0o444 | os.FileMode(h.Mode)&0o111
			if content, err = io.ReadAll(archive); err == nil {
				err = errors.Join(root.WriteFile(name, content, mode), root.Chmod(name, mode))
			}
		}
		if err != nil {
			return err
		}
		if files > agentdir.MaxFiles {
			return fmt.Errorf("the directory holds more than %d files", agentdir.MaxFiles)
		}
	}
}
