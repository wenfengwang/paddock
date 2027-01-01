// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"go.paddockai.dev/agentsdk/adapter"
)

// As runs fn with the file system ids of u.
func As(u *adapter.User, fn func() error) error {
	if u == nil {
		return fn()
	}
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := become(u); err != nil {
			done <- err
			return
		}
		done <- fn()
	}()
	return <-done
}

func become(u *adapter.User) error {
	groups := u.Groups
	if len(groups) == 0 {
		groups = []uint32{u.GID}
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_SETGROUPS, uintptr(len(groups)), uintptr(unsafe.Pointer(&groups[0])), 0); e != 0 {
		return fmt.Errorf("act as uid %d: setgroups: %w", u.UID, e)
	}
	syscall.RawSyscall(syscall.SYS_SETFSGID, uintptr(u.GID), 0, 0)
	syscall.RawSyscall(syscall.SYS_SETFSUID, uintptr(u.UID), 0, 0)
	gid, _, _ := syscall.RawSyscall(syscall.SYS_SETFSGID, ^uintptr(0), 0, 0)
	uid, _, _ := syscall.RawSyscall(syscall.SYS_SETFSUID, ^uintptr(0), 0, 0)
	if uint32(uid) != u.UID || uint32(gid) != u.GID {
		return fmt.Errorf("act as uid %d: the file system ids are %d:%d", u.UID, uint32(uid), uint32(gid))
	}
	return nil
}
