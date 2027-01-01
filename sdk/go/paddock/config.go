// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"context"
	"net/http"
	"net/url"
)

type configLayer struct {
	handle
	query url.Values
}

func (c *configLayer) update(ctx context.Context, patch any, opts []WriteOption) (*ConfigLayers, error) {
	r := request{method: http.MethodPatch, path: c.route, query: c.query, write: collectWrite(opts)}
	return call[ConfigLayers](ctx, c.t, r, patch)
}

// ConfigHandle is an agent's config, where a write is a commit that changes
// the agent's paddock.yaml, or a session's own, which covers the agent's for
// that session. Every write returns the config after it.
type ConfigHandle struct {
	MCPServers   *ToggleableConfigEntries[MCPServerInput]
	Plugins      *ToggleableConfigEntries[PluginInput]
	Skills       *ToggleableConfigEntries[SkillInput]
	Marketplaces *ConfigEntries[MarketplaceInput]

	c *configLayer
}

func newConfigHandle(owner handle) *ConfigHandle {
	return configHandle(&configLayer{handle: owner.below("config")})
}

func configHandle(c *configLayer) *ConfigHandle {
	return &ConfigHandle{
		MCPServers:   &ToggleableConfigEntries[MCPServerInput]{ConfigEntries[MCPServerInput]{c, "mcpServers"}},
		Plugins:      &ToggleableConfigEntries[PluginInput]{ConfigEntries[PluginInput]{c, "plugins"}},
		Skills:       &ToggleableConfigEntries[SkillInput]{ConfigEntries[SkillInput]{c, "skills"}},
		Marketplaces: &ConfigEntries[MarketplaceInput]{c, "marketplaces"},
		c:            c,
	}
}

// Get returns the agent's config, the session's own on a session, and the
// two merged.
func (h *ConfigHandle) Get(ctx context.Context) (*ConfigLayers, error) {
	return call[ConfigLayers](ctx, h.c.t, request{method: http.MethodGet, path: h.c.route}, nil)
}

// Update changes the fields the patch sets; null removes a value, so that
// on a session the agent's applies again. The entries of a list are changed
// by name, several at once if need be; the methods of each list change one.
func (h *ConfigHandle) Update(ctx context.Context, patch ConfigPatch, opts ...WriteOption) (*ConfigLayers, error) {
	return h.c.update(ctx, patch, opts)
}

// AgentConfig is an agent's config. Its writes keep the sessions' own
// values: a session that set a field or an entry goes on using its own.
type AgentConfig struct {
	*ConfigHandle
}

func newAgentConfig(agent handle) *AgentConfig { return &AgentConfig{newConfigHandle(agent)} }

// ResetSessions returns the agent's config, whose writes then also clear
// each session's own value of the fields and entries they change.
func (a *AgentConfig) ResetSessions() *ConfigHandle {
	return configHandle(&configLayer{handle: a.c.handle, query: url.Values{"resetSessions": {"true"}}})
}

// ConfigEntries are the entries of one list of a config, by name.
type ConfigEntries[S any] struct {
	c    *configLayer
	list string
}

func (e *ConfigEntries[S]) change(ctx context.Context, name string, entry any, opts []WriteOption) (*ConfigLayers, error) {
	return e.c.update(ctx, map[string]any{e.list: map[string]any{name: entry}}, opts)
}

// Set adds the entry, or replaces the one of that name whole.
func (e *ConfigEntries[S]) Set(ctx context.Context, name string, spec S, opts ...WriteOption) (*ConfigLayers, error) {
	return e.change(ctx, name, spec, opts)
}

// Remove removes the entry of that name. On a session, the agent's entry of
// the name applies again.
func (e *ConfigEntries[S]) Remove(ctx context.Context, name string, opts ...WriteOption) (*ConfigLayers, error) {
	return e.change(ctx, name, nil, opts)
}

// ToggleableConfigEntries are the entries of a list whose entries switch
// on and off: MCP servers, plugins and skills.
type ToggleableConfigEntries[S any] struct {
	ConfigEntries[S]
}

// SetEnabled switches the entry on or off. On a session it takes a name only
// the agent has too, and the entry goes on following the agent's. A name
// nothing has is 404 not_found.
func (e *ToggleableConfigEntries[S]) SetEnabled(ctx context.Context, name string, enabled bool, opts ...WriteOption) (*ConfigLayers, error) {
	return e.change(ctx, name, EnabledInput{Enabled: enabled}, opts)
}
