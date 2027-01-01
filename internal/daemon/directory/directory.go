// SPDX-License-Identifier: AGPL-3.0-only

package directory

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	pollEvery = 100 * time.Millisecond
	minRetry  = time.Second
	maxRetry  = time.Minute

	retired = ".old"
)

type Functions interface {
	Load(ctx context.Context, tree agentdir.Tree, def *linkv1.Definition) *linkv1.LoadedEntries
	Use(v *linkv1.Version, dir string, has func(ctx context.Context, commit string) bool)
	Settle(ctx context.Context, commit string, reruns []*linkv1.InboxRunRef) []string
}

type Options struct {
	AgentID   string
	Copy      string
	Dir       string
	Hook      string
	User      *account.User
	Gateway   linkv1.DaemonGatewayClient
	Functions Functions
	GitRuns   func() bool
	Log       *slog.Logger
	applyWait time.Duration
	step      func(string)
}

type Host struct {
	Connected func() bool
	Use       func(*InUse)
	Failed    func(*linkv1.AgentLive, error)
	Decided   func()
}

// Directory has two goroutines. One brings the live version here and into the working copy, the other decides pushes and
// looks for what is not live. A version is live here once it is in the store, exported and in the working copy.
type Directory struct {
	o     Options
	host  Host
	store *store
	copy  *workCopy

	news    chan struct{}
	asks    chan func()
	live    atomic.Pointer[linkv1.AgentLive]
	sending atomic.Bool
	copying sync.Mutex

	mu      sync.Mutex
	latest  *linkv1.AgentLive
	welcome bool
	kept    string

	open bool     // of the goroutine that follows
	used []string // the exports that functions run from

	unsent   *request // of the one that decides
	sendAt   retry
	online   time.Time
	accepted string
}

type retry struct {
	at      time.Time
	backoff time.Duration
}

func (r *retry) failed() {
	r.backoff = min(max(2*r.backoff, minRetry), maxRetry)
	r.at = time.Now().Add(r.backoff)
}

func (r *retry) waits() bool { return time.Now().Before(r.at) }

func New(o Options) *Directory {
	if o.step == nil {
		o.step = func(string) {}
	}
	if o.GitRuns == nil {
		o.GitRuns = func() bool { return false }
	}
	o.applyWait = cmp.Or(o.applyWait, applyWait)
	s := newStore(filepath.Join(o.Dir, o.AgentID+".git"), o.Gateway, o.Log)
	return &Directory{
		o:     o,
		store: s,
		copy:  &workCopy{dir: o.Copy, store: s.dir, hook: o.Hook, hooks: filepath.Join(o.Dir, "hooks"), filled: s.path("filled"), user: o.User, gitRuns: o.GitRuns, began: time.Now(), log: o.Log},
		news:  make(chan struct{}, 1),
		asks:  make(chan func()),
	}
}

func (d *Directory) WritableDirs() []string {
	return []string{d.o.Copy, filepath.Join(d.o.Copy, ".git")}
}

func (d *Directory) Run(ctx context.Context, h Host) {
	d.host = h
	for _, dir := range []string{d.o.Dir, d.store.dir} {
		if err := atomicfile.Sweep(dir); err != nil {
			d.o.Log.Warn("directory: the files that a kill left", "err", err)
		}
	}
	d.loadUnsent()
	var wg sync.WaitGroup
	wg.Go(func() { d.follow(ctx) })
	wg.Go(func() { d.serve(ctx) })
	wg.Wait()
	d.store.packing.Lock()
}

func (d *Directory) Live(al *linkv1.AgentLive, welcome bool) {
	d.mu.Lock()
	d.welcome = welcome || d.welcome && d.latest != d.live.Load()
	d.latest = al
	d.mu.Unlock()
	d.Tidy()
}

func (d *Directory) Keep(dir string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.kept = dir
	_, err := os.Stat(dir)
	return err == nil
}

// Sending says that a push is being decided, or that one that was kept can be sent now.
func (d *Directory) Sending() bool { return d.sending.Load() }

func (d *Directory) Tidy() {
	select {
	case d.news <- struct{}{}:
	default:
	}
}

func (d *Directory) follow(ctx context.Context) {
	backoff, again := minRetry, (<-chan time.Time)(nil)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.news:
		case <-again:
		}
		if d.apply(ctx) {
			backoff, again = minRetry, nil
		} else {
			backoff, again = min(2*backoff, maxRetry), time.After(backoff)
		}
	}
}

// apply puts the newest version in use once the working copy shows it, or when that takes too long. A version that
// cannot be used leaves the one of before.
func (d *Directory) apply(ctx context.Context) bool {
	d.mu.Lock()
	al, welcome := d.latest, d.welcome
	d.mu.Unlock()
	was := d.live.Load()
	if al == was {
		return al == nil || d.tidy(ctx, al)
	}
	u, err := d.prepare(ctx, al, welcome)
	if err != nil {
		if ctx.Err() == nil {
			d.o.Log.Error("directory: the live version", "commit", al.GetLive().GetCommit(), "err", err)
			d.host.Failed(al, err)
			if was != nil {
				d.tidy(ctx, was)
			}
		}
		return false
	}
	use := sync.OnceFunc(func() { d.live.Store(al); d.host.Use(u) })
	late := time.AfterFunc(d.o.applyWait, use)
	tidy := d.tidy(ctx, al)
	late.Stop()
	use()
	d.store.repack(ctx)
	return tidy
}

func (d *Directory) exports() string { return filepath.Join(d.o.Dir, "live") }

func (d *Directory) prepare(ctx context.Context, al *linkv1.AgentLive, welcome bool) (*InUse, error) {
	if !d.open {
		if err := d.store.open(); err != nil {
			return nil, err
		}
		d.open = true
	}
	d.o.step("live")
	if err := d.store.fetch(ctx, al, d.live.Load()); err != nil {
		return nil, err
	}
	d.o.step("imported")
	live, good := al.GetLive(), cmp.Or(al.GetLastGood(), al.GetLive())
	var keep []string
	for _, v := range []*linkv1.Version{live, good} {
		dir := filepath.Join(d.exports(), v.GetCommit())
		keep = append(keep, dir)
		if _, err := os.Stat(dir); err == nil {
			continue
		}
		made, err := export(ctx, d.store.git, v.GetCommit(), d.exports())
		if err == nil {
			err = os.Rename(made, dir)
		}
		if err != nil {
			return nil, err
		}
	}
	d.o.step("exported")
	u := &InUse{Frame: al}
	var err error
	if u.Live, err = readVersion(live, filepath.Join(d.exports(), live.GetCommit())); err != nil {
		return nil, err
	}
	if good.GetCommit() != live.GetCommit() {
		if u.Good, err = readVersion(good, filepath.Join(d.exports(), good.GetCommit())); err != nil {
			return nil, err
		}
	} else if al.GetLastGood() != nil {
		u.Good = u.Live
	}
	if d.o.Functions != nil && (welcome || !proto.Equal(d.live.Load().GetLive(), live)) {
		d.o.Functions.Use(live, u.Live.Dir, func(ctx context.Context, commit string) bool {
			has, err := d.store.git.has(ctx, live.GetCommit(), commit)
			return err == nil && has
		})
		d.used = append(d.used, u.Live.Dir)
		d.used = d.used[max(0, len(d.used)-2):]
	}
	if err := d.prune(append(keep, d.used...)); err != nil {
		d.o.Log.Warn("directory: exports that are out of use", "err", err)
	}
	return u, nil
}

func (d *Directory) prune(keep []string) (err error) {
	dirs, _ := filepath.Glob(filepath.Join(d.exports(), "*"))
	for _, dir := range dirs {
		if fullID.MatchString(filepath.Base(dir)) && !slices.Contains(keep, dir) && d.retire(dir) {
			err = errors.Join(err, removeAll(dir+retired))
		}
	}
	return err
}

func (d *Directory) retire(dir string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return dir != d.kept && os.Rename(dir, dir+retired) == nil
}

func (d *Directory) tidy(ctx context.Context, al *linkv1.AgentLive) bool {
	d.copying.Lock()
	defer d.copying.Unlock()
	err := d.copy.tidy(ctx, al)
	if err != nil && ctx.Err() == nil {
		d.o.Log.Warn("directory: the working copy", "live", al.GetLive().GetCommit(), "err", err)
	}
	d.o.step("tidied")
	return err == nil
}

func (d *Directory) serve(ctx context.Context) {
	d.online = time.Now()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		ask := func() {}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case ask = <-d.asks:
		}
		if d.host.Connected() {
			d.online = time.Now()
		}
		d.pushes(ctx)
		ask()
	}
}
