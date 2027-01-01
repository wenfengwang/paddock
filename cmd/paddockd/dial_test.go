// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func serveHealth(t *testing.T, unary grpc.UnaryServerInterceptor, stream grpc.StreamServerInterceptor) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if unary != nil {
		opts = append(opts, grpc.UnaryInterceptor(unary))
	}
	if stream != nil {
		opts = append(opts, grpc.StreamInterceptor(stream))
	}
	srv := grpc.NewServer(opts...)
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go srv.Serve(ln)
	t.Cleanup(srv.Stop)
	return ln.Addr().String()
}

func TestDialReadsTheCredentialFileOnlyWhenMarkedNotInjected(t *testing.T) {
	got := make(chan string, 2)
	addr := serveHealth(t, func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		got <- md.Get("authorization")[0]
		return h(ctx, req)
	}, nil)
	paths := daemon.Paths{Root: t.TempDir()}
	file := paths.Credential(signedtoken.AudienceGateway)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := dial(addr, credential{paths, signedtoken.AudienceGateway})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	check := func(want string) {
		t.Helper()
		if _, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
			t.Fatal(err)
		}
		if a := <-got; a != want {
			t.Fatalf("authorization = %q, want %q", a, want)
		}
	}
	check("Bearer placeholder")
	if err := os.WriteFile(file, []byte("cred\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("Bearer placeholder")
	write := func(b string) {
		t.Helper()
		if err := os.WriteFile(secretenv.Path(paths.Root), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	marks := func(injected bool) {
		t.Helper()
		write(fmt.Sprintf(`{"credentials":[{"audience":"gateway","host":"gw.example.com","injected":%t}]}`, injected))
	}
	marks(false)
	check("Bearer cred")
	marks(true)
	check("Bearer placeholder")
	write(`{"credentials":[{"audience":"models","host":"models.example.com","injected":false}]}`)
	check("Bearer placeholder")
	write(`{"credentials":`)
	check("Bearer placeholder")
	marks(false)
	check("Bearer cred")
}

func TestInjectedModelCredentialIgnoresCredentialFiles(t *testing.T) {
	paths := daemon.Paths{Root: t.TempDir()}
	c := credential{paths, signedtoken.AudienceModels}
	file := paths.Credential(c.audience)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("stale-model-credential\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ marks, want string }{
		{`{"credentials":[{"audience":"models","injected":true}]}`, daemon.EgressPlaceholder},
		{`{"credentials":[{"audience":"models","injected":false}]}`, "stale-model-credential"},
		{`{"credentials":[{"audience":"gateway","injected":false}]}`, daemon.EgressPlaceholder},
		{`{`, daemon.EgressPlaceholder},
	} {
		if err := os.WriteFile(secretenv.Path(paths.Root), []byte(tc.marks), 0o600); err != nil {
			t.Fatal(err)
		}
		if c.Token() != tc.want {
			t.Fatalf("model credential does not match delivery marks %s", tc.marks)
		}
	}
}

type rule struct {
	mu    sync.Mutex
	value string
}

func (r *rule) set(v string) {
	r.mu.Lock()
	r.value = v
	r.mu.Unlock()
}

func (r *rule) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.value
}

type fixed string

func (f fixed) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(f)}, nil
}

func (fixed) RequireTransportSecurity() bool { return false }

func TestRedialAfterTheCredentialExpired(t *testing.T) {
	keys, err := signedtoken.ParseKeys(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1763000000, 0)
	var clockMu sync.Mutex
	now := start
	at := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	auth := func(ctx context.Context) error {
		_, err := signedtoken.VerifyIncoming(ctx, keys.Verifier, signedtoken.AudienceGateway, at())
		return err
	}
	addr := serveHealth(t, func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		if err := auth(ctx); err != nil {
			return nil, err
		}
		return h(ctx, req)
	}, func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if err := auth(ss.Context()); err != nil {
			return err
		}
		return h(srv, ss)
	})
	issue := func(t0 time.Time) string {
		c, err := keys.Issue(signedtoken.AudienceGateway, "agt_a", "prj_a", t0, t0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	egress := &rule{value: issue(start)}
	dials := 0
	conn, err := newRedialConn(func() (*grpc.ClientConn, error) {
		dials++
		return grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(fixed(egress.get())))
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	hc := healthpb.NewHealthClient(conn)
	ctx := context.Background()
	watch := func() error {
		s, err := hc.Watch(ctx, &healthpb.HealthCheckRequest{})
		if err != nil {
			return err
		}
		_, err = s.Recv()
		return err
	}
	if err := watch(); err != nil {
		t.Fatal(err)
	}

	renewed := start.Add(time.Hour / 2)
	egress.set(issue(renewed))
	clockMu.Lock()
	now = start.Add(time.Hour + time.Minute)
	clockMu.Unlock()
	err = watch()
	if s := status.Convert(err); s.Code() != codes.Unauthenticated || s.Message() != "expired credential" {
		t.Fatalf("the expired credential: %v", err)
	}
	if err := watch(); err != nil {
		t.Fatalf("after the redial: %v", err)
	}
	if _, err := hc.Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("a unary call after the redial: %v", err)
	}
	if dials != 2 {
		t.Fatalf("dials = %d, want 2", dials)
	}
}
