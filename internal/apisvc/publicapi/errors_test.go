// SPDX-License-Identifier: AGPL-3.0-only

package publicapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/platform/apierror"
	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/route"
)

func TestErrorsFollowTheContract(t *testing.T) {
	cases := []struct {
		err        error
		status     int
		code       string
		reason     string
		retryable  bool
		retryAfter bool
	}{
		{apierror.Invalid("name", "bad"), 400, "invalid_request", "", false, false},
		{apierror.Unauthenticated("revoked"), 401, "unauthenticated", "revoked", false, false},
		{apierror.Forbidden("no"), 403, "forbidden", "", false, false},
		{fmt.Errorf("insert: %w", &pgconn.PgError{Code: "23503"}), 404, "not_found", "", false, false},
		{apierror.Conflict("project_not_empty", "full"), 409, "conflict", "project_not_empty", false, false},
		{providerInUse("agt_1"), 409, "conflict", "sandbox_provider_in_use", false, false},
		{orphanOnMachine(&svcv1.ProviderSandbox{AgentId: "agt_1", Deleting: true}), 409, "conflict", "sandbox_provider_in_use", false, false},
		{apierror.InProgress("busy"), 409, "conflict", "request_in_progress", true, true},
		{fromStatus(status.Error(codes.AlreadyExists, "x"), "f", "w"), 500, "internal", "", true, false},
		{fromStatus(status.Error(codes.FailedPrecondition, "x"), "config", "w"), 500, "internal", "", true, false},
		{fromStatus(status.Error(codes.NotFound, "x"), "f", "w"), 404, "not_found", "", false, false},
		{awakeError("path", "no file", status.Error(codes.AlreadyExists, "x")), 409, "conflict", "terminal_exists", false, false},
		{awakeError("path", "no file", status.Error(codes.ResourceExhausted, "x")), 429, "rate_limited", "", true, true},
		{awakeError("path", "no file", status.Error(codes.Unimplemented, "x")), 422, "unsupported", "", false, false},
		{apierror.Unavailable("sleeping", "asleep"), 503, "unavailable", "sleeping", false, false},
		{errors.New("boom"), 500, "internal", "", true, false},
		{fmt.Errorf("query: %w", context.Canceled), 503, "unavailable", "disconnected", true, false},
		{fromStatus(status.Error(codes.Unavailable, "x"), "f", "w"), 503, "unavailable", "disconnected", true, false},
		{apierror.AuthorizationUnavailable(), 503, "unavailable", "authorization", true, false},
		{apierror.New(503, "unavailable", "provider_unreachable", "x"), 503, "unavailable", "provider_unreachable", true, false},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		apierror.Write(w, route.AsError(c.err))
		var body struct {
			Error struct {
				Code         string  `json:"code"`
				Reason       *string `json:"reason"`
				Retryable    bool    `json:"retryable"`
				RetryAfterMs *int64  `json:"retryAfterMs"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: %s", c.err, w.Body)
		}
		got := body.Error
		reason := ""
		if got.Reason != nil {
			reason = *got.Reason
		}
		if w.Code != c.status || got.Code != c.code || reason != c.reason || got.Retryable != c.retryable ||
			(got.RetryAfterMs != nil) != c.retryAfter || (w.Header().Get("Retry-After") != "") != c.retryAfter {
			t.Errorf("%v: %d %s %v", c.err, w.Code, w.Body, w.Header())
		}
	}
}

func TestRuntimeTransportFailureKeepsAddressesInTheLog(t *testing.T) {
	e := newForkEnv(t)
	raw := `connection error: desc = "transport: Error while dialing: dial tcp 10.0.0.5:9090: connect: connection refused"; ` +
		`lookup runtime.paddock.svc.cluster.local on 10.96.0.10:53: no such host; dial tcp runtime:9090: i/o timeout`
	for _, code := range []codes.Code{codes.Unavailable, codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.Internal} {
		e.log.take()
		e.rt.set(nil, status.Error(code, raw))
		r := e.must("GET", "/v1/agents/"+e.source, nil, "")
		if code == codes.Internal {
			e.want(r, 500, "")
		} else if e.want(r, 503, "disconnected"); !strings.Contains(string(r.raw), "the service is unavailable") {
			t.Fatalf("%v: %s", code, r.raw)
		}
		leaktest.NoForeignAddresses(t, string(r.raw))
		logged := e.log.take()
		if !strings.Contains(logged, "10.0.0.5:9090") || !strings.Contains(logged, "level=ERROR") || strings.Count(logged, r.header.Get("Request-Id")) != 1 {
			t.Errorf("%v: the server log lacks the transport error: %s", code, logged)
		}
	}
}
