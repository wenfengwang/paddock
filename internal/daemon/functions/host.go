// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"bytes"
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

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/atomicfile"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type Gateway interface {
	ReportInboxEntries(ctx context.Context, in *linkv1.ReportInboxEntriesRequest, opts ...grpc.CallOption) (*linkv1.ReportInboxEntriesResponse, error)
	FinishInboxRun(ctx context.Context, in *linkv1.FinishInboxRunRequest, opts ...grpc.CallOption) (*linkv1.FinishInboxRunResponse, error)
}

type Options struct {
	Gateway       Gateway
	User          *account.User
	Home          string
	Dir           string
	State         string
	Env           []string
	Secrets       string
	GitCredential string
	Clock         clock.Clock
	Log           *slog.Logger
}

var defaultLimits = &linkv1.RunLimits{DurationMs: 60_000, ResponseBytes: 1 << 20, Messages: 20, MessageBytes: 256 << 10, OutputBytes: 64 << 10}

type Host struct {
	o       Options
	log     *slog.Logger
	ctx     context.Context
	cancel  context.CancelFunc
	records *records

	mu       sync.Mutex
	limit    *linkv1.RunLimits
	next     *next
	live     *version
	changed  chan struct{}
	loaded   map[string]*result
	installs singleflight.Group
	runs     map[runKey]*run
	written  chan struct{} // closed once the last state is in status/inbox
	closed   bool

	slots      chan struct{}
	connecting sync.Mutex
	work       sync.WaitGroup
	busy       atomic.Int32
	idle       func()
}

func New(o Options) *Host {
	o.Clock = cmp.Or(o.Clock, clock.Real())
	o.Log = cmp.Or(o.Log, slog.Default())
	if real, err := filepath.EvalSymlinks(filepath.Dir(o.Dir)); err == nil {
		o.Dir = filepath.Join(real, filepath.Base(o.Dir))
	}
	h := &Host{
		o: o, log: o.Log,
		limit: defaultLimits, changed: make(chan struct{}), loaded: map[string]*result{},
		runs:  map[runKey]*run{},
		slots: make(chan struct{}, atOnce), written: make(chan struct{}), idle: func() {},
	}
	close(h.written)
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.records = newRecords(o)
	for _, dir := range []string{o.Dir, filepath.Join(o.Dir, "code"), filepath.Join(o.Dir, "packages")} {
		if err := errors.Join(os.MkdirAll(dir, 0o755), os.Chmod(dir, 0o755), atomicfile.Sweep(dir)); err != nil {
			h.log.Error("inbox: a directory of the functions", "err", err)
		}
	}
	if err := atomicfile.Sweep(o.State); err != nil {
		h.log.Error("inbox: the state of the sources", "err", err)
	}
	return h
}

func (h *Host) Limits(l *linkv1.RunLimits) {
	merged := proto.Clone(defaultLimits).(*linkv1.RunLimits)
	proto.Merge(merged, l)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limit = merged
}

func (h *Host) limits() *linkv1.RunLimits {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.limit
}

// Busy says that a function runs which a planned end of paddockd waits for: an open, a close, or a run whose result was
// not handed in yet. What could not be handed in at the first try is not waited for.
func (h *Host) Busy() bool { return h.busy.Load() > 0 }

// Idle has f called each time that none runs any more.
func (h *Host) Idle(f func()) { h.idle = f }

func (h *Host) begin() (over func()) {
	h.busy.Add(1)
	return sync.OnceFunc(func() {
		if h.busy.Add(-1) == 0 {
			h.idle()
		}
	})
}

func (h *Host) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.cancel()
	h.work.Wait()
}

func (h *Host) spawn(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.work.Add(1)
	go func() {
		defer h.work.Done()
		f()
	}()
}

func (h *Host) environ(def *linkv1.Definition) []string {
	secrets, err := secretenv.Read(h.o.Secrets)
	if err != nil {
		h.log.Warn("inbox: the secrets are not in the functions' environment", "err", err)
	}
	env := secretenv.Environ(h.o.Env, secrets.Env(h.o.GitCredential), def.GetConfig().GetEnv())
	return append(h.o.User.Env(env), "PWD="+h.o.Home)
}

func (h *Host) mask(text string) string {
	secrets, err := secretenv.Read(h.o.Secrets)
	if err != nil {
		return text
	}
	return secrets.Values().Mask(text)
}

func (h *Host) runnerFile() string { return filepath.Join(h.o.Dir, "runner.mjs") }

func (h *Host) writeRunner() error {
	if b, err := os.ReadFile(h.runnerFile()); err == nil && bytes.Equal(b, runner) {
		return nil
	}
	return atomicfile.Write(h.runnerFile(), bytes.NewReader(runner), 0o644)
}

func (h *Host) execute(ctx context.Context, env []string, t *task, limit time.Duration) (outcome, error) {
	for retry := true; ; retry = false {
		p, err := h.take(env)
		if err != nil {
			return outcome{}, err
		}
		o, err := p.do(ctx, t, limit)
		if retry && errors.Is(err, errNotBegun) {
			continue
		}
		return o, err
	}
}

// next is the process that waits for the next task.
type next struct {
	env     []string
	started func() (*process, error)
}

func (h *Host) take(env []string) (*process, error) {
	h.mu.Lock()
	n := h.next
	h.next = nil
	h.mu.Unlock()
	defer h.ahead(env)
	if n != nil && slices.Equal(n.env, env) {
		if p, err := n.started(); err == nil {
			return p, nil
		}
	}
	h.drop(n)
	return h.start(env)
}

// ahead starts the process for the next task, when there are functions.
func (h *Host) ahead(env []string) {
	h.mu.Lock()
	old, needed := h.next, h.live != nil && len(h.live.entries) > 0
	if old != nil && needed && slices.Equal(old.env, env) {
		h.mu.Unlock()
		return
	}
	h.next = nil
	if needed {
		n := &next{env, sync.OnceValues(func() (*process, error) { return h.start(env) })}
		h.next = n
		defer h.spawn(func() { n.started() })
	}
	h.mu.Unlock()
	h.drop(old)
}

func (h *Host) drop(n *next) {
	if n == nil {
		return
	}
	h.spawn(func() {
		if p, err := n.started(); err == nil {
			p.kill()
		}
	})
}
