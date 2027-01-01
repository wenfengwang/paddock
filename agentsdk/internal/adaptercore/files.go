// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"go.paddockai.dev/agentsdk/adapter"
)

func Environ(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out
}

func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// PrivateDir holds files that only the user of the harness can read. The first of them makes it.
type PrivateDir struct {
	user *adapter.User
	path string
}

func NewPrivateDir(u *adapter.User) *PrivateDir { return &PrivateDir{user: u} }

func (d *PrivateDir) Write(name string, data []byte) (path string, err error) {
	err = As(d.user, func() error {
		if d.path == "" {
			if d.path, err = os.MkdirTemp("", "paddock-"); err != nil {
				return fmt.Errorf("private directory: %w", err)
			}
		}
		path = filepath.Join(d.path, name)
		return os.WriteFile(path, data, 0o600)
	})
	return path, err
}

func (d *PrivateDir) Remove() error {
	return As(d.user, func() error { return os.RemoveAll(d.path) })
}

func WriteFileAtomic(u *adapter.User, path string, data []byte, perm os.FileMode) error {
	tmp := path + ".paddock-tmp"
	return As(u, func() error {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		defer os.Remove(tmp)
		if err := os.WriteFile(tmp, data, perm); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	})
}
