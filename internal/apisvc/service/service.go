// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/internalapi"
	"github.com/wenfengwang/paddock/internal/apisvc/migrations"
	"github.com/wenfengwang/paddock/internal/apisvc/publicapi"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/models/vendors"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/migrate"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

const Name = "api"

const (
	sweepEvery  = time.Hour
	settleEvery = time.Minute
)

type Options = publicapi.Options

type Service struct {
	*publicapi.Service
	routes *route.Server
	stop   context.CancelFunc
	wg     sync.WaitGroup
}

var _ host.Service = (*Service)(nil)

func New(ctx context.Context, o Options) (*Service, error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Plugin == nil {
		return nil, errors.New("api: no auth plugin")
	}
	if o.ProviderHTTP == nil {
		o.ProviderHTTP = vendors.ProjectTransport()
	}
	if o.TokenKeys.Empty() {
		return nil, errors.New("api: no token keys")
	}
	o.Log.Info("client tokens are signed with keys.token's first key", "public_key", o.TokenKeys.PublicKey())
	if err := Migrate(ctx, o.DB); err != nil {
		return nil, err
	}
	public := publicapi.New(o)
	return &Service{Service: public, routes: public.Routes()}, nil
}

func (s *Service) Register(srv *host.Servers) {
	srv.HTTP.Handle("/v1/", s.routes)
	svcv1.RegisterApiServer(srv.Internal, &internalapi.Service{Service: s.Service})
	srv.Health("postgres", s.DB.Ping)
}

func (s *Service) Start(ctx context.Context) error {
	loop, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.stop = stop
	for _, run := range []func(context.Context){
		host.Every(sweepEvery, s.Log, "api: sweep receipts", s.routes.Sweep),
		host.Every(sweepEvery, s.Log, "api: sweep usage", (&usage.Store{DB: s.DB, Now: s.Now}).Sweep),
		host.Every(settleEvery, s.Log, "api: settle agents", s.Settle),
	} {
		s.wg.Go(func() { run(loop) })
	}
	return nil
}

func (s *Service) Stop(ctx context.Context) error {
	if s.stop != nil {
		s.stop()
		s.wg.Wait()
	}
	return nil
}

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if err := migrate.Apply(ctx, pool, migrations.Service, migrations.FS()); err != nil {
		return fmt.Errorf("api: migrate: %w", err)
	}
	return nil
}
