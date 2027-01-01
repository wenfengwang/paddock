// SPDX-License-Identifier: AGPL-3.0-only

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func TestACallToAServerWhoseMachineIsGoneEndsWithinHalfAMinute(t *testing.T) {
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln
	}
	behind, ln := listen(), listen()
	s := NewGRPCServer(slog.New(slog.DiscardHandler))
	go s.Serve(behind)
	t.Cleanup(s.Stop)

	// From here on nothing passes in either direction, and neither side is told.
	gone := make(chan struct{})
	pass := func(to, from net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			if err != nil {
				return
			}
			select {
			case <-gone:
			default:
				_, _ = to.Write(buf[:n])
			}
		}
	}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", behind.Addr().String())
			if err != nil {
				return
			}
			t.Cleanup(func() { client.Close(); server.Close() })
			go pass(client, server)
			go pass(server, client)
		}
	}()

	conn, err := Dial(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := grpc_health_v1.NewHealthClient(conn).Watch(t.Context(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call.Recv(); err != nil {
		t.Fatal(err)
	}
	close(gone)
	start := time.Now()
	if _, err := call.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("the call ended with %v, want %v", err, codes.Unavailable)
	}
	if took := time.Since(start); took > 35*time.Second {
		t.Errorf("the call ended after %s", took)
	}
}

type failing struct {
	svcv1.UnimplementedApiServer
	err error
}

func (f *failing) GetAgent(context.Context, *svcv1.GetAgentRequest) (*publicv1.Agent, error) {
	return nil, f.err
}

func (f *failing) GetTemplateBundle(*svcv1.GetTemplateBundleRequest, grpc.ServerStreamingServer[svcv1.TemplateBundleChunk]) error {
	return f.err
}

func TestAnErrorWithoutACodeIsThatTheServiceCannotAnswerNow(t *testing.T) {
	f, s := &failing{}, NewGRPCServer(slog.New(slog.DiscardHandler))
	svcv1.RegisterApiServer(s, f)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ln)
	t.Cleanup(s.Stop)
	cc, err := Dial(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	c := svcv1.NewApiClient(cc)
	for want, err := range map[codes.Code]error{
		codes.Unavailable:      errors.New("no connection to the database"),
		codes.Canceled:         fmt.Errorf("read: %w", context.Canceled),
		codes.DeadlineExceeded: fmt.Errorf("read: %w", context.DeadlineExceeded),
		codes.NotFound:         fmt.Errorf("read: %w", apierror.NotFound("no agent agt_1")),
	} {
		f.err = err
		if _, got := c.GetAgent(t.Context(), &svcv1.GetAgentRequest{}); status.Code(got) != want || !strings.Contains(got.Error(), err.Error()) {
			t.Errorf("a call that fails with %v = %v, want %v", err, got, want)
		}
		stream, got := c.GetTemplateBundle(t.Context(), &svcv1.GetTemplateBundleRequest{})
		if got == nil {
			_, got = stream.Recv()
		}
		if status.Code(got) != want {
			t.Errorf("a stream that fails with %v = %v, want %v", err, got, want)
		}
	}
}
