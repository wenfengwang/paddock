// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"unicode/utf8"
)

type Plugin interface {
	Authenticate(ctx context.Context, credential string) (Identity, error)
	Allow(ctx context.Context, req Request) (allowed bool, reason string, err error)
	Projects(ctx context.Context, id Identity) (Projects, error)
}

var ErrUnauthenticated = errors.New("unauthenticated")

type Identity struct {
	ID   string
	Name string
}

type Request struct {
	Identity Identity
	Action   Action
	Project  string
	Agent    string
	Author   string
	Details  map[string]string
}

type Projects struct {
	All bool
	IDs []string
}

type Action string

const (
	ProjectsCreate   Action = "projects.create"
	ProjectsUpdate   Action = "projects.update"
	ProjectsDelete   Action = "projects.delete"
	TemplatesRead    Action = "templates.read"
	TemplatesWrite   Action = "templates.write"
	ProvidersRead    Action = "providers.read"
	ProvidersWrite   Action = "providers.write"
	SandboxesRead    Action = "sandboxes.read"
	SandboxesWrite   Action = "sandboxes.write"
	AgentsRead       Action = "agents.read"
	AgentsWrite      Action = "agents.write"
	AgentsDelete     Action = "agents.delete"
	AgentsSend       Action = "agents.send"
	AgentsFilesRead  Action = "agents.files.read"
	AgentsFilesWrite Action = "agents.files.write"
	AgentsSandbox    Action = "agents.sandbox"
	ModelsUse        Action = "models.use"
	SandboxesRun     Action = "sandboxes.run"
	UsageRead        Action = "usage.read"
)

var Actions = []Action{ProjectsCreate, ProjectsUpdate, ProjectsDelete, TemplatesRead, TemplatesWrite,
	ProvidersRead, ProvidersWrite, SandboxesRead, SandboxesWrite, AgentsRead, AgentsWrite, AgentsDelete, AgentsSend,
	AgentsFilesRead, AgentsFilesWrite, AgentsSandbox, ModelsUse, SandboxesRun, UsageRead}

var known = func() map[Action]bool {
	m := map[Action]bool{}
	for _, a := range Actions {
		m[a] = true
	}
	return m
}()

const (
	MinSecretLen  = 32
	maxIdentityID = 255
	maxNameRunes  = 200
)

var deployment = Identity{ID: "deployment", Name: "deployment"}

type defaultPlugin struct{ secret []byte }

func DefaultPlugin(secret string) (Plugin, error) {
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("keys.deployment_secret: want at least %d characters", MinSecretLen)
	}
	return defaultPlugin{[]byte(secret)}, nil
}

func (p defaultPlugin) Authenticate(_ context.Context, credential string) (Identity, error) {
	if subtle.ConstantTimeCompare([]byte(credential), p.secret) != 1 {
		return Identity{}, ErrUnauthenticated
	}
	return deployment, nil
}

func (defaultPlugin) Allow(_ context.Context, r Request) (bool, string, error) {
	return known[r.Action], "", nil
}

func (defaultPlugin) Projects(context.Context, Identity) (Projects, error) {
	return Projects{All: true}, nil
}

func CheckIdentity(id Identity) error {
	switch {
	case id.ID == "" || len(id.ID) > maxIdentityID:
		return fmt.Errorf("the plugin returned an identity whose id is %d bytes, want 1 to %d", len(id.ID), maxIdentityID)
	case utf8.RuneCountInString(id.Name) > maxNameRunes:
		return fmt.Errorf("the plugin returned an identity whose name is over %d characters", maxNameRunes)
	}
	return nil
}
