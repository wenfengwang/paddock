// SPDX-License-Identifier: AGPL-3.0-only

package atomicfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

func temporary(base string) string { return "." + base + "-*" }

func Write(path string, r io.Reader, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, temporary(filepath.Base(path)))
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, r)
	if err := errors.Join(err, tmp.Chmod(perm), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Sweep removes what a Write that was killed left in dir. No Write may run in dir meanwhile.
func Sweep(dir string) error {
	left, err := filepath.Glob(filepath.Join(dir, temporary("*")))
	for _, name := range left {
		err = errors.Join(err, os.Remove(name))
	}
	return err
}
