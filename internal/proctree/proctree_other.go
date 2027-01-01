// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package proctree

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func Snapshot() []Process {
	out, err := exec.Command("ps", "-A", "-o", "pid=", "-o", "ppid=", "-o", "stat=", "-o", "comm=").Output()
	if err != nil {
		return nil
	}
	var procs []Process
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			procs = append(procs, Process{PID: pid, PPID: ppid, State: f[2][:1], Name: filepath.Base(strings.Join(f[3:], " "))})
		}
	}
	return procs
}

// Stopped says that a process does not run, or that it has ended.
func Stopped(pid int) bool {
	for _, p := range Snapshot() {
		if p.PID == pid {
			return p.State == "T" || p.State == "Z"
		}
	}
	return true
}
