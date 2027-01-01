// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import "testing"

func TestSessionCwd(t *testing.T) {
	for _, tc := range []struct{ root, workspace, cwd, want string }{
		{"/", "/w", "sub/dir", "/w/sub/dir"},
		{"/", "/w", ".", "/w"},
		{"/", "/w", "/abs/x/../y", "/abs/y"},
		{"/", "/w", "../out", "/out"},
		{"/a/agt", "/a/agt/home/user/workspace", "repo", "/a/agt/home/user/workspace/repo"},
		{"/a/agt", "/a/agt/home/user/workspace", "/home/user/workspace/repo", "/a/agt/home/user/workspace/repo"},
		{"/a/agt", "/a/agt/home/user/workspace", "/a/agt/home/user/workspace/repo", "/a/agt/home/user/workspace/repo"},
		{"/a/agt", "/a/agt/home/user/workspace", "/a/agt", "/a/agt"},
		{"/a/agt", "/a/agt/home/user/workspace", "/a/agtx/y", "/a/agt/a/agtx/y"},
		{"/a/agt", "/a/agt/home/user/workspace", "/a/agt/../other", "/a/agt/a/other"},
		{"/a/agt", "/a/agt/home/user/workspace", "../../../../../etc", "/a/agt/etc"},
	} {
		if got := sessionCwd(tc.root, tc.workspace, tc.cwd); got != tc.want {
			t.Errorf("sessionCwd(%q, %q, %q) = %q; want %q", tc.root, tc.workspace, tc.cwd, got, tc.want)
		}
	}
}
