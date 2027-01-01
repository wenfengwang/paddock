// SPDX-License-Identifier: AGPL-3.0-only

package account

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
	"go.paddockai.dev/agentsdk/adapter"
)

type User struct {
	UID, GID uint32
	Groups   []uint32
	Name     string
	Home     string
	Switch   bool
}

func Current() *User {
	return &User{UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}
}

func Sandbox(root, home string) (*User, error) {
	if os.Geteuid() != 0 || (root != "" && filepath.Clean(root) != "/") {
		return Current(), nil
	}
	return lookup(sandboxlayout.User, home)
}

func lookup(name, home string) (*User, error) {
	acct, err := user.Lookup(name)
	if err != nil {
		return nil, fmt.Errorf("the sandbox user: %w", err)
	}
	uid, uerr := strconv.ParseUint(acct.Uid, 10, 32)
	gid, gerr := strconv.ParseUint(acct.Gid, 10, 32)
	if uerr != nil || gerr != nil {
		return nil, fmt.Errorf("the sandbox user %s has ids %s:%s", name, acct.Uid, acct.Gid)
	}
	if uid == 0 {
		return nil, fmt.Errorf("the sandbox user %s is root", name)
	}
	u := &User{UID: uint32(uid), GID: uint32(gid), Name: acct.Username, Home: home, Switch: true}
	ids, err := acct.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("the sandbox user's groups: %w", err)
	}
	for _, id := range ids {
		if g, err := strconv.ParseUint(id, 10, 32); err == nil {
			u.Groups = append(u.Groups, uint32(g))
		}
	}
	return u, nil
}

func (u *User) Cmd(cmd *exec.Cmd) {
	if !u.Switch {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: u.UID, Gid: u.GID, Groups: u.Groups}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = u.Env(cmd.Env)
}

func (u *User) Env(env []string) []string {
	if !u.Switch {
		return env
	}
	set := map[string]string{"HOME": u.Home, "USER": u.Name, "LOGNAME": u.Name}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := set[k]; !ok {
			out = append(out, kv)
		}
	}
	for _, k := range []string{"HOME", "USER", "LOGNAME"} {
		out = append(out, k+"="+set[k])
	}
	return out
}

func (u *User) Chown(paths ...string) error {
	if !u.Switch {
		return nil
	}
	for _, p := range paths {
		if err := os.Lchown(p, int(u.UID), int(u.GID)); err != nil {
			return err
		}
	}
	return nil
}

func (u *User) MkdirAll(dir string, perm os.FileMode) error {
	return u.Do(func() error { return os.MkdirAll(dir, perm) })
}

func (u *User) Harness() *adapter.User {
	if !u.Switch {
		return nil
	}
	return &adapter.User{UID: u.UID, GID: u.GID, Groups: u.Groups}
}
