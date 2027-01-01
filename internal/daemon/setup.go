// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"maps"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/setup"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

type Setup interface {
	Due() bool
	Run(ctx context.Context, v *directory.Version, env map[string]string) (ran bool, err error)
	Result() setup.Result
}

func (d *Daemon) setupDue() bool {
	return d.cfg.Setup != nil && !d.settingUp && d.inUse != nil && d.cfg.Setup.Due()
}

func (d *Daemon) maybeSetup() {
	if d.phase != phaseRunning || !d.setupDue() || !d.dir.Keep(d.inUse.Live.Dir) {
		return
	}
	d.settingUp = true
	d.applySecretEnv()
	ctx, v, env, began := d.ctx, d.inUse.Live, maps.Clone(d.inUse.Live.Config.GetEnv()), d.now()
	if v.Setup != "" {
		d.setup = setup.Result{State: setup.Running}
	}
	d.bg.Go(func() {
		ran, err := d.cfg.Setup.Run(ctx, v, env)
		if ctx.Err() != nil {
			return
		}
		d.post(func() { d.setupDone(v.Commit, d.now().Sub(began), ran, err) })
	})
}

func (d *Daemon) setupDone(commit string, took time.Duration, ran bool, err error) {
	d.settingUp, d.setup = false, d.cfg.Setup.Result()
	d.dir.Keep("")
	if err != nil {
		msg := d.env.Values().ErrorText(err.Error(), nil)
		d.log.Error("daemon: the setup script failed", "commit", commit, "err", msg)
		d.store(d.event(nil, nil, nil, systemActor, nil, &corev1.AgentSetupFailedData{Commit: commit, Message: msg}))
	} else if ran {
		d.store(d.event(nil, nil, nil, systemActor, nil, &corev1.AgentSetupCompletedData{Commit: commit, DurationMs: took.Milliseconds()}))
	}
	if ran {
		d.probeAll()
	}
}
