// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	"go.paddockai.dev/harness/internal/sse"
)

var httpClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

const maxResponse = 16 << 20

type endpoint struct {
	url     string
	headers http.Header
}

// newEndpoint also returns the bearer token, which no result may show.
func newEndpoint(spec Server) (*endpoint, string) {
	headers, token := make(http.Header), spec.Token
	for k, v := range spec.Headers {
		headers.Set(k, v)
	}
	headers.Del("Mcp-Session-Id")
	headers.Del("MCP-Protocol-Version")
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	} else if scheme, value, ok := strings.Cut(headers.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		token = value
	}
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "application/json, text/event-stream")
	return &endpoint{spec.URL, headers}, token
}

func (e *endpoint) close() {}

func (e *endpoint) send(ctx context.Context, req message, data []byte) (*message, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid MCP endpoint")
	}
	r.Header = e.headers.Clone()
	resp, err := httpClient.Do(r)
	if err != nil {
		return nil, errors.New("MCP HTTP request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("MCP HTTP status %d", resp.StatusCode)
	}
	if req.ID == nil {
		return nil, nil
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" && req.Method == "initialize" {
		e.headers.Set("Mcp-Session-Id", session)
	}
	for data, err := range messages(resp) {
		if err != nil {
			return nil, errors.New("cannot read MCP response")
		}
		msg, err := decode(data, func(line []byte) { _, _ = e.send(ctx, message{}, line) })
		if err != nil {
			return nil, err
		}
		if msg != nil && !bytes.Equal(msg.ID, req.ID) {
			return nil, errors.New("unexpected MCP response id")
		}
		if msg != nil {
			return msg, nil
		}
	}
	return nil, errors.New("MCP stream ended without a response")
}

func messages(resp *http.Response) iter.Seq2[[]byte, error] {
	body := http.MaxBytesReader(nil, resp.Body, maxResponse)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return sse.Data(body, maxResponse)
	}
	return func(yield func([]byte, error) bool) {
		yield(io.ReadAll(body))
	}
}
