// SPDX-License-Identifier: AGPL-3.0-only

package account

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

func (u *User) Do(fn func() error) error {
	if !u.Switch {
		return fn()
	}
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := u.become(); err != nil {
			done <- err
			return
		}
		done <- fn()
	}()
	return <-done
}

func (u *User) become() error {
	groups := u.Groups
	if len(groups) == 0 {
		groups = []uint32{u.GID}
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_SETGROUPS, uintptr(len(groups)), uintptr(unsafe.Pointer(&groups[0])), 0); e != 0 {
		return fmt.Errorf("act as %s: setgroups: %w", u.Name, e)
	}
	syscall.RawSyscall(syscall.SYS_SETFSGID, uintptr(u.GID), 0, 0)
	syscall.RawSyscall(syscall.SYS_SETFSUID, uintptr(u.UID), 0, 0)
	gid, _, _ := syscall.RawSyscall(syscall.SYS_SETFSGID, ^uintptr(0), 0, 0)
	uid, _, _ := syscall.RawSyscall(syscall.SYS_SETFSUID, ^uintptr(0), 0, 0)
	if uint32(uid) != u.UID || uint32(gid) != u.GID {
		return fmt.Errorf("act as %s: the file system ids are %d:%d", u.Name, uint32(uid), uint32(gid))
	}
	return nil
}
