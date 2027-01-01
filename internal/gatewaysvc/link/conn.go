// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

type conn struct {
	s          *Server
	stream     linkv1.DaemonGateway_ConnectServer
	agentID    string
	instanceID string
	epoch      int64
	welcome    *linkv1.Welcome
	sessions   []*linkv1.SessionState
	head       int64

	// The daemon was heard at lastHeard, which gw_links has as of written, and a link before this one at heardBefore.
	lastHeard, written, heardBefore time.Time
	fetched                         atomic.Bool // the daemon has a release to move to

	endpoints map[string]*linkv1.ModelEndpoint
	baseURL   string
	live      *linkv1.AgentLive

	ctx    context.Context
	cancel context.CancelCauseFunc
	out    chan *linkv1.GatewayFrame

	mu      sync.Mutex
	pending map[string]chan *linkv1.Reply
}

func (c *conn) close(err error) { c.cancel(err) }

func (c *conn) send(f *linkv1.GatewayFrame) bool {
	select {
	case c.out <- f:
		return true
	case <-c.ctx.Done():
		return false
	}
}

func (c *conn) run(frames <-chan *linkv1.DaemonFrame, ended <-chan error) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer c.cancel(nil)
	if err := c.begin(); err != nil {
		return err
	}
	wg.Go(c.write)
	wg.Go(c.usage)
	wg.Go(func() { c.s.opts.Directory.FollowTemplate(c.ctx, c.agentID) })
	wg.Go(func() { c.stopped("log follower", c.follow()) })
	wg.Go(func() { c.stopped("inbox", c.s.opts.Inbox.Serve(c.ctx, c.agentID, c.epoch, c.heardBefore, c.send)) })
	for {
		select {
		case <-c.ctx.Done():
			return context.Cause(c.ctx)
		case err := <-ended:
			c.cancel(err)
			return nil
		case f := <-frames:
			c.heard()
			c.handle(f)
		}
	}
}

// begin sends the recovery state. Each message has a frame of its own, so that no frame grows with their number.
func (c *conn) begin() error {
	for _, st := range c.sessions {
		parts := []*linkv1.SessionState{st}
		for _, q := range st.Queued {
			parts = append(parts, &linkv1.SessionState{SessionId: st.SessionId, Queued: []*linkv1.Queued{q}})
		}
		for _, q := range st.MainTurn.GetTaken() {
			parts = append(parts, &linkv1.SessionState{SessionId: st.SessionId, MainTurn: &linkv1.MainTurn{Taken: []*linkv1.Queued{q}}})
		}
		st.Queued = nil
		if st.MainTurn != nil {
			st.MainTurn.Taken = nil
		}
		for _, part := range parts {
			if err := c.stream.Send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_SessionChanged{
				SessionChanged: &linkv1.SessionChanged{Session: part}}}); err != nil {
				return err
			}
		}
	}
	return c.stream.Send(&linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Welcome{Welcome: c.welcome}})
}

// heard notes that the daemon lives, and once in a beat for everybody.
func (c *conn) heard() {
	c.lastHeard = c.s.now()
	if c.lastHeard.Sub(c.written) < c.s.opts.HeartbeatInterval {
		return
	}
	c.written = c.lastHeard
	if _, err := c.s.opts.Pool.Exec(c.ctx, `UPDATE gw_links SET last_heard = greatest(last_heard, $3) WHERE agent_id = $1 AND epoch = $2`,
		c.agentID, c.epoch, c.lastHeard); err != nil && c.ctx.Err() == nil {
		c.s.log.Warn("link: write last heard", "agent_id", c.agentID, "error", err)
	}
}

// stopped ends the connection when a part of it has ended.
func (c *conn) stopped(part string, err error) {
	switch {
	case c.ctx.Err() != nil:
	case errors.Is(err, eventstore.ErrFenced):
		c.close(errFenced)
	default:
		c.s.log.Warn("link: the "+part+" stopped", "agent_id", c.agentID, "error", err)
		c.close(status.Error(codes.Unavailable, "link: the "+part+" stopped"))
	}
}

func (c *conn) write() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case f := <-c.out:
			if err := c.stream.Send(f); err != nil {
				c.close(err)
				return
			}
		}
	}
}

func (c *conn) handle(f *linkv1.DaemonFrame) {
	switch fr := f.GetFrame().(type) {
	case *linkv1.DaemonFrame_Append:
		c.appendFrame(fr.Append)
	case *linkv1.DaemonFrame_Partial:
		c.partial(fr.Partial)
	case *linkv1.DaemonFrame_Progress:
		c.progress(fr.Progress)
	case *linkv1.DaemonFrame_LiveReport:
		c.liveReport(fr.LiveReport)
	case *linkv1.DaemonFrame_HarnessReport:
		c.harnessReport(fr.HarnessReport)
	case *linkv1.DaemonFrame_Reply:
		c.reply(fr.Reply)
	case *linkv1.DaemonFrame_Heartbeat:
		c.fetched.Store(fr.Heartbeat.GetRelease() != "")
	case *linkv1.DaemonFrame_Hello:
		c.close(status.Error(codes.InvalidArgument, "link: Hello is only the first frame"))
	default:
		c.s.log.Warn("link: an unknown frame", "agent_id", c.agentID)
	}
}

func (c *conn) reply(r *linkv1.Reply) {
	c.mu.Lock()
	ch, ok := c.pending[r.GetRequestId()]
	delete(c.pending, r.GetRequestId())
	c.mu.Unlock()
	if ok {
		ch <- r
	}
}

func (c *conn) request(ctx context.Context, req *linkv1.Request) *linkv1.Reply {
	ch := make(chan *linkv1.Reply, 1)
	c.mu.Lock()
	c.pending[req.GetRequestId()] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, req.GetRequestId())
		c.mu.Unlock()
	}()
	select {
	case c.out <- &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Request{Request: req}}:
	case <-ctx.Done():
		return nil
	case <-c.ctx.Done():
		return nil
	}
	select {
	case r := <-ch:
		return r
	case <-ctx.Done():
		return nil
	case <-c.ctx.Done():
		return nil
	}
}
