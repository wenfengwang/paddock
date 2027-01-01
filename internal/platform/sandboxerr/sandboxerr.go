// SPDX-License-Identifier: AGPL-3.0-only

package sandboxerr

import (
	"context"
	"net/http"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type States interface {
	GetSandboxStates(ctx context.Context, in *svcv1.GetSandboxStatesRequest,
		opts ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error)
}

const (
	ReasonRefused    = "sandbox_refused"
	ReasonWakeFailed = "wake_failed"
	ReasonNoSpace    = "no_space"
	RetryAtKey       = "retryAt"
)

func Refused(message string) *apierror.Error {
	return apierror.New(http.StatusForbidden, "forbidden", ReasonRefused, "%s", message)
}

func Lost() *apierror.Error {
	return apierror.Conflict("sandbox_lost", "the sandbox is lost; recreate it first")
}

func RefusedOf(err error) *apierror.Error {
	st, ok := status.FromError(err)
	if !ok || err == nil {
		return nil
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == ReasonRefused {
			return Refused(st.Message())
		}
	}
	return nil
}

func Map(ctx context.Context, rt States, agentID string, err error) *apierror.Error {
	st, ok := status.FromError(err)
	if !ok || err == nil {
		return nil
	}
	if e := RefusedOf(err); e != nil {
		return e
	}
	if e := wakeFailed(st); e != nil {
		return e
	}
	switch st.Code() {
	case codes.FailedPrecondition:
		if State(ctx, rt, agentID) == "lost" {
			return Lost()
		}
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted:
		switch State(ctx, rt, agentID) {
		case "lost":
			return Lost()
		case "awake":
			return apierror.Unavailable("disconnected", "the sandbox cannot be reached")
		}
		return apierror.Unavailable("provider_unreachable", "the sandbox did not wake; retry later")
	case codes.ResourceExhausted:
		for _, d := range st.Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == ReasonNoSpace {
				return apierror.New(http.StatusInsufficientStorage, "insufficient_storage", "",
					"the workspace has no space left")
			}
		}
	}
	return nil
}

func wakeFailed(st *status.Status) *apierror.Error {
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == ReasonWakeFailed {
			e := apierror.Unavailable(ReasonWakeFailed, "%s", st.Message())
			if at := info.GetMetadata()[RetryAtKey]; at != "" {
				e.Details.RetryAt = &at
			}
			return e
		}
	}
	return nil
}

func State(ctx context.Context, rt States, agentID string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	st, err := rt.GetSandboxStates(ctx, &svcv1.GetSandboxStatesRequest{AgentIds: []string{agentID}})
	if err != nil {
		return "unknown"
	}
	return st.GetStates()[agentID]
}
