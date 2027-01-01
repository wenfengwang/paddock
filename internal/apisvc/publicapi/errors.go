// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
)

// fromWrite is fromStatus for a write that the state of the agent may not allow.
func fromWrite(err error, field, notFoundWhat string) error {
	if _, told := apierror.Of(err); !told && status.Code(err) == codes.FailedPrecondition {
		return apierror.Invalid(field, "%s cannot be applied to the agent as it is now", field)
	}
	return fromStatus(err, field, notFoundWhat)
}

// fromStatus gives a refusal of another service the words of the request that led to it, unless it has words
// of its own.
func fromStatus(err error, field, notFoundWhat string) error {
	if _, told := apierror.Of(err); told {
		return err
	}
	switch st := status.Convert(err); st.Code() {
	case codes.InvalidArgument:
		for _, d := range st.Details() {
			if br, ok := d.(*errdetails.BadRequest); ok && len(br.GetFieldViolations()) > 0 {
				v := br.GetFieldViolations()[0]
				return apierror.Invalid(v.GetField(), "%s", v.GetDescription())
			}
		}
		return apierror.Invalid(field, "%s", st.Message())
	case codes.NotFound:
		return apierror.NotFound("%s", notFoundWhat)
	case codes.PermissionDenied:
		return apierror.Forbidden("%s", st.Message())
	}
	return err
}

func statusReason(err error) string {
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}
