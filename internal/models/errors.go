// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

var errorKinds = map[int]string{
	http.StatusUnauthorized:          "authentication_error",
	http.StatusPaymentRequired:       "billing_error",
	http.StatusForbidden:             "permission_error",
	http.StatusNotFound:              "not_found_error",
	http.StatusRequestEntityTooLarge: "request_too_large",
	http.StatusTooManyRequests:       "rate_limit_error",
	http.StatusGatewayTimeout:        "timeout_error",
	529:                              "overloaded_error",
}

type failure struct {
	status     int
	message    string
	retryAfter string
	useless    bool // trying again would not help
}

func refuse(status int, format string, args ...any) *failure {
	return &failure{status: status, message: fmt.Sprintf(format, args...), useless: status == http.StatusUnauthorized || status == http.StatusForbidden}
}

func (f *failure) body(protocol vendors.Kind) map[string]any {
	kind := errorKinds[f.status]
	if kind == "" {
		kind = "api_error"
		if f.status/100 == 4 {
			kind = "invalid_request_error"
		}
	}
	if protocol != vendors.OpenAI {
		return map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": f.message}}
	}
	code := kind
	if f.status == http.StatusUnauthorized {
		code = "invalid_api_key"
	}
	return map[string]any{"error": map[string]any{"message": f.message, "type": kind, "code": code}}
}

func (f *failure) write(w http.ResponseWriter, protocol vendors.Kind) {
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	if f.useless {
		w.Header().Set(shouldRetryHeader, "false")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	_ = json.NewEncoder(w).Encode(f.body(protocol))
}

// tooLong is the refusal of too long an input in the words on which a harness
// of the Messages API shortens it.
func (c *call) tooLong() *failure {
	m := &c.meter
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tooLong == nil || c.protocol != vendors.Anthropic || c.provider.Kind != vendors.OpenAI || c.path == countTokensPath {
		return nil
	}
	const prefix = "prompt is too long: "
	f := refuse(http.StatusBadRequest, "%s", prefix+strings.TrimPrefix(*m.tooLong, prefix))
	if f.retryAfter = m.retryAfter; m.status == http.StatusBadGateway {
		f.status, f.useless = m.status, true
	}
	return f
}

func (c *call) failure(e *schemas.BifrostError) *failure {
	c.failed = true
	if f := c.tooLong(); f != nil {
		return f
	}
	status, message := http.StatusBadGateway, ""
	if e.StatusCode != nil && *e.StatusCode >= 400 {
		status = *e.StatusCode
	}
	if e.Error != nil {
		message = e.Error.Message
	}
	f := refuse(status, "model provider %s could not be reached: %s", c.Provider, message)
	if !e.IsBifrostError && e.StatusCode != nil {
		f.message = e.GetErrorString()
	}
	if ms := e.ExtraFields.RetryAfter; ms > 0 {
		f.retryAfter = strconv.FormatInt((ms+999)/1000, 10)
	}
	return f
}
