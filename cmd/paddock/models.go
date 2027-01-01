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
	{"models check [--config FILE]",
		"check tries every model provider of a deployment's file, " + config.HostedPath + " unless --config:\n" +
			"in each of its protocols a short conversation with a tool, on a model bound to it. It costs a few model tokens.\n" +
			"Run it where the model endpoint runs, which may reach addresses that this machine does not.", offline, checkModels},
}

func serveModels(c *call) error {
	f, err := config.Load(cmp.Or(c.value("config"), config.HostedPath), config.RoleModels)
	if err != nil {
		return err
	}
	return models.Serve(c.ctx, f, logging.New(os.Stderr, models.Name, f.Deployment.LogLevel))
}

func checkModels(c *call) error {
	f, err := config.Load(cmp.Or(c.value("config"), config.HostedPath), 0)
	if err != nil {
		return err
	}
	return models.Check(c.ctx, f.Models, os.Stdout)
}
