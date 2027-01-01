// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle

import (
	"fmt"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGRPCErrorEndedFork(t *testing.T) {
	st := status.Convert(grpcError(fmt.Errorf("%w: op_1", ErrEnded)))
	reason := ""
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			reason = info.GetReason()
		}
	}
	if st.Code() != codes.FailedPrecondition || reason != "fork_ended" {
		t.Fatalf("%s %q", st.Code(), reason)
	}
}
