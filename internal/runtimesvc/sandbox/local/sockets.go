// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
)

const (
	RolePlatform  = "platform"
	RoleSandbox   = "sandbox"
	maxSocketPath = 103
	writable      = 0x2
)

func SocketDir(getenv func(string) string) string {
	xdg := getenv("XDG_RUNTIME_DIR")
	dir := filepath.Join(xdg, "paddock")
	if runtime.GOOS == "linux" && filepath.IsAbs(xdg) && syscall.Access(xdg, writable) == nil && len(SocketPath(dir, "", "", "")) <= maxSocketPath {
		return dir
	}
	return "/tmp/paddock-" + strconv.Itoa(os.Getuid())
}

func EnsureSocketDir(dir string) error {
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		var fi fs.FileInfo
		if fi, err = os.Lstat(dir); err == nil && (!fi.IsDir() || int(fi.Sys().(*syscall.Stat_t).Uid) != os.Getuid()) {
			err = errors.New("it is not a directory of this user")
		}
		if err == nil {
			err = os.Chmod(dir, 0o700)
		}
	}
	if err != nil {
		return fmt.Errorf("the socket directory %s: %w", dir, err)
	}
	return nil
}

func SocketPath(dir, home, agent, role string) string {
	sum := sha256.Sum256([]byte(home + "\x00" + agent + "\x00" + role))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".sock")
}

func RemoveSockets(home string, getenv func(string) string) {
	agents, _ := os.ReadDir(AgentsDir(home))
	for _, a := range agents {
		if _, running := supervisor(filepath.Join(AgentsDir(home), a.Name())); !running {
			_ = os.Remove(SocketPath(SocketDir(getenv), home, a.Name(), RolePlatform))
			_ = os.Remove(SocketPath(SocketDir(getenv), home, a.Name(), RoleSandbox))
		}
	}
}
