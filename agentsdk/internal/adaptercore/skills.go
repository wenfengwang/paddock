// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func validSkillName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("invalid skill name %q", name)
	}
	return nil
}

func checkSkill(s *corev1.SkillConfig) error {
	if err := validSkillName(s.Name); err != nil {
		return err
	}
	if _, ok := s.Files["SKILL.md"]; !ok {
		return errors.New("no SKILL.md")
	}
	for rel := range s.Files {
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return fmt.Errorf("file %q is outside the skill folder", rel)
		}
	}
	return nil
}

func writeSkill(u *adapter.User, dir string, files map[string][]byte) error {
	tmp := dir + ".paddock-tmp"
	return As(u, func() error {
		err := os.RemoveAll(tmp)
		for rel, data := range files {
			path := filepath.Join(tmp, filepath.FromSlash(rel))
			err = cmp.Or(err, os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, data, 0o644))
		}
		if err == nil {
			err = cmp.Or(os.RemoveAll(dir), os.Rename(tmp, dir))
		}
		return cmp.Or(err, os.RemoveAll(tmp))
	})
}

// SkillIn says whether the folder of a skill in dir has the skill's files, and no other.
func SkillIn(dir string) func(*corev1.SkillConfig) bool {
	return func(s *corev1.SkillConfig) bool {
		folder, found := filepath.Join(dir, s.Name), 0
		err := filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			rel, _ := filepath.Rel(folder, path)
			want, is := s.Files[filepath.ToSlash(rel)]
			if info, err := d.Info(); err != nil || !is || info.Size() != int64(len(want)) {
				return fs.ErrInvalid
			}
			if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, want) {
				return fs.ErrInvalid
			}
			found++
			return nil
		})
		return err == nil && found == len(s.Files)
	}
}
