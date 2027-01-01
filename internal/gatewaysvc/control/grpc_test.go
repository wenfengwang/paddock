// SPDX-License-Identifier: AGPL-3.0-only

package control_test

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/server"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

func (e *env) client() svcv1.GatewayClient {
	lis := bufconn.Listen(1 << 20)
	g := server.NewGRPCServer(slog.New(slog.DiscardHandler))
	e.svc.Register(g, nil)
	go g.Serve(lis)
	e.t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///gateway",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cc.Close() })
	return svcv1.NewGatewayClient(cc)
}

func TestGatewayService(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	req := &svcv1.Requester{Actor: user.Actor}
	if _, err := e.svc.CreateAgent(e.ctx, e.creation(&linkv1.Definition{Harness: "codex",
		Config: &corev1.Config{SmallModel: ptr("gpt-5.5-mini"), Skills: []*corev1.SkillConfig{{Name: "review", Enabled: true}}}})); err != nil {
		t.Fatal(err)
	}
	meta, _ := structpb.NewStruct(map[string]any{"team": "infra", "tier": nil})
	if _, err := c.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), Requester: req, Metadata: meta}); err != nil {
		t.Fatal(err)
	}
	if c := e.last().GetData().GetAgentMetadataUpdated().GetChanges(); len(c) != 1 || c["team"].GetTo().GetStringValue() != "infra" {
		t.Fatalf("agent.metadata.updated changes %v", c)
	}
	sts, err := c.GetAgentStates(e.ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{e.agent, ids.New("agt"), e.agent}})
	if err != nil || len(sts.GetStates()) != 1 {
		t.Fatalf("GetAgentStates = %v, %v", sts, err)
	}
	st := sts.GetStates()[e.agent]
	live, err := directory.Live(e.ctx, e.db.Pool, e.agent)
	if err != nil {
		t.Fatal(err)
	}
	if st.GetCommit() != live.CommitID || !st.GetSelfEdit() || st.GetHarness() != "codex" ||
		st.GetConfig().GetSmallModel() != "gpt-5.5-mini" || len(st.GetConfig().GetSkills()[0].GetFiles()) != 0 ||
		st.GetMetadata().GetFields()["team"].GetStringValue() != "infra" || st.GetSandbox() != "sleeping" {
		t.Fatalf("GetAgentStates = %v", st)
	}
	if _, err := c.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), Requester: req, SelfEdit: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	sts, err = c.GetAgentStates(e.ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{e.agent}})
	if st := sts.GetStates()[e.agent]; err != nil || st.GetSelfEdit() {
		t.Fatalf("GetAgentStates after self_edit = false: %v, %v", st, err)
	}

	for name, tc := range map[string]struct {
		call func() error
		want codes.Code
	}{
		"invalid event id": {func() error {
			_, err := c.DeleteAgent(e.ctx, &svcv1.DeleteAgentRequest{AgentId: e.agent, EventId: "x", Requester: req})
			return err
		}, codes.InvalidArgument},
		"unknown agent": {func() error {
			_, err := c.DeleteAgent(e.ctx, &svcv1.DeleteAgentRequest{AgentId: ids.New("agt"), EventId: evt(), Requester: req})
			return err
		}, codes.NotFound},
		"purge of a live agent": {func() error {
			return e.svc.PurgeAgent(e.ctx, e.agent)
		}, codes.FailedPrecondition},
		"metadata key too long": {func() error {
			long, _ := structpb.NewStruct(map[string]any{strings.Repeat("k", 129): 1})
			_, err := c.UpdateAgent(e.ctx, &svcv1.UpdateAgentRequest{AgentId: e.agent, EventId: evt(), Requester: req, Metadata: long})
			return err
		}, codes.InvalidArgument},
		"created twice": {func() error {
			_, err := e.svc.CreateAgent(e.ctx, e.creation(&linkv1.Definition{}))
			return err
		}, codes.FailedPrecondition},
	} {
		if got := status.Code(tc.call()); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	if _, err := c.DeleteAgent(e.ctx, &svcv1.DeleteAgentRequest{AgentId: e.agent, EventId: evt(), Requester: req}); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PurgeAgent(e.ctx, e.agent); err != nil {
		t.Fatal(err)
	}
	if sts, err := c.GetAgentStates(e.ctx, &svcv1.GetAgentStatesRequest{AgentIds: []string{e.agent}}); err != nil || len(sts.GetStates()) != 0 {
		t.Fatalf("state after purge = %v, %v", sts, err)
	}
}
