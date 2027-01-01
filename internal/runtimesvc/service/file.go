// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	svcv1 "github.com/wenfengwang/paddock/internal/proto/paddock/svc/v1"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

// Part is the runtime in a process. local runs the sandboxes on this machine, nil where the file has no such provider.
func Part(c Config, local sandbox.Provider) host.Part {
	return host.Part{Name: Name, Build: func(ctx context.Context, d host.Deps) (host.Service, error) {
		c = c.fromFile(d.File)
		providers := NewProviders(c.Daemons, c.Blocked)
		providers.Local = local
		return New(ctx, Deps{
			Pool: d.Pool, Providers: providers, Instances: d.File.Sandbox.Providers,
			Gateway: d.Sandboxes, Api: d.Api, Keys: d.File.Keys.Runtime.Keys(), Log: d.Log,
		}, c)
	}}
}

func (c Config) fromFile(f *config.File) Config {
	c.Env, c.Blocked = f.Deployment.Name, f.Runtime.ProviderBlockedCIDRs
	c.Daemons = Daemons{
		ReleasesURL: f.Runtime.DaemonReleasesURL, GatewayAddr: f.Gateway.PublicAddr, ModelEndpoint: f.Models.PublicURL,
	}
	return c
}

func deploymentInstances(list []config.SandboxProvider) []*svcv1.DeploymentInstance {
	out := make([]*svcv1.DeploymentInstance, 0, len(list))
	for _, in := range list {
		out = append(out, &svcv1.DeploymentInstance{Name: in.Name, Kind: string(in.Kind), Default: in.Default, IdleSleepSeconds: int64(in.IdleSleepSeconds),
			Domain: in.Domain, Endpoint: in.Endpoint, Image: in.Image})
	}
	return out
}
