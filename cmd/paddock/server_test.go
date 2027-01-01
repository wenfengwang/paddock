// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServerStatusAndStopWithoutAServer(t *testing.T) {
	home := t.TempDir()
	r := run(t, "server", "status", "--home", home, "--json")
	var st struct {
		Running   bool              `json:"running"`
		Postgres  bool              `json:"postgres"`
		Home      string            `json:"home"`
		Harnesses map[string]string `json:"harnesses"`
	}
	if r.code != 0 || json.Unmarshal([]byte(r.stdout), &st) != nil || st.Running || st.Postgres || st.Home == "" {
		t.Fatalf("status = %d %s %s", r.code, r.stdout, r.stderr)
	}
	r = run(t, "server", "status", "--home", home)
	if r.code != 0 || !strings.Contains(r.stdout, "Server      not running") || !strings.Contains(r.stdout, "Harnesses   none installed") {
		t.Fatalf("status = %d %s", r.code, r.stdout)
	}
	r = run(t, "server", "stop", "--home", home)
	if r.code != 0 || !strings.Contains(r.stdout, "No paddock server is running") {
		t.Fatalf("stop = %d %s %s", r.code, r.stdout, r.stderr)
	}
}

func TestServerUsage(t *testing.T) {
	if r := run(t, "server", "run", "--services", "api"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --services") {
		t.Fatalf("--services = %d %s", r.code, r.stderr)
	}
	if r := run(t, "server", "stop", "--json"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --json") {
		t.Fatalf("stop --json = %d %s", r.code, r.stderr)
	}
	if r := run(t, "server", "start", "--help"); r.code != 0 || !strings.Contains(r.stdout, "--home") || !strings.Contains(r.stdout, "--config") {
		t.Fatalf("start --help = %d %s", r.code, r.stdout)
	}
	if r := run(t, "server", "run", "--port", "1"); r.code != 2 || !strings.Contains(r.stderr, "unknown flag --port") {
		t.Fatalf("run --port = %d %s", r.code, r.stderr)
	}
	if r := run(t, "server", "restart", "--help"); r.code != 0 || !strings.Contains(r.stdout, "--yes") || !strings.Contains(r.stdout, "--config") {
		t.Fatalf("restart --help = %d %s", r.code, r.stdout)
	}
	if r := run(t, "help"); !strings.Contains(r.stdout, "paddock server start") {
		t.Fatal("usage lacks paddock server")
	}
}

func holdLock(t *testing.T, path string) *os.File {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	return lock
}

func fakeServerHome(t *testing.T) (home string, alive func(after time.Duration) bool) {
	t.Helper()
	home = t.TempDir()
	server := holdLock(t, filepath.Join(home, "run", "server.lock"))
	cmd := exec.Command("sleep", "60")
	cmd.ExtraFiles = []*os.File{server}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-done })
	fmt.Fprintf(server, "%d\n", cmd.Process.Pid)
	server.Close()
	if err := os.WriteFile(filepath.Join(home, "run", "server.json"), []byte(`{"baseUrl":"http://127.0.0.1:1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(home, "agents", "agt_1")
	fmt.Fprintf(holdLock(t, filepath.Join(agent, "var/lib/paddock/run/supervisor.lock")), "%d\n", os.Getpid())
	os.WriteFile(filepath.Join(agent, "sandbox.json"), []byte(`{"id":"local-agt_1","metadata":{"paddock_agent_id":"agt_1"}}`), 0o644)
	return home, func(after time.Duration) bool {
		select {
		case <-done:
			return false
		case <-time.After(after):
			return true
		}
	}
}

func TestServerStopAsksFirst(t *testing.T) {
	const question = "Stop the paddock server and 1 running agent? [y/N] "
	for _, answer := range []string{"n\n", "\n", "no\n", ""} {
		home, alive := fakeServerHome(t)
		r := runWith(t, runOpts{terminal: true, stdin: answer}, "server", "stop", "--home", home)
		if r.code != 0 || !strings.Contains(r.stdout, question) || !strings.Contains(r.stdout, "Not stopped") ||
			!alive(300*time.Millisecond) {
			t.Fatalf("answer %q: %d %q %q", answer, r.code, r.stdout, r.stderr)
		}
	}
	for _, answer := range []string{"y\n", "YES\n"} {
		home, alive := fakeServerHome(t)
		r := runWith(t, runOpts{terminal: true, stdin: answer}, "server", "stop", "--home", home)
		if r.code != 0 || !strings.Contains(r.stdout, question) ||
			!strings.Contains(r.stdout, "Paddock server stopped, with 1 agent") || alive(time.Minute) {
			t.Fatalf("answer %q: %d %q %q", answer, r.code, r.stdout, r.stderr)
		}
	}
}

func TestServerStopRefusesWithoutATerminal(t *testing.T) {
	home, alive := fakeServerHome(t)
	r := runWith(t, runOpts{stdin: "y\n"}, "server", "stop", "--home", home)
	if r.code != 1 || !strings.Contains(r.stderr, "pass --yes") || strings.Contains(r.stdout, "[y/N]") ||
		!alive(300*time.Millisecond) {
		t.Fatalf("stop = %d %q %q", r.code, r.stdout, r.stderr)
	}
	home, alive = fakeServerHome(t)
	r = runWith(t, runOpts{}, "server", "stop", "--home", home, "--yes")
	if r.code != 0 || strings.Contains(r.stdout, "[y/N]") || !strings.Contains(r.stdout, "Paddock server stopped") ||
		alive(time.Minute) {
		t.Fatalf("stop --yes = %d %q %q", r.code, r.stdout, r.stderr)
	}
	if r := runWith(t, runOpts{}, "server", "stop", "--home", home, "-y"); r.code != 2 {
		t.Fatalf("stop -y = %d %q %q", r.code, r.stdout, r.stderr)
	}
}

func TestServerRestartAsksFirst(t *testing.T) {
	home, alive := fakeServerHome(t)
	r := runWith(t, runOpts{terminal: true, stdin: "n\n"}, "server", "restart", "--home", home)
	if r.code != 0 || !strings.Contains(r.stdout, "Not stopped") || strings.Contains(r.stdout, "Paddock is running") ||
		!alive(300*time.Millisecond) {
		t.Fatalf("restart = %d %q %q", r.code, r.stdout, r.stderr)
	}
}

func TestDevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f) {
		t.Fatal("/dev/null reads as a terminal")
	}
}
