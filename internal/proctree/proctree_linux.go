// SPDX-License-Identifier: AGPL-3.0-only

package proctree

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func Snapshot() []Process {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []Process
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if p, ok := stat(filepath.Join("/proc", e.Name(), "stat")); ok {
			p.PID = pid
			out = append(out, p)
		}
	}
	return out
}

// Stopped says that no thread of a process runs, or that it has ended.
func Stopped(pid int) bool {
	tasks := filepath.Join("/proc", strconv.Itoa(pid), "task")
	entries, _ := os.ReadDir(tasks)
	for _, e := range entries {
		if p, ok := stat(filepath.Join(tasks, e.Name(), "stat")); ok && !strings.Contains("TtZX", p.State) {
			return false
		}
	}
	return true
}

func stat(path string) (Process, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Process{}, false
	}
	return parseStat(string(data))
}

func parseStat(s string) (Process, bool) {
	_, s, _ = strings.Cut(s, "(")
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return Process{}, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return Process{}, false
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return Process{}, false
	}
	return Process{PPID: ppid, State: f[0], Name: s[:i]}, true
}
