// SPDX-License-Identifier: AGPL-3.0-only

package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
)

// MaxMessage is the largest gRPC message, between the services and on the link to a daemon.
const MaxMessage = 8 << 20

func NewGRPCServer(log *slog.Logger, opts ...grpc.ServerOption) *grpc.Server {
	base := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxMessage),
		grpc.MaxSendMsgSize(MaxMessage),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 20 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			start := time.Now()
			resp, err := h(ctx, req)
			err = coded(err)
			logCall(ctx, log, info.FullMethod, start, err)
			return resp, err
		}),
		grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			start := time.Now()
			err := coded(h(srv, ss))
			logCall(ss.Context(), log, info.FullMethod, start, err)
			return err
		}),
	}
	s := grpc.NewServer(append(base, opts...)...)
	grpc_health_v1.RegisterHealthServer(s, health.NewServer())
	return s
}

// coded is what a caller gets of an error that has no code of its own: the service cannot answer now.
func coded(err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if ended := status.FromContextError(err); ended.Code() != codes.Unknown {
		return ended.Err()
	}
	return status.Error(codes.Unavailable, err.Error())
}

func logCall(ctx context.Context, log *slog.Logger, method string, start time.Time, err error) {
	if method == "/grpc.health.v1.Health/Check" && err == nil {
		return
	}
	attrs := []any{"method", method, "duration_ms", time.Since(start).Milliseconds()}
	if err != nil {
		log.WarnContext(ctx, "grpc call failed", append(attrs, "error", err.Error())...)
		return
	}
	log.InfoContext(ctx, "grpc call", attrs...)
}

// Dial connects to a service of the deployment. A call to one whose machine has vanished ends within 30 seconds.
func Dial(addr string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr, append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time: 20 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true,
		}),
		grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: 5 * time.Second, Backoff: backoff.Config{
			BaseDelay: 100 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 2 * time.Second,
		}}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxMessage), grpc.MaxCallSendMsgSize(MaxMessage)))...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	return conn, nil
}

// ErrStopping is why the context of UntilStop ends when the server stops.
var ErrStopping = status.Error(codes.Unavailable, "the server is stopping")

type stopKey struct{}

// WithStop tells UntilStop below ctx when the server begins to stop: when stop ends.
func WithStop(ctx, stop context.Context) context.Context {
	return context.WithValue(ctx, stopKey{}, stop)
}

// Stoppable is WithStop for the calls of a gRPC server.
func Stoppable(stop context.Context) grpc.ServerOption {
	return grpc.InTapHandle(func(ctx context.Context, _ *tap.Info) (context.Context, error) {
		return WithStop(ctx, stop), nil
	})
}

// UntilStop is the context of a stream that has no end of its own. A server that stops waits for every other request.
func UntilStop(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	release := func() bool { return true }
	if stop, ok := ctx.Value(stopKey{}).(context.Context); ok {
		release = context.AfterFunc(stop, func() { cancel(ErrStopping) })
	}
	return ctx, func() {
		release()
		cancel(nil)
	}
}
