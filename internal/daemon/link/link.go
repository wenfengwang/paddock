// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const (
	ProtocolVersion   = 3
	DefaultMaxUnacked = 100_000
	minBackoff        = 100 * time.Millisecond
	maxBackoff        = 30 * time.Second
)

var ErrOverflow = errors.New("link: the resend queue is full")

type Config struct {
	Client     linkv1.DaemonGatewayClient
	Hello      *linkv1.Hello
	Runs       func() []*linkv1.InboxRunRef
	Redialed   <-chan struct{}
	Clock      clock.Clock
	Log        *slog.Logger
	MaxUnacked int
}

type Inbound interface{ inbound() }

// Welcome is the whole recovery state, with every active session.
type Welcome struct {
	*linkv1.Welcome
	Sessions []*linkv1.SessionState
}

type Frame struct{ Frame *linkv1.GatewayFrame }

func (Welcome) inbound() {}
func (Frame) inbound()   {}

type Client struct {
	cfg Config

	mu    sync.Mutex
	queue []*item // in the order in which they came
	sent  int     // how many of the first ones this connection has sent
	acked uint64  // how many before them the gateway has acknowledged on it
	up    bool    // from a Welcome to the end of its connection
	news  chan struct{}
}

// item is a frame that waits to be sent, or a stored one that waits for its acknowledgement.
type item struct {
	frame *linkv1.DaemonFrame
	acked chan struct{} // nil for a live frame, which is over once it is sent
}

func New(cfg Config) *Client {
	cfg.Clock = cmp.Or(cfg.Clock, clock.Real())
	cfg.Log = cmp.Or(cfg.Log, slog.Default())
	cfg.MaxUnacked = cmp.Or(cfg.MaxUnacked, DefaultMaxUnacked)
	return &Client{cfg: cfg, news: make(chan struct{}, 1)}
}

func (c *Client) Run(ctx context.Context, deliver func(Inbound)) error {
	backoff := minBackoff
	for {
		welcomed, err := c.connect(ctx, deliver)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.cfg.Log.Warn("link: disconnected", "err", err)
		if welcomed {
			backoff = minBackoff
		}
		wait, cancel := clock.WithTimeout(ctx, c.cfg.Clock, backoff)
		select {
		case <-wait.Done():
			backoff = min(backoff*2, maxBackoff)
		case <-c.cfg.Redialed:
			backoff = minBackoff
		}
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (c *Client) connect(ctx context.Context, deliver func(Inbound)) (welcomed bool, err error) {
	ctx, end := context.WithCancelCause(ctx)
	var writing sync.WaitGroup
	defer func() {
		end(nil)
		writing.Wait()
		c.down()
	}()
	stream, err := c.cfg.Client.Connect(ctx)
	if err != nil {
		return false, fmt.Errorf("link: connect: %w", err)
	}
	hello := proto.Clone(c.cfg.Hello).(*linkv1.Hello)
	hello.ProtocolVersion = ProtocolVersion
	if c.cfg.Runs != nil {
		hello.InboxRuns = c.cfg.Runs()
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: hello}}); err != nil {
		end(fmt.Errorf("send: %w", err))
	}
	var sessions []*linkv1.SessionState
	for {
		f, err := stream.Recv()
		if err != nil {
			return welcomed, fmt.Errorf("link: receive: %w", cmp.Or(context.Cause(ctx), err))
		}
		switch x := f.GetFrame().(type) {
		case *linkv1.GatewayFrame_Welcome:
			welcomed = true
			c.mu.Lock()
			c.up = true
			c.mu.Unlock()
			writing.Go(func() { end(c.write(ctx, stream)) })
			deliver(Welcome{Welcome: x.Welcome, Sessions: sessions})
		case *linkv1.GatewayFrame_Refused:
			deliver(Frame{Frame: f})
			return welcomed, fmt.Errorf("link: the gateway speaks protocol version %d, not %d", x.Refused.GetProtocolVersion(), ProtocolVersion)
		case *linkv1.GatewayFrame_Ack:
			c.ack(x.Ack)
		default:
			if welcomed {
				deliver(Frame{Frame: f})
			} else if st := f.GetSessionChanged().GetSession(); st == nil {
				c.cfg.Log.Warn("link: a frame before Welcome", "frame", fmt.Sprintf("%T", x))
			} else if n := len(sessions); n > 0 && sessions[n-1].GetSessionId() == st.GetSessionId() {
				proto.Merge(sessions[n-1], st)
			} else {
				sessions = append(sessions, st)
			}
		}
	}
}

// down is the end of a connection. The next one gets every stored frame again, and no live one.
func (c *Client) down() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.up, c.sent, c.acked = false, 0, 0
	c.queue = slices.DeleteFunc(c.queue, func(it *item) bool { return it.acked == nil })
}

func (c *Client) write(ctx context.Context, stream linkv1.DaemonGateway_ConnectClient) error {
	for {
		c.mu.Lock()
		if c.sent == len(c.queue) {
			c.mu.Unlock()
			select {
			case <-c.news:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		it := c.queue[c.sent]
		if it.acked != nil {
			c.sent++
			it.frame.GetAppend().Frame = c.acked + uint64(c.sent)
		} else {
			c.queue = slices.Delete(c.queue, c.sent, c.sent+1)
		}
		c.mu.Unlock()
		if err := stream.Send(it.frame); err != nil {
			return fmt.Errorf("send: %w", err)
		}
	}
}

func (c *Client) ack(a *linkv1.Ack) {
	for _, r := range a.GetRejected() {
		c.cfg.Log.Error("link: the gateway rejected a frame", "frame", r.GetFrame(), "reason", r.GetReason())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for ; c.sent > 0 && c.acked < a.GetUpToFrame(); c.acked++ {
		close(c.queue[0].acked)
		c.queue, c.sent = c.queue[1:], c.sent-1
	}
}

// fits says whether a message on the link can hold the frame with its number. Another one would end the connection, and
// each one after it.
func (c *Client) fits(f *linkv1.DaemonFrame) bool {
	b, err := proto.Marshal(f)
	if err == nil && len(b) > server.MaxMessage-16 {
		err = fmt.Errorf("%d bytes are too large for a message", len(b))
	}
	if err != nil {
		c.cfg.Log.Error("link: a frame cannot be sent and is dropped", "frame", fmt.Sprintf("%T", f.GetFrame()), "err", err)
	}
	return err == nil
}

// Store sends events that the log has to take, again on each connection until the gateway has them.
func (c *Client) Store(events ...*linkv1.Event) error {
	f := &linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Append{Append: &linkv1.Append{Events: events}}}
	if !c.fits(f) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) >= c.cfg.MaxUnacked {
		return ErrOverflow
	}
	c.put(&item{frame: f, acked: make(chan struct{})})
	return nil
}

// Send sends a live frame. A newer state of a text takes the place of the one that still waits.
func (c *Client) Send(f *linkv1.DaemonFrame) bool {
	fits := c.fits(f)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.up || !fits {
		return false
	}
	text := textOf(f)
	for _, it := range c.queue[c.sent:] {
		if text != "" && textOf(it.frame) == text {
			it.frame = f
			return true
		}
	}
	c.put(&item{frame: f})
	return true
}

func (c *Client) put(it *item) {
	c.queue = append(c.queue, it)
	select {
	case c.news <- struct{}{}:
	default:
	}
}

// textOf names the text that a live frame has a state of.
func textOf(f *linkv1.DaemonFrame) string {
	if p := f.GetPartial(); p != nil {
		return p.GetSessionId() + " " + p.GetData().GetMessageId()
	}
	if p := f.GetProgress(); p != nil {
		return p.GetSessionId() + " " + p.GetData().GetCallId()
	}
	return ""
}

func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.up
}

func (c *Client) Unacked() (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range c.queue {
		if it.acked != nil {
			n++
		}
	}
	return n
}

// UnackedEvents are the ids of the events that the gateway has not acknowledged.
func (c *Client) UnackedEvents() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]bool{}
	for _, it := range c.queue {
		for _, e := range it.frame.GetAppend().GetEvents() {
			out[e.GetId()] = true
		}
	}
	return out
}

func (c *Client) Acked() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range slices.Backward(c.queue) {
		if it.acked != nil {
			return it.acked
		}
	}
	none := make(chan struct{})
	close(none)
	return none
}

func (c *Client) WaitAcked(ctx context.Context) error {
	for c.Unacked() > 0 {
		select {
		case <-c.Acked():
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
