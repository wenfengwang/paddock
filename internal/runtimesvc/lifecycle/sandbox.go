// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"path"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

type SandboxServices interface {
	Conn(ctx context.Context, sandboxID string) (grpc.ClientConnInterface, error)
}

// connections has one gRPC connection for each sandbox. It is made at the first call, with the provider as it is
// configured then, and closes when nothing has used it for a while.
type connections struct {
	s *Service

	mu   sync.Mutex
	open map[string]*grpc.ClientConn
}

const connectionIdle = 15 * time.Minute

func (c *connections) Conn(ctx context.Context, sandboxID string) (grpc.ClientConnInterface, error) {
	c.mu.Lock()
	have := c.open[sandboxID]
	c.mu.Unlock()
	if have != nil {
		return have, nil
	}
	found, err := c.s.store.list(ctx, `WHERE record ->> 'sandboxId' = $1`, sandboxID)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("lifecycle: no agent has the sandbox %s", sandboxID)
	}
	r := found[0]
	spec, err := c.s.spec(ctx, r.AgentID)
	if err != nil {
		return nil, err
	}
	made, err := grpc.NewClient("passthrough:///"+sandboxID, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithIdleTimeout(connectionIdle),
		grpc.WithPerRPCCredentials(bearer{s: c.s, agentID: r.AgentID, project: spec.GetProjectId()}),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			p, err := c.s.openInstance(ctx, r.Provider, r.Kind)
			if err != nil {
				return nil, err
			}
			conn, err := p.Connect(ctx, sandboxID)
			if err != nil {
				p.Close()
				return nil, err
			}
			return providerConn{Conn: conn, provider: p}, nil
		}))
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if have := c.open[sandboxID]; have != nil {
		made.Close()
		return have, nil
	}
	c.open[sandboxID] = made
	return made, nil
}

type providerConn struct {
	net.Conn
	provider sandbox.Provider
}

func (c providerConn) Close() error {
	defer c.provider.Close()
	return c.Conn.Close()
}

// close closes the connection to a sandbox, or every one with "".
func (c *connections) close(sandboxID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.open {
		if sandboxID == "" || id == sandboxID {
			conn.Close()
			delete(c.open, id)
		}
	}
}

type bearer struct {
	s                *Service
	agentID, project string
}

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := b.s.token(signedtoken.AudienceSandbox, b.agentID, b.project)
	return map[string]string{"authorization": "Bearer " + token}, err
}

func (bearer) RequireTransportSecurity() bool { return false }

func (s *Service) sandboxConn(ctx context.Context, sandboxID string) (grpc.ClientConnInterface, error) {
	conn, err := s.opts.Sandboxes.Conn(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("lifecycle: reach the sandbox service of %s: %w", sandboxID, err)
	}
	return conn, nil
}

type WakeFailedError struct {
	Message string
	RetryAt time.Time
}

func (e *WakeFailedError) Error() string { return e.Message }

type RunRefusedError struct{ Reason string }

func (e *RunRefusedError) Error() string { return e.Reason }

func (s *Service) awaitAwake(ctx context.Context, agentID, trigger string) (string, error) {
	r, err := s.store.get(ctx, agentID)
	if err != nil {
		return "", err
	}
	if r == nil || !r.ready() {
		if err := s.Wake(ctx, agentID, trigger, ""); err != nil {
			return "", err
		}
	}
	return s.awaitReady(ctx, agentID)
}

func (s *Service) awaitReady(ctx context.Context, agentID string) (id string, err error) {
	deadline := s.now().Add(s.t.FileWait)
	err = s.await(ctx, agentID, func(r *Record) (bool, error) {
		if err := r.exists(); err != nil {
			return false, err
		}
		now := s.now()
		switch {
		case r.ready():
			id = r.SandboxID
			return s.hold(ctx, r)
		case s.stopping.Err() != nil:
			return false, ErrStopping
		case r.Op == nil && r.Held == HeldRefused:
			return false, &RunRefusedError{Reason: r.Problem}
		case r.Op == nil && r.Missing == nil && r.Failures > 0 && !r.halfStarted() && (r.Blocked || r.At.After(now)):
			return false, &WakeFailedError{Message: cmp.Or(r.Problem, "the sandbox did not wake"), RetryAt: r.At}
		case now.After(deadline):
			return false, ErrFileWait
		}
		return false, nil
	})
	return id, err
}

// hold keeps an agent awake while a request is on its way to the sandbox, which cannot say yet that it is busy.
func (s *Service) hold(ctx context.Context, r *Record) (bool, error) {
	if r.UsedUntil.Sub(s.now()) > useTime/2 {
		return true, nil
	}
	r, err := s.store.update(ctx, r.AgentID, "", func(r, _ *Record) error {
		if !r.ready() {
			return errUnchanged
		}
		r.UsedUntil = s.now().Add(useTime)
		return nil
	})
	return err == nil && r.ready(), err
}

func (s *Service) open(ctx context.Context, agentID, trigger string, desc *grpc.StreamDesc,
	first proto.Message) (grpc.ClientStream, error) {
	id, err := s.awaitAwake(ctx, agentID, trigger)
	if err != nil {
		return nil, err
	}
	conn, err := s.sandboxConn(ctx, id)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(s.t.FileWait)
	probe := time.AfterFunc(s.t.ServiceProbe, func() { s.probe(agentID, "sandbox service") })
	defer probe.Stop()
	for {
		sctx, cancel := context.WithCancel(ctx)
		late := time.AfterFunc(time.Until(deadline), cancel)
		atStop := context.AfterFunc(s.stopping, cancel)
		stream, err := s.tryStream(sctx, agentID, id, conn, desc, first)
		stopping, timedOut := !atStop(), !late.Stop()
		if err == nil && !timedOut && !stopping {
			return cancelStream{ClientStream: stream, cancel: cancel, unary: !desc.ServerStreams && !desc.ClientStreams}, nil
		}
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case stopping:
			return nil, ErrStopping
		case timedOut || !time.Now().Before(deadline):
			return nil, ErrFileWait
		case status.Code(err) != codes.Unavailable:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.t.FilePoll):
		}
	}
}

type cancelStream struct {
	grpc.ClientStream
	cancel context.CancelFunc
	unary  bool
}

func (c cancelStream) RecvMsg(m any) error {
	err := c.ClientStream.RecvMsg(m)
	if err != nil || c.unary {
		c.cancel()
	}
	return err
}

func (s *Service) tryStream(ctx context.Context, agentID, sandboxID string, conn grpc.ClientConnInterface,
	desc *grpc.StreamDesc, first proto.Message) (grpc.ClientStream, error) {
	method := "/" + svcv1.Runtime_ServiceDesc.ServiceName + "/" + desc.StreamName
	stream, err := conn.NewStream(ctx, desc, method, grpc.WaitForReady(true))
	if err != nil {
		return nil, err
	}
	// A probe can resume the VM while NewStream waits, before the sandbox is ready.
	if id, err := s.awaitReady(ctx, agentID); err != nil {
		return nil, err
	} else if id != sandboxID {
		return nil, ErrNotAwake
	}
	if err := stream.SendMsg(first); err != nil && err != io.EOF {
		return nil, err
	}
	if !desc.ClientStreams {
		if err := stream.CloseSend(); err != nil {
			return nil, err
		}
	}
	md, err := stream.Header()
	if err != nil {
		return nil, err
	}
	if md == nil {
		if err := stream.RecvMsg(&emptypb.Empty{}); err != nil && err != io.EOF {
			return nil, err
		}
	}
	return stream, nil
}

func (s *Service) call(ctx context.Context, agentID, trigger, method string, in, out proto.Message) error {
	cs, err := s.open(ctx, agentID, trigger, &grpc.StreamDesc{StreamName: path.Base(method)}, in)
	if err != nil {
		return err
	}
	return cs.RecvMsg(out)
}

func (s *Service) awakeClient(ctx context.Context, agentID string) (svcv1.RuntimeClient, error) {
	r, err := s.store.get(ctx, agentID)
	if err == nil && r != nil {
		err = r.exists()
	}
	if err != nil {
		return nil, err
	}
	if r == nil || !r.ready() {
		return nil, status.Error(codes.Unavailable, "lifecycle: the sandbox is not awake")
	}
	conn, err := s.sandboxConn(ctx, r.SandboxID)
	if err != nil {
		return nil, err
	}
	return svcv1.NewRuntimeClient(conn), nil
}

func (s *Service) Watch(ctx context.Context, in *svcv1.WatchRequest, ready func() error,
	send func(*svcv1.WatchFrame) error) error {
	for {
		r, err := s.store.get(ctx, in.GetAgentId())
		if err == nil && r != nil {
			err = r.exists()
		}
		if err != nil {
			return err
		}
		wctx, cancel := context.WithCancel(ctx)
		var stream svcv1.Runtime_WatchClient
		if r != nil && r.ready() {
			stream, err = s.openWatch(wctx, r.SandboxID, in)
		}
		if err == nil && ready != nil {
			err, ready = ready(), nil
		}
		if err == nil && stream != nil {
			err = watchError(ctx, pumpWatch(stream, send))
		}
		cancel()
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.t.FilePoll):
		}
	}
}

func (s *Service) openWatch(ctx context.Context, sandboxID string,
	in *svcv1.WatchRequest) (svcv1.Runtime_WatchClient, error) {
	conn, err := s.opts.Sandboxes.Conn(ctx, sandboxID)
	if err != nil {
		s.log.Debug("lifecycle: watch", "agent_id", in.GetAgentId(), "error", err)
		return nil, nil
	}
	stream, err := svcv1.NewRuntimeClient(conn).Watch(ctx, in)
	if err == nil {
		var md metadata.MD
		if md, err = stream.Header(); err == nil && md == nil {
			if err = stream.RecvMsg(&svcv1.WatchFrame{}); err == nil || err == io.EOF {
				err = status.Error(codes.Unavailable, "lifecycle: the watch ended before it started")
			}
		}
	}
	if err != nil {
		return nil, watchError(ctx, err)
	}
	return stream, nil
}

func pumpWatch(stream svcv1.Runtime_WatchClient, send func(*svcv1.WatchFrame) error) error {
	first := true
	for {
		f, err := stream.Recv()
		if err != nil {
			return err
		}
		if first && f.GetResync() == nil {
			if err := send(&svcv1.WatchFrame{Frame: &svcv1.WatchFrame_Resync{Resync: &svcv1.WatchResync{}}}); err != nil {
				return err
			}
		}
		first = false
		if err := send(f); err != nil {
			return err
		}
	}
}

func watchError(ctx context.Context, err error) error {
	switch c := status.Code(err); {
	case ctx.Err() != nil, c == codes.Unavailable, c == codes.Canceled:
		return nil
	}
	return err
}
