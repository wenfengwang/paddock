// SPDX-License-Identifier: AGPL-3.0-only

package lifecycletest

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory/directorytest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/link"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b/e2bfake"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

// TestMessageToAPausedAwakeSandbox is a message for an awake agent whose
// sandbox E2B paused outside the rotation: its daemon is silent, and the
// gateway has the runtime resume the sandbox well before hang detection.
func TestMessageToAPausedAwakeSandbox(t *testing.T) {
	ctx := context.Background()
	f := e2bfake.New()
	t.Cleanup(f.Close)
	f.OnRun = func(id, user string, argv []string) (sandbox.RunResult, bool) {
		if strings.Contains(argv[len(argv)-1], " supervise") {
			return sandbox.RunResult{Stdout: ensured}, true
		}
		return sandbox.RunResult{}, false
	}
	svcs := newServices(t, f.Provider(), true, apiFake{}, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now,
		rtlifecycle.Timings{FilePoll: 10 * time.Millisecond})
	rt, gw := svcs.rt.Lifecycle(), svcs.gw.Lifecycle()
	agent := ids.New("agt")
	if _, err := svcs.gw.Control().CreateAgent(ctx, control.CreateAgent{AgentID: agent, EventID: ids.New("evt"),
		Commit: directorytest.Create(&linkv1.Definition{Harness: "claude-code"}), Requester: user}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svcs.deleteAgent(t, agent) })
	if err := rt.Wake(ctx, agent, "file", ""); err != nil {
		t.Fatal(err)
	}
	awake := func() *rtlifecycle.Record {
		t.Helper()
		deadline := time.Now().Add(wait)
		for {
			r, err := rt.Record(ctx, agent)
			if err != nil {
				t.Fatal(err)
			}
			if r != nil && r.State == rtlifecycle.Awake && r.Op == nil {
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("not awake: %+v", r)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	r := awake()

	token, err := svcs.credKey.Issue(signedtoken.AudienceGateway, agent, "prj_1", time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithCancel(signedtoken.WithBearer(ctx, token))
	t.Cleanup(cancel)
	stream, err := linkv1.NewDaemonGatewayClient(svcs.gateway).Connect(dctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&linkv1.DaemonFrame{Frame: &linkv1.DaemonFrame_Hello{Hello: &linkv1.Hello{
		AgentId: agent, DaemonVersion: "0.1.0", ProtocolVersion: link.ProtocolVersion, InstanceId: "inst-1", Start: linkv1.Start_START_FIRST_BOOT,
	}}}); err != nil {
		t.Fatal(err)
	}
	if f, err := stream.Recv(); err != nil || f.GetWelcome() == nil {
		t.Fatalf("no Welcome: %v %v", f, err)
	}
	var asked atomic.Int64
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				return
			}
			if f.GetRequest().GetQuery() == linkv1.Query_QUERY_WORK {
				asked.Add(1)
			}
		}
	}()

	f.Expire(r.SandboxID)
	if f.Box(r.SandboxID).State != e2b.StatePaused {
		t.Fatal("the fake did not pause the sandbox")
	}
	before := len(f.Calls())
	start := time.Now()
	gw.Wake(ctx, agent, "message", ids.New("evt"))
	deadline := start.Add(wait)
	for !slices.Contains(f.Calls()[before:], "resume "+r.SandboxID) {
		if time.Now().After(deadline) {
			t.Fatalf("the paused sandbox was not resumed within %v of the message; calls %v", wait, f.Calls()[before:])
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("resumed %v after the message", time.Since(start).Round(100*time.Millisecond))
	after := awake()
	if !after.StartedAt.After(r.StartedAt) || after.WakeNumber != r.WakeNumber || f.Box(r.SandboxID).State != e2b.StateRunning || asked.Load() == 0 {
		t.Fatalf("after the resume: %+v, sandbox %s, work requests %d", after, f.Box(r.SandboxID).State, asked.Load())
	}
}
