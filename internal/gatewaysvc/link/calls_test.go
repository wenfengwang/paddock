// SPDX-License-Identifier: AGPL-3.0-only

package link_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type directory struct {
	agent  string
	commit *linkv1.PushCommit
	pack   []byte
	err    error

	mu        sync.Mutex
	live      *linkv1.AgentLive
	isolation string // of the transaction that read it last
	followed  chan string
}

// FollowTemplate says in followed whose template it follows, and "" once it stops.
func (d *directory) FollowTemplate(ctx context.Context, agentID string) {
	if d.followed == nil {
		return
	}
	d.followed <- agentID
	<-ctx.Done()
	d.followed <- ""
}

func (d *directory) set(live *linkv1.AgentLive) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live = live
}

func (d *directory) Live(ctx context.Context, q projection.Querier, _ string) (*linkv1.AgentLive, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return proto.CloneOf(d.live), q.QueryRow(ctx, "SHOW transaction_isolation").Scan(&d.isolation)
}

func (d *directory) Push(_ context.Context, agentID string, c *linkv1.PushCommit, pack io.Reader) (*linkv1.PushCommitResponse, error) {
	b, err := io.ReadAll(pack)
	if err != nil {
		return nil, err
	}
	d.agent, d.commit, d.pack = agentID, c, b
	return &linkv1.PushCommitResponse{Live: true, Lines: []string{"AGENTS.md"}}, d.err
}

func (d *directory) Packs(_ context.Context, agentID string, after int64, send func(*linkv1.PackPart) error) error {
	d.agent = agentID
	if err := send(&linkv1.PackPart{Number: after + 1, Data: []byte("a")}); err != nil {
		return err
	}
	return send(&linkv1.PackPart{Number: after + 1, Data: []byte("b"), Last: true})
}

func (d *directory) ReportVersion(_ context.Context, agentID string, _ *linkv1.ReportVersionRequest) error {
	d.agent = agentID
	return d.err
}

func push(t *testing.T, c linkv1.DaemonGatewayClient, parts ...*linkv1.PushCommitRequest) (*linkv1.PushCommitResponse, error) {
	t.Helper()
	stream, err := c.PushCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range parts {
		if err := stream.Send(p); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	return stream.CloseAndRecv()
}

func named(commit string) *linkv1.PushCommitRequest {
	return &linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Commit{Commit: &linkv1.PushCommit{Commit: commit}}}
}

func packed(b string) *linkv1.PushCommitRequest {
	return &linkv1.PushCommitRequest{Part: &linkv1.PushCommitRequest_Pack{Pack: []byte(b)}}
}

func TestCallsNameTheAgentByItsCredential(t *testing.T) {
	e := newEnv(t)
	dir := &directory{}
	denied := status.Error(codes.Unauthenticated, "no credential")
	var identity error
	e.gatewayWith("gw-1", func(o *link.Options) {
		o.Directory = dir
		o.Identify = func(context.Context) (string, error) { return "agt_1", identity }
	})
	c := linkv1.NewDaemonGatewayClient(e.conn("gw-1"))

	r, err := push(t, c, named("63ee660"), packed("PA"), packed(""), packed("CK"))
	if err != nil || !r.GetLive() || dir.agent != "agt_1" || dir.commit.GetCommit() != "63ee660" || !bytes.Equal(dir.pack, []byte("PACK")) {
		t.Fatalf("push = %v, %v; the directory got %q %v %q", r, err, dir.agent, dir.commit, dir.pack)
	}
	for name, parts := range map[string][]*linkv1.PushCommitRequest{
		"no commit":     {packed("PACK")},
		"second commit": {named("63ee660"), packed("PA"), named("d133041")},
	} {
		if _, err := push(t, c, parts...); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}

	packs, err := c.GetPacks(e.ctx, &linkv1.GetPacksRequest{After: 4})
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	for {
		p, err := packs.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || p.GetNumber() != 5 {
			t.Fatalf("pack part %v, %v", p, err)
		}
		got = append(got, p.GetData()...)
	}
	if string(got) != "ab" {
		t.Fatalf("packs = %q", got)
	}

	dir.err = errors.New("the database is down")
	if _, err := c.ReportVersion(e.ctx, &linkv1.ReportVersionRequest{}); status.Code(err) != codes.Unavailable {
		t.Errorf("a failing directory = %v, want Unavailable", err)
	}
	identity = denied
	dir.agent = "nobody"
	for name, call := range map[string]func() error{
		"ReportVersion": func() error {
			_, err := c.ReportVersion(e.ctx, &linkv1.ReportVersionRequest{})
			return err
		},
		"PushCommit": func() error {
			_, err := push(t, c, named("63ee660"))
			return err
		},
		"GetPacks": func() error {
			packs, err := c.GetPacks(e.ctx, &linkv1.GetPacksRequest{})
			if err == nil {
				_, err = packs.Recv()
			}
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.Unauthenticated || dir.agent != "nobody" {
			t.Errorf("%s without a credential = %v, and the directory saw %q", name, err, dir.agent)
		}
	}
}
