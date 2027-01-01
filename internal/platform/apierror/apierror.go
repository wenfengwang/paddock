// SPDX-License-Identifier: AGPL-3.0-only

package apierror

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/wenfengwang/paddock/internal/corejson"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

const internalBody = `{"error":{"code":"internal","reason":null,"message":"an internal error","retryable":true,"retryAfterMs":null,"details":{}}}`

const defaultRetryAfter = time.Second

type Error struct {
	Status    int
	Code      string
	Reason    string
	Message   string
	Details   *publicv1.ErrorDetails
	Transient bool
	After     time.Duration
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func New(status int, code, reason, format string, args ...any) *Error {
	message := strings.ToValidUTF8(fmt.Sprintf(format, args...), "\uFFFD")
	return &Error{Status: status, Code: code, Reason: reason, Message: message, Details: &publicv1.ErrorDetails{}}
}

func Invalid(field, format string, args ...any) *Error {
	e := New(http.StatusBadRequest, "invalid_request", "", format, args...)
	e.Details.Field = new(strings.ToValidUTF8(field, "\uFFFD"))
	return e
}

func BadJSON(err error) *Error {
	var fe *corejson.FieldError
	if !errors.As(err, &fe) {
		return Invalid("body", "the body is not valid JSON")
	}
	if fe.Path == "" {
		return Invalid("body", "the body %s", fe.Problem)
	}
	return Invalid(fe.Path, "%s %s", fe.Path, fe.Problem)
}

func Unauthenticated(reason string) *Error {
	if reason == "" {
		return New(http.StatusUnauthorized, "unauthenticated", "", "the credential is not accepted")
	}
	return New(http.StatusUnauthorized, "unauthenticated", reason, "the credential is not accepted: %s", reason)
}

func Forbidden(format string, args ...any) *Error {
	return New(http.StatusForbidden, "forbidden", "", format, args...)
}

func NotFound(format string, args ...any) *Error {
	return New(http.StatusNotFound, "not_found", "", format, args...)
}

func Conflict(reason, format string, args ...any) *Error {
	return New(http.StatusConflict, "conflict", reason, format, args...)
}

func TooLarge(format string, args ...any) *Error {
	return New(http.StatusRequestEntityTooLarge, "payload_too_large", "", format, args...)
}

func Unsupported(format string, args ...any) *Error {
	return New(http.StatusUnprocessableEntity, "unsupported", "", format, args...)
}

func Unavailable(reason, format string, args ...any) *Error {
	return New(http.StatusServiceUnavailable, "unavailable", reason, format, args...)
}

func AuthorizationUnavailable() *Error {
	return Unavailable("authorization", "the auth plugin could not decide; retry later")
}

func KeyReused() *Error {
	return Conflict("idempotency_key_reused", "the Idempotency-Key was used for another request")
}

func InProgress(format string, args ...any) *Error {
	return Conflict("request_in_progress", format, args...)
}

func Internal() *Error {
	return New(http.StatusInternalServerError, "internal", "", "an internal error")
}

func (e *Error) Retryable() bool {
	switch e.Code {
	case "rate_limited", "internal":
		return true
	case "conflict":
		return e.Reason == "request_in_progress"
	case "unavailable":
		return e.Reason != "sleeping" && e.Reason != "wake_failed"
	}
	return false
}

func (e *Error) RetryAfter() time.Duration {
	if e.After > 0 {
		return e.After
	}
	switch {
	case e.Code == "rate_limited", e.Reason == "request_in_progress", e.Reason == "busy":
		return defaultRetryAfter
	}
	return 0
}

func (e *Error) Body() []byte {
	b, err := corejson.Marshal(&publicv1.ErrorResponse{Error: e.Proto()})
	if err != nil {
		return []byte(internalBody)
	}
	return b
}

func (e *Error) Proto() *publicv1.Error {
	out := &publicv1.Error{Code: e.Code, Message: e.Message, Retryable: e.Retryable(), Details: e.Details}
	if e.Details == nil {
		out.Details = &publicv1.ErrorDetails{}
	}
	if e.Reason != "" {
		out.Reason = &e.Reason
	}
	if d := e.RetryAfter(); d > 0 {
		out.RetryAfterMs = new(d.Milliseconds())
	}
	return out
}

func Write(w http.ResponseWriter, e *Error) {
	if d := e.RetryAfter(); d > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((d+time.Second-1)/time.Second)))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body())
}

var grpcCodes = map[int]codes.Code{
	http.StatusBadRequest:            codes.InvalidArgument,
	http.StatusUnauthorized:          codes.Unauthenticated,
	http.StatusForbidden:             codes.PermissionDenied,
	http.StatusNotFound:              codes.NotFound,
	http.StatusConflict:              codes.FailedPrecondition,
	http.StatusRequestEntityTooLarge: codes.OutOfRange,
	http.StatusInternalServerError:   codes.Internal,
	http.StatusServiceUnavailable:    codes.Unavailable,
}

// GRPCStatus is how the error leaves a service that another one calls. There, Of finds it again.
func (e *Error) GRPCStatus() *status.Status {
	st := status.New(cmp.Or(grpcCodes[e.Status], codes.Unknown), e.Message)
	st, _ = st.WithDetails(e.Proto(), wrapperspb.Int32(int32(e.Status)))
	return st
}

// Of is the error of the API that err is, or that the service answered with to which the call went.
func Of(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	for _, d := range status.Convert(err).Details() {
		switch d := d.(type) {
		case *publicv1.Error:
			e = &Error{Code: d.GetCode(), Reason: d.GetReason(), Message: d.GetMessage(), Details: d.GetDetails(),
				After: time.Duration(d.GetRetryAfterMs()) * time.Millisecond}
		case *wrapperspb.Int32Value:
			if e != nil {
				e.Status = int(d.GetValue())
			}
		}
	}
	return e, e != nil
}
