// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/wenfengwang/paddock/internal/atomicfile"
)

func replaceFile(name, content string, perm os.FileMode) error {
	return atomicfile.Write(name, strings.NewReader(content), perm)
}

func putFile(name, content string, perm os.FileMode) error {
	info, err := os.Lstat(name)
	if err == nil && info.Mode() == perm && info.Size() == int64(len(content)) {
		if b, err := os.ReadFile(name); err == nil && string(b) == content {
			return nil
		}
	}
	if err == nil && info.IsDir() {
		if err := removeAll(name); err != nil {
			return err
		}
	}
	return replaceFile(name, content, perm)
}

func openDir(name string) error {
	if err := os.MkdirAll(name, 0o755); err != nil {
		return err
	}
	info, err := os.Stat(name)
	if err != nil || info.Mode()&0o700 == 0o700 {
		return err
	}
	return os.Chmod(name, info.Mode().Perm()|0o700)
}

func removeAll(name string) error {
	err := os.RemoveAll(name)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	filepath.WalkDir(name, func(p string, e fs.DirEntry, _ error) error {
		if e != nil && e.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(name)
}
