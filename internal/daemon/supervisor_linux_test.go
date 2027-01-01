// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/proctree"
)

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSuperviseReapsOrphans(t *testing.T) {
	paths, runs := fakeDaemon(t, "sh -c 'until [ -e end ]; do sleep 0.05; done >/dev/null 2>&1 & echo $! > orphan.new; mv orphan.new orphan'; exit 76")
	t.Chdir(paths.Root)
	stop := supervise(t, paths, time.Hour, nil)
	defer stop()
	waitUntil(t, func() bool { return len(runs()) == 2 })
	data, err := os.ReadFile("orphan")
	if err != nil {
		t.Fatal(err)
	}
	orphan, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	parent := func() (pid int, state string) {
		for _, p := range proctree.Snapshot() {
			if p.PID == orphan {
				return p.PPID, p.State
			}
		}
		return 0, ""
	}
	if pid, state := parent(); pid != os.Getpid() {
		t.Fatalf("the orphan %d in state %q is under %d, want the supervisor %d", orphan, state, pid, os.Getpid())
	}
	if err := os.WriteFile("end", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the orphan is reaped", func() bool { pid, _ := parent(); return pid == 0 })
}

func TestGitRuns(t *testing.T) {
	prompt := filepath.Join(t.TempDir(), "gitstatusd")
	if err := os.WriteFile(prompt, []byte("#!/bin/sh\nsleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sh := exec.Command("sh", "-c", "'"+prompt+"' & git -c 'alias.wait=!sleep 600' wait; sleep 600")
	sh.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sh.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-sh.Process.Pid, syscall.SIGKILL); sh.Wait() })
	child := func(name string) (pid int) {
		eventually(t, name+" runs", func() bool {
			for _, p := range proctree.Snapshot() {
				if p.PPID == sh.Process.Pid && p.Name == name {
					pid = p.PID
				}
			}
			return pid > 0
		})
		return pid
	}
	child("gitstatusd")
	git, paths, another := child("git"), Paths{Root: t.TempDir()}, os.Getpid()+1<<30
	if !gitRuns(paths, sh.Process.Pid) {
		t.Error("a git under the supervisor does not count")
	}
	if gitRuns(paths, another) {
		t.Error("a git outside of the sandbox counts")
	}
	lock, err := SandboxLock(paths)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	lock.Truncate(0)
	lock.WriteAt([]byte(strconv.Itoa(sh.Process.Pid)+"\n"), 0)
	if !gitRuns(paths, another) {
		t.Error("a git in a terminal of the sandbox service that an earlier supervisor started does not count")
	}
	if err := syscall.Kill(git, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no git runs any more", func() bool { return !gitRuns(paths, sh.Process.Pid) })
}
