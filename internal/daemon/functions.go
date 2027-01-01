// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"

	"github.com/wenfengwang/paddock/internal/agentdir"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type Functions interface {
	Limits(l *linkv1.RunLimits)
	Load(ctx context.Context, tree agentdir.Tree, def *linkv1.Definition) *linkv1.LoadedEntries
	Use(v *linkv1.Version, dir string, has func(ctx context.Context, commit string) bool)
	Settle(ctx context.Context, commit string, reruns []*linkv1.InboxRunRef) []string
	Outcomes(ctx context.Context, reruns []*linkv1.InboxRunRef) []string
	Run(ev *linkv1.InboxEvent)
	// Busy says that a function runs which a planned end has to wait for, and f is called each time that none does any more.
	Busy() bool
	Idle(f func())
	State(st *linkv1.InboxState)
	Runs() []*linkv1.InboxRunRef
}

func (d *Daemon) runFunction(ev *linkv1.InboxEvent) {
	if d.cfg.Functions != nil && !d.leaving {
		d.cfg.Functions.Run(ev)
	}
}

func (d *Daemon) functionRuns() bool { return d.cfg.Functions != nil && d.cfg.Functions.Busy() }
