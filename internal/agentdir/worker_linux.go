// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import "golang.org/x/sys/unix"

func limitMemory() error {
	return unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: workerMemory + raceMemory, Max: workerMemory + raceMemory})
}
