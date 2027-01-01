// SPDX-License-Identifier: AGPL-3.0-only

package sandboxlayout

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostPath(t *testing.T) {
	for _, tc := range []struct{ root, path, want string }{
		{"/", "/home/user/workspace", "/home/user/workspace"},
		{"/", "/a/../b/", "/b"},
		{"/srv/agt", "/home/user/workspace", "/srv/agt/home/user/workspace"},
		{"/srv/agt", "/srv/agt/home/user/workspace", "/srv/agt/home/user/workspace"},
		{"/srv/agt", "/srv/agt", "/srv/agt"},
		{"/srv/agt", "/srv/agtx", "/srv/agt/srv/agtx"},
		{"/srv/agt", "/srv/agt/../x", "/srv/agt/srv/x"},
		{"/srv/agt/", "/srv/agt/y", "/srv/agt/y"},
	} {
		if got := HostPath(tc.root, tc.path); got != tc.want {
			t.Errorf("HostPath(%q, %q) = %q; want %q", tc.root, tc.path, got, tc.want)
		}
	}
}

func TestHostPathAcceptsBothSpellingsOfASymlinkedRoot(t *testing.T) {
	real := filepath.Join(t.TempDir(), "agt")
	if err := os.MkdirAll(filepath.Join(real, "home", "user", "workspace"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	sibling := real + "2"
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(real, "out")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ root, path, want string }{
		{link, sibling + "/x", link + sibling + "/x"},
		{real, sibling + "/x", real + sibling + "/x"},
		{link, real + "/out/f", link + real + "/out/f"},
		{real, outside + "/f", real + outside + "/f"},
		{link, outside + "/f", link + outside + "/f"},
		{real, real + "/home/user/workspace", real + "/home/user/workspace"},
		{real, link + "/home/user/workspace", real + "/home/user/workspace"},
		{real, link + "/home/user/workspace/new/dir", real + "/home/user/workspace/new/dir"},
		{link, real + "/home/user/workspace", link + "/home/user/workspace"},
		{link, link + "/home/user/workspace", link + "/home/user/workspace"},
		{real, "/home/user/workspace", real + "/home/user/workspace"},
		{real, link + "x/a", real + link + "x/a"},
	} {
		if got := HostPath(tc.root, tc.path); got != tc.want {
			t.Errorf("HostPath(%q, %q) = %q; want %q", tc.root, tc.path, got, tc.want)
		}
	}
}
