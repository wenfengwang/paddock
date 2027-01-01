// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/wenfengwang/paddock/internal/daemon/account"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestAFunctionIsNotRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	s := newSandbox(t)
	s.Close()
	defer syscall.Umask(syscall.Umask(0o077))
	home := filepath.Join(s.root, "home")
	if err := os.RemoveAll(filepath.Join(s.root, "functions")); err != nil {
		t.Fatal(err)
	}
	s.user = &account.User{UID: 65534, GID: 65534, Groups: []uint32{65534}, Name: "nobody", Home: home, Switch: true}
	for _, p := range []string{home, filepath.Join(home, ".paddock")} {
		if err := os.Chown(p, 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
	for p := s.root; p != "/"; p = filepath.Dir(p) {
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.root, "secrets.json"), []byte(`{"secrets":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PADDOCK_CREDENTIAL", "the daemon's own")
	s.start()

	files := withPackage(t, `import { greet } from "greet";
import * as fs from "node:fs";
const attempt = (f) => { try { f(); return "allowed"; } catch (e) { return e.code; } };
const root = `+strconv.Quote(s.root)+`;
export default {
  open: () => "secret of the hook",
  fetch: () => Response.json({
    uid: process.getuid(), gid: process.getgid(), groups: process.getgroups(), home: process.env.HOME, user: process.env.USER, said: greet("you"),
    fds: fs.readdirSync("/proc/self/fd").map((n) => attempt(() => fs.readlinkSync("/proc/self/fd/" + n)) === "allowed" && fs.readlinkSync("/proc/self/fd/" + n))
      .filter((to) => typeof to === "string" && to.startsWith(root)),
    code: attempt(() => fs.appendFileSync(process.argv[1], "x")),
    bundles: attempt(() => fs.writeFileSync(root + "/functions/packages/x", "x")),
    packages: attempt(() => fs.writeFileSync(new URL("./node_modules/greet/index.js", import.meta.url), "x")),
    status: attempt(() => fs.writeFileSync(process.env.HOME + "/.paddock/status/inbox/github/000001.json", "x")),
    secrets: attempt(() => fs.readFileSync(root + "/secrets.json")),
    state: attempt(() => fs.readFileSync(root + "/inbox/github.json")),
    parent: attempt(() => fs.readFileSync("/proc/" + process.ppid + "/environ")),
    record: attempt(() => fs.readFileSync(process.env.HOME + "/.paddock/status/inbox/github/000001.json")),
    own: attempt(() => fs.writeFileSync("own", "x")),
  }),
};`)
	s.use(first, files, func(v *linkv1.Version) { v.Inbox[0].Connected = false })
	if c := s.connections(first); c[0].GetError() != "" {
		t.Fatalf("connections %v", c)
	}
	res := s.run(post("github", 1, ""))
	var got map[string]any
	if err := json.Unmarshal(res.GetResponse().GetBody(), &got); err != nil {
		t.Fatalf("%v: %v", res, err)
	}
	for key, want := range map[string]any{
		"uid": 65534.0, "gid": 65534.0, "home": home, "user": "nobody", "said": "hello you", "record": "allowed", "own": "allowed",
		"code": "EACCES", "bundles": "EACCES", "packages": "EACCES", "status": "EACCES", "secrets": "EACCES", "state": "EACCES", "parent": "EACCES",
	} {
		if got[key] != want {
			t.Errorf("%s: %v, want %v", key, got[key], want)
		}
	}
	if groups := got["groups"].([]any); len(groups) != 1 || groups[0] != 65534.0 {
		t.Errorf("groups %v", groups)
	}
	if fds := got["fds"].([]any); len(fds) != 0 {
		t.Errorf("open files %v", fds)
	}

	owner := func(path string) uint32 {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Uid
	}
	if owner(filepath.Join(home, "installs")) != 65534 || owner(filepath.Join(home, "own")) != 65534 {
		t.Error("an install script or the function did not run as the user")
	}
	var others []string
	for dir, uid := range map[string]uint32{filepath.Join(s.root, "functions"): 0, filepath.Join(home, ".paddock", "status"): 65534} {
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || owner(p) != uid {
				others = append(others, p)
			}
			return nil
		})
	}
	if len(others) != 0 {
		t.Errorf("another's: %v", slices.Compact(others))
	}
}
