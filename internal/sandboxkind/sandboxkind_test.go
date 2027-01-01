// SPDX-License-Identifier: AGPL-3.0-only

package sandboxkind

import "testing"

func TestDefaultIdleSleepSeconds(t *testing.T) {
	for kind, want := range map[string]int{"e2b": 600, "instabox": 600, "ssh": 0, "local": 0} {
		if got := DefaultIdleSleepSeconds(kind); got != want {
			t.Errorf("DefaultIdleSleepSeconds(%q) = %d, want %d", kind, got, want)
		}
	}
}
