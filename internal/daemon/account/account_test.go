// SPDX-License-Identifier: AGPL-3.0-only

package account

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestOnlyAHostedRootDaemonSwitchesUser(t *testing.T) {
	if u, err := Sandbox(t.TempDir(), "/home/user"); err != nil || u.Switch {
		t.Fatalf("Sandbox of the local runtime = %+v, %v", u, err)
	}
	if os.Geteuid() != 0 {
		if u, err := Sandbox("/", "/home/user"); err != nil || u.Switch {
			t.Fatalf("Sandbox as a user = %+v, %v", u, err)
		}
	}
}

func TestLookupRefusesAMissingOrRootUser(t *testing.T) {
	for _, name := range []string{"root", "paddock-no-such-user"} {
		if u, err := lookup(name, "/home/user"); err == nil {
			t.Fatalf("lookup(%s) = %+v", name, u)
		}
	}
	u, err := lookup("nobody", "/home/user")
	if err != nil || u.UID == 0 || u.Name != "nobody" || u.Home != "/home/user" || !u.Switch {
		t.Fatalf("lookup(nobody) = %+v, %v", u, err)
	}
}

func TestTheCurrentUserChangesNothing(t *testing.T) {
	u := Current()
	env := []string{"HOME=/root", "A=1"}
	if got := u.Env(env); !slices.Equal(got, env) {
		t.Fatalf("Env = %q", got)
	}
	cmd := exec.Command("true")
	u.Cmd(cmd)
	if cmd.SysProcAttr != nil || cmd.Env != nil {
		t.Fatalf("Cmd set %+v %q", cmd.SysProcAttr, cmd.Env)
	}
	if u.Harness() != nil {
		t.Fatal("Harness of the current user")
	}
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := u.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := u.Chown(dir); err != nil {
		t.Fatal(err)
	}
}

func TestUserEnvAndCmd(t *testing.T) {
	u := &User{UID: 1000, GID: 1000, Groups: []uint32{1000, 27}, Name: "user", Home: "/home/user", Switch: true}
	got := u.Env([]string{"HOME=/root", "USER=root", "PATH=/bin", "LOGNAME=root"})
	want := []string{"PATH=/bin", "HOME=/home/user", "USER=user", "LOGNAME=user"}
	if !slices.Equal(got, want) {
		t.Fatalf("Env = %q, want %q", got, want)
	}
	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	u.Cmd(cmd)
	c := cmd.SysProcAttr.Credential
	if !cmd.SysProcAttr.Setpgid || c == nil || c.Uid != 1000 || c.Gid != 1000 || !slices.Equal(c.Groups, []uint32{1000, 27}) {
		t.Fatalf("SysProcAttr %+v", cmd.SysProcAttr)
	}
	if !slices.Contains(cmd.Env, "HOME=/home/user") {
		t.Fatalf("Env %q", cmd.Env)
	}
	if h := u.Harness(); h.UID != 1000 || h.GID != 1000 || len(h.Groups) != 2 {
		t.Fatalf("Harness = %+v", h)
	}
}

func TestTheUserOwnsWhatItCreates(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	base, err := os.MkdirTemp("", "account-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	os.Chmod(base, 0o755)
	home := filepath.Join(base, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(home, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	u, err := lookup("nobody", home)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.MkdirAll(filepath.Join(home, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(home, "a"), filepath.Join(home, "a", "b")} {
		fi, _ := os.Stat(p)
		if fi.Sys().(*syscall.Stat_t).Uid != u.UID {
			t.Fatalf("%s is not the user's", p)
		}
	}
	root := filepath.Join(base, "root-owned")
	if err := os.WriteFile(root, []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	if err := u.Do(func() error { return os.WriteFile(filepath.Join(home, "link"), []byte("x"), 0o644) }); err == nil {
		t.Fatal("the user wrote a root file through a link")
	}
	if err := u.MkdirAll(filepath.Join(base, "c"), 0o755); err == nil {
		t.Fatal("the user created a directory in a root directory")
	}
	if b, _ := os.ReadFile(root); string(b) != "root" {
		t.Fatalf("the root file is %q", b)
	}
	if os.WriteFile(filepath.Join(base, "after"), nil, 0o644) != nil {
		t.Fatal("the daemon is no longer root after acting as the user")
	}
	cmd := exec.Command("sh", "-c", "id -u; echo $HOME")
	u.Cmd(cmd)
	out, err := cmd.Output()
	if err != nil || strings.Fields(string(out))[0] != "65534" || strings.Fields(string(out))[1] != home {
		t.Fatalf("id -u; echo $HOME = %q, %v", out, err)
	}
}
