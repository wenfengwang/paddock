// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"net"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func (e *env) hello(instance string) error {
	e.t.Helper()
	cc, err := grpc.NewClient("passthrough:///gw1",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return e.lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	stream, err := linkv1.NewDaemonGatewayClient(cc).Connect(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{
		AgentId: e.agent, DaemonVersion: "0.1.0", ProtocolVersion: link.ProtocolVersion, InstanceId: instance, Start: linkv1.Start_START_FIRST_BOOT,
	}}}); err != nil {
		e.t.Fatal(err)
	}
	for {
		f, err := stream.Recv()
		if err != nil {
			return err
		}
		if f.GetWelcome() != nil {
			return nil
		}
	}
}

func TestRecreatedEndsTheLoss(t *testing.T) {
	e := newEnv(t)
	e.createSession()
	lost := sandboxEvent(e, "agent.sandbox.lost", &corev1.EventData{Data: &corev1.EventData_AgentSandboxLost{AgentSandboxLost: &corev1.AgentSandboxLostData{Message: "gone"}}})
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, lost); err != nil {
		t.Fatal(err)
	}
	if err := e.hello("inst-1"); err == nil {
		t.Fatal("a Hello while the sandbox is lost was welcomed")
	}
	rc := sandboxEvent(e, "agent.sandbox.recreated", &corev1.EventData{Data: &corev1.EventData_AgentSandboxRecreated{AgentSandboxRecreated: &corev1.AgentSandboxRecreatedData{}}})
	rc.Requester = &svcv1.Requester{Actor: &corev1.Actor{Kind: "user", Id: ptr("usr_1")}}
	if _, err := e.svc.AppendSandboxEvent(e.ctx, e.agent, rc); err != nil {
		t.Fatal(err)
	}
	if err := e.hello("inst-2"); err != nil {
		t.Fatalf("a Hello after recreated: %v", err)
	}
	if got := types(e.events(0)); got[len(got)-1] != "agent.sandbox.recreated" {
		t.Fatalf("events %v", got)
	}
}
