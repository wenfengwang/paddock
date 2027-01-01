// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	gwlifecycle "github.com/wenfengwang/paddock/internal/gatewaysvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/livefacts"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/public"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/status"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/jobs"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const Name = "gateway"

const (
	jobWorkers   = 10
	receiptSweep = time.Hour
)

type Deps struct {
	Pool        *pgxpool.Pool
	Api         svcv1.ApiClient
	Runtime     svcv1.RuntimeClient
	RuntimeKeys signedtoken.Verifier
	Now         func() time.Time
	Log         *slog.Logger
}

type Config struct {
	Instance      string
	Address       string
	PublicURL     string
	DaemonRelease *linkv1.DaemonRelease
	// Repositories is the directory the agents' repositories are cached in.
	// Empty is the host's directory for temporary files.
	Repositories string
	Timings      Timings
}

type Timings struct {
	StorePoll         time.Duration
	LinkHeartbeat     time.Duration
	Sweep             time.Duration
	LiveSweep         time.Duration
	SilentAfter       time.Duration
	DisconnectedAfter time.Duration
}

type Service struct {
	deps      Deps
	cfg       Config
	log       *slog.Logger
	writePool *pgxpool.Pool
	changes   *changes.Changes
	store     *eventstore.Store
	directory *directory.Cache
	commits   *commits.Service
	link      *link.Server
	life      *gwlifecycle.Service
	control   *control.Service
	inbox     *inbox.Service
	public    *public.Server

	mu     sync.Mutex
	jobs   *river.Client[pgx.Tx]
	cancel context.CancelFunc
	loops  sync.WaitGroup
}

var _ host.Service = (*Service)(nil)

func New(ctx context.Context, d Deps, c Config) (*Service, error) {
	if d.Pool == nil || d.Api == nil || d.Runtime == nil || d.RuntimeKeys.Empty() {
		return nil, errors.New("gateway: Pool, Api, Runtime and RuntimeKeys are required")
	}
	c.PublicURL = strings.TrimSuffix(c.PublicURL, "/")
	if strings.HasSuffix(c.PublicURL, "/v1") {
		return nil, errors.New("gateway: deployment.public_url is the origin clients reach the API at, without /v1")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if c.Instance == "" {
		c.Instance = ids.New("gw")
	}
	if c.Timings.LiveSweep <= 0 {
		c.Timings.LiveSweep = eventstore.DefaultLiveTTL
	}
	repositories, err := directory.New(ctx, directory.Options{Pool: d.Pool, Dir: c.Repositories})
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	if err := Migrate(ctx, d.Pool); err != nil {
		repositories.Close()
		return nil, err
	}
	writes := d.Pool.Config()
	writes.MaxConns = max(2, writes.MaxConns/4)
	writes.MinConns = writes.MaxConns
	writePool, err := pgxpool.NewWithConfig(ctx, writes)
	if err != nil {
		repositories.Close()
		return nil, fmt.Errorf("gateway: open the write pool: %w", err)
	}
	news, err := changes.New(ctx, d.Pool, d.Log)
	if err != nil {
		repositories.Close()
		writePool.Close()
		return nil, fmt.Errorf("gateway: %w", err)
	}
	s := &Service{deps: d, cfg: c, log: d.Log, writePool: writePool, changes: news, directory: repositories}
	s.store = eventstore.New(d.Pool, writePool, news, eventstore.Options{Now: d.Now,
		Hooks: []eventstore.Hook{projection.Apply}})
	s.inbox = inbox.New(inbox.Options{Store: s.store, Pool: d.Pool, Lifecycle: lifecycle{s}, PublicURL: c.PublicURL,
		Poll: c.Timings.StorePoll, Now: d.Now, Log: d.Log})
	incoming := &struct{ link.Directory }{}
	s.link = link.New(link.Options{Store: s.store, Pool: d.Pool, Directory: incoming, Instance: c.Instance,
		Address: c.Address, DaemonRelease: c.DaemonRelease, Identify: identify(d.RuntimeKeys, d.Now),
		Inbox: s.inbox, Dial: dialer(c.Address), Now: d.Now, HeartbeatInterval: c.Timings.LinkHeartbeat,
		SilentAfter: c.Timings.SilentAfter, DisconnectedAfter: c.Timings.DisconnectedAfter,
		Sandbox: sandbox(d.Api, d.Runtime), ModelEndpoints: modelEndpoints(d.Api), Usage: agentUsage(d.Api),
		Logger: d.Log})
	s.life = gwlifecycle.New(gwlifecycle.Options{Store: s.store, Pool: d.Pool, Link: s.link, Runtime: d.Runtime,
		Now: d.Now, Sweep: c.Timings.Sweep, Logger: d.Log,
		Purge:  func(ctx context.Context, agentID string) error { return s.control.PurgeAgent(ctx, agentID) },
		Forked: func(ctx context.Context, source, agentID string) error { return s.commits.Forked(ctx, source, agentID) }})
	s.control = control.New(control.Options{Store: s.store, Pool: d.Pool, Lifecycle: s.life,
		Facts: status.New(status.Options{Runtime: d.Runtime, Link: s.link, Log: d.Log}),
		Purge: []control.Purge{inbox.Purge, public.Purge, livefacts.Purge}})
	s.commits = commits.New(commits.Options{Pool: d.Pool, Directory: repositories, Control: s.control, Inbox: s.inbox,
		Api: d.Api, Link: s.link, Lifecycle: s.life, Now: d.Now, Log: d.Log})
	incoming.Directory = s.commits
	s.public = public.New(public.Options{Store: s.store, Pool: d.Pool, Writes: writePool, Changes: news,
		Control: s.control, Commits: s.commits, Inbox: s.inbox, Api: d.Api, Runtime: d.Runtime,
		Poll: c.Timings.StorePoll, Now: d.Now, Logger: d.Log})
	return s, nil
}

type lifecycle struct{ s *Service }

func (l lifecycle) Wake(ctx context.Context, agentID, trigger, cause string) {
	l.s.life.Wake(ctx, agentID, trigger, cause)
}

func (l lifecycle) EventWaits(ctx context.Context, agentID string) { l.s.life.EventWaits(ctx, agentID) }

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	for _, m := range []struct {
		service string
		files   func() fs.FS
	}{
		{eventstore.MigrationService, eventstore.Migrations},
		{projection.MigrationService, projection.Migrations},
		{directory.MigrationService, directory.Migrations},
		{link.MigrationService, link.Migrations},
		{livefacts.MigrationService, livefacts.Migrations},
		{inbox.MigrationService, inbox.Migrations},
		{public.MigrationService, public.Migrations},
	} {
		if err := migrate.Apply(ctx, pool, m.service, m.files()); err != nil {
			return fmt.Errorf("gateway migrations: %w", err)
		}
	}
	if err := jobs.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("gateway migrations: %w", err)
	}
	return nil
}

func (s *Service) Register(srv *host.Servers) {
	for _, p := range s.public.Patterns() {
		srv.HTTP.Handle(p, s.public)
	}
	srv.HTTP.Handle(inbox.AddressPath, s.inbox)
	s.control.Register(srv.Internal, s.commits)
	s.life.Register(srv.Internal)
	s.link.RegisterLink(srv.Internal)
	s.link.RegisterDaemon(srv.Daemon)
	if srv.Health != nil {
		srv.Health("postgres", s.deps.Pool.Ping)
		srv.Health("pubsub", s.changes.Ping)
	}
}

func (s *Service) Start(ctx context.Context) error {
	workers := river.NewWorkers()
	river.AddWorker(workers, &control.TimeoutWorker{Service: s.control})
	client, err := river.NewClient(riverpgxv5.New(s.deps.Pool), &river.Config{
		Queues: map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: jobWorkers}},
		// A job of an instance that died is worked again after this time.
		RescueStuckJobsAfter: 2 * time.Minute,
		Workers:              workers,
		Logger:               s.log.With("component", "river"),
	})
	if err != nil {
		return fmt.Errorf("gateway: jobs: %w", err)
	}
	if err := client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("gateway: start the jobs: %w", err)
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s.mu.Lock()
	s.jobs, s.cancel = client, cancel
	s.mu.Unlock()
	for _, run := range []func(context.Context){s.inbox.Run, s.life.Run, s.renewViews,
		host.Every(s.cfg.Timings.LiveSweep, s.log, "gateway: sweep live frames", s.store.SweepLive),
		host.Every(receiptSweep, s.log, "gateway: sweep receipts", s.public.Sweep)} {
		s.loops.Add(1)
		go func() {
			defer s.loops.Done()
			run(lctx)
		}()
	}
	return nil
}

func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	client, cancel := s.jobs, s.cancel
	s.mu.Unlock()
	var err error
	if cancel != nil {
		cancel()
		done := make(chan struct{})
		go func() {
			s.loops.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if client != nil {
		if serr := client.Stop(ctx); serr != nil {
			err = errors.Join(err, fmt.Errorf("gateway: stop the jobs: %w", serr))
		}
	}
	s.changes.Close()
	s.writePool.Close()
	return errors.Join(err, s.directory.Close())
}

func (s *Service) Store() *eventstore.Store        { return s.store }
func (s *Service) Control() *control.Service       { return s.control }
func (s *Service) Lifecycle() *gwlifecycle.Service { return s.life }
func (s *Service) Inbox() *inbox.Service           { return s.inbox }
func (s *Service) Link() *link.Server              { return s.link }

func dialer(address string) func(string) (linkv1.LinkClient, error) {
	if address == "" {
		return nil
	}
	return func(addr string) (linkv1.LinkClient, error) {
		cc, err := server.Dial(addr)
		if err != nil {
			return nil, err
		}
		return linkv1.NewLinkClient(cc), nil
	}
}
