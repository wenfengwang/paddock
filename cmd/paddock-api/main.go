// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"log/slog"

	"github.com/wenfengwang/paddock/apiserver"
	apiservice "github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
)

func main() { host.Main(apiservice.Name, config.RoleAPI|config.RoleDefaultAuthPlugin, run) }

func run(ctx context.Context, f *config.File, log *slog.Logger) error {
	plugin, err := apiserver.DefaultPlugin(f.Keys.DeploymentSecret.Value())
	if err != nil {
		return err
	}
	cfg := apiserver.ConfigFromFile(f)
	cfg.Plugin, cfg.Log = plugin, log
	return apiserver.Run(ctx, cfg)
}
