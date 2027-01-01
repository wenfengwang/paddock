// SPDX-License-Identifier: Apache-2.0

package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func ToolsBin(t testing.TB) string {
	t.Helper()
	return filepath.Join(RepoRoot(t), ".tools", "node_modules", ".bin")
}

func RequirePinnedCLIs(t *testing.T) {
	t.Helper()
	v, err := LoadVersions(RepoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	bin := ToolsBin(t)
	if err := CheckPinnedCLIs(bin, v); err != nil {
		t.Fatalf("%v (run scripts/install-harnesses.sh)", err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
}

func CheckPinnedCLIs(bin string, pins Versions) error {
	for _, cli := range []struct{ name, want string }{{"claude", pins.Claude}, {"codex", pins.Codex}, {"pi", pins.Pi}} {
		out, err := exec.Command(filepath.Join(bin, cli.name), "--version").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s --version: %w", cli.name, err)
		}
		if !matchVersionOutput(string(out), cli.want) {
			return fmt.Errorf("%s --version = %q, want pinned version %s", cli.name, strings.TrimSpace(string(out)), cli.want)
		}
	}
	return nil
}

func matchVersionOutput(out, want string) bool {
	for _, field := range strings.Fields(out) {
		if field == want {
			return true
		}
	}
	return false
}
