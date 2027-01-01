// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type probeState struct {
	running bool
	again   bool
	filed   *corev1.Config // what the harness's files can hold of ours
	report  *linkv1.HarnessReport
}

func (d *Daemon) probeAll() {
	for _, h := range harnesses.All {
		d.probe(h)
	}
}

func (d *Daemon) probe(h harnesses.Harness) {
	p := d.probes[h]
	if p == nil {
		p = &probeState{}
		d.probes[h] = p
	}
	if p.running {
		p.again = true
		return
	}
	p.running = true
	d.applySecretEnv()
	now, last, l, timeout := probeConfig(d.inUse), cmp.Or(p.filed, &corev1.Config{}), d.probeLaunch(h), d.probeTimeout
	d.bg.Go(func() {
		rep := &linkv1.HarnessReport{Harness: string(h)}
		refused, err := d.runProbe(h, l, now, last, timeout, rep)
		d.post(func() {
			p.running = false
			p.filed = filed(last, now, refused, err == nil)
			for path, why := range refused {
				d.log.Warn("daemon: a harness probe's config change failed", "harness", h, "change", path, "err", d.env.Values().Mask(why.Error()))
			}
			switch {
			case p.again:
				p.again = false
				d.probe(h)
			case err != nil:
				d.log.Warn("daemon: the harness probe failed", "harness", h, "err", d.env.Values().Mask(err.Error()))
			default:
				rep.CheckedAt, p.report = corejson.FormatTime(d.now()), rep
				d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_HarnessReport{HarnessReport: rep}})
			}
		})
	})
}

// runProbe puts into rep what a harness outside of any session has. A harness that has no subagents says nothing of them.
func (d *Daemon) runProbe(h harnesses.Harness, l harnesses.Launch, now, last *corev1.Config, timeout time.Duration, rep *linkv1.HarnessReport) (adapter.Refused, error) {
	a, refused, err := d.cfg.Open(d.ctx, h, l, adapter.Options{Probe: true, Report: func(adapter.Event) {}}, now, last)
	if err != nil {
		return nil, fmt.Errorf("opening: %w", err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(d.ctx, timeout)
	defer cancel()
	refused, _ = barred(refused)
	facts, err := a.Facts(ctx)
	if rep.Commands, rep.Subagents = facts.GetCommands(), facts.GetSubagents(); rep.Commands == nil {
		return refused, fmt.Errorf("reading the commands: %w", err)
	}
	return refused, nil
}

func (d *Daemon) resendHarnessReports() {
	for _, h := range harnesses.All {
		if p := d.probes[h]; p != nil && p.report != nil {
			d.link.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_HarnessReport{HarnessReport: p.report}})
		}
	}
}

func (d *Daemon) probeLaunch(h harnesses.Harness) harnesses.Launch {
	mask := &errorMask{}
	l := harnesses.Launch{WorkDir: d.cfg.Workspace, Home: filepath.Join(d.cfg.HomeRoot, ".probe-"+string(h)), User: d.cfg.User.Harness(), Redact: d.redactor(mask)}
	if e := d.endpoints[string(h)]; e != nil {
		l.Model = d.modelEndpoint(e, "")
		mask.remember(l.Model.Token)
	}
	return l
}

func probeConfig(u *directory.InUse) *corev1.Config {
	c := u.Live.Config
	return &corev1.Config{Marketplaces: c.GetMarketplaces(), Plugins: c.GetPlugins(), Skills: c.GetSkills()}
}
