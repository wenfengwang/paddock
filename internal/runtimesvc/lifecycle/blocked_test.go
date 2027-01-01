// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/netcause/leaktest"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/netguard"
	"github.com/wenfengwang/paddock/internal/runtimesvc/providerfake"
	"github.com/wenfengwang/paddock/internal/runtimesvc/service"
	"github.com/wenfengwang/paddock/internal/runtimesvc/ssh/sshtest"
)

func TestSSHInstanceOnABlockedAddress(t *testing.T) {
	s := sshtest.Start(t)
	host, port := s.Endpoint()
	machine, _ := json.Marshal(map[string]any{"host": host, "port": port, "user": "root", "privateKey": s.UserKey(),
		"hostKey": s.AuthorizedHostKey()})
	inst := newInstances()
	inst.add("sbp_1", "ssh", string(machine))
	pc := service.NewProviders(providerfake.Daemons,
		[]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")})
	e := newEnvWith(t, e2bKit(t), apiFake{instances: inst}, func(o *lifecycle.Options) { o.Open = pc.Open })
	inst.name(e.agent, "sbp_1")
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	r := e.settle("the failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if r.State != lifecycle.Sleeping || r.SandboxID != "" {
		t.Fatalf("the record: %+v", r)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "wake failed") || !strings.Contains(logs, "the deployment blocks connections to this address") {
		t.Fatalf("the ops log: %s", logs)
	}
	if n := len(s.Ran()); n != 0 {
		t.Fatalf("the machine ran %d commands", n)
	}
}

func TestWakeFailedNamesNoBlockedAddress(t *testing.T) {
	s := sshtest.Start(t)
	host, port := s.Endpoint()
	machine, _ := json.Marshal(map[string]any{"host": host, "port": port, "user": "root", "privateKey": s.UserKey(),
		"hostKey": s.AuthorizedHostKey()})
	inst := newInstances()
	inst.add("sbp_1", "ssh", string(machine))
	g := netguard.New(nil)
	metadata := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return g.DialContext(ctx, network, "169.254.169.254:22")
	}
	pc := service.NewProvidersOn(providerfake.Daemons,
		service.Network{Vendors: g.HTTPClient(), Releases: http.DefaultClient, Dial: metadata})
	e := newEnvWith(t, e2bKit(t), apiFake{instances: inst}, func(o *lifecycle.Options) { o.Open = pc.Open })
	inst.name(e.agent, "sbp_1")
	if err := e.svc.Wake(e.ctx, e.agent, "message", ids.New("evt")); err != nil {
		t.Fatal(err)
	}
	r := e.settle("the failed wake", func(r *lifecycle.View) bool { return r.Failures == 1 })
	if r.WakeError == "" || !strings.Contains(r.WakeError, "the deployment blocks connections") {
		t.Fatalf("the record: %+v", r)
	}
	supplied := net.JoinHostPort(host, strconv.Itoa(port))
	leaktest.NoForeignAddresses(t, r.WakeError, supplied)
	leaktest.NoForeignAddresses(t, r.LastWakeError, supplied)
}
