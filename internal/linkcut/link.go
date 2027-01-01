// SPDX-License-Identifier: AGPL-3.0-only

// Package linkcut is a link between daemons and a gateway that can be cut at
// any step of an agent's commits and events, of the trials of its versions
// (design/spec/351 sections 3.1, 6.1 and 9), and of the updates of paddockd
// (design/spec/262 section 6.10). It passes every call and every frame on as
// it came, unless a rule for the agent holds, loses or delays it.
package linkcut

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var errGone = status.Error(codes.Unavailable, "linkcut: the link is gone")

type Link struct {
	linkv1.UnimplementedDaemonGatewayServer

	conn    *grpc.ClientConn
	gateway linkv1.DaemonGatewayClient
	server  *grpc.Server

	mu     sync.Mutex
	agents map[string]*agent
}

type agent struct {
	rules []*Rule
	calls []*call
	back  time.Time
}

// New makes a link to the gateway at an address.
func New(gateway string) (*Link, error) {
	conn, err := grpc.NewClient(gateway, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(server.MaxMessage), grpc.MaxCallSendMsgSize(server.MaxMessage)),
		grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: 5 * time.Second,
			Backoff: backoff.Config{BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: time.Second}}))
	if err != nil {
		return nil, fmt.Errorf("linkcut: dial the gateway: %w", err)
	}
	l := &Link{conn: conn, gateway: linkv1.NewDaemonGatewayClient(conn), agents: map[string]*agent{},
		server: server.NewGRPCServer(slog.New(slog.DiscardHandler))}
	linkv1.RegisterDaemonGatewayServer(l.server, l)
	return l, nil
}

func (l *Link) Serve(ln net.Listener) error { return l.server.Serve(ln) }

func (l *Link) Close() error {
	l.server.Stop()
	return l.conn.Close()
}

// Rule is what happens to one message of an agent, once.
type Rule struct {
	match    func(proto.Message) bool
	lost     bool
	delay    time.Duration
	fired    chan struct{}
	once     sync.Once
	released chan struct{}
}

// Hold holds the first message of the agent that match picks, and whatever
// follows it in the same direction of the same call, until Release.
func (l *Link) Hold(agentID string, match func(proto.Message) bool) *Rule {
	return l.rule(agentID, &Rule{match: match})
}

// Lose loses the message, and with it the call or the connection it is on.
func (l *Link) Lose(agentID string, match func(proto.Message) bool) *Rule {
	return l.rule(agentID, &Rule{match: match, lost: true})
}

// Delay holds the message for a while.
func (l *Link) Delay(agentID string, d time.Duration, match func(proto.Message) bool) *Rule {
	return l.rule(agentID, &Rule{match: match, delay: d})
}

func (l *Link) rule(agentID string, r *Rule) *Rule {
	r.fired, r.released = make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.agent(agentID)
	a.rules = append(a.rules, r)
	return r
}

// Fired is closed when the link has the message.
func (r *Rule) Fired() <-chan struct{} { return r.fired }

// Release lets the message go on. A rule that has not fired never will.
func (r *Rule) Release() { r.once.Do(func() { close(r.released) }) }

// Cut ends every call of the agent and refuses new ones for a while.
func (l *Link) Cut(agentID string, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.agent(agentID)
	a.back = time.Now().Add(d)
	for _, c := range a.calls {
		c.end(errGone)
	}
}

func (l *Link) agent(id string) *agent {
	if l.agents[id] == nil {
		l.agents[id] = &agent{}
	}
	return l.agents[id]
}

type call struct {
	link  *Link
	agent string
	ctx   context.Context
	end   context.CancelCauseFunc
}

func (l *Link) begin(ctx context.Context) (*call, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	c := &call{link: l, agent: subject(md)}
	c.ctx, c.end = context.WithCancelCause(metadata.NewOutgoingContext(ctx, md))
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.agent(c.agent)
	if time.Now().Before(a.back) {
		c.end(errGone)
		return nil, errGone
	}
	a.calls = append(a.calls, c)
	return c, nil
}

// subject reads the agent out of a credential without checking it, which the
// gateway does.
func subject(md metadata.MD) string {
	for _, h := range md.Get("authorization") {
		parts := strings.Split(signedtoken.Bearer(h), ".")
		if len(parts) != 3 {
			continue
		}
		var claims signedtoken.Claims
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil && json.Unmarshal(b, &claims) == nil {
			return claims.Subject
		}
	}
	return ""
}

func (c *call) over() {
	c.end(nil)
	c.link.mu.Lock()
	defer c.link.mu.Unlock()
	a := c.link.agent(c.agent)
	a.calls = slices.DeleteFunc(a.calls, func(other *call) bool { return other == c })
}

func (c *call) pass(m proto.Message) error {
	if c.ctx.Err() != nil {
		return context.Cause(c.ctx)
	}
	r := c.link.take(c.agent, m)
	if r == nil {
		return nil
	}
	close(r.fired)
	if r.lost {
		c.end(errGone)
		return errGone
	}
	if r.delay > 0 {
		defer time.AfterFunc(r.delay, r.Release).Stop()
	}
	select {
	case <-r.released:
		return nil
	case <-c.ctx.Done():
		return context.Cause(c.ctx)
	}
}

func (l *Link) take(agentID string, m proto.Message) *Rule {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.agent(agentID)
	a.rules = slices.DeleteFunc(a.rules, func(r *Rule) bool {
		select {
		case <-r.released:
			return true
		default:
			return false
		}
	})
	i := slices.IndexFunc(a.rules, func(r *Rule) bool { return r.match(m) })
	if i < 0 {
		return nil
	}
	r := a.rules[i]
	a.rules = slices.Delete(a.rules, i, i+1)
	return r
}

func (c *call) result(err error) error {
	switch {
	case errors.Is(context.Cause(c.ctx), errGone):
		return errGone
	case errors.Is(err, io.EOF):
		return nil
	}
	return err
}

func (l *Link) Connect(daemon grpc.BidiStreamingServer[linkv1.DaemonFrame, linkv1.GatewayFrame]) error {
	c, err := l.begin(daemon.Context())
	if err != nil {
		return err
	}
	defer c.over()
	gateway, err := l.gateway.Connect(c.ctx)
	if err != nil {
		return c.result(err)
	}
	go func() {
		if err := forward(c, daemon.Recv, gateway.Send); errors.Is(err, io.EOF) {
			_ = gateway.CloseSend()
		} else {
			c.end(err)
		}
	}()
	return c.result(forward(c, gateway.Recv, daemon.Send))
}

func forward[M proto.Message](c *call, from func() (M, error), to func(M) error) error {
	for {
		m, err := from()
		if err == nil {
			err = c.pass(m)
		}
		if err == nil {
			err = to(m)
		}
		if err != nil {
			return err
		}
	}
}

func (l *Link) PushCommit(daemon grpc.ClientStreamingServer[linkv1.PushCommitRequest, linkv1.PushCommitResponse]) error {
	c, err := l.begin(daemon.Context())
	if err != nil {
		return err
	}
	defer c.over()
	gateway, err := l.gateway.PushCommit(c.ctx)
	if err != nil {
		return c.result(err)
	}
	if err := forward(c, daemon.Recv, gateway.Send); !errors.Is(err, io.EOF) {
		return c.result(err)
	}
	answer, err := gateway.CloseAndRecv()
	if err == nil {
		err = c.pass(answer)
	}
	if err != nil {
		return c.result(err)
	}
	return daemon.SendAndClose(answer)
}

func (l *Link) GetPacks(r *linkv1.GetPacksRequest, daemon grpc.ServerStreamingServer[linkv1.PackPart]) error {
	c, err := l.begin(daemon.Context())
	if err != nil {
		return err
	}
	defer c.over()
	if err := c.pass(r); err != nil {
		return c.result(err)
	}
	gateway, err := l.gateway.GetPacks(c.ctx, r)
	if err != nil {
		return c.result(err)
	}
	return c.result(forward(c, gateway.Recv, daemon.Send))
}

func (l *Link) ReportVersion(ctx context.Context, r *linkv1.ReportVersionRequest) (*linkv1.ReportVersionResponse, error) {
	return unary(ctx, l, r, l.gateway.ReportVersion)
}

func (l *Link) ReportInboxEntries(ctx context.Context, r *linkv1.ReportInboxEntriesRequest) (*linkv1.ReportInboxEntriesResponse, error) {
	return unary(ctx, l, r, l.gateway.ReportInboxEntries)
}

func (l *Link) FinishInboxRun(ctx context.Context, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	return unary(ctx, l, r, l.gateway.FinishInboxRun)
}

func (l *Link) SendToSession(ctx context.Context, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error) {
	return unary(ctx, l, r, l.gateway.SendToSession)
}

func (l *Link) RerunInbox(ctx context.Context, r *linkv1.RerunInboxRequest) (*linkv1.RerunInboxResponse, error) {
	return unary(ctx, l, r, l.gateway.RerunInbox)
}

func unary[Q, A proto.Message](ctx context.Context, l *Link, request Q, gateway func(context.Context, Q, ...grpc.CallOption) (A, error)) (A, error) {
	var none A
	c, err := l.begin(ctx)
	if err != nil {
		return none, err
	}
	defer c.over()
	if err := c.pass(request); err != nil {
		return none, c.result(err)
	}
	answer, err := gateway(c.ctx, request)
	if err == nil {
		err = c.pass(answer)
	}
	if err != nil {
		return none, c.result(err)
	}
	return answer, nil
}
