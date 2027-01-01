// SPDX-License-Identifier: AGPL-3.0-only

package daemonrelease

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func TestSuperviseScript(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	log := "echo \"$*\" $PADDOCK_WAKE_ID >> " + calls + "\n"
	for _, c := range []struct {
		name, script string
		restart      bool
		calls, out   string
		code         int
	}{
		{"supervise", log + "echo wake=6\n", false, "supervise --wake=7 7.1\n", "wake=6\n", 0},
		{"restart", log + "echo wake=6\n", true, "restart --wake=7 7.1\n", "wake=6\n", 0},
		{"failed", log + "exit 2\n", true, "restart --wake=7 7.1\n", "", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.Remove(calls)
			bin := filepath.Join(dir, "paddockd")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+c.script), 0o755); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("/bin/bash", "-c", "true && "+SuperviseScript(bin, 7, "7.1", c.restart)).Output()
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(calls)
			if code != c.code || string(got) != c.calls || (c.code == 0 && string(out) != c.out) {
				t.Fatalf("exit %d, calls %q, out %q; want exit %d, calls %q, out %q", code, got, out, c.code, c.calls, c.out)
			}
		})
	}
}

func TestSandboxScriptStartsOneSandboxService(t *testing.T) {
	root := t.TempDir()
	calls, pid := filepath.Join(root, "calls"), filepath.Join(root, "pid")
	lock := filepath.Join(root, sandboxlayout.RunDir, "sandbox.lock")
	bin := filepath.Join(root, "paddockd")
	script := "#!/bin/sh\n[ \"$1\" = sandbox ] || exit 2\necho \"$*\" >> " + calls + "\necho $$ > " + pid + "\nexec flock -x " + lock + " sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pid); err == nil {
			exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	start := func() {
		cmd := exec.Command("/bin/bash", "-c", SandboxScript(bin))
		cmd.Env = append(os.Environ(), "PADDOCK_ROOT="+root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	start()
	deadline := time.Now().Add(time.Minute)
	for {
		if b, _ := os.ReadFile(calls); string(b) == "sandbox\n" && exec.Command("flock", "-n", "-s", lock, "true").Run() != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sandbox service did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start()
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(calls); string(b) != "sandbox\n" {
		t.Fatalf("calls %q", b)
	}
}

func TestSandboxScriptNamesMissingTools(t *testing.T) {
	cmd := exec.Command("/bin/bash", "-c", SandboxScript(filepath.Join(t.TempDir(), "paddockd")))
	cmd.Env = []string{"PATH=" + t.TempDir()}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.Contains(stderr.String(), "setpriv flock setsid") {
		t.Fatalf("%v: %q", err, stderr.String())
	}
}

func TestSandboxScriptAsRootReturnsWhileTheServiceRuns(t *testing.T) {
	dir := t.TempDir()
	stubs := filepath.Join(dir, "bin")
	if err := os.Mkdir(stubs, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"id":      "echo 0",
		"chown":   "exit 0",
		"mkdir":   "exit 0",
		"touch":   "exit 0",
		"flock":   "exit 0",
		"setpriv": "while [ \"${1#--}\" != \"$1\" ]; do shift; done\nexec \"$@\"",
	} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pid := filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "paddockd")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > "+pid+"\nexec sleep 120\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pid); err == nil {
			exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	cmd := exec.Command("/bin/bash", "-c", SandboxScript(bin))
	cmd.Env = []string{"PATH=" + stubs + ":/usr/bin:/bin"}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
	case <-time.After(time.Minute):
		t.Fatal("the script's output stays open while the sandbox service runs")
	}
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(pid); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sandbox service did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
