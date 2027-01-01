// SPDX-License-Identifier: AGPL-3.0-only

package main

import "testing"

func TestModeLineNamesTheProvider(t *testing.T) {
	for _, c := range []struct{ kind, want string }{
		{"", "local mode: agents run on this machine, not in sandboxes"},
		{"local", "local mode: agents run on this machine, not in sandboxes"},
		{"instabox", "agents run in instabox sandboxes"},
		{"e2b", "agents run in e2b sandboxes"},
	} {
		if got := modeLine(c.kind); got != c.want {
			t.Errorf("modeLine(%q) = %q, want %q", c.kind, got, c.want)
		}
	}
}
