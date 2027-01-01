// SPDX-License-Identifier: AGPL-3.0-only

package sandboxsvc

import (
	"context"
	"syscall"
	"testing"

	"google.golang.org/grpc"

	"github.com/wenfengwang/paddock/internal/platform/sandboxerr"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

type awake struct{}

func (awake) GetSandboxStates(_ context.Context, in *svcv1.GetSandboxStatesRequest, _ ...grpc.CallOption) (*svcv1.GetSandboxStatesResponse, error) {
	return &svcv1.GetSandboxStatesResponse{States: map[string]string{in.GetAgentIds()[0]: "awake"}}, nil
}

func TestAFullWorkspaceReachesTheAPIAsInsufficientStorage(t *testing.T) {
	err := fileError("a.txt", syscall.ENOSPC)
	e := sandboxerr.Map(context.Background(), awake{}, "agt_1", err)
	if e == nil || e.Status != 507 || e.Code != "insufficient_storage" {
		t.Fatalf("%v mapped to %+v", err, e)
	}
}
