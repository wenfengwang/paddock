// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/jackc/pgx/v5"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	platform "github.com/wenfengwang/paddock/internal/platform/server"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

func (s *Service) Register(g grpc.ServiceRegistrar) {
	svcv1.RegisterRuntimeServer(g, server{s: s})
}

type server struct {
	svcv1.UnimplementedRuntimeServer
	s *Service
}

const reasonBusy = "busy"

func grpcError(err error) error {
	if err == nil {
		return nil
	}
	if st, ok := status.FromError(err); ok {
		return st.Err()
	}
	if refused, ok := errors.AsType[*sandbox.Refused](err); ok {
		return status.Error(codes.InvalidArgument, refused.Reason)
	}
	if notRun, ok := errors.AsType[*RunRefusedError](err); ok {
		return detailed(codes.FailedPrecondition, notRun.Reason, &errdetails.ErrorInfo{Reason: sandboxerr.ReasonRefused})
	}
	if failed, ok := errors.AsType[*WakeFailedError](err); ok {
		info := &errdetails.ErrorInfo{Reason: sandboxerr.ReasonWakeFailed}
		if !failed.RetryAt.IsZero() {
			info.Metadata = map[string]string{sandboxerr.RetryAtKey: corejson.FormatTime(failed.RetryAt)}
		}
		return detailed(codes.Unavailable, failed.Message, info)
	}
	switch {
	case errors.Is(err, ErrBusy):
		return detailed(codes.Unavailable, err.Error(), &errdetails.ErrorInfo{Reason: reasonBusy})
	case errors.Is(err, ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrNotFound), errors.Is(err, sandbox.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, ErrLost), errors.Is(err, ErrNotLost), errors.Is(err, ErrNotAwake):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return err
}

func detailed(code codes.Code, message string, detail protoadapt.MessageV1) error {
	st, err := status.New(code, message).WithDetails(detail)
	if err != nil {
		return status.Error(code, message)
	}
	return st.Err()
}

func (g server) GetSandboxStates(ctx context.Context, r *svcv1.GetSandboxStatesRequest) (*svcv1.GetSandboxStatesResponse, error) {
	out := &svcv1.GetSandboxStatesResponse{States: map[string]string{}, Providers: map[string]string{}}
	rows, err := g.s.store.pool.Query(ctx, `SELECT agent_id, coalesce(record ->> 'state', $2), coalesce(record ->> 'provider', '')
FROM runtime_sandboxes WHERE agent_id = ANY($1) AND NOT record ? 'deleted'`, r.GetAgentIds(), Sleeping)
	if err == nil {
		var id, state, provider string
		_, err = pgx.ForEachRow(rows, []any{&id, &state, &provider}, func() error {
			out.States[id], out.Providers[id] = state, provider
			return nil
		})
	}
	return out, grpcError(err)
}

func (g server) ListAwakeSandboxes(ctx context.Context, _ *svcv1.ListAwakeSandboxesRequest) (*svcv1.ListAwakeSandboxesResponse, error) {
	out := &svcv1.ListAwakeSandboxesResponse{}
	awake, err := g.s.readable(ctx, `WHERE record ? 'ready' AND record ->> 'state' = $1
AND NOT record ?| '{stopping,deleted}' ORDER BY agent_id`, Awake)
	for _, a := range awake {
		sb := &svcv1.AwakeSandbox{AgentId: a.AgentID}
		if !a.StartedAt.IsZero() {
			sb.StartedAt = timestamppb.New(a.StartedAt)
		}
		out.Sandboxes = append(out.Sandboxes, sb)
	}
	return out, grpcError(err)
}

func (g server) GetDeploymentInstances(context.Context, *svcv1.GetDeploymentInstancesRequest) (*svcv1.GetDeploymentInstancesResponse, error) {
	return &svcv1.GetDeploymentInstancesResponse{Instances: g.s.opts.Instances}, nil
}

func (g server) GetReservedHosts(ctx context.Context, r *svcv1.GetReservedHostsRequest) (*svcv1.GetReservedHostsResponse, error) {
	return &svcv1.GetReservedHostsResponse{Hosts: g.s.ReservedHosts()}, nil
}

func (g server) GetSandboxWelcome(ctx context.Context, r *svcv1.GetSandboxWelcomeRequest) (*svcv1.GetSandboxWelcomeResponse, error) {
	u, resumes, err := g.s.SandboxWelcome(ctx, r.GetAgentId())
	return &svcv1.GetSandboxWelcomeResponse{ModelBaseUrl: u, Resumes: uint64(resumes)}, grpcError(err)
}

func (g server) SetSandboxSecrets(ctx context.Context, r *svcv1.SetSandboxSecretsRequest) (*svcv1.SetSandboxSecretsResponse, error) {
	return &svcv1.SetSandboxSecretsResponse{}, grpcError(g.s.SetSecrets(ctx, r.GetAgentId()))
}

func (g server) GetProviderSandboxes(ctx context.Context, r *svcv1.GetProviderSandboxesRequest) (*svcv1.GetProviderSandboxesResponse, error) {
	out, providers := &svcv1.GetProviderSandboxesResponse{}, r.GetSandboxProviders()
	if len(providers) == 0 || slices.Contains(providers, "") {
		return nil, grpcError(fmt.Errorf("%w: sandbox_providers %q", ErrInvalid, providers))
	}
	on, err := g.s.store.list(ctx, `WHERE record ->> 'provider' = ANY($1) ORDER BY record ->> 'provider', agent_id`, providers)
	for _, o := range on {
		sb := &svcv1.ProviderSandbox{SandboxProvider: o.Provider, AgentId: o.AgentID, Deleting: o.Deleted}
		if o.Deleted && o.Problem != "" {
			sb.DeleteError = &o.Problem
		}
		out.Sandboxes = append(out.Sandboxes, sb)
	}
	return out, grpcError(err)
}

func (g server) SandboxProviderChanged(ctx context.Context, r *svcv1.SandboxProviderChangedRequest) (*svcv1.SandboxProviderChangedResponse, error) {
	return &svcv1.SandboxProviderChangedResponse{}, grpcError(g.s.ProviderChanged(ctx, r.GetSandboxProvider()))
}

func (g server) CheckSandboxProvider(ctx context.Context, r *svcv1.CheckSandboxProviderRequest) (*svcv1.CheckSandboxProviderResponse, error) {
	err := g.s.opts.Check(ctx, r.GetKind(), r.GetConfig())
	if refused, ok := errors.AsType[*sandbox.Refused](err); ok {
		return nil, detailed(codes.InvalidArgument, refused.Reason, &errdetails.BadRequest{
			FieldViolations: []*errdetails.BadRequest_FieldViolation{{Field: refused.Field, Description: refused.Reason}}})
	}
	return &svcv1.CheckSandboxProviderResponse{}, grpcError(err)
}

func (g server) Wake(ctx context.Context, r *svcv1.WakeRequest) (*svcv1.WakeResponse, error) {
	err := g.s.askWake(ctx, r.GetAgentId(), r.GetTrigger(), r.GetCause(), r.GetRetry())
	return &svcv1.WakeResponse{}, grpcError(err)
}

func (g server) Sleep(ctx context.Context, r *svcv1.SleepRequest) (*svcv1.SleepResponse, error) {
	return &svcv1.SleepResponse{}, grpcError(g.s.Sleep(ctx, r.GetAgentId()))
}

func (g server) Reboot(ctx context.Context, r *svcv1.RebootRequest) (*svcv1.RebootResponse, error) {
	return &svcv1.RebootResponse{}, grpcError(g.s.Reboot(ctx, r.GetAgentId(), r.GetReason()))
}

func (g server) ProbeSandbox(ctx context.Context, r *svcv1.ProbeSandboxRequest) (*svcv1.ProbeSandboxResponse, error) {
	g.s.probe(r.GetAgentId(), "daemon")
	return &svcv1.ProbeSandboxResponse{}, nil
}

func (g server) ForkAgent(ctx context.Context, r *svcv1.ForkAgentRequest) (*svcv1.ForkAgentResponse, error) {
	err := g.s.ForkAgent(ctx, r.GetSourceAgentId(), r.GetAgentId(), r.GetClaimToken(), r.GetStopEventId())
	return &svcv1.ForkAgentResponse{}, grpcError(err)
}

func (g server) RecreateSandbox(ctx context.Context, r *svcv1.RecreateSandboxRequest) (*svcv1.RecreateSandboxResponse, error) {
	err := g.s.RecreateSandbox(ctx, r.GetAgentId(), r.GetEventId(), r.GetRequester())
	return &svcv1.RecreateSandboxResponse{}, grpcError(err)
}

func (g server) DeleteSandbox(ctx context.Context, r *svcv1.DeleteSandboxRequest) (*svcv1.DeleteSandboxResponse, error) {
	return &svcv1.DeleteSandboxResponse{}, grpcError(g.s.DeleteSandbox(ctx, r.GetAgentId()))
}

func (g server) ListEntries(ctx context.Context, r *svcv1.ListEntriesRequest) (*svcv1.ListEntriesResponse, error) {
	out := &svcv1.ListEntriesResponse{}
	return out, grpcError(g.s.call(ctx, r.GetAgentId(), TriggerFile, svcv1.Runtime_ListEntries_FullMethodName, r, out))
}

func (g server) ReadFile(r *svcv1.ReadFileRequest, stream svcv1.Runtime_ReadFileServer) error {
	cs, err := g.s.open(stream.Context(), r.GetAgentId(), TriggerFile, &svcv1.Runtime_ServiceDesc.Streams[0], r)
	if err != nil {
		return grpcError(err)
	}
	return grpcError(relay(cs, stream.Send))
}

func (g server) WriteFile(stream svcv1.Runtime_WriteFileServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	h := first.GetHeader()
	if h == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the header")
	}
	cs, err := g.s.open(stream.Context(), h.GetAgentId(), TriggerFile, &svcv1.Runtime_ServiceDesc.Streams[1], first)
	if err != nil {
		return grpcError(err)
	}
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err := cs.SendMsg(m); err != nil {
			break
		}
	}
	if err := cs.CloseSend(); err != nil {
		return grpcError(err)
	}
	out := &svcv1.WriteFileResponse{}
	if err := cs.RecvMsg(out); err != nil {
		return grpcError(err)
	}
	return stream.SendAndClose(out)
}

func (g server) DeletePath(ctx context.Context, r *svcv1.DeletePathRequest) (*svcv1.DeletePathResponse, error) {
	out := &svcv1.DeletePathResponse{}
	return out, grpcError(g.s.call(ctx, r.GetAgentId(), TriggerFile, svcv1.Runtime_DeletePath_FullMethodName, r, out))
}

func (g server) Exec(r *svcv1.ExecRequest, stream svcv1.Runtime_ExecServer) error {
	cs, err := g.s.open(stream.Context(), r.GetAgentId(), TriggerExec, &svcv1.Runtime_ServiceDesc.Streams[2], r)
	if err != nil {
		return grpcError(err)
	}
	_ = stream.SendHeader(metadata.MD{})
	return grpcError(relay(cs, stream.Send))
}

func (g server) OpenPty(ctx context.Context, r *svcv1.OpenPtyRequest) (*svcv1.Pty, error) {
	out := &svcv1.Pty{}
	return out, grpcError(g.s.call(ctx, r.GetAgentId(), TriggerPty, svcv1.Runtime_OpenPty_FullMethodName, r, out))
}

func (g server) ClosePty(ctx context.Context, r *svcv1.ClosePtyRequest) (*svcv1.ClosePtyResponse, error) {
	out := &svcv1.ClosePtyResponse{}
	return out, grpcError(g.s.call(ctx, r.GetAgentId(), TriggerPty, svcv1.Runtime_ClosePty_FullMethodName, r, out))
}

func (g server) ListPtys(ctx context.Context, r *svcv1.ListPtysRequest) (*svcv1.ListPtysResponse, error) {
	c, err := g.s.awakeClient(ctx, r.GetAgentId())
	if err != nil {
		return nil, grpcError(err)
	}
	out, err := c.ListPtys(ctx, r)
	return out, grpcError(err)
}

func (g server) GetPty(ctx context.Context, r *svcv1.GetPtyRequest) (*svcv1.Pty, error) {
	c, err := g.s.awakeClient(ctx, r.GetAgentId())
	if err != nil {
		return nil, grpcError(err)
	}
	out, err := c.GetPty(ctx, r)
	return out, grpcError(err)
}

func (g server) AttachPty(stream svcv1.Runtime_AttachPtyServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	a := first.GetAttach()
	if a == nil {
		return status.Error(codes.InvalidArgument, "the first message must be the attach")
	}
	ctx, cancel := platform.UntilStop(stream.Context())
	defer cancel()
	cs, err := g.s.open(ctx, a.GetAgentId(), TriggerPty, &svcv1.Runtime_ServiceDesc.Streams[3], first)
	if err != nil {
		return grpcError(err)
	}
	_ = stream.SendHeader(metadata.MD{})
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = cs.CloseSend()
				} else {
					cancel()
				}
				return
			}
			if cs.SendMsg(m) != nil {
				return
			}
		}
	}()
	return grpcError(relay(cs, stream.Send))
}

func (g server) Watch(r *svcv1.WatchRequest, stream svcv1.Runtime_WatchServer) error {
	ctx, cancel := platform.UntilStop(stream.Context())
	defer cancel()
	return grpcError(g.s.Watch(ctx, r, func() error { return stream.SendHeader(metadata.MD{}) }, stream.Send))
}

func relay[T any, P interface {
	*T
	proto.Message
}](cs grpc.ClientStream, send func(P) error) error {
	for {
		m := P(new(T))
		if err := cs.RecvMsg(m); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := send(m); err != nil {
			return err
		}
	}
}
