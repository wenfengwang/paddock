// SPDX-License-Identifier: AGPL-3.0-only

package linkcut

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/server"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	one = "agt_01h455vb4pex5vsknk084sn02q"
	two = "agt_01h455vb4pex5vsknk084sn02r"
)

type gateway struct {
	linkv1.UnimplementedDaemonGatewayServer
	keys signedtoken.Keys
	mu   sync.Mutex
	seen []string
}

func (g *gateway) see(ctx context.Context, format string, args ...any) error {
	claims, err := signedtoken.VerifyIncoming(ctx, g.keys.Verifier, signedtoken.AudienceGateway, time.Now())
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = append(g.seen, claims.Subject+" "+fmt.Sprintf(format, args...))
	return nil
}

func (g *gateway) saw(agentID, what string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Contains(g.seen, agentID+" "+what)
}

func (g *gateway) Connect(s grpc.BidiStreamingServer[linkv1.DaemonFrame, linkv1.GatewayFrame]) error {
	for {
		f, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			err = g.see(s.Context(), "frame %d", f.GetAppend().GetFrame())
		}
		if err == nil {
			err = s.Send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Ack{Ack: &linkv1.Ack{UpToFrame: f.GetAppend().GetFrame()}}})
		}
		if err != nil {
			return err
		}
	}
}

func (g *gateway) PushCommit(s grpc.ClientStreamingServer[linkv1.PushCommitRequest, linkv1.PushCommitResponse]) error {
	first, err := s.Recv()
	size := 0
	for err == nil {
		var part *linkv1.PushCommitRequest
		part, err = s.Recv()
		size += len(part.GetPack())
	}
	if !errors.Is(err, io.EOF) {
		return err
	}
	if err := g.see(s.Context(), "commit %s of %d bytes", first.GetCommit().GetCommit(), size); err != nil {
		return err
	}
	return s.SendAndClose(&linkv1.PushCommitResponse{Live: true})
}

func (g *gateway) GetPacks(r *linkv1.GetPacksRequest, s grpc.ServerStreamingServer[linkv1.PackPart]) error {
	for n := r.GetAfter() + 1; n <= 3; n++ {
		if err := s.Send(&linkv1.PackPart{Number: n, Last: true}); err != nil {
			return err
		}
	}
	return g.see(s.Context(), "packs after %d", r.GetAfter())
}

func (g *gateway) FinishInboxRun(ctx context.Context, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	if r.GetCommit() == "" {
		st, err := status.New(codes.InvalidArgument, "no commit").WithDetails(&errdetails.ErrorInfo{Reason: "commit"})
		if err != nil {
			return nil, err
		}
		return nil, st.Err()
	}
	return &linkv1.FinishInboxRunResponse{Error: "answered " + r.GetCommit()}, g.see(ctx, "run %s", r.GetCommit())
}

type bench struct {
	t       *testing.T
	link    *Link
	addr    string
	gateway *gateway
}

func newBench(t *testing.T) *bench {
	t.Helper()
	key, err := signedtoken.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := signedtoken.ParseKeys(key)
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{t: t, gateway: &gateway{keys: keys}}
	behind, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	linkv1.RegisterDaemonGatewayServer(s, b.gateway)
	go s.Serve(behind)
	t.Cleanup(s.Stop)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if b.link, err = New(behind.Addr().String()); err != nil {
		t.Fatal(err)
	}
	b.addr = ln.Addr().String()
	go b.link.Serve(ln)
	t.Cleanup(func() { b.link.Close() })
	return b
}

type daemon struct {
	linkv1.DaemonGatewayClient
	t   *testing.T
	ctx context.Context
}

func (b *bench) daemon(agentID string) daemon {
	b.t.Helper()
	now := time.Now()
	token, err := b.gateway.keys.Issue(signedtoken.AudienceGateway, agentID, "prj_01h455vb4pex5vsknk084sn02q", now, now.Add(time.Hour))
	if err != nil {
		b.t.Fatal(err)
	}
	conn, err := grpc.NewClient(b.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		b.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(signedtoken.WithBearer(context.Background(), token), time.Minute)
	b.t.Cleanup(func() { cancel(); conn.Close() })
	return daemon{linkv1.NewDaemonGatewayClient(conn), b.t, ctx}
}

func (d daemon) finish(commit string) error {
	r, err := d.FinishInboxRun(d.ctx, &linkv1.FinishInboxRunRequest{Commit: commit})
	if err == nil && r.GetError() != "answered "+commit {
		d.t.Errorf("the answer to %s is %v", commit, r)
	}
	return err
}

func (d daemon) connect() grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame] {
	d.t.Helper()
	s, err := d.Connect(d.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	return s
}

func frame(n uint64) *linkv1.DaemonFrame {
	return &linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Frame: n}}}
}

func run(commit string) func(proto.Message) bool {
	return func(m proto.Message) bool {
		r, ok := m.(*linkv1.FinishInboxRunRequest)
		return ok && r.GetCommit() == commit
	}
}

func answer(m proto.Message) bool {
	_, ok := m.(*linkv1.FinishInboxRunResponse)
	return ok
}

func fired(t *testing.T, r *Rule) {
	t.Helper()
	select {
	case <-r.Fired():
	case <-time.After(time.Minute):
		t.Fatal("the rule did not fire")
	}
}

func gone(t *testing.T, err error) {
	t.Helper()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("%v, want that the link is gone", err)
	}
}

func TestEverythingPasses(t *testing.T) {
	b := newBench(t)
	d := b.daemon(one)
	s := d.connect()
	for n := uint64(1); n <= 100; n++ {
		if err := s.Send(frame(n)); err != nil {
			t.Fatal(err)
		}
	}
	for n := uint64(1); n <= 100; n++ {
		if f, err := s.Recv(); err != nil || f.GetAck().GetUpToFrame() != n {
			t.Fatalf("frame %d: %v %v", n, f, err)
		}
	}
	if err := s.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("the end of the connection: %v", err)
	}

	push, err := d.PushCommit(d.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*linkv1.PushCommitRequest{
		{Part: &linkv1.PushCommitRequest_Commit{Commit: &linkv1.PushCommit{Commit: "63ee660"}}},
		{Part: &linkv1.PushCommitRequest_Pack{Pack: make([]byte, 1<<20)}},
		{Part: &linkv1.PushCommitRequest_Pack{Pack: make([]byte, 5)}},
	} {
		if err := push.Send(r); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := push.CloseAndRecv(); err != nil || !r.GetLive() || !b.gateway.saw(one, "commit 63ee660 of 1048581 bytes") {
		t.Fatalf("the push: %v %v", r, err)
	}

	packs, err := d.GetPacks(d.ctx, &linkv1.GetPacksRequest{After: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{2, 3} {
		if p, err := packs.Recv(); err != nil || p.GetNumber() != n {
			t.Fatalf("pack %d: %v %v", n, p, err)
		}
	}
	if _, err := packs.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("the end of the packs: %v", err)
	}

	if err := d.finish("a"); err != nil {
		t.Fatal(err)
	}
	st := status.Convert(d.finish(""))
	if st.Code() != codes.InvalidArgument || st.Message() != "no commit" || len(st.Details()) != 1 {
		t.Fatalf("a refusal of the gateway's: %v %v", st, st.Details())
	}
	stranger := daemon{d.DaemonGatewayClient, t, context.Background()}
	if err := stranger.finish("a"); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("without a credential: %v", err)
	}
}

func TestACallIsHeldBeforeAndAfterTheGateway(t *testing.T) {
	b := newBench(t)
	d := b.daemon(one)
	before, after := b.link.Hold(one, run("a")), b.link.Hold(one, answer)
	done := make(chan error, 1)
	go func() { done <- d.finish("a") }()
	fired(t, before)
	if err := b.daemon(two).finish("a"); err != nil || !b.gateway.saw(two, "run a") {
		t.Fatalf("another agent waits as well: %v", err)
	}
	if b.gateway.saw(one, "run a") {
		t.Fatal("the gateway saw a call that is held before it")
	}
	select {
	case <-after.Fired():
		t.Fatal("an answer before the call")
	default:
	}
	before.Release()
	fired(t, after)
	if !b.gateway.saw(one, "run a") {
		t.Fatal("the gateway did not see the call whose answer is held")
	}
	select {
	case err := <-done:
		t.Fatalf("the daemon has the answer that is held: %v", err)
	default:
	}
	after.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := d.finish("a"); err != nil {
		t.Fatalf("a rule fires once: %v", err)
	}
}

func TestACallIsLostBeforeOrAfterTheGateway(t *testing.T) {
	b := newBench(t)
	d := b.daemon(one)
	b.link.Lose(one, run("a"))
	gone(t, d.finish("a"))
	if b.gateway.saw(one, "run a") {
		t.Fatal("the gateway saw a call that was lost before it")
	}
	b.link.Lose(one, answer)
	gone(t, d.finish("b"))
	if !b.gateway.saw(one, "run b") {
		t.Fatal("the gateway did not see the call whose answer was lost")
	}
	if err := d.finish("a"); err != nil {
		t.Fatal(err)
	}
}

func TestAHeldFrameHoldsWhatFollowsIt(t *testing.T) {
	b := newBench(t)
	s := b.daemon(one).connect()
	r := b.link.Hold(one, func(m proto.Message) bool {
		f, ok := m.(*linkv1.DaemonFrame)
		return ok && f.GetAppend().GetFrame() == 2
	})
	for n := uint64(1); n <= 3; n++ {
		if err := s.Send(frame(n)); err != nil {
			t.Fatal(err)
		}
	}
	fired(t, r)
	if f, err := s.Recv(); err != nil || f.GetAck().GetUpToFrame() != 1 || b.gateway.saw(one, "frame 2") || b.gateway.saw(one, "frame 3") {
		t.Fatalf("while frame 2 is held: %v %v", f, err)
	}
	r.Release()
	for n := uint64(2); n <= 3; n++ {
		if f, err := s.Recv(); err != nil || f.GetAck().GetUpToFrame() != n {
			t.Fatalf("frame %d: %v %v", n, f, err)
		}
	}
}

func TestALostFrameTakesTheConnectionWithIt(t *testing.T) {
	b := newBench(t)
	d := b.daemon(one)
	s := d.connect()
	b.link.Lose(one, func(m proto.Message) bool {
		f, ok := m.(*linkv1.GatewayFrame)
		return ok && f.GetAck().GetUpToFrame() == 1
	})
	if err := s.Send(frame(1)); err != nil {
		t.Fatal(err)
	}
	_, err := s.Recv()
	gone(t, err)
	if !b.gateway.saw(one, "frame 1") {
		t.Fatal("the gateway did not see the frame whose answer was lost")
	}
	s = d.connect()
	if err := s.Send(frame(1)); err != nil {
		t.Fatal(err)
	}
	if f, err := s.Recv(); err != nil || f.GetAck().GetUpToFrame() != 1 {
		t.Fatalf("on a new connection: %v %v", f, err)
	}
}

func TestADelayEnds(t *testing.T) {
	b := newBench(t)
	r := b.link.Delay(one, 300*time.Millisecond, run("a"))
	start := time.Now()
	if err := b.daemon(one).finish("a"); err != nil || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	fired(t, r)
}

func TestAReleasedRuleNeverFires(t *testing.T) {
	b := newBench(t)
	b.link.Hold(one, run("a")).Release()
	if err := b.daemon(one).finish("a"); err != nil {
		t.Fatal(err)
	}
}

func TestTheLinkIsGoneForAWhile(t *testing.T) {
	b := newBench(t)
	d := b.daemon(one)
	s := d.connect()
	if err := s.Send(frame(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Recv(); err != nil {
		t.Fatal(err)
	}
	held := b.link.Hold(one, answer)
	done := make(chan error, 1)
	go func() { done <- d.finish("a") }()
	fired(t, held)

	const while = 500 * time.Millisecond
	start := time.Now()
	b.link.Cut(one, while)
	_, err := s.Recv()
	gone(t, err)
	gone(t, <-done)
	gone(t, d.finish("b"))
	if err := b.daemon(two).finish("b"); err != nil {
		t.Fatalf("another agent has no link either: %v", err)
	}
	for d.finish("c") != nil {
		if time.Since(start) > time.Minute {
			t.Fatal("the link did not come back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e := time.Since(start); e < while || b.gateway.saw(one, "run b") {
		t.Fatalf("the link was back after %v", e)
	}
}
