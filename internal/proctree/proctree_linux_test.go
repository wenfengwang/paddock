// SPDX-License-Identifier: AGPL-3.0-only

package proctree

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseStat(t *testing.T) {
	p, ok := parseStat("12 (a) b (c) S 7 12 0 0\n")
	if !ok || p.State != "S" || p.PPID != 7 || p.Name != "a) b (c" {
		t.Errorf("parseStat = %+v, %v", p, ok)
	}
	for _, s := range []string{"", "12 (a", "12 (a) S", "12 (a) S x"} {
		if _, ok := parseStat(s); ok {
			t.Errorf("parseStat(%q) ok", s)
		}
	}
}

func TestDescendants(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & wait")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for deadline := time.Now().Add(time.Minute); len(Descendants(cmd.Process.Pid)) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.Contains(Descendants(os.Getpid()), cmd.Process.Pid) || len(Descendants(cmd.Process.Pid)) != 1 {
		t.Errorf("Descendants(%d) = %v", cmd.Process.Pid, Descendants(cmd.Process.Pid))
	}
}

func TestKillTreeMissesNothingThatStartsMeanwhile(t *testing.T) {
	seconds := fmt.Sprintf("30.%d", os.Getpid())
	running := func() (pids []int) {
		names, _ := filepath.Glob("/proc/[0-9]*/cmdline")
		for _, name := range names {
			if b, _ := os.ReadFile(name); strings.Contains(string(b), seconds) {
				pid, _ := strconv.Atoi(strings.Split(name, "/")[2])
				pids = append(pids, pid)
			}
		}
		return pids
	}
	for range 5 {
		cmd := exec.Command("sh", "-c", "for i in $(seq 300); do sleep "+seconds+" & done; wait")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		KillTree(cmd.Process.Pid)
		cmd.Wait()
	}
	left := running()
	for deadline := time.Now().Add(time.Minute); len(left) > 0 && time.Now().Before(deadline); left = running() {
		time.Sleep(50 * time.Millisecond)
	}
	for _, pid := range left {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	if len(left) > 0 {
		t.Errorf("%d processes are left", len(left))
	}
}

func TestHolder(t *testing.T) {
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		desc, text string
		locked     bool
		pid        int
		held       bool
	}{
		{"nobody holds it", strconv.Itoa(os.Getpid()) + "\n", false, 0, false},
		{"its holder is named", strconv.Itoa(os.Getpid()) + "\n", true, os.Getpid(), true},
		{"its holder has not written itself down", "", true, 0, true},
		{"it still names an earlier holder", strconv.Itoa(gone.Process.Pid) + "\n", true, 0, true},
	} {
		lock := filepath.Join(t.TempDir(), "lock")
		f, err := os.Create(lock)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.WriteString(c.text)
		if c.locked {
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
		}
		if pid, held := Holder(lock); pid != c.pid || held != c.held {
			t.Errorf("%s: Holder = %d, %v, want %d, %v", c.desc, pid, held, c.pid, c.held)
		}
	}
	if pid, held := Holder(filepath.Join(t.TempDir(), "none")); pid != 0 || held {
		t.Errorf("no file: Holder = %d, %v", pid, held)
	}
}
