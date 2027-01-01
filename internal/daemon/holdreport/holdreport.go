// SPDX-License-Identifier: AGPL-3.0-only

package holdreport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
)

type Report struct {
	Execs    int            `json:"execs"`
	PTYs     int            `json:"ptys"`
	TouchAge *time.Duration `json:"touchAge,omitempty"`
}

// Answer is what the daemon says to a report: the variables that a command has of the agent's secrets, or why not.
type Answer struct {
	Env   map[string]string `json:"env,omitzero"`
	Error string            `json:"error,omitzero"`
}

type Sink interface {
	Hold(source string, r Report) Answer
	Release(source string)
}

func Serve(ctx context.Context, ln net.Listener, sink Sink) error {
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	var wg sync.WaitGroup
	defer wg.Wait()
	for n := 1; ; n++ {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("holdreport: accept: %w", err)
		}
		wg.Go(func() { receive(ctx, c, fmt.Sprint("sandbox-", n), sink) })
	}
}

func receive(ctx context.Context, c net.Conn, source string, sink Sink) {
	defer context.AfterFunc(ctx, func() { c.Close() })()
	defer c.Close()
	defer sink.Release(source)
	for d := json.NewDecoder(c); ; {
		var r Report
		if d.Decode(&r) != nil {
			return
		}
		b, _ := json.Marshal(sink.Hold(source, r))
		if _, err := c.Write(b); err != nil {
			return
		}
	}
}

// Client tells the daemon what holds the sandbox awake, and tells it again when the daemon has restarted.
type Client struct {
	path string
	clk  clock.Clock

	mu      sync.Mutex
	now     Report
	last    Answer
	touched time.Time
	conn    net.Conn
}

func NewClient(path string, clk clock.Clock) *Client { return &Client{path: path, clk: clk} }

// Run keeps the connection to the daemon until ctx ends.
func (c *Client) Run(ctx context.Context) {
	for up := true; up; up = clock.Sleep(ctx, c.clk, time.Second) {
		c.connect()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.close()
}

func (c *Client) connect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.SetReadDeadline(time.Now().Add(time.Millisecond))
		if _, err := c.conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
			return
		}
		c.close()
	}
	if conn, err := net.Dial("unix", c.path); err == nil {
		c.conn = conn
		c.send()
	}
}

func (c *Client) close() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

// Report answers what the daemon said last, also when this report did not reach it.
func (c *Client) Report(execs, ptys int, touch bool) (Answer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now.Execs, c.now.PTYs = execs, ptys
	if touch {
		c.touched = c.clk.Now()
	}
	err := c.send()
	return c.last, err
}

// send waits two seconds at most for the daemon. Who comes after one that waited in vain does not wait at all.
func (c *Client) send() error {
	if c.conn == nil {
		return errors.New("the daemon is not connected")
	}
	if !c.touched.IsZero() {
		age := c.clk.Now().Sub(c.touched)
		c.now.TouchAge = &age
	}
	c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	var a Answer
	err := json.NewEncoder(c.conn).Encode(c.now)
	if err == nil {
		err = json.NewDecoder(c.conn).Decode(&a)
	}
	if err != nil {
		c.close()
		return err
	}
	c.last = a
	return nil
}
