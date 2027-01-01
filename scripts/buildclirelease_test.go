// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildCLIRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI, daemon and admin tool four times each")
	}
	dir := t.TempDir()
	cmd := exec.Command("bash", "build-cli-release.sh", "--version", "0.1.test")
	cmd.Env = append(os.Environ(), "PADDOCK_CLI_RELEASE_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build-cli-release.sh: %v\n%s", err, out)
	}
	sums, err := os.ReadFile(filepath.Join(dir, "0.1.test", "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(sums), "\n"); n != 13 {
		t.Errorf("SHA256SUMS has %d lines, want 13:\n%s", n, sums)
	}
	draft, err := os.ReadFile(filepath.Join(dir, "0.1.test", "paddock-models.yaml"))
	if err != nil || !strings.Contains(string(sums), fmt.Sprintf("%x  paddock-models.yaml\n", sha256.Sum256(draft))) {
		t.Fatalf("missing starter draft or checksum: %v", err)
	}
	for _, bin := range []string{"paddock", "paddockd", "paddock-admin"} {
		for _, p := range []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64"} {
			name := bin + "-" + p
			data, err := os.ReadFile(filepath.Join(dir, "0.1.test", name))
			if err != nil {
				t.Fatal(err)
			}
			if line := fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name); !strings.Contains(string(sums), line) {
				t.Errorf("SHA256SUMS lacks %q:\n%s", line, sums)
			}
		}
	}
	for bin, want := range map[string]string{"paddock": "paddock 0.1.test\n", "paddockd": "0.1.test\n", "paddock-admin": "paddock-admin 0.1.test\n"} {
		host := filepath.Join(dir, "0.1.test", bin+"-"+runtime.GOOS+"-"+runtime.GOARCH)
		if out, err := exec.Command(host, "version").Output(); err != nil || string(out) != want {
			t.Fatalf("%s version = %q, %v", bin, out, err)
		}
	}
	if out, err := exec.Command("bash", "build-cli-release.sh", "--version", "latest").CombinedOutput(); err == nil {
		t.Fatalf("version latest was accepted: %s", out)
	}
}

func TestBuildCLIReleaseShellcheck(t *testing.T) {
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not installed")
	}
	if out, err := exec.Command(sc, "build-cli-release.sh").CombinedOutput(); err != nil {
		t.Fatalf("shellcheck: %v\n%s", err, out)
	}
}
