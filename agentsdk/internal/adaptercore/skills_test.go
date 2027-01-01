// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func TestASkillIsAFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s")
	if err := writeSkill(nil, dir, map[string][]byte{"SKILL.md": []byte("a"), "x/y.txt": []byte("b")}); err != nil {
		t.Fatal(err)
	}
	if err := writeSkill(nil, dir, map[string][]byte{"SKILL.md": []byte("c")}); err != nil {
		t.Fatal(err)
	}
	has := func(files map[string][]byte) bool {
		return SkillIn(filepath.Dir(dir))(&corev1.SkillConfig{Name: "s", Files: files})
	}
	replaced := map[string][]byte{"SKILL.md": []byte("c")}
	if !has(replaced) || has(map[string][]byte{"SKILL.md": []byte("a")}) || has(map[string][]byte{"SKILL.md": []byte("c"), "x/y.txt": nil}) {
		t.Error("the folder has other files than the replacement")
	}
	for name, change := range map[string]func(file string) error{
		"one file more": func(string) error { return os.WriteFile(filepath.Join(dir, "more"), nil, 0o644) },
		"a link in its place": func(file string) error {
			return errors.Join(os.Rename(file, dir+"-file"), os.Symlink(dir+"-file", file))
		},
		"a folder in its place": func(file string) error { return errors.Join(os.Remove(file), os.Mkdir(file, 0o755)) },
		"a pipe in its place": func(file string) error {
			return errors.Join(os.Rename(file, filepath.Join(dir, "more")), syscall.Mkfifo(file, 0o644))
		},
	} {
		refused := adapter.Refused{}
		if err := change(filepath.Join(dir, "SKILL.md")); err != nil || has(replaced) {
			t.Errorf("%s is not seen, %v", name, err)
		}
		if WriteSkills(nil, filepath.Dir(dir), []*corev1.SkillConfig{{Name: "s", Files: replaced}}, nil, refused); !has(replaced) || len(refused) > 0 {
			t.Errorf("%s stays, %v", name, refused)
		}
	}
	if err := checkSkill(&corev1.SkillConfig{Name: "s", Files: map[string][]byte{"SKILL.md": nil, "../out": nil}}); err == nil {
		t.Error("a file outside the folder was accepted")
	}
	if _, err := os.Stat(dir + ".paddock-tmp"); !os.IsNotExist(err) {
		t.Errorf("temp folder left behind: %v", err)
	}
	if err := checkSkill(&corev1.SkillConfig{Name: "s", Files: map[string][]byte{"a.md": nil}}); err == nil {
		t.Error("a skill without SKILL.md was accepted")
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`} {
		if validSkillName(name) == nil {
			t.Errorf("validSkillName(%q) = nil", name)
		}
	}
}
