// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/holdreport"
	"github.com/wenfengwang/paddock/internal/platform/grpcws"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type Holds interface {
	Report(execs, ptys int, touch bool) (holdreport.Answer, error)
}

type Config struct {
	Root      string
	Workspace string
	Holds     Holds
	Log       *slog.Logger
	Clock     clock.Clock
	Skel      string
}

const (
	touchEvery = time.Second

	maxExecs    = 16
	maxPtys     = 32
	maxAttached = 8
	maxWatches  = 16
)

type Service struct {
	svcv1.UnimplementedRuntimeServer
	cfg   Config
	root  string
	start string // which process this is
	log   *slog.Logger
	clk   clock.Clock

	reportMu  sync.Mutex
	execs     chan struct{}
	watches   chan struct{}
	mu        sync.Mutex
	lastTouch time.Time
	terminals map[string]*terminal

	waitingSince func() time.Time
}

func New(cfg Config) (*Service, error) {
	cfg.Root = cmp.Or(cfg.Root, "/")
	root, err := filepath.EvalSymlinks(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("the sandbox's root: %w", err)
	}
	cfg.Log = cmp.Or(cfg.Log, slog.Default())
	cfg.Skel = cmp.Or(cfg.Skel, "/etc/skel")
	cfg.Clock = cmp.Or(cfg.Clock, clock.Real())
	return &Service{cfg: cfg, root: root, start: rand.Text(), log: cfg.Log, clk: cfg.Clock, terminals: map[string]*terminal{},
		execs: make(chan struct{}, maxExecs), watches: make(chan struct{}, maxWatches), waitingSince: sync.OnceValue(cfg.Clock.Now)}, nil
}

func (s *Service) Serve(ctx context.Context, ln net.Listener, check func(credential string) error) error {
	auth := func(ctx context.Context) error {
		md, _ := metadata.FromIncomingContext(ctx)
		for _, v := range md.Get("authorization") {
			if got, ok := strings.CutPrefix(v, "Bearer "); ok && check(got) == nil {
				return nil
			}
		}
		return status.Error(codes.Unauthenticated, "sandbox: a valid sandbox credential is required")
	}
	srv := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			if err := auth(ctx); err != nil {
				return nil, err
			}
			return h(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			if err := auth(ss.Context()); err != nil {
				return err
			}
			return h(srv, ss)
		}),
	)
	svcv1.RegisterRuntimeServer(srv, s)
	stop := context.AfterFunc(ctx, srv.Stop)
	defer stop()
	defer s.closePtys()
	if err := srv.Serve(grpcws.Listen(ctx, ln)); err != nil && !errors.Is(err, grpc.ErrServerStopped) && ctx.Err() == nil {
		return fmt.Errorf("sandbox: serve: %w", err)
	}
	return nil
}

// Idle waits until no command and no terminal has run for a second, whether a client is attached to it or not. The second is
// for the last answers.
func (s *Service) Idle() {
	for idle := 0; idle < 10; time.Sleep(time.Second / 10) {
		s.mu.Lock()
		if idle++; len(s.execs) > 0 {
			idle = 0
		}
		for _, t := range s.terminals {
			if t.info.State == running {
				idle = 0
			}
		}
		s.mu.Unlock()
	}
}

func (s *Service) report(change func(), touch bool) holdreport.Answer {
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	s.mu.Lock()
	if change != nil {
		change()
	}
	execs, attached := len(s.execs), 0
	for _, t := range s.terminals {
		attached += int(t.info.Attached)
	}
	if touch {
		s.lastTouch = s.clk.Now()
	}
	s.mu.Unlock()
	said, err := s.cfg.Holds.Report(execs, attached, touch)
	if err != nil {
		s.log.Warn("sandbox: report the hold to the daemon", "err", err)
	}
	return said
}

func (s *Service) hold(ctx context.Context, touch bool) {
	s.report(nil, touch)
	grpc.SendHeader(ctx, nil)
}

func (s *Service) touchSoon() {
	s.mu.Lock()
	now := s.clk.Now()
	due := now.Sub(s.lastTouch) >= touchEvery
	if due {
		s.lastTouch = now
	}
	s.mu.Unlock()
	if due {
		go s.report(nil, true)
	}
}

func (s *Service) closePtys() {
	s.mu.Lock()
	open := s.terminals
	s.terminals = map[string]*terminal{}
	s.mu.Unlock()
	for _, t := range open {
		t.close()
	}
}
