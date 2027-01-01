// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type credential struct {
	paths    daemon.Paths
	audience string
}

func (c credential) Token() string {
	s, err := secretenv.Read(secretenv.Path(c.paths.Root))
	if err != nil || !s.InFile(c.audience) {
		return daemon.EgressPlaceholder
	}
	b, err := os.ReadFile(c.paths.Credential(c.audience))
	if t := strings.TrimSpace(string(b)); err == nil && t != "" {
		return t
	}
	return daemon.EgressPlaceholder
}

func (c credential) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + c.Token()}, nil
}

func (credential) RequireTransportSecurity() bool { return false }

func dial(addr string, cred credential) (*grpc.ClientConn, error) {
	creds := insecure.NewCredentials()
	if _, port, err := net.SplitHostPort(addr); err == nil && port == "443" {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(creds),
		grpc.WithDisableServiceConfig(),
		grpc.WithPerRPCCredentials(cred),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 20 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(server.MaxMessage), grpc.MaxCallSendMsgSize(server.MaxMessage)),
	)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	return conn, nil
}

type redialConn struct {
	dial func() (*grpc.ClientConn, error)
	log  *slog.Logger

	mu   sync.Mutex
	conn *grpc.ClientConn
}

func newRedialConn(dial func() (*grpc.ClientConn, error), log *slog.Logger) (*redialConn, error) {
	c, err := dial()
	if err != nil {
		return nil, err
	}
	return &redialConn{dial: dial, log: log, conn: c}, nil
}

func (r *redialConn) current() *grpc.ClientConn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conn
}

func (r *redialConn) refused(c *grpc.ClientConn, err error) {
	if status.Code(err) == codes.Unauthenticated {
		r.redial(c, "credential refused: "+status.Convert(err).Message())
	}
}

func (r *redialConn) redial(c *grpc.ClientConn, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != c {
		return
	}
	n, err := r.dial()
	if err != nil {
		r.log.Warn("dial a new connection", "reason", reason, "err", err)
		return
	}
	n.Connect()
	r.log.Info("dialed a new connection", "reason", reason)
	r.conn = n
	c.Close()
}

func (r *redialConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	c := r.current()
	err := c.Invoke(ctx, method, args, reply, opts...)
	r.refused(c, err)
	return err
}

func (r *redialConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	c := r.current()
	s, err := c.NewStream(ctx, desc, method, opts...)
	if err != nil {
		r.refused(c, err)
		return nil, err
	}
	return &redialStream{ClientStream: s, r: r, c: c}, nil
}

func (r *redialConn) Close() error { return r.current().Close() }

type redialStream struct {
	grpc.ClientStream
	r *redialConn
	c *grpc.ClientConn
}

func (s *redialStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	s.r.refused(s.c, err)
	return err
}
