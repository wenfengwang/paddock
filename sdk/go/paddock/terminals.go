// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// TerminalMessageKind is the kind of a message of an attached terminal.
type TerminalMessageKind string

// The messages of an attached terminal.
const (
	// TerminalOutput is output bytes. The first output after a connection
	// opens replays the scrollback, which redraws the screen.
	TerminalOutput TerminalMessageKind = "output"
	// TerminalExited is the process's exit, the last message.
	TerminalExited TerminalMessageKind = "exit"
	// TerminalConnectionState is a change of the connection: open at the
	// attach, before the scrollback; reconnecting after a disconnect, then
	// open again.
	TerminalConnectionState TerminalMessageKind = "connection"
)

// TerminalMessage is one message of an attached terminal.
type TerminalMessage struct {
	Kind TerminalMessageKind
	// Data is the output of an output message.
	Data []byte
	// ExitCode is the exit code of an exit message; nil when a signal ended
	// the process.
	ExitCode *int32
	// State is open or reconnecting on a connection message.
	State ConnectionState
}

// TerminalConnection is a client attached to a terminal. It reconnects
// after a disconnect on its own, with backoff and a fresh credential, and
// the server replays the scrollback on each connection. Write and Resize
// may be called while another goroutine calls Next.
type TerminalConnection struct {
	t     *transport
	path  route
	check func(ctx context.Context) error
	again retries
	since time.Time
	pause time.Duration

	mu     sync.Mutex
	ws     *websocket.Conn
	opened bool
	closed bool
}

// Attach attaches to the terminal: its scrollback, then live output. It
// returns once the connection is open, so Write and Resize take effect at
// once, and the first message Next returns is that open. A failed wake
// is returned directly; other refusals are checked with the terminal's GET.
func (tm *Terminals) Attach(ctx context.Context, id string) (*TerminalConnection, error) {
	c := &TerminalConnection{t: tm.t, path: tm.at("{terminalId}/attach", id), again: retries{t: tm.t}, check: func(ctx context.Context) error {
		_, err := tm.Get(ctx, id)
		return err
	}}
	if err := c.dial(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *TerminalConnection) dial(ctx context.Context) error {
	req, err := c.t.newHTTPRequest(ctx, request{method: http.MethodGet, path: c.path})
	if err != nil {
		return err
	}
	ws, resp, err := websocket.Dial(ctx, req.URL.String(), &websocket.DialOptions{
		HTTPClient: c.t.http, HTTPHeader: req.Header, Subprotocols: []string{"paddock.terminal.v1"}})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			failure := parseError(resp, body)
			if wakeFailed(failure) {
				return failure
			}
			if cerr := c.check(ctx); cerr != nil {
				return cerr
			}
			return failure
		}
		return &ConnectionError{Err: err}
	}
	ws.SetReadLimit(-1)
	c.again.refused = false
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_ = ws.CloseNow()
		return nil
	}
	c.ws, c.since, c.opened = ws, time.Now(), true
	return nil
}

func wakeFailed(e *APIError) bool {
	return e.Status == http.StatusServiceUnavailable && e.Code == ErrorCodeUnavailable && e.Reason == "wake_failed"
}

func reattachable(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusServiceUnavailable {
		return !wakeFailed(apiErr)
	}
	return streamRetryable(err)
}

// Next returns the next message. After the exit message, after Close, or
// when the server closes the connection normally, it returns io.EOF. An
// error a reconnect cannot fix ends the connection with that error.
func (c *TerminalConnection) Next(ctx context.Context) (TerminalMessage, error) {
	for {
		c.mu.Lock()
		ws, opened, closed := c.ws, c.opened, c.closed
		c.opened = false
		c.mu.Unlock()
		switch {
		case opened:
			return TerminalMessage{Kind: TerminalConnectionState, State: ConnectionOpen}, nil
		case closed:
			return TerminalMessage{}, io.EOF
		case ws == nil:
			if err := c.reconnect(ctx); err != nil {
				return TerminalMessage{}, err
			}
			continue
		}
		typ, b, err := ws.Read(ctx)
		if err != nil {
			if ctx.Err() != nil || websocket.CloseStatus(err) == websocket.StatusNormalClosure {
				_ = c.Close()
				return TerminalMessage{}, cmp.Or(ctx.Err(), io.EOF)
			}
			c.mu.Lock()
			c.again.closed(c.since)
			c.ws, c.pause, closed = nil, c.again.wait(err), c.closed
			c.mu.Unlock()
			if closed {
				return TerminalMessage{}, io.EOF
			}
			return TerminalMessage{Kind: TerminalConnectionState, State: ConnectionReconnecting}, nil
		}
		if typ == websocket.MessageBinary {
			return TerminalMessage{Kind: TerminalOutput, Data: b}, nil
		}
		var frame struct {
			Exit *TerminalExit `json:"exit"`
		}
		if err := json.Unmarshal(b, &frame); err != nil {
			return TerminalMessage{}, fmt.Errorf("paddock: terminal: decode a text frame: %w", err)
		}
		if frame.Exit != nil {
			_ = c.Close()
			return TerminalMessage{Kind: TerminalExited, ExitCode: frame.Exit.ExitCode}, nil
		}
	}
}

func (c *TerminalConnection) reconnect(ctx context.Context) error {
	for {
		if !sleep(ctx, c.pause) {
			return ctx.Err()
		}
		opening, done := context.WithTimeout(ctx, c.t.streamIdle)
		err := c.dial(opening)
		done()
		switch {
		case err == nil:
			return nil
		case c.again.renews(err):
			c.pause = 0
		case !reattachable(err):
			_ = c.Close()
			return err
		default:
			c.pause = c.again.wait(err)
		}
	}
}

// Write sends input to the terminal; the input of several clients
// interleaves. Input while the connection is down is dropped.
func (c *TerminalConnection) Write(ctx context.Context, p []byte) error {
	return c.send(ctx, websocket.MessageBinary, p)
}

// Resize changes the terminal's size. A resize while the connection is
// down is dropped.
func (c *TerminalConnection) Resize(ctx context.Context, cols, rows int32) error {
	b, err := json.Marshal(map[string]TerminalResize{"resize": {Cols: cols, Rows: rows}})
	if err != nil {
		return err
	}
	return c.send(ctx, websocket.MessageText, b)
}

func (c *TerminalConnection) send(ctx context.Context, typ websocket.MessageType, b []byte) error {
	c.mu.Lock()
	ws := c.ws
	c.mu.Unlock()
	if ws == nil {
		return nil
	}
	if err := ws.Write(ctx, typ, b); err != nil && ctx.Err() != nil {
		return &ConnectionError{Err: err}
	}
	return nil
}

// Close detaches this client; the terminal keeps running.
func (c *TerminalConnection) Close() error {
	c.mu.Lock()
	ws := c.ws
	c.ws, c.closed = nil, true
	c.mu.Unlock()
	if ws == nil {
		return nil
	}
	return ws.Close(websocket.StatusNormalClosure, "")
}
