// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log/slog"

	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	rtservice "github.com/wenfengwang/paddock/internal/runtimesvc/service"
)

func main() { host.Main(rtservice.Name, config.RoleRuntime, run) }

func run(ctx context.Context, f *config.File, log *slog.Logger) error {
	key := f.Keys.Runtime.Keys().PublicKey()
	log.Info("runtime credentials are signed with keys.runtime's first key", "public_key", key)
	for _, in := range f.Sandbox.Providers {
		log.Info("sandbox provider", "name", in.Name, "kind", in.Kind, "default", in.Default,
			"idle_sleep_seconds", in.IdleSleepSeconds)
	}
	log.Info("config loaded", "deployment", f.Deployment.Name)
	l := f.Runtime.Listen
	return host.Run(ctx, host.Options{
		File: f, Role: config.RoleRuntime, Log: log, HTTP: l.HTTP, GRPC: l.GRPC,
		Parts: []host.Part{rtservice.Part(rtservice.Config{}, nil)},
	})
}
