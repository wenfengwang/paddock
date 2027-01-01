// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const ProtocolVersion = 3

const (
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultSilentAfter       = 2 * time.Minute
	DefaultDisconnectedAfter = 5 * time.Minute
	DefaultRequestDeadline   = 5 * time.Second
	DefaultUsageInterval     = 5 * time.Minute
	sendQueue                = 256
)

type Options struct {
	Store             *eventstore.Store
	Pool              *pgxpool.Pool
	Instance          string
	Address           string
	DaemonRelease     *linkv1.DaemonRelease
	Identify          func(ctx context.Context) (agentID string, err error)
	Directory         Directory
	Inbox             Inbox
	Dial              func(address string) (linkv1.LinkClient, error)
	Now               func() time.Time
	HeartbeatInterval time.Duration
	SilentAfter       time.Duration
	DisconnectedAfter time.Duration
	Logger            *slog.Logger
	Sandbox           func(ctx context.Context, agentID string) (Sandbox, error)
	ModelEndpoints    func(ctx context.Context, agentID string) (map[string]*linkv1.ModelEndpoint, error)
	Usage             func(ctx context.Context, agentID string) (*linkv1.AgentUsage, error)
	UsageInterval     time.Duration
}

type Sandbox struct {
	ModelEndpoints map[string]*linkv1.ModelEndpoint
	ModelBaseURL   string
	Resumes        uint64
}

type Server struct {
	opts Options
	log  *slog.Logger

	mu      sync.Mutex
	links   map[string]*conn
	clients map[string]linkv1.LinkClient
}

func New(opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if opts.SilentAfter <= 0 {
		opts.SilentAfter = DefaultSilentAfter
	}
	if opts.DisconnectedAfter <= 0 {
		opts.DisconnectedAfter = DefaultDisconnectedAfter
	}
	if opts.UsageInterval <= 0 {
		opts.UsageInterval = DefaultUsageInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{
		opts:    opts,
		log:     opts.Logger.With("gateway_instance", opts.Instance),
		links:   map[string]*conn{},
		clients: map[string]linkv1.LinkClient{},
	}
}

func (s *Server) Register(g grpc.ServiceRegistrar) {
	s.RegisterDaemon(g)
	s.RegisterLink(g)
}

func (s *Server) RegisterDaemon(g grpc.ServiceRegistrar) {
	linkv1.RegisterDaemonGatewayServer(g, daemonGateway{s: s})
}

func (s *Server) RegisterLink(g grpc.ServiceRegistrar) {
	linkv1.RegisterLinkServer(g, linkService{s: s})
}

type daemonGateway struct {
	linkv1.UnimplementedDaemonGatewayServer
	s *Server
}

func (d daemonGateway) Connect(stream linkv1.DaemonGateway_ConnectServer) error {
	ctx, cancel := server.UntilStop(stream.Context())
	defer cancel()
	frames, ended := make(chan *linkv1.DaemonFrame), make(chan error, 1)
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				ended <- err
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	var first *linkv1.DaemonFrame
	select {
	case first = <-frames:
	case err := <-ended:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	h := first.GetHello()
	if h == nil {
		return status.Error(codes.InvalidArgument, "link: the first frame must be Hello")
	}
	if h.GetProtocolVersion() != ProtocolVersion {
		d.s.log.Warn("link: refused a daemon's protocol version", "agent_id", h.GetAgentId(), "protocol_version", h.GetProtocolVersion())
		return stream.Send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Refused{Refused: &linkv1.Refused{ProtocolVersion: ProtocolVersion, DaemonRelease: d.s.opts.DaemonRelease}}})
	}
	if h.GetAgentId() == "" || h.GetInstanceId() == "" {
		return status.Error(codes.InvalidArgument, "link: Hello needs agent_id and instance_id")
	}
	agentID, err := d.agent(ctx)
	if err != nil {
		return err
	}
	if agentID != h.GetAgentId() {
		return status.Error(codes.PermissionDenied, "the gateway credential is not the agent's")
	}
	c, err := d.s.hello(ctx, h)
	if err != nil {
		return err
	}
	c.stream = stream
	c.ctx, c.cancel = context.WithCancelCause(ctx)
	if !d.s.attach(c) {
		return errFenced
	}
	defer d.s.detach(c)
	return c.run(frames, ended)
}

func (s *Server) now() time.Time { return s.opts.Now().UTC().Truncate(time.Millisecond) }

var errFenced = status.Error(codes.Aborted, "link: a newer epoch fenced this connection")

// attach has c answer the requests for its agent, unless a newer link does.
func (s *Server) attach(c *conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.links[c.agentID]; old != nil && old.epoch > c.epoch {
		return false
	}
	s.links[c.agentID] = c
	return true
}

func (s *Server) detach(c *conn) {
	s.mu.Lock()
	if s.links[c.agentID] == c {
		delete(s.links, c.agentID)
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.opts.Pool.Exec(ctx, `UPDATE gw_links SET last_heard = greatest(last_heard, $3), disconnected_since = $4
WHERE agent_id = $1 AND epoch = $2 AND disconnected_since IS NULL`, c.agentID, c.epoch, c.lastHeard, s.now()); err != nil {
		s.log.Warn("link: record disconnect", "agent_id", c.agentID, "error", err)
	}
}

func (s *Server) local(agentID string) *conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links[agentID]
}

func (s *Server) client(address string) (linkv1.LinkClient, error) {
	if s.opts.Dial == nil {
		return nil, errors.New("link: no dialer")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[address]; c != nil {
		return c, nil
	}
	c, err := s.opts.Dial(address)
	if err != nil {
		return nil, fmt.Errorf("link: dial %s: %w", address, err)
	}
	s.clients[address] = c
	return c, nil
}
