// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// APIError is a response outside 2xx. Code is the error's stable code; a
// code this version does not know is kept as received.
type APIError struct {
	Status int
	Code   ErrorCode
	// Reason is the specific condition within Code, such as
	// project_not_empty for conflict; empty for a code that has none.
	Reason  string
	Message string
	// Retryable says whether the SDK retries the error automatically. A
	// retryable error still reaches the caller from Tokens.Create, Exec.Run
	// and Exec.Stream, which are sent once, and after MaxRetries attempts;
	// the caller may retry it then.
	Retryable bool
	// Details holds what the code names, such as field for
	// invalid_request.
	Details ErrorDetails
	// RequestID is the response's Request-Id header.
	RequestID string
	// RetryAfter is the response's Retry-After, or zero.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("paddock: %d %s: %s", e.Status, e.Code, e.Message)
	if e.RequestID != "" {
		s += " (request " + e.RequestID + ")"
	}
	return s
}

// ConnectionError is a request that got no response: the connection failed
// or an attempt timed out. A timed-out attempt is the one whose
// errors.Is(err, context.DeadlineExceeded) holds.
type ConnectionError struct {
	Err error
}

func (e *ConnectionError) Error() string { return "paddock: connection: " + e.Err.Error() }

func (e *ConnectionError) Unwrap() error { return e.Err }

func streamError(b Error) *APIError {
	e := &APIError{Code: b.Code, Message: b.Message, Retryable: b.Retryable, Details: b.Details}
	if b.Reason != nil {
		e.Reason = *b.Reason
	}
	return e
}

func parseError(resp *http.Response, body []byte) *APIError {
	e := &APIError{Status: resp.StatusCode, RequestID: resp.Header.Get("Request-Id"), RetryAfter: retryAfter(resp.Header)}
	var b ErrorResponse
	if json.Unmarshal(body, &b) == nil && b.Error.Code != "" {
		se := streamError(b.Error)
		se.Status, se.RequestID, se.RetryAfter = e.Status, e.RequestID, e.RetryAfter
		return se
	}
	e.Message = http.StatusText(resp.StatusCode)
	e.Retryable = resp.StatusCode >= 500
	return e
}

func inputError(field, message string) *APIError {
	return &APIError{Status: http.StatusBadRequest, Code: ErrorCodeInvalidRequest, Message: message, Details: ErrorDetails{Field: &field}}
}
