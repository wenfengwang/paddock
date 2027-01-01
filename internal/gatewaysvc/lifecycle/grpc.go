// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"context"
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func (s *Service) Register(g grpc.ServiceRegistrar) {
	svcv1.RegisterSandboxesServer(g, server{s: s})
}

type server struct {
	svcv1.UnimplementedSandboxesServer
	s *Service
}

func grpcError(err error) error {
	switch {
	case errors.Is(err, ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, eventstore.ErrNotPending), errors.Is(err, eventstore.ErrStopMissing), errors.Is(err, ErrNotHeld):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, ErrEnded):
		return withReason(codes.FailedPrecondition, err, "fork_ended")
	case errors.Is(err, ErrBusy):
		return withReason(codes.Unavailable, err, "busy")
	}
	return err
}

func withReason(code codes.Code, err error, reason string) error {
	st, derr := status.New(code, err.Error()).WithDetails(&errdetails.ErrorInfo{Reason: reason})
	if derr != nil {
		return status.Error(code, err.Error())
	}
	return st.Err()
}

func (g server) AppendSandboxEvent(ctx context.Context, r *svcv1.AppendSandboxEventRequest) (*svcv1.AppendSandboxEventResponse, error) {
	seq, err := g.s.AppendSandboxEvent(ctx, r.GetAgentId(), r.GetEvent())
	return &svcv1.AppendSandboxEventResponse{Seq: seq}, grpcError(err)
}

func (g server) StageWake(ctx context.Context, r *svcv1.StageWakeRequest) (*svcv1.StageWakeResponse, error) {
	return &svcv1.StageWakeResponse{}, grpcError(g.s.StageWake(ctx, r.GetAgentId(), r.GetEvent()))
}

func (g server) ResumeDelivery(ctx context.Context, r *svcv1.ResumeDeliveryRequest) (*svcv1.ResumeDeliveryResponse, error) {
	return &svcv1.ResumeDeliveryResponse{}, grpcError(g.s.ResumeDelivery(ctx, r.GetAgentId()))
}

func (g server) SetInstanceIdleSleep(ctx context.Context, r *svcv1.SetInstanceIdleSleepRequest) (*svcv1.SetInstanceIdleSleepResponse, error) {
	return &svcv1.SetInstanceIdleSleepResponse{}, grpcError(g.s.SetInstanceIdleSleep(ctx, r.GetAgentId(), r.GetIdleSleepSeconds()))
}

func (g server) BeginFork(ctx context.Context, r *svcv1.BeginForkRequest) (*svcv1.BeginForkResponse, error) {
	return &svcv1.BeginForkResponse{}, grpcError(g.s.BeginFork(ctx, r.GetSourceAgentId(), r.GetAgentId(), r.GetOpId(), r.GetProjectId()))
}

func (g server) CopyLog(ctx context.Context, r *svcv1.CopyLogRequest) (*svcv1.CopyLogResponse, error) {
	sessions, err := g.s.CopyLog(ctx, r.GetSourceAgentId(), r.GetAgentId(), r.GetOpId(), r.GetStopEventId())
	return &svcv1.CopyLogResponse{Sessions: sessions}, grpcError(err)
}

func (g server) PurgeAgent(ctx context.Context, r *svcv1.PurgeAgentRequest) (*svcv1.PurgeAgentResponse, error) {
	return &svcv1.PurgeAgentResponse{}, g.s.opts.Purge(ctx, r.GetAgentId())
}

func (g server) EndFork(ctx context.Context, r *svcv1.EndForkRequest) (*svcv1.EndForkResponse, error) {
	return &svcv1.EndForkResponse{}, grpcError(g.s.EndFork(ctx, r.GetAgentId(), r.GetOpId()))
}
