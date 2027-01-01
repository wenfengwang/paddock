// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2b

package e2b

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/sandboxtest"
)

func realProvider(t *testing.T) (*Provider, string) {
	key, template, releases := os.Getenv("E2B_API_KEY"), os.Getenv("E2B_TEMPLATE"), os.Getenv("PADDOCK_DAEMON_RELEASES_URL")
	if key == "" || template == "" || releases == "" {
		t.Skip("E2B_API_KEY, E2B_TEMPLATE (an image with paddockd) and PADDOCK_DAEMON_RELEASES_URL not set")
	}
	return NewProvider(key, "e2b.app", http.DefaultClient, daemonrelease.New(releases, http.DefaultClient)), template
}

// baseSandbox is one of E2B's own image, without paddockd.
func baseSandbox(t *testing.T, name string) (*Provider, string) {
	key := os.Getenv("E2B_API_KEY")
	if key == "" {
		t.Skip("E2B_API_KEY not set")
	}
	p := NewProvider(key, "e2b.app", http.DefaultClient, nil)
	id, err := p.Create(context.Background(), sandbox.CreateRequest{Image: "base", Key: fmt.Sprintf("paddock-e2btest-%d", time.Now().UnixNano()),
		Metadata: map[string]string{"paddock_agent_id": fmt.Sprintf("agt_e2btest_%s_%d", name, time.Now().Unix()), "paddock_env": "e2btest"}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { p.Kill(context.Background(), id) })
	return p, id
}

type execution struct {
	box
	StartedAt time.Time
	Lifecycle struct{ OnTimeout string }
}

func (p *Provider) execution(id string) (execution, error) {
	var out execution
	_, err := p.call(context.Background(), "get", http.MethodGet, "/sandboxes/"+id, "", nil, &out)
	return out, err
}

func TestRealContract(t *testing.T) {
	sandboxtest.Run(t, func(t *testing.T) sandboxtest.Setup {
		p, template := realProvider(t)
		return sandboxtest.Setup{
			Provider:    p,
			Image:       template,
			Unreachable: NewProvider("key", "e2b.invalid", http.DefaultClient, p.Releases),
			Inspect:     sandboxtest.InspectRoot(p),
			RootOwner:   "root",
			ListLags:    5 * time.Second,
		}
	})
}

func TestRealLifecycle(t *testing.T) {
	p, template := realProvider(t)
	ctx := context.Background()
	agent := fmt.Sprintf("agt_e2btest_lifecycle_%d", time.Now().Unix())
	md := map[string]string{"paddock_agent_id": agent, "paddock_env": "e2btest"}
	idem := fmt.Sprintf("paddock-e2btest-%d", time.Now().UnixNano())

	if _, err := p.KeepAlive(ctx, "i0paddock0nosuch0sbx"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive of an unknown sandbox = %#v, want E2B's not found", err)
	}

	req := sandbox.CreateRequest{Image: template, Metadata: md, Key: idem}
	id, err := p.Create(ctx, req)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Logf("sandbox %s", id)
	t.Cleanup(func() {
		found, _ := p.List(context.WithoutCancel(ctx), md)
		for _, other := range found {
			if other != id {
				p.Kill(context.WithoutCancel(ctx), other)
			}
		}
		if err := p.Kill(context.WithoutCancel(ctx), id); err != nil {
			t.Errorf("cleanup kill %s: %v", id, err)
		}
	})
	if again, err := p.Create(ctx, req); err != nil || again != id {
		t.Fatalf("a create retried with its key = %q, %v; want %s", again, err, id)
	}
	var found []string
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		if found, err = p.List(ctx, md); err != nil || len(found) > 0 {
			break
		}
	}
	if err != nil || len(found) != 1 || found[0] != id {
		t.Fatalf("List = %+v, %v; want the one sandbox %s", found, err, id)
	}
	if again, err := p.Create(ctx, req); err != nil || again != id {
		t.Fatalf("a create retried with its key once listed = %q, %v; want %s", again, err, id)
	}
	sb, err := p.execution(id)
	if err != nil || sb.State != StateRunning || sb.Lifecycle.OnTimeout != "pause" || sb.EndAt.IsZero() {
		t.Fatalf("the sandbox after Create = %+v, %v", sb, err)
	}
	started := sb.StartedAt

	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if sb, err = p.execution(id); err != nil || sb.State != StatePaused {
		t.Fatalf("the sandbox after Pause = %+v, %v", sb, err)
	}
	t.Logf("paused: endAt %v", sb.EndAt)
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause of a paused sandbox: %v", err)
	}

	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("Resume (connect): %v", err)
	}
	if sb, err = p.execution(id); err != nil || sb.State != StateRunning || !sb.StartedAt.After(started) {
		t.Fatalf("the sandbox after Resume = %+v, %v; want a new execution after %v", sb, err, started)
	}
	if err := p.connect(ctx, id, false); err != nil {
		t.Fatalf("connect to a running sandbox: %v", err)
	}

	kept, err := p.KeepAlive(ctx, id)
	if err != nil || kept.State != sandbox.StateRunning || kept.RunEnd.Before(time.Now().Add(30*time.Minute)) {
		t.Fatalf("KeepAlive = %+v, %v; want a run end at least 30 minutes away", kept, err)
	}
	t.Logf("keepalive run end %v", kept.RunEnd)

	second := sb.StartedAt
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("rotation pause: %v", err)
	}
	if _, err := p.Resume(ctx, id); err != nil {
		t.Fatalf("rotation resume: %v", err)
	}
	if sb, err = p.execution(id); err != nil || sb.State != StateRunning || !sb.StartedAt.After(second) {
		t.Fatalf("the sandbox after the rotation = %+v, %v", sb, err)
	}

	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := p.Kill(ctx, id); err != nil {
		t.Fatalf("Kill of a killed sandbox: %v", err)
	}
	var gerr error
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
		if _, gerr = p.KeepAlive(ctx, id); errors.Is(gerr, sandbox.ErrNotFound) {
			break
		}
	}
	if !errors.Is(gerr, sandbox.ErrNotFound) {
		t.Fatalf("KeepAlive after Kill = %v", gerr)
	}
	if err := p.connect(ctx, id, false); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("connect after Kill = %#v, want not found", err)
	}
	if err := p.act(ctx, "timeout", http.MethodPost, id, "/timeout", map[string]any{"timeout": 60}); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("a timeout after Kill = %v, want not found", err)
	}
	if err := p.act(ctx, "pause", http.MethodPost, id, "/pause", nil); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("a pause after Kill = %v, want not found", err)
	}
}

func TestRealKeepaliveOfAPausedSandbox(t *testing.T) {
	ctx := context.Background()
	p, id := baseSandbox(t, "paused")
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	err := p.act(ctx, "timeout", http.MethodPost, id, "/timeout", map[string]any{"timeout": runSeconds})
	t.Logf("a timeout of a paused sandbox = %v", err)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("a timeout of a paused sandbox = %v", err)
	}
	if sb, err := p.KeepAlive(ctx, id); err != nil || sb.State != sandbox.StatePaused {
		t.Fatalf("KeepAlive = %+v, %v", sb, err)
	}
}

func TestRealEgressRules(t *testing.T) {
	ctx := context.Background()
	p, id := baseSandbox(t, "egress")
	stamp := time.Now().UnixNano()
	first, second := fmt.Sprintf("dummylit%da", stamp), fmt.Sprintf("dummylit%db", stamp)
	write := func(v string) error {
		return sandboxtest.Write(ctx, p, id, sandbox.Files{Secrets: sandbox.Secrets{Credentials: []sandbox.Credential{{Audience: "gateway", Host: "httpbin.org", Token: v}}}})
	}
	set := func(v string) {
		t.Helper()
		if err := write(v); err != nil {
			t.Fatalf("write the secrets: %v", err)
		}
	}
	run := func(script string) string {
		t.Helper()
		res, err := p.RunRoot(ctx, id, script)
		if err != nil {
			t.Fatalf("run %q: %v", script, err)
		}
		return res.Stdout
	}
	echo := func() string {
		t.Helper()
		return run(`curl -s -m 20 -H 'Authorization: Bearer placeholder' https://httpbin.org/headers`)
	}
	set(first)
	if got := echo(); !strings.Contains(got, "Bearer "+first) || strings.Contains(got, "placeholder") {
		t.Fatalf("the rule's value did not replace the placeholder: %s", got)
	}
	if got := run(`curl -s -m 20 -o /dev/null -w '%{http_code}' https://example.com`); got != "200" {
		t.Fatalf("a host without a rule after the update: %q", got)
	}
	if got := run(`grep -rlaE 'dummyli[t]` + fmt.Sprint(stamp) + `' /etc /home /root /tmp /run /opt /var 2>/dev/null; for p in /proc/[0-9]*; do grep -qaE 'dummyli[t]` + fmt.Sprint(stamp) + `' $p/environ $p/cmdline 2>/dev/null && echo $p; done; true`); strings.TrimSpace(got) != "" {
		t.Fatalf("the sandbox holds the rule's value: %s", got)
	}
	set(second)
	if got := echo(); !strings.Contains(got, "Bearer "+second) {
		t.Fatalf("the new value did not reach a new connection: %s", got)
	}
	if err := p.Pause(ctx, id); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	t.Logf("the secrets written into a paused sandbox = %v", write(first))
	if err := p.connect(ctx, id, false); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if got := echo(); !strings.Contains(got, "Bearer "+second) {
		t.Fatalf("the rule after a pause and a resume: %s", got)
	}
	set(first)
	if got := echo(); !strings.Contains(got, "Bearer "+first) {
		t.Fatalf("the rule written after the resume: %s", got)
	}
}
