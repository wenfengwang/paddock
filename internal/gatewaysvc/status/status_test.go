// SPDX-License-Identifier: AGPL-3.0-only

package status_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/status"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

var _ status.Link = (*link.Server)(nil)

const agent = "agt_1"

type runtime struct {
	svcv1.UnimplementedRuntimeServer
	states map[string]string
}

func (r runtime) GetSandboxStates(context.Context, *svcv1.GetSandboxStatesRequest) (*svcv1.GetSandboxStatesResponse, error) {
	return &svcv1.GetSandboxStatesResponse{States: r.states}, nil
}

func states(t *testing.T, says map[string]string) (map[string]string, error) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	svcv1.RegisterRuntimeServer(g, runtime{states: says})
	go g.Serve(lis)
	t.Cleanup(g.Stop)
	cc, err := grpc.NewClient("passthrough:///runtime",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return status.New(status.Options{Runtime: svcv1.NewRuntimeClient(cc)}).SandboxStates(t.Context(), []string{agent})
}

func TestSandboxStates(t *testing.T) {
	for state, want := range map[string]string{"awake": "awake", "lost": "lost", "": "sleeping"} {
		says := map[string]string{}
		if state != "" {
			says[agent] = state
		}
		if st, err := states(t, says); err != nil || st[agent] != want {
			t.Fatalf("runtime %q: states %v, %v", state, st, err)
		}
	}
	if _, err := states(t, map[string]string{agent: "pausing"}); err == nil {
		t.Fatal("a state 261 does not define was served")
	}
}

type daemon struct {
	work  *linkv1.Work
	err   error
	asked int
}

func (d *daemon) Work(context.Context, string, time.Time) (*linkv1.Work, error) {
	d.asked++
	return d.work, d.err
}

func TestHolds(t *testing.T) {
	holds := func(d *daemon) *corev1.StringList {
		return status.New(status.Options{Link: d}).Holds(t.Context(), agent)
	}
	d := &daemon{work: &linkv1.Work{Hold: true, Holds: &corev1.StringList{Values: []string{"exec", "activity"}}}}
	if h := holds(d); !slices.Equal(h.GetValues(), []string{"exec", "activity"}) || d.asked != 1 {
		t.Fatalf("holds %v, asked %d times", h, d.asked)
	}
	if h := holds(&daemon{work: &linkv1.Work{Holds: &corev1.StringList{}}}); h == nil || len(h.GetValues()) != 0 {
		t.Fatalf("nothing holds: %v; want an empty list", h)
	}
	if h := holds(&daemon{work: &linkv1.Work{Hold: true}}); h != nil {
		t.Fatalf("a Work reply with holds unset: %v; want null holds", h)
	}
	if h := holds(&daemon{}); h != nil {
		t.Fatalf("no daemon answers: %v; want null holds", h)
	}
	if h := holds(&daemon{err: errors.New("the link registry is unavailable")}); h != nil {
		t.Fatalf("a failing link: %v; want null holds", h)
	}
}
