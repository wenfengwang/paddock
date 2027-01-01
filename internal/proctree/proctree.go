// SPDX-License-Identifier: AGPL-3.0-only

package proctree

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const standStill = time.Second

type Process struct {
	PID   int
	PPID  int
	State string
	Name  string
}

// Descendants are the processes under pid, without those in except and what is under them.
func Descendants(pid int, except ...int) []int {
	children := map[int][]int{}
	for _, p := range Snapshot() {
		if !slices.Contains(except, p.PID) {
			children[p.PPID] = append(children[p.PPID], p.PID)
		}
	}
	var out []int
	queue := []int{pid}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, c := range children[next] {
			out = append(out, c)
			queue = append(queue, c)
		}
	}
	return out
}

// Holder is the process that holds a lock file, which names it. It is 0 as long as the file names no process that runs.
func Holder(lock string) (pid int, held bool) {
	f, err := os.Open(lock)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
		return 0, false
	}
	b, _ := os.ReadFile(lock)
	pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return 0, true
	}
	return pid, true
}

func stands(pid int) bool {
	for deadline := time.Now().Add(standStill); !Stopped(pid); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// KillTree kills a process, its group and all that descends from it. Each of them stands still before its children are
// looked for, so none is missed.
func KillTree(pid int) {
	syscall.Kill(-pid, syscall.SIGSTOP)
	var tree []int
	for found := []int{pid}; len(found) > 0; {
		for _, p := range found {
			syscall.Kill(p, syscall.SIGSTOP)
		}
		for _, p := range found {
			stands(p)
		}
		tree = append(tree, found...)
		found = slices.DeleteFunc(Descendants(pid), func(p int) bool { return slices.Contains(tree, p) })
	}
	syscall.Kill(-pid, syscall.SIGKILL)
	for _, p := range tree {
		syscall.Kill(p, syscall.SIGKILL)
	}
}
