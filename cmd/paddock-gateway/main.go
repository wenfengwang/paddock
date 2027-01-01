// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log/slog"

	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/runtimesvc/daemonrelease"
)

func main() { host.Main(gwservice.Name, config.RoleGateway, run) }

func run(ctx context.Context, f *config.File, log *slog.Logger) error {
	if err := gwservice.ComputeDefaults(f); err != nil {
		return err
	}
	log.Info("config loaded", "instance_addr", f.Gateway.InstanceAddr, "daemon_release_version", f.Gateway.DaemonReleaseVersion)
	release := daemonrelease.Current(f.Runtime.DaemonReleasesURL, f.Gateway.DaemonReleaseVersion)
	l := f.Gateway.Listen
	return host.Run(ctx, host.Options{
		File: f, Role: config.RoleGateway, Log: log, HTTP: l.HTTP, GRPC: l.GRPC, Daemon: l.Daemon,
		Parts: []host.Part{gwservice.Part(gwservice.Config{DaemonRelease: release})},
	})
}
