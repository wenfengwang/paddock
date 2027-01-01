// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

type peer struct {
	transport
	info        Status
	definitions []definition
	token       string
	calls       atomic.Uint64
}

// transport takes a request to a server and brings its answer. A notification has none.
type transport interface {
	send(ctx context.Context, req message, data []byte) (*message, error)
	close()
}

// message is a request, a notification or an answer, of either side.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *failure        `json:"error,omitempty"`
}

type failure struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (p *peer) redact(s string) string {
	if p.token == "" {
		return s
	}
	return strings.ReplaceAll(s, p.token, "[redacted]")
}

func (p *peer) call(ctx context.Context, method string, params, out any) error {
	req := message{JSONRPC: "2.0", Method: method, Params: params}
	if out != nil {
		req.ID = fmt.Appendf(nil, `"mcp-%d"`, p.calls.Add(1))
	}
	data, err := json.Marshal(req)
	if err != nil {
		return errors.New("invalid MCP request")
	}
	msg, err := p.send(ctx, req, data)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || out == nil {
		return err
	}
	if msg.Error != nil {
		if method == "tools/call" {
			return fmt.Errorf("MCP error %d: %s", msg.Error.Code, p.redact(msg.Error.Message))
		}
		return fmt.Errorf("MCP error %d", msg.Error.Code)
	}
	if !bytes.HasPrefix(msg.Result, []byte("{")) || json.Unmarshal(msg.Result, out) != nil {
		return errors.New("invalid MCP result")
	}
	return nil
}

// decode reads an answer. What a server sends on its own account is nil; reply takes the answer to a request of its own.
func decode(data []byte, reply func([]byte)) (*message, error) {
	var msg message
	if json.Unmarshal(data, &msg) != nil || msg.JSONRPC != "2.0" {
		return nil, errors.New("invalid MCP response")
	}
	switch {
	case msg.Method == "" && !bytes.HasPrefix(msg.ID, []byte(`"`)):
		return nil, errors.New("unexpected MCP response id")
	case msg.Method == "":
		return &msg, nil
	case msg.ID != nil:
		answer := message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("{}")}
		if msg.Method != "ping" {
			answer.Result, answer.Error = nil, &failure{-32601, "method not found: " + msg.Method}
		}
		data, _ := json.Marshal(answer)
		reply(data)
	}
	return nil, nil
}
