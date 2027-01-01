// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"cmp"
	"os"

	"github.com/wenfengwang/paddock/internal/models"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/logging"
)

var modelsCommands = []command{
	{"models serve [--config FILE]",
		"serve runs a hosted deployment's model endpoint on models.listen, from the file every service of the deployment reads,\n" +
			config.HostedPath + " unless --config.", offline, serveModels},
}

func serveModels(c *call) error {
	f, err := config.Load(cmp.Or(c.value("config"), config.HostedPath), config.RoleModels)
	if err != nil {
		return err
	}
	return models.Serve(c.ctx, f, logging.New(os.Stderr, models.Name, f.Deployment.LogLevel))
}
