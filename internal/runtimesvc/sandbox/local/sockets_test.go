// SPDX-License-Identifier: AGPL-3.0-only

package local

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

func TestSocketDirChoice(t *testing.T) {
	tmp := "/tmp/paddock-" + strconv.Itoa(os.Getuid())
	xdg := shortTemp(t)
	long := filepath.Join(xdg, strings.Repeat("d", 100))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	usable := tmp
	if runtime.GOOS == "linux" {
		usable = filepath.Join(xdg, "paddock")
	}
	for dir, want := range map[string]string{"": tmp, xdg: usable, filepath.Join(xdg, "missing"): tmp, long: tmp, "relative": tmp} {
		if got := SocketDir(func(string) string { return dir }); got != want {
			t.Errorf("with XDG_RUNTIME_DIR=%q: %s, want %s", dir, got, want)
		}
	}
}

func TestSocketPathLongHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), strings.Repeat("long-directory/", 12))
	dir := filepath.Join(shortTemp(t), "s")
	if err := EnsureSocketDir(dir); err != nil {
		t.Fatal(err)
	}
	sock := SocketPath(dir, home, "agt_01h455vb4pex5vsknk084sn02q", RolePlatform)
	if len(sock) > maxSocketPath || !strings.HasPrefix(sock, dir+"/") || strings.Contains(sock, "long-directory") {
		t.Fatalf("socket path = %s (%d bytes)", sock, len(sock))
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen on %s: %v", sock, err)
	}
	ln.Close()
}

func TestSocketPathsDoNotCollide(t *testing.T) {
	seen := map[string]string{}
	for _, home := range []string{"/Users/ada/.paddock", "/Users/bob/.paddock"} {
		for _, agent := range []string{"agt_a", "agt_b"} {
			for _, role := range []string{RolePlatform, "other"} {
				p := SocketPath("/tmp/paddock-1", home, agent, role)
				key := home + " " + agent + " " + role
				if prev, ok := seen[p]; ok {
					t.Fatalf("%s and %s share %s", prev, key, p)
				}
				seen[p] = key
			}
		}
	}
	if SocketPath("/d", "/h", "agt_a", RolePlatform) != SocketPath("/d", "/h", "agt_a", RolePlatform) {
		t.Fatal("the socket path is not stable")
	}
}

func TestEnsureSocketDirPermissions(t *testing.T) {
	dir := filepath.Join(shortTemp(t), "s")
	if err := EnsureSocketDir(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 || !fi.IsDir() {
		t.Fatalf("socket dir = %v, %v", fi.Mode(), err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSocketDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("an existing dir kept mode %v", fi.Mode())
	}
}

func TestEnsureSocketDirRefusesForeignOrSymlink(t *testing.T) {
	base := shortTemp(t)
	dir := filepath.Join(base, "s")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSocketDir("/"); os.Getuid() != 0 && (err == nil || !strings.Contains(err.Error(), "not a directory of this user")) {
		t.Fatalf("a dir owned by another user = %v", err)
	}
	link := filepath.Join(base, "l")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSocketDir(link); err == nil || !strings.Contains(err.Error(), "not a directory of this user") {
		t.Fatalf("a symlink = %v", err)
	}
	file := filepath.Join(base, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSocketDir(file); err == nil {
		t.Fatal("a regular file was accepted")
	}
}

func TestRemoveSocketsKeepsRunningAgents(t *testing.T) {
	home, xdg := t.TempDir(), shortTemp(t)
	getenv := func(string) string { return xdg }
	dir := SocketDir(getenv)
	if err := EnsureSocketDir(dir); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"agt_stale", "agt_live"} {
		if err := os.MkdirAll(filepath.Join(AgentsDir(home), a, "var/lib/paddock/run"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(SocketPath(dir, home, a, RolePlatform), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lock := filepath.Join(AgentsDir(home), "agt_live", sandboxlayout.SupervisorLock)
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	RemoveSockets(home, getenv)
	if _, err := os.Stat(SocketPath(dir, home, "agt_stale", RolePlatform)); !os.IsNotExist(err) {
		t.Fatalf("the stopped agent's socket stays: %v", err)
	}
	if _, err := os.Stat(SocketPath(dir, home, "agt_live", RolePlatform)); err != nil {
		t.Fatalf("the running agent's socket was removed: %v", err)
	}
}

func shortTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
