// SPDX-License-Identifier: AGPL-3.0-only

package models

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/wenfengwang/paddock/internal/models/vendors"
)

var errorKinds = map[int]string{
	http.StatusUnauthorized:   "authentication_error",
	http.StatusForbidden:      "permission_error",
	http.StatusNotFound:       "not_found_error",
	http.StatusGatewayTimeout: "timeout_error",
}

type failure struct {
	status  int
	message string
}

func refuse(status int, format string, args ...any) *failure {
	return &failure{status: status, message: fmt.Sprintf(format, args...)}
}

func (f *failure) body(protocol string) map[string]any {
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

func (f *failure) write(w http.ResponseWriter, protocol string) {
	if f.status == http.StatusUnauthorized || f.status == http.StatusForbidden {
		w.Header().Set(shouldRetryHeader, "false")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	_ = json.NewEncoder(w).Encode(f.body(protocol))
}
