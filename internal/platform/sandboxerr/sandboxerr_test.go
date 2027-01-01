// SPDX-License-Identifier: AGPL-3.0-only

package sandboxerr

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type states string

func (s states) GetSandboxStates(context.Context, *svcv1.GetSandboxStatesRequest, ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	return &svcv1.GetSandboxStatesResponse{States: map[string]string{"agt_1": string(s)}}, nil
}

func TestMapGivesEveryCallerTheSameRuntimeErrors(t *testing.T) {
	noSpace, _ := status.New(codes.ResourceExhausted, "full").WithDetails(&errdetails.ErrorInfo{Reason: ReasonNoSpace})
	wakeFailed, _ := status.New(codes.Unavailable, "resume: boom").WithDetails(&errdetails.ErrorInfo{Reason: ReasonWakeFailed, Metadata: map[string]string{RetryAtKey: "2026-12-10T12:00:00.000Z"}})
	cases := []struct {
		name   string
		state  string
		err    error
		status int
		code   string
		reason string
		retry  bool
		mapped bool
	}{
		{"wake failed", "sleeping", status.Error(codes.Unavailable, "x"), 503, "unavailable", "provider_unreachable", true, true},
		{"wake failed with its error", "sleeping", wakeFailed.Err(), 503, "unavailable", "wake_failed", false, true},
		{"wake timed out", "", status.Error(codes.DeadlineExceeded, "x"), 503, "unavailable", "provider_unreachable", true, true},
		{"awake but unreachable", "awake", status.Error(codes.Unavailable, "x"), 503, "unavailable", "disconnected", true, true},
		{"awake and aborted", "awake", status.Error(codes.Aborted, "x"), 503, "unavailable", "disconnected", true, true},
		{"lost on wake", "lost", status.Error(codes.Unavailable, "x"), 409, "conflict", "sandbox_lost", false, true},
		{"lost", "lost", status.Error(codes.FailedPrecondition, "x"), 409, "conflict", "sandbox_lost", false, true},
		{"no space", "awake", noSpace.Err(), 507, "insufficient_storage", "", false, true},
		{"a limit", "awake", status.Error(codes.ResourceExhausted, "x"), 0, "", "", false, false},
		{"a path conflict", "awake", status.Error(codes.FailedPrecondition, "x"), 0, "", "", false, false},
		{"not a status", "awake", errors.New("x"), 0, "", "", false, false},
	}
	for _, c := range cases {
		e := Map(context.Background(), states(c.state), "agt_1", c.err)
		ok := e != nil
		if !ok {
			e = &apierror.Error{}
		}
		if ok != c.mapped || e.Status != c.status || e.Code != c.code || e.Reason != c.reason || (ok && e.Retryable() != c.retry) {
			t.Errorf("%s: %+v %v", c.name, e, ok)
		}
	}
}

func TestAFailedWakeCarriesItsErrorAndRetryTime(t *testing.T) {
	st, _ := status.New(codes.Unavailable, "resume: boom").WithDetails(&errdetails.ErrorInfo{Reason: ReasonWakeFailed, Metadata: map[string]string{RetryAtKey: "2026-12-10T12:00:00.000Z"}})
	e := Map(context.Background(), states("sleeping"), "agt_1", st.Err())
	if e == nil || e.Message != "resume: boom" || e.Proto().GetDetails().GetRetryAt() != "2026-12-10T12:00:00.000Z" {
		t.Fatalf("Map = %+v", e)
	}
	bare, _ := status.New(codes.Unavailable, "resume: boom").WithDetails(&errdetails.ErrorInfo{Reason: ReasonWakeFailed})
	if e := Map(context.Background(), states("sleeping"), "agt_1", bare.Err()); e == nil || e.Reason != ReasonWakeFailed || e.Proto().GetDetails().RetryAt != nil {
		t.Fatalf("Map without a retry time = %+v", e)
	}
}
