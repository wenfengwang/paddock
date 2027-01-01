// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

const Name = "runtime"

const defaultTick = 5 * time.Second

// Deps are what the runtime works with. Instances are the deployment's own sandbox providers.
type Deps struct {
	Pool      *pgxpool.Pool
	Providers *Providers
	Instances []config.SandboxProvider
	Gateway   svcv1.SandboxesClient
	Api       svcv1.ApiClient
	Keys      signedtoken.Keys
	Sandboxes lifecycle.SandboxServices
	Now       func() time.Time
	Log       *slog.Logger
}

type Config struct {
	Env             string
	Daemons         Daemons
	Tick            time.Duration
	Timings         lifecycle.Timings
	SleepOnShutdown bool
	Blocked         []netip.Prefix
}

type Service struct {
	deps Deps
	cfg  Config
	life *lifecycle.Service

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

var (
	_ host.Service = (*Service)(nil)
	_ host.Drainer = (*Service)(nil)
)

func New(ctx context.Context, d Deps, c Config) (*Service, error) {
	if d.Pool == nil || d.Providers == nil || d.Gateway == nil || d.Api == nil || d.Keys.Empty() {
		return nil, errors.New("runtime: Pool, Providers, Gateway, Api and Keys are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if c.Tick <= 0 {
		c.Tick = defaultTick
	}
	deployment, warnings, err := d.Providers.deployed(ctx, d.Instances)
	for _, w := range warnings {
		d.Log.Warn(w)
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := Migrate(ctx, d.Pool); err != nil {
		return nil, err
	}
	life, err := lifecycle.New(lifecycle.Options{
		Pool: d.Pool, Deployment: deployment, Instances: deploymentInstances(d.Instances),
		Open: d.Providers.Open, Check: d.Providers.Check, Gateway: d.Gateway, Api: d.Api,
		Env: c.Env, Sandboxes: d.Sandboxes, Keys: d.Keys,
		DaemonGatewayAddr: c.Daemons.GatewayAddr, ModelEndpoint: c.Daemons.ModelEndpoint, Now: d.Now, Timings: c.Timings, Logger: d.Log,
	})
	if err != nil {
		return nil, err
	}
	return &Service{deps: d, cfg: c, life: life}, nil
}

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if err := migrate.Apply(ctx, pool, lifecycle.MigrationService, lifecycle.Migrations()); err != nil {
		return fmt.Errorf("runtime migrations: %w", err)
	}
	return nil
}

func (s *Service) Register(srv *host.Servers) {
	s.life.Register(srv.Internal)
	if srv.Health != nil {
		srv.Health("postgres", s.deps.Pool.Ping)
	}
}

func (s *Service) Start(ctx context.Context) error {
	if err := s.life.CheckInstances(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("runtime: %w", err)
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	s.mu.Lock()
	s.cancel, s.done = cancel, done
	s.mu.Unlock()
	go func() {
		defer close(done)
		s.life.Run(lctx, s.cfg.Tick)
	}()
	return nil
}

func (s *Service) Drain(ctx context.Context) error {
	if !s.cfg.SleepOnShutdown {
		return nil
	}
	if err := s.stopLoop(ctx); err != nil {
		return err
	}
	n, err := s.life.SleepAll(ctx)
	s.deps.Log.Info("runtime: sandboxes put to sleep", "count", n)
	return err
}

func (s *Service) Stop(ctx context.Context) error {
	err := s.stopLoop(ctx)
	s.life.Close()
	return err
}

func (s *Service) stopLoop(ctx context.Context) error {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) Lifecycle() *lifecycle.Service { return s.life }
