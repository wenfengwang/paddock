// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package sandbox_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const e2bCLI = "@e2b/cli@2.24.0"

func configValue(name string) string {
	dir := os.Getenv("PADDOCK_CONFIG_DIR")
	if dir == "" {
		dir = filepath.Join(repoRoot(), "config")
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(line)
}

type e2b struct {
	t   *testing.T
	key string
}

func (c e2b) run(args ...string) (string, error) {
	c.t.Helper()
	cmd := exec.Command("npx", append([]string{"--yes", e2bCLI}, args...)...)
	cmd.Env = append(os.Environ(), "E2B_API_KEY="+c.key)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), &cliError{err: err, stderr: stderr.String()}
	}
	return stdout.String(), nil
}

type cliError struct {
	err    error
	stderr string
}

func (e *cliError) Error() string { return e.err.Error() + ": " + e.stderr }

func (c e2b) sh(id, script string) string {
	c.t.Helper()
	out, err := c.run("sandbox", "exec", id, "bash", "-lc", script)
	if err != nil {
		c.t.Fatalf("sandbox exec %q: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(out)
}

func TestSandboxImage(t *testing.T) {
	key := configValue("e2bapikey")
	template := configValue("sandbox-image")
	if key == "" || template == "" {
		t.Skip("needs config/e2bapikey and config/sandbox-image (scripts/build-sandbox-image.sh)")
	}
	var pinned struct{ Claude, Codex, Pi string }
	b, err := os.ReadFile(filepath.Join(repoRoot(), "harness-versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &pinned); err != nil {
		t.Fatal(err)
	}

	c := e2b{t: t, key: key}
	out, err := c.run("sandbox", "create", "--detach", "--timeout", "600", template)
	if err != nil {
		t.Fatalf("create a sandbox from %s: %v", template, err)
	}
	lines := strings.Fields(out)
	if len(lines) == 0 {
		t.Fatal("sandbox create printed no sandbox ID")
	}
	id := lines[len(lines)-1]
	t.Logf("sandbox %s from template %s", id, template)
	t.Cleanup(func() {
		if _, err := c.run("sandbox", "kill", id); err != nil {
			t.Errorf("kill sandbox %s: %v", id, err)
		}
	})

	if got := c.sh(id, "whoami"); got != "user" {
		t.Fatalf("commands run as %q, want the sandbox user", got)
	}
	if got := c.sh(id, "claude --version"); !containsWord(got, pinned.Claude) {
		t.Fatalf("claude --version = %q, want %s", got, pinned.Claude)
	}
	if got := c.sh(id, "codex --version"); !containsWord(got, pinned.Codex) {
		t.Fatalf("codex --version = %q, want %s", got, pinned.Codex)
	}
	if got := c.sh(id, "pi --version"); !containsWord(got, pinned.Pi) {
		t.Fatalf("pi --version = %q, want %s", got, pinned.Pi)
	}

	version := c.sh(id, "/opt/paddock/bin/current/paddockd version")
	if version == "" || version == "0.0.0-dev" {
		t.Fatalf("paddockd version = %q, want a release version", version)
	}
	if got := c.sh(id, "readlink /opt/paddock/bin/current"); got != version {
		t.Fatalf("current links to %q, want %q", got, version)
	}
	c.sh(id, "for d in /home/user/workspace /home/user/.paddock/sessions; do test -d $d -a -w $d || { echo not writable: $d; exit 1; }; done")
	c.sh(id, "for d in /opt/paddock /opt/paddock/bin /var/lib/paddock /var/lib/paddock/log /var/lib/paddock/run /etc/paddock; do "+
		"test -d $d -a ! -w $d -a \"$(stat -c %U $d)\" = root || { echo not root only: $d; exit 1; }; done")
	c.sh(id, "test ! -e /home/user/.paddock/memory || { echo the image creates /home/user/.paddock/memory; exit 1; }")

	c.sh(id, `sudo -n sh -c "printf 'PADDOCK_AGENT_ID=agt_e2btest\nPADDOCK_GATEWAY_ADDR=127.0.0.1:1\n' >/etc/paddock/daemon.env"`)
	c.sh(id, "sudo -n /opt/paddock/bin/current/paddockd supervise")

	running := func() string {
		return c.sh(id, `pgrep -u root -f 'paddockd supervise' >/dev/null && echo supervisor; `+
			`pgrep -u root -fx /opt/paddock/bin/current/paddockd >/dev/null && echo daemon; `+
			`pgrep -u user -x paddockd >/dev/null && echo sandbox; `+
			`sudo -n grep -q '"msg":"link: disconnected"' /var/lib/paddock/log/paddockd.log 2>/dev/null && echo disconnect; true`)
	}
	want := func(state string) bool {
		for _, w := range []string{"supervisor", "daemon", "sandbox", "disconnect"} {
			if !strings.Contains(state, w) {
				return false
			}
		}
		return true
	}
	wait := func(what string) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for state := running(); !want(state); state = running() {
			if time.Now().After(deadline) {
				logs := c.sh(id, "ps -eo user,pid,args | grep [p]addockd; sudo -n tail -n 20 /var/lib/paddock/log/supervisor.log /var/lib/paddock/log/supervisor.out /var/lib/paddock/log/paddockd.log 2>&1; true")
				t.Fatalf("%s: %q, want the supervisor and the daemon running as root, the sandbox service as user, and a connect failure logged\n%s", what, state, logs)
			}
			time.Sleep(2 * time.Second)
		}
	}
	wait("after paddockd supervise")
	supervisor := c.sh(id, "pgrep -u root -f 'paddockd supervise'")
	sandboxService := c.sh(id, "pgrep -u user -x paddockd")

	c.sh(id, "pkill -x paddockd; sleep 3; true")
	wait("after pkill as user")
	if got := c.sh(id, "pgrep -u root -f 'paddockd supervise'"); got != supervisor {
		t.Fatalf("the supervisor is %q after pkill as user, was %q", got, supervisor)
	}
	if got := c.sh(id, "pgrep -u user -x paddockd"); got == sandboxService {
		t.Fatalf("pkill as user left the sandbox service %s running", got)
	}
	t.Log(c.sh(id, `grep -m1 '"msg":"link: disconnected"' /var/lib/paddock/log/paddockd.log`))
}

func containsWord(s, word string) bool {
	for _, f := range strings.Fields(s) {
		if f == word {
			return true
		}
	}
	return false
}
