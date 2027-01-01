// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
)

func killGroups(groups []int) {
	for _, g := range groups {
		syscall.Kill(-g, syscall.SIGKILL)
	}
}

func groupsUnder(pid int) []int {
	ps := "/bin/ps"
	if _, err := os.Stat(ps); err != nil {
		ps = "ps"
	}
	table, _ := exec.Command(ps, "-A", "-o", "pid=", "-o", "ppid=", "-o", "pgid=").Output()
	children := map[int][][2]int{}
	for r := bytes.NewReader(table); ; {
		var child, parent, group int
		if n, _ := fmt.Fscan(r, &child, &parent, &group); n < 3 {
			break
		}
		children[parent] = append(children[parent], [2]int{child, group})
	}
	groups := []int{pid}
	for queue := []int{pid}; len(queue) > 0; queue = queue[1:] {
		for _, c := range children[queue[0]] {
			if c[1] > 1 && c[1] != syscall.Getpgrp() && !slices.Contains(groups, c[1]) {
				groups = append(groups, c[1])
			}
			queue = append(queue, c[0])
		}
	}
	return groups
}
