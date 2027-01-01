// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

type statesRuntime struct {
	svcv1.RuntimeClient
	state string
}

func (r statesRuntime) GetSandboxStates(_ context.Context, in *svcv1.GetSandboxStatesRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	return &svcv1.GetSandboxStatesResponse{States: map[string]string{in.GetAgentIds()[0]: r.state}}, nil
}

func TestFileErrorMapsTheSandboxConditions(t *testing.T) {
	noSpace, _ := status.New(codes.ResourceExhausted, "full").WithDetails(&errdetails.ErrorInfo{Reason: sandboxerr.ReasonNoSpace})
	cases := []struct {
		name   string
		state  string
		err    error
		status int
		code   string
		reason string
	}{
		{"full workspace", "awake", noSpace.Err(), 507, "insufficient_storage", ""},
		{"wake failed", "sleeping", status.Error(codes.Unavailable, "x"), 503, "unavailable", "provider_unreachable"},
		{"awake but unreachable", "awake", status.Error(codes.Unavailable, "x"), 503, "unavailable", "disconnected"},
		{"lost", "lost", status.Error(codes.FailedPrecondition, "x"), 409, "conflict", "sandbox_lost"},
		{"a path of the wrong type", "awake", status.Error(codes.FailedPrecondition, "x"), 409, "conflict", "file_type"},
		{"missing", "awake", status.Error(codes.NotFound, "x"), 404, "not_found", ""},
	}
	for _, c := range cases {
		s := New(Options{Runtime: statesRuntime{state: c.state}})
		e := route.AsError(s.fileError(context.Background(), "agt_1", "no such file", c.err))
		if e.Status != c.status || e.Code != c.code || e.Reason != c.reason {
			t.Errorf("%s: %+v", c.name, e)
		}
	}
}
