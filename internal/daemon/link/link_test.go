// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func TestOverflowAndDisconnectedSends(t *testing.T) {
	c := New(Config{MaxUnacked: 1})
	if err := c.Store(); err != nil {
		t.Fatal(err)
	}
	if err := c.Store(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("second store: %v", err)
	}
	if c.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}) {
		t.Fatal("a live frame was sent while disconnected")
	}
	c.ack(&linkv1.Ack{UpToFrame: 5})
	if c.Unacked() != 1 {
		t.Fatal("an ack dropped a frame never sent on this connection")
	}
}

func TestWhatNoMessageCanHoldIsNotSent(t *testing.T) {
	var log strings.Builder
	c := New(Config{Log: slog.New(slog.NewTextHandler(&log, nil))})
	c.up = true
	sized := func(size int) *linkv1.Event { return &linkv1.Event{Id: strings.Repeat("x", size)} }
	reply := &linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Reply{Reply: &linkv1.Reply{RequestId: strings.Repeat("x", server.MaxMessage)}}}
	if err := c.Store(sized(server.MaxMessage)); err != nil || c.Send(reply) || c.Unacked() != 0 || len(c.queue) != 0 {
		t.Fatalf("%v, %d frames wait for an ack, %d are sent", err, c.Unacked(), len(c.queue))
	}
	if n := strings.Count(log.String(), "too large"); n != 2 {
		t.Fatalf("the log says it %d times:\n%s", n, log.String())
	}
	text := &corev1.MessageCreatedData{Message: &corev1.Message{Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: "caf\xe9 \xff"}}}}
	if err := c.Store(&linkv1.Event{Data: corejson.EventData(text)}); err != nil || c.Unacked() != 0 || !strings.Contains(log.String(), "invalid UTF-8") || strings.Contains(log.String(), "caf") {
		t.Fatalf("a text that is not UTF-8: %v, %d frames wait for an ack, the log says\n%s", err, c.Unacked(), log.String())
	}
	if err := c.Store(sized(server.MaxMessage - 40)); err != nil || c.Unacked() != 1 {
		t.Fatalf("%v, %d frames wait for an ack", err, c.Unacked())
	}
	c.queue[0].frame.GetAppend().Frame = math.MaxUint64
	if n := proto.Size(c.queue[0].frame); n > server.MaxMessage {
		t.Fatalf("the frame has %d bytes with its number", n)
	}
}

type connects struct {
	linkv1.DaemonGatewayClient
	connect func() (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error)
}

func (c connects) Connect(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error) {
	return c.connect()
}

// oneFrame is a connection that ends after the first frame of its gateway.
type oneFrame struct {
	grpc.ClientStream
	first *linkv1.GatewayFrame
}

func (*oneFrame) Send(*linkv1.DaemonFrame) error { return nil }

func (*oneFrame) CloseSend() error { return nil }

func (a *oneFrame) Recv() (*linkv1.GatewayFrame, error) {
	f := a.first
	if a.first = nil; f == nil {
		return nil, io.EOF
	}
	return f, nil
}

// slow is a connection whose gateway takes one frame for each value of takes.
type slow struct {
	grpc.ClientStream
	ctx     context.Context
	takes   chan struct{}
	taken   chan string
	welcome chan struct{}
}

func (s *slow) Send(f *linkv1.DaemonFrame) error {
	if f.GetHello() != nil {
		close(s.welcome)
		return nil
	}
	<-s.takes
	switch f.GetFrame().(type) {
	case *linkv1.DaemonFrame_Append:
		s.taken <- fmt.Sprintf("event %d", f.GetAppend().GetFrame())
	case *linkv1.DaemonFrame_Partial:
		s.taken <- f.GetPartial().GetData().GetMessageId() + ": " + f.GetPartial().GetData().GetText()
	case *linkv1.DaemonFrame_Progress:
		s.taken <- f.GetProgress().GetData().GetCallId() + ": " + f.GetProgress().GetData().GetText()
	}
	return nil
}

func (s *slow) Recv() (*linkv1.GatewayFrame, error) {
	select {
	case <-s.welcome:
		s.welcome = nil
		return &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Welcome{Welcome: &linkv1.Welcome{}}}, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestANewerStateOfATextTakesThePlaceOfTheOneThatWaits(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	gw := &slow{ctx: ctx, takes: make(chan struct{}), taken: make(chan string, 10), welcome: make(chan struct{})}
	c := New(Config{Hello: &linkv1.Hello{}, Client: connects{connect: func() (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error) {
		return gw, nil
	}}})
	welcomed := make(chan struct{})
	go c.Run(ctx, func(Inbound) { close(welcomed) })
	<-welcomed
	event := func() {
		if err := c.Store(); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(session, id, text string) {
		c.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Partial{Partial: &linkv1.Partial{SessionId: session, Data: &corev1.MessagePartialData{MessageId: id, Text: text}}}})
	}
	output := func(text string) {
		c.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Progress{Progress: &linkv1.Progress{SessionId: "ses_1", Data: &corev1.MessageProgressData{CallId: "call_1", Text: text}}}})
	}
	event()
	reply("ses_1", "msg_1", "One")
	event()
	output("1")
	reply("ses_2", "msg_2", "Two")
	for range 1000 {
		reply("ses_1", "msg_1", "One word")
		output("12")
	}
	event()
	close(gw.takes)
	var got []string
	for range 6 {
		got = append(got, <-gw.taken)
	}
	if want := []string{"event 1", "msg_1: One word", "event 2", "call_1: 12", "msg_2: Two", "event 3"}; !slices.Equal(got, want) {
		t.Errorf("the gateway got %q, want %q", got, want)
	}
}

// waits is a clock on which every wait is over at once, except those in never, by their number: when one of them
// begins, its function is called.
type waits struct {
	clock.Clock
	never map[int]func()
	all   []time.Duration
}

func (w *waits) AfterFunc(d time.Duration, f func()) clock.Timer {
	w.all = append(w.all, d)
	if during, ok := w.never[len(w.all)]; ok {
		during()
		return clock.NewFake(time.Time{}).AfterFunc(d, f)
	}
	return w.Clock.AfterFunc(0, f)
}

func TestTheWaitBeforeTheNextConnection(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	w := &waits{Clock: clock.Real()}
	tries := 0
	c := New(Config{Clock: w, Hello: &linkv1.Hello{}, Client: connects{connect: func() (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error) {
		switch tries++; tries {
		case 3, 4:
			return &oneFrame{first: &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Refused{Refused: &linkv1.Refused{}}}}, nil
		case 12:
			return &oneFrame{first: &linkv1.GatewayFrame{Frame: &linkv1.GatewayFrame_Welcome{Welcome: &linkv1.Welcome{}}}}, nil
		case 14:
			stop()
		}
		return nil, status.Error(codes.Unavailable, "the gateway is down")
	}}})
	if err := c.Run(ctx, func(Inbound) {}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	const ms = time.Millisecond
	want := []time.Duration{100 * ms, 200 * ms, 400 * ms, 800 * ms, 1600 * ms, 3200 * ms, 6400 * ms, 12800 * ms, 25600 * ms, 30000 * ms, 30000 * ms, 100 * ms, 200 * ms}
	if !slices.Equal(w.all, want) {
		t.Errorf("the waits are %v, want %v", w.all, want)
	}
}

func TestANewConnectionIsNotWaitedFor(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	redialed := make(chan struct{}, 1)
	redial := func() { redialed <- struct{}{} }
	w := &waits{Clock: clock.Real(), never: map[int]func(){4: redial, 5: func() {}}}
	tries := 0
	c := New(Config{Clock: w, Redialed: redialed, Hello: &linkv1.Hello{}, Client: connects{connect: func() (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error) {
		switch tries++; tries {
		case 5:
			redial()
		case 8:
			stop()
		}
		return nil, status.Error(codes.Unavailable, "the gateway is down")
	}}})
	if err := c.Run(ctx, func(Inbound) {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v, in the waits %v", err, w.all)
	}
	const ms = time.Millisecond
	want := []time.Duration{100 * ms, 200 * ms, 400 * ms, 800 * ms, 100 * ms, 100 * ms, 200 * ms}
	if !slices.Equal(w.all, want) {
		t.Errorf("the waits are %v, want %v", w.all, want)
	}
}
