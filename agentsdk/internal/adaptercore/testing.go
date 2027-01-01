// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"cmp"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
)

// Launch is adapter.Launch with what only tests set.
type Launch struct {
	adapter.Launch
	Testing Testing
}

// Command is a call of the harness, which is at path.
func (l Launch) Command(name, path string, env map[string]string, args ...string) Command {
	return Command{Name: name, Path: cmp.Or(l.Testing.Command, path), Args: args, Dir: l.WorkDir, Env: Environ(env),
		User: l.User, Grace: l.Testing.CloseGrace, Redact: l.Redact}
}

type Testing struct {
	Command    string
	StopGrace  time.Duration
	CloseGrace time.Duration
}
