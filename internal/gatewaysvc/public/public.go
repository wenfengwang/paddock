// SPDX-License-Identifier: AGPL-3.0-only

package public

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/commits"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/inbox"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/viewstore"
	"github.com/wenfengwang/paddock/internal/platform/changes"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type Options struct {
	Store *eventstore.Store
	Pool  *pgxpool.Pool
	// Writes is the pool that the store has for its writes: a request that writes is one transaction with it.
	Writes  *pgxpool.Pool
	Changes *changes.Changes
	Control *control.Service
	Inbox   *inbox.Service
	Commits *commits.Service
	Api     svcv1.ApiClient
	Runtime svcv1.RuntimeClient
	// Poll is how often a stream looks at the log without being told of something new.
	Poll   time.Duration
	Now    func() time.Time
	Logger *slog.Logger
}

type Server struct {
	Options
	publicv1.UnimplementedAgentsServer
	publicv1.UnimplementedSessionsServer
	publicv1.UnimplementedCommitsServer
	publicv1.UnimplementedInboxServer
	publicv1.UnimplementedMessagesServer
	publicv1.UnimplementedQuestionsServer
	routes  *route.Server
	views   *viewstore.Store
	history chan struct{}
}

func New(opts Options) *Server {
	opts.Poll = cmp.Or(opts.Poll, eventstore.DefaultPoll)
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{Options: opts}
	s.views = viewstore.New(opts.Store, opts.Pool, viewstore.Options{Now: opts.Now, Log: opts.Logger})
	s.history = make(chan struct{}, max(1, s.views.ViewSlots()-1))
	s.routes = route.New(route.Options{DB: opts.Writes, Receipts: "gw_receipts", Access: access{s}, Now: opts.Now,
		Log: opts.Logger})
	for _, service := range []grpc.ServiceDesc{publicv1.Sessions_ServiceDesc, publicv1.Events_ServiceDesc,
		publicv1.Commits_ServiceDesc, publicv1.Inbox_ServiceDesc, publicv1.Messages_ServiceDesc,
		publicv1.Questions_ServiceDesc} {
		s.routes.RegisterService(&service, s)
	}
	here := func(name string) bool { return name == "WatchAgent" || name == "GetAgentHarnesses" }
	s.routes.RegisterService(route.Part(publicv1.Agents_ServiceDesc, here), s)
	return s
}

func (s *Server) Patterns() []string { return s.routes.Patterns() }

func (s *Server) Sweep(ctx context.Context) error { return s.routes.Sweep(ctx) }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.routes.ServeHTTP(w, r) }

func (s *Server) now() time.Time { return s.Now().UTC() }
