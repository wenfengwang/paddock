// SPDX-License-Identifier: AGPL-3.0-only

// Package apiserver runs paddock's api with an auth plugin of the
// deployment's own. A deployment's binary reads the same paddock-server.yaml
// as paddock-api with LoadConfig, sets Config.Plugin and calls Run; it runs
// paddock's gateway and runtime images of the same release unchanged.
package apiserver

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wenfengwang/paddock/internal/apisvc/service"
	"github.com/wenfengwang/paddock/internal/apisvc/usage"
	"github.com/wenfengwang/paddock/internal/platform/authz"
	"github.com/wenfengwang/paddock/internal/platform/config"
	"github.com/wenfengwang/paddock/internal/platform/host"
	"github.com/wenfengwang/paddock/internal/platform/logging"
)

// Plugin authenticates a deployment's credentials and decides what each
// identity may do. The api calls it on every request that does not carry a
// client token, and keeps nothing of its answers. It must be safe for
// concurrent use.
//
// Authenticate returns the identity of credential, or ErrUnauthenticated
// when the plugin does not accept it. Any other error fails the request; it
// never accepts it.
//
// Allow reports whether the request's identity may perform its action. A
// denial may carry reason, a short text shown to the caller of models.use
// and sandboxes.run. An error fails the request and never allows it, except
// for models.use and sandboxes.run, which an error allows.
//
// Projects returns the projects the identity may reach, for GET /projects
// and GET /projects/{projectId}.
type Plugin = authz.Plugin

// DeploymentHour holds a project's recorded usage of deployment providers
// for one UTC hour. Model rows group tokens by Model, RequestedMode (fast
// or empty), ServedSpeed (standard, fast or empty if unconfirmed), ReportKind
// (final, partial or missing) and Outcome (success or failure). An empty
// ReportKind and Outcome mean the counts are not split by these dimensions.
// A sandbox row has an empty Model and reports vCPU-seconds and GiB-seconds.
type DeploymentHour = usage.DeploymentHour

// DeploymentUsageReader reads hours starting in [from, to) for the given
// project IDs. An empty list returns no rows. If a plugin implements
// SetDeploymentUsageReader(DeploymentUsageReader), Run supplies the reader
// once before serving requests. The reader is valid while Run serves.
type DeploymentUsageReader func(ctx context.Context, projects []string, from, to time.Time) ([]DeploymentHour, error)

// ErrUnauthenticated is what Authenticate returns for a credential the
// plugin does not accept.
var ErrUnauthenticated = authz.ErrUnauthenticated

// Identity is who a deployment credential belongs to. paddock records it as
// the author of the writes made with it. ID is stable for as long as the
// identity exists, 1 to 255 bytes. Name is shown to people, at most 200
// characters; it may be empty.
type Identity = authz.Identity

// Request is one action an identity asks to perform. Project is the project
// the action is in: the project in the path, or the agent's project; for
// projects.create it is the id the api gives the project it is about to
// create. Agent is the agent the action is on, or "" for an action that
// names no agent. Author is the id of the author the request's
// Paddock-Author header names, or "" when it carries none; Allow decides
// whether the identity may write as that author. Details holds the facts
// of models.use and sandboxes.run, keyed as 371 section 3.4 lists; every
// other action carries none. Their scope, deployment for a provider of the
// deployment's file and project for one of the agent's project, tells
// apart two providers of the same name. models.use and sandboxes.run are
// asked by paddock itself, with an empty Identity.
type Request = authz.Request

// Projects is the set of projects an identity may reach. All means every
// project of the deployment, those created later included; IDs is then
// ignored. IDs may name ids that no project has, such as a deleted
// project's; the api lists only the projects that exist.
type Projects = authz.Projects

// Action is what a route does. A plugin denies an action it does not know.
type Action = authz.Action

const (
	ProjectsCreate   = authz.ProjectsCreate
	ProjectsUpdate   = authz.ProjectsUpdate
	ProjectsDelete   = authz.ProjectsDelete
	TemplatesRead    = authz.TemplatesRead
	TemplatesWrite   = authz.TemplatesWrite
	ProvidersRead    = authz.ProvidersRead
	ProvidersWrite   = authz.ProvidersWrite
	SandboxesRead    = authz.SandboxesRead
	SandboxesWrite   = authz.SandboxesWrite
	AgentsRead       = authz.AgentsRead
	AgentsWrite      = authz.AgentsWrite
	AgentsDelete     = authz.AgentsDelete
	AgentsSend       = authz.AgentsSend
	AgentsFilesRead  = authz.AgentsFilesRead
	AgentsFilesWrite = authz.AgentsFilesWrite
	AgentsSandbox    = authz.AgentsSandbox
	ModelsUse        = authz.ModelsUse
	SandboxesRun     = authz.SandboxesRun
	UsageRead        = authz.UsageRead
)

// Actions is every action paddock's routes check.
var Actions = authz.Actions

// DefaultPlugin returns the plugin paddock-api runs: it accepts exactly one
// credential, secret, as the identity {ID: "deployment", Name:
// "deployment"}, allows every action in every project, and reaches every
// project. A secret shorter than 32 characters is an error.
func DefaultPlugin(secret string) (Plugin, error) { return authz.DefaultPlugin(secret) }

// Config is everything the api needs to run: the deployment's
// paddock-server.yaml (design/spec/675), the auth plugin and the log.
type Config struct {
	// Log is a logger to standard error at the file's deployment.log_level
	// when nil.
	Log *slog.Logger
	// Plugin is required.
	Plugin Plugin

	file *config.File
}

// LoadConfig reads and checks the file at path for an api that runs a
// plugin of its own, and returns every problem the file has in one error.
func LoadConfig(path string) (Config, error) {
	f, err := config.Load(path, config.RoleAPI)
	if err != nil {
		return Config{}, err
	}
	return ConfigFromFile(f), nil
}

// ConfigFromFile is the Config of a file paddock-api has loaded.
func ConfigFromFile(f *config.File) Config {
	return Config{file: f}
}

// Run runs the api until ctx ends: it migrates the api's tables and serves
// the public routes and the internal API.
func Run(ctx context.Context, cfg Config) error {
	f := cfg.file
	switch {
	case f == nil:
		return errors.New("config: no paddock-server.yaml; build Config with LoadConfig")
	case cfg.Plugin == nil:
		return errors.New("config: an auth plugin is required")
	}
	log := cfg.Log
	if log == nil {
		log = logging.New(os.Stderr, service.Name, f.Deployment.LogLevel)
	}
	api := service.Part(cfg.Plugin, func(_ context.Context, pool *pgxpool.Pool) error {
		if p, ok := cfg.Plugin.(interface{ SetDeploymentUsageReader(DeploymentUsageReader) }); ok {
			p.SetDeploymentUsageReader((&usage.Store{DB: pool}).DeploymentHours)
		}
		return nil
	})
	return host.Run(ctx, host.Options{File: f, Role: config.RoleAPI, Log: log, Parts: []host.Part{api},
		HTTP: f.API.Listen.HTTP, GRPC: f.API.Listen.GRPC})
}
