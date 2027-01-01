// SPDX-License-Identifier: AGPL-3.0-only

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

var deploymentSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func checkServerConfig(t *testing.T, path string) {
	t.Helper()
	f, err := config.Load(path, config.RoleServer)
	if err != nil {
		t.Fatal(err)
	}
	if secret := f.Keys.DeploymentSecret.Value(); !deploymentSecret.MatchString(secret) {
		t.Errorf("deployment_secret has %d characters, want 43 of base64url without padding: a browser refuses any other as a WebSocket subprotocol", len(secret))
	}
}

func TestServerConfigScript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "home", config.FileName)
	if out, err := exec.Command("./server-config.sh", path, "18080", "19443").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	checkServerConfig(t, path)
}

func TestImageEntrypointWritesTheConfig(t *testing.T) {
	script, err := os.ReadFile("../deploy/paddock/entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	home, bin := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{"node": "echo '{}'", "paddock": `echo "$@"`} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", strings.Replace(string(script), "home=/var/lib/paddock", "home="+home, 1))
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if want := "server run --home " + home + " --install-harnesses\n"; err != nil || string(out) != want {
		t.Fatalf("%v, printed %q, want %q", err, out, want)
	}
	checkServerConfig(t, filepath.Join(home, config.FileName))
}
