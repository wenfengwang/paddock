// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/config"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
)

const seed = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

const runtimeFile = `
deployment: { name: staging }
database: { url: postgres://db/paddock }
keys: { runtime: [` + seed + `] }
gateway: { public_addr: "gateway.example.com:443" }
runtime:
  daemon_releases_url: https://releases.example.com/paddockd
  provider_blocked_cidrs: [10.0.0.0/8, "::1/128"]
models: { public_url: https://models.example.com/models }
sandbox:
  providers:
    - { name: first, kind: instabox, api_key: ibox-SECRET, image: snap }
    - { name: main, kind: e2b, default: true, api_key: e2b-SECRET, image: tpl, idle_sleep_seconds: 1800 }
`

func TestConfigFromFile(t *testing.T) {
	f, ps := config.Parse([]byte(runtimeFile), config.RoleRuntime)
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	cfg := Config{}.fromFile(f)
	if cfg.Env != "staging" {
		t.Fatalf("cfg = %+v", cfg)
	}
	if cfg.Daemons.GatewayAddr != "gateway.example.com:443" ||
		cfg.Daemons.ModelEndpoint != "https://models.example.com/models" || cfg.Daemons.ReleasesURL != "https://releases.example.com/paddockd" {
		t.Fatalf("daemons = %+v", cfg.Daemons)
	}
	if len(cfg.Blocked) != 2 || cfg.Blocked[0].String() != "10.0.0.0/8" || cfg.Blocked[1].String() != "::1/128" {
		t.Fatalf("blocked = %v", cfg.Blocked)
	}
}

func TestDeploymentInstancesFollowTheFileWithoutSecrets(t *testing.T) {
	f, ps := config.Parse([]byte(runtimeFile), config.RoleRuntime)
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	got := &svcv1.GetDeploymentInstancesResponse{Instances: deploymentInstances(f.Sandbox.Providers)}
	want := &svcv1.GetDeploymentInstancesResponse{Instances: []*svcv1.DeploymentInstance{
		{Name: "first", Kind: "instabox", IdleSleepSeconds: 600, Endpoint: "https://api.instabox.sh", Image: "snap"},
		{Name: "main", Kind: "e2b", Default: true, IdleSleepSeconds: 1800, Domain: "e2b.app", Image: "tpl"},
	}}
	if !proto.Equal(got, want) {
		t.Fatalf("instances = %v, want %v", got, want)
	}
	if out := protojson.Format(got); strings.Contains(out, "SECRET") {
		t.Fatalf("the instances carry a secret: %s", out)
	}
	if n := len(deploymentInstances(nil)); n != 0 {
		t.Fatalf("no instance: %d", n)
	}
}
