// SPDX-License-Identifier: AGPL-3.0-only

package grpcws_test

import (
	"context"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/wenfengwang/paddock/internal/platform/grpcws"
)

func TestDirectAndCarriedConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(grpcws.Listen(ctx, ln)) }()
	t.Cleanup(func() {
		cancel()
		srv.Stop()
		<-served
	})
	addr := ln.Addr().String()
	for name, opts := range map[string][]grpc.DialOption{
		"direct":    nil,
		"websocket": {grpc.WithContextDialer(grpcws.Dialer("ws://"+addr+grpcws.Path, nil))},
	} {
		t.Run(name, func(t *testing.T) {
			target := addr
			if opts != nil {
				target = "passthrough:///tunnel"
			}
			conn, err := grpc.NewClient(target, append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))...)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			res, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{})
			if err != nil || res.GetStatus() != healthpb.HealthCheckResponse_SERVING {
				t.Fatalf("check = %v, %v", res, err)
			}
		})
	}
	conn, err := grpc.NewClient("passthrough:///tunnel", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(grpcws.Dialer("ws://"+addr+"/elsewhere", nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("a WebSocket at another path = %v", err)
	}
}

type fullOnce struct {
	net.Listener
	failed bool
}

func (l *fullOnce) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestTooManyOpenFilesPass(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go srv.Serve(grpcws.Listen(t.Context(), &fullOnce{Listener: ln}))
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}, grpc.WaitForReady(true)); err != nil {
		t.Fatalf("after one accept that failed: %v", err)
	}
}
