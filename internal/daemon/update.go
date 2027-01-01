// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

const (
	minRetry = time.Second
	maxRetry = time.Minute
)

// keepCurrent fetches the release that the gateway names. Each heartbeat says that it is there.
func (d *Daemon) keepCurrent() {
	if d.cfg.Install == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for wait := minRetry; d.until(d.behind); {
		rel := d.release
		err := d.fetch(rel)
		if err == nil {
			wait = minRetry
			continue
		}
		d.log.Error("daemon: a release cannot be installed; trying again", "version", rel.GetVersion(), "wait", wait, "err", err)
		d.within(wait, func() bool { return d.release.GetVersion() != rel.GetVersion() })
		wait = min(2*wait, maxRetry)
	}
}

func (d *Daemon) behind() bool {
	v := d.release.GetVersion()
	return v != "" && v != d.cfg.Version && (v != d.fetched || d.refused)
}

func (d *Daemon) fetch(rel *linkv1.DaemonRelease) error {
	if rel.GetVersion() != d.fetched {
		var install func() error
		var err error
		if d.off(func() { install, err = d.cfg.Install(d.ctx, rel) }); err != nil {
			return err
		}
		d.fetched, d.install = rel.GetVersion(), install
		d.link.Send(d.beat())
	}
	if d.refused && d.fetched == d.release.GetVersion() {
		return d.move()
	}
	return nil
}

func (d *Daemon) move() error {
	d.log.Info("daemon: updating", "from", d.cfg.Version, "to", d.fetched, "refused", d.refused)
	if err := d.install(); err != nil {
		d.fetched = ""
		return err
	}
	if d.welcomes == 0 {
		d.end(ErrUnheard)
	} else {
		d.end(ErrUpdate)
	}
	return nil
}

func (d *Daemon) beat() *linkv1.DaemonFrame {
	h := &linkv1.Heartbeat{}
	if d.fetched == d.release.GetVersion() {
		h.Release = d.fetched
	}
	return &linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: h}}
}

// update moves the daemon to the release that it has. The gateway says when, and knows of no work in the sandbox; what
// has begun since, the daemon sees itself.
func (d *Daemon) update() {
	to, idle, holds, unacked := d.beat().GetHeartbeat().GetRelease(), d.idleNow(), d.holds(), d.link.Unacked()
	if to == "" || !idle || len(holds) > 0 || unacked > 0 {
		d.log.Info("daemon: not quiet any more; the update waits", "to", to, "idle", idle, "holds", holds, "unacked", unacked)
		return
	}
	if err := d.move(); err != nil {
		d.log.Error("daemon: the update failed", "version", to, "err", err)
	}
}

func installRelease(ctx context.Context, paths Paths, rel *linkv1.DaemonRelease) (func() error, error) {
	version := rel.GetVersion()
	if version == "" || strings.ContainsAny(version, `/\`) || version == "." || version == ".." {
		return nil, fmt.Errorf("invalid release version %q", version)
	}
	install := func() error { return makeCurrent(paths, version) }
	file := filepath.Join(paths.BinDir(), version, "paddockd")
	if _, err := os.Stat(file); err == nil {
		return install, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.GetUrl(), nil)
	if err != nil {
		return nil, fmt.Errorf("install release %s: %w", version, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download release %s: %w", version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download release %s: status %d", version, resp.StatusCode)
	}
	if err := atomicfile.Write(file, resp.Body, 0o755); err != nil {
		return nil, fmt.Errorf("download release %s: %w", version, err)
	}
	return install, nil
}

// makeCurrent keeps the release that was current until now, which still runs, and deletes the others.
func makeCurrent(paths Paths, version string) error {
	link := paths.join(sandboxlayout.CurrentDir)
	before, _ := os.Readlink(link)
	os.Remove(link + ".tmp")
	err := os.Symlink(version, link+".tmp")
	if err == nil {
		err = os.Rename(link+".tmp", link)
	}
	if err != nil {
		return fmt.Errorf("link release %s: %w", version, err)
	}
	entries, _ := os.ReadDir(paths.BinDir())
	for _, e := range entries {
		if name := e.Name(); e.IsDir() && name != version && name != before {
			os.RemoveAll(filepath.Join(paths.BinDir(), name))
		}
	}
	return nil
}
