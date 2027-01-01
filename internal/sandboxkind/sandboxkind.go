// SPDX-License-Identifier: AGPL-3.0-only

package sandboxkind

// DefaultIdleSleepSeconds is the idle sleep of an instance of the kind that
// sets none (395 §3.7): 600 where a sleep keeps the sandbox's memory and
// stops its compute billing, and 0, never, where a sleep stops every process
// and saves nothing.
func DefaultIdleSleepSeconds(kind string) int {
	switch kind {
	case "e2b", "instabox":
		return 600
	}
	return 0
}
