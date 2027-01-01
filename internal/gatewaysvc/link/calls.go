// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const PackPartSize = 1 << 20

type Directory interface {
	Push(ctx context.Context, agentID string, c *linkv1.PushCommit, pack io.Reader) (*linkv1.PushCommitResponse, error)
	Packs(ctx context.Context, agentID string, after int64, send func(*linkv1.PackPart) error) error
	ReportVersion(ctx context.Context, agentID string, r *linkv1.ReportVersionRequest) error
	// Live reads in q what AgentLive says of the agent. It is called inside
	// the append of a Hello.
	Live(ctx context.Context, q projection.Querier, agentID string) (*linkv1.AgentLive, error)
	// FollowTemplate looks for new versions of the agent's template until ctx
	// ends.
	FollowTemplate(ctx context.Context, agentID string)
}

type Inbox interface {
	RunLimits() *linkv1.RunLimits
	// Connected takes in, within the Hello's transaction, which runs the daemon still has and whether its sandbox lost what it had loaded.
	Connected(ctx context.Context, tx pgx.Tx, agentID string, runs []*linkv1.InboxRunRef, fresh bool) error
	// Serve sends the daemon its events and the state of the entries until ctx ends. heard is when a link of the agent was last heard.
	Serve(ctx context.Context, agentID string, epoch int64, heard time.Time, send func(*linkv1.GatewayFrame) bool) error
	ReportEntries(ctx context.Context, agentID string, r *linkv1.ReportInboxEntriesRequest) error
	FinishRun(ctx context.Context, agentID string, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error)
	SendToSession(ctx context.Context, agentID string, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error)
	Rerun(ctx context.Context, agentID string, r *linkv1.RerunInboxRequest) (*linkv1.RerunInboxResponse, error)
}

// agent is whose credential a daemon came with.
func (d daemonGateway) agent(ctx context.Context) (string, error) {
	if d.s.opts.Identify == nil {
		return "", status.Error(codes.Unauthenticated, "link: no credential check is configured")
	}
	return d.s.opts.Identify(ctx)
}

func call[Q, R any](ctx context.Context, d daemonGateway, r *Q, do func(ctx context.Context, agentID string, r *Q) (*R, error)) (*R, error) {
	agentID, err := d.agent(ctx)
	if err != nil {
		return nil, err
	}
	return do(ctx, agentID, r)
}

func (d daemonGateway) PushCommit(stream linkv1.DaemonGateway_PushCommitServer) error {
	agentID, err := d.agent(stream.Context())
	if err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	c := first.GetCommit()
	if c.GetCommit() == "" {
		return status.Error(codes.InvalidArgument, "link: the first part of PushCommit must name the commit")
	}
	resp, err := d.s.opts.Directory.Push(stream.Context(), agentID, c, &packReader{stream: stream})
	if err != nil {
		return err
	}
	return stream.SendAndClose(resp)
}

type packReader struct {
	stream linkv1.DaemonGateway_PushCommitServer
	rest   []byte
}

func (r *packReader) Read(p []byte) (int, error) {
	for len(r.rest) == 0 {
		m, err := r.stream.Recv()
		if err != nil {
			return 0, err
		}
		if m.GetCommit() != nil {
			return 0, status.Error(codes.InvalidArgument, "link: only the first part of PushCommit names the commit")
		}
		r.rest = m.GetPack()
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

func (d daemonGateway) GetPacks(r *linkv1.GetPacksRequest, stream linkv1.DaemonGateway_GetPacksServer) error {
	agentID, err := d.agent(stream.Context())
	if err != nil {
		return err
	}
	return d.s.opts.Directory.Packs(stream.Context(), agentID, r.GetAfter(), stream.Send)
}

func (d daemonGateway) ReportVersion(ctx context.Context, r *linkv1.ReportVersionRequest) (*linkv1.ReportVersionResponse, error) {
	return call(ctx, d, r, func(ctx context.Context, agentID string, r *linkv1.ReportVersionRequest) (*linkv1.ReportVersionResponse, error) {
		return &linkv1.ReportVersionResponse{}, d.s.opts.Directory.ReportVersion(ctx, agentID, r)
	})
}

func (d daemonGateway) ReportInboxEntries(ctx context.Context, r *linkv1.ReportInboxEntriesRequest) (*linkv1.ReportInboxEntriesResponse, error) {
	return call(ctx, d, r, func(ctx context.Context, agentID string, r *linkv1.ReportInboxEntriesRequest) (*linkv1.ReportInboxEntriesResponse, error) {
		return &linkv1.ReportInboxEntriesResponse{}, d.s.opts.Inbox.ReportEntries(ctx, agentID, r)
	})
}

func (d daemonGateway) FinishInboxRun(ctx context.Context, r *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
	return call(ctx, d, r, d.s.opts.Inbox.FinishRun)
}

func (d daemonGateway) SendToSession(ctx context.Context, r *linkv1.SendToSessionRequest) (*linkv1.SendToSessionResponse, error) {
	return call(ctx, d, r, d.s.opts.Inbox.SendToSession)
}

func (d daemonGateway) RerunInbox(ctx context.Context, r *linkv1.RerunInboxRequest) (*linkv1.RerunInboxResponse, error) {
	return call(ctx, d, r, d.s.opts.Inbox.Rerun)
}
