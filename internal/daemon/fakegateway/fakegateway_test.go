// SPDX-License-Identifier: AGPL-3.0-only

package fakegateway_test

import (
	"context"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/link"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func connect(t *testing.T, g *fakegateway.Gateway) *link.Client {
	c := link.New(link.Config{Client: g.Client(), Clock: clock.NewFake(time.Now()),
		Hello: &linkv1.Hello{AgentId: "agt_1", InstanceId: "dmn_1", Start: linkv1.Start_START_FIRST_BOOT}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Run(ctx, func(link.Inbound) {}); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	g.Wait(c.Connected)
	return c
}

func accepted(sid, msgID string) *linkv1.Event {
	return &linkv1.Event{Id: ids.New("evt"), Type: "message.accepted", SessionId: proto.String(sid), ThreadId: proto.String("main"),
		Actor: &corev1.Actor{Kind: "user"}, OccurredAt: corejson.FormatTime(time.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_MessageAccepted{MessageAccepted: &corev1.MessageAcceptedData{MessageId: msgID}}}}
}

func TestChecksRejectAFrameWhole(t *testing.T) {
	g := fakegateway.New(t, "agt_1")
	g.OpenSession("ses_1", "")
	c := connect(t, g)
	g.ExpectViolation("not queued")
	bad := accepted("ses_1", "msg_nope")
	ok := &linkv1.Event{Id: ids.New("evt"), Type: "session.thread.started", SessionId: proto.String("ses_1"), ThreadId: proto.String("main"),
		Actor: &corev1.Actor{Kind: "system"}, OccurredAt: corejson.FormatTime(time.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main"}}}}
	if err := c.Store(ok, bad); err != nil {
		t.Fatal(err)
	}
	g.Wait(func() bool { return c.Unacked() == 0 })
	if len(g.Rejected()) != 1 || len(g.SessionLog("ses_1")) != 1 {
		t.Fatalf("rejected %v, log %v", g.Rejected(), g.SessionLog("ses_1"))
	}
}

func TestAFrameSentTwiceIsAppendedOnce(t *testing.T) {
	g := fakegateway.New(t, "agt_1")
	g.OpenSession("ses_1", "")
	c := connect(t, g)
	ev := &linkv1.Event{Id: ids.New("evt"), Type: "session.thread.started", SessionId: proto.String("ses_1"), ThreadId: proto.String("main"),
		Actor: &corev1.Actor{Kind: "system"}, OccurredAt: corejson.FormatTime(time.Now()),
		Data: &corev1.EventData{Data: &corev1.EventData_SessionThreadStarted{SessionThreadStarted: &corev1.SessionThreadStartedData{Kind: "main"}}}}
	_ = c.Store(ev)
	_ = c.Store(ev)
	g.Wait(func() bool { return c.Unacked() == 0 })
	if n := len(g.SessionLog("ses_1")); n != 2 {
		t.Fatalf("%d events", n)
	}
}

func TestBadEventsAreViolations(t *testing.T) {
	g := fakegateway.New(t, "agt_1")
	g.OpenSession("ses_1", "")
	c := connect(t, g)
	cases := []*linkv1.Event{
		{Id: "x", Type: "session.thread.started"},
		{Id: ids.New("evt"), Type: "agent.sandbox.slept", Actor: &corev1.Actor{Kind: "system"}, OccurredAt: corejson.FormatTime(time.Now()),
			Data: &corev1.EventData{Data: &corev1.EventData_AgentSandboxSlept{AgentSandboxSlept: &corev1.AgentSandboxSleptData{}}}},
		{Id: ids.New("evt"), Type: "session.turn.ended", SessionId: proto.String("ses_1"), ThreadId: proto.String("main"), TurnId: proto.String("trn_x"),
			Actor: &corev1.Actor{Kind: "agent"}, OccurredAt: corejson.FormatTime(time.Now()),
			Data: &corev1.EventData{Data: &corev1.EventData_SessionTurnEnded{SessionTurnEnded: &corev1.SessionTurnEndedData{Outcome: "completed"}}}},
	}
	for _, ev := range cases {
		_ = c.Store(ev)
	}
	g.Wait(func() bool { return c.Unacked() == 0 })
	if n := len(g.Violations()); n != len(cases) {
		t.Fatalf("violations %v", g.Violations())
	}
	g.ExpectViolation("")
}
