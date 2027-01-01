// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestKillGroups(t *testing.T) {
	cmd, child := startTree(t)
	_, other := startTree(t)
	groups := groupsUnder(cmd.Process.Pid)
	if len(groups) != 3 || groups[0] != cmd.Process.Pid {
		t.Fatalf("groupsUnder = %v, want the groups of %d and of the two below it", groups, cmd.Process.Pid)
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	cmd.Wait()
	if !alive(child) {
		t.Fatal("the grandchild died with the shell's group")
	}
	killGroups(groups)
	requireGone(t, child)
	if !alive(other) {
		t.Fatal("a process of another tree died")
	}
}

func TestOwnGroupEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := Command{Path: "/bin/sh", Args: []string{"-c", "/bin/sleep 300 & echo $!; wait"}}.cmd(ctx)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var child int
	if _, err := fmt.Fscan(out, &child); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	cancel()
	cmd.Wait()
	requireGone(t, child)
}

func startTree(t *testing.T) (*exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command("/bin/bash", "-c", `set -m; /bin/bash -c "set -m; /bin/sleep 300 & echo \$!; wait" & wait`)
	t.Setenv("PATH", t.TempDir())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	buf := make([]byte, 32)
	n, err := out.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	if pgid, _ := syscall.Getpgid(child); pgid == cmd.Process.Pid {
		t.Fatal("the grandchild shares the shell's process group")
	}
	return cmd, child
}

func requireGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d survived", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return (err == nil || errors.Is(err, syscall.EPERM)) && !zombie(pid)
}

// zombie reports a killed process that its parent, often a PID 1 that does
// not reap orphans, has not reaped yet.
func zombie(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(stat), ')')
	return i >= 0 && strings.HasPrefix(string(stat[i+1:]), " Z")
}
