// SPDX-License-Identifier: AGPL-3.0-only

package leaktest

import (
	"slices"
	"testing"
)

func TestAddresses(t *testing.T) {
	for s, want := range map[string][]string{
		`dial tcp 10.0.0.5:9090: connect: connection refused`:                 {"10.0.0.5"},
		`lookup runtime on [fd00::a]:53: no such host`:                        {"[fd00::a]"},
		`lookup machine.example.com on 10.96.0.10:53: no such host`:           {"10.96.0.10", "machine.example.com"},
		`Error while dialing: dial tcp runtime:9090: i/o timeout`:             {"runtime:9090"},
		`the machine at config.host (machine.example.com:22): did not answer`: {"machine.example.com", "machine.example.com:22"},
		`the service is unavailable; retry later`:                             nil,
		`the server at runtime.daemon_releases_url: host not found`:           nil,
	} {
		if got := Addresses(s); !slices.Equal(got, want) {
			t.Errorf("Addresses(%q) = %q, want %q", s, got, want)
		}
	}
}
