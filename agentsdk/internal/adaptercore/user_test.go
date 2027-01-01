// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
)

func TestUserCmdSetsTheCredential(t *testing.T) {
	u := &adapter.User{UID: 1000, GID: 1001, Groups: []uint32{1001, 27}}
	attr := Command{Path: "true", User: u}.cmd(t.Context()).SysProcAttr
	if c := attr.Credential; !attr.Setpgid || c == nil || c.Uid != 1000 || c.Gid != 1001 || len(c.Groups) != 2 {
		t.Fatalf("SysProcAttr = %+v, credential %+v", attr, c)
	}
	if c := (Command{Path: "true"}).cmd(t.Context()).SysProcAttr.Credential; c != nil {
		t.Fatalf("without a user the credential is %+v", c)
	}
}

func owner(t *testing.T, path string) (uint32, uint32) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return st.Uid, st.Gid
}

func TestUserOwnsWhatItCreates(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	u := &adapter.User{UID: 65534, GID: 65534}
	base, err := os.MkdirTemp("", "adaptercore-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	os.Chmod(base, 0o755)
	if err := As(u, func() error { return os.MkdirAll(filepath.Join(base, "a"), 0o755) }); err == nil {
		t.Fatal("the user created a directory in a root directory")
	}
	home := filepath.Join(base, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(home, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	base = home
	if err := As(u, func() error { return os.MkdirAll(filepath.Join(base, "a", "b"), 0o755) }); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(base, "a"), filepath.Join(base, "a", "b")} {
		if uid, gid := owner(t, p); uid != 65534 || gid != 65534 {
			t.Fatalf("%s is owned by %d:%d", p, uid, gid)
		}
	}
	f := filepath.Join(base, "a", "b", "f")
	if err := WriteFileAtomic(u, f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if uid, _ := owner(t, f); uid != 65534 {
		t.Fatalf("the file is owned by %d", uid)
	}
	rootFile := filepath.Join(filepath.Dir(base), "root-owned")
	if err := os.WriteFile(rootFile, []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "settings.json")
	if err := os.Symlink(rootFile, link); err != nil {
		t.Fatal(err)
	}
	if err := As(u, func() error { return os.WriteFile(link, []byte("x"), 0o644) }); err == nil {
		t.Fatal("the user wrote a root file through a link")
	}
	if b, _ := os.ReadFile(rootFile); string(b) != "root" {
		t.Fatalf("the root file is %q", b)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(base), "after"), nil, 0o644); err != nil {
		t.Fatalf("the caller is no longer root after acting as the user: %v", err)
	}
	private := NewPrivateDir(u)
	secret, err := private.Write("secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	if uid, _ := owner(t, filepath.Dir(secret)); uid != 65534 {
		t.Fatalf("the private directory is owned by %d", uid)
	}
	if err := private.Remove(); err != nil {
		t.Fatal(err)
	}
	out, err := Command{Path: "id", Args: []string{"-u"}, User: u}.Output(t.Context())
	if err != nil || strings.TrimSpace(string(out)) != "65534" {
		t.Fatalf("id -u = %q, %v", out, err)
	}
}
