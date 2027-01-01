// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type server struct {
	Type    string            `json:"type"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type mcpStatus struct {
	Name, Status, Error, Scope string
	Tools                      []struct{ Name string }
	Config                     *server
}

var scopes = map[string]types.Scope{
	"user": types.ScopeHome, "project": types.ScopeProject, "local": types.ScopeProject,
	"plugin": types.ScopePlugin, "builtin": types.ScopeBuiltin, "claudeai": types.ScopeBuiltin,
}

// servers are those that Claude Code lists. It never tells the env of one, so of ours it is known what it was given.
func (a *Adapter) servers(list []mcpStatus) *corev1.LiveMCPServerList {
	out := &corev1.LiveMCPServerList{}
	for _, s := range list {
		c, state, scope := &corev1.MCPServerConfig{}, types.MCPFailed, scopes[s.Scope]
		switch s.Status {
		case "connected":
			state = types.MCPLoaded
		case "disabled":
			state = types.MCPDisabled
		}
		if ours := a.loaded[s.Name]; ours != nil && scope == types.ScopeHome {
			c = proto.CloneOf(ours)
		} else if d := s.Config; d != nil && (d.Type == "" || d.Type == "stdio" || d.Type == "http") {
			c = &corev1.MCPServerConfig{Command: d.Command, Url: d.URL,
				Args: &corev1.StringList{Values: d.Args}, Headers: &corev1.StringMap{Values: d.Headers}}
		}
		c.Name = s.Name
		fact := adaptercore.ServerFact(c, state, scope)
		if state == types.MCPFailed {
			fact.Error = optional(cmp.Or(s.Error, s.Status))
		}
		if s.Tools != nil {
			fact.Tools = &corev1.StringList{}
		}
		for _, t := range s.Tools {
			fact.Tools.Values = append(fact.Tools.Values, t.Name)
		}
		out.Values = append(out.Values, fact)
	}
	return out
}

func definition(s *corev1.MCPServerConfig) *server {
	return &server{Type: s.Kind, Command: s.Command, Args: s.Args.GetValues(), Env: s.Env.GetValues(),
		URL: s.Url, Headers: s.Headers.GetValues()}
}

// fileServers writes the servers of the settings into the home's file, where one of the repository under the same
// name goes before them.
func (a *Adapter) fileServers(want, last *corev1.Config) (changed bool, err error) {
	if len(want.McpServers)+len(last.McpServers) == 0 {
		return false, nil
	}
	return adaptercore.EditJSON(a.launch.User, a.homeFile(".claude.json"), 0o600, func(file map[string]any) error {
		servers, err := adaptercore.Object(file, "mcpServers")
		if err != nil {
			return err
		}
		for _, s := range last.McpServers {
			delete(servers, s.Name)
		}
		for _, s := range want.McpServers {
			servers[s.Name] = definition(s)
		}
		return nil
	})
}

// fileLook is a little more than the second after which Claude Code looks at that file again.
var fileLook = 1200 * time.Millisecond

const fileLooks = 5

// switchServers has a running Claude Code go by the file. After its next look at it, Claude Code lists a new server
// by itself, and takes a new definition when the server goes off and on. One that is no longer in the file never
// leaves the list of the process, but it can go off. A write of Claude Code's own can undo ours.
func (a *Adapter) switchServers(ctx context.Context, want, last *corev1.Config, why adapter.Refused) {
	missing := false
	for range fileLooks {
		changed, err := a.fileServers(want, last)
		if changed || missing {
			a.filed = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(a.filed.Add(fileLook))):
		}
		var says struct{ MCPServers []mcpStatus }
		if a.ask(ctx, "reload_plugins", nil, &says) != nil {
			return
		}
		a.Lock()
		differs := a.differ(want, last, &corev1.LiveFacts{McpServers: a.servers(says.MCPServers)}, nil)
		for _, s := range want.McpServers {
			if _, is := differs["mcpServers."+s.Name]; !is {
				a.loaded[s.Name] = s
			}
		}
		a.Unlock()
		if len(differs) == 0 {
			return
		}
		missing = false
		for path, instead := range differs {
			s, listed := instead.(*corev1.LiveMCPServer)
			if !listed {
				missing, why[path] = true, err
				continue
			}
			wanted, on := named(want.McpServers, s.Name), s.State != string(types.MCPDisabled)
			if on {
				why[path] = a.toggle(ctx, s.Name, false)
			}
			if wanted.GetEnabled() || wanted == nil && !on {
				why[path] = a.toggle(ctx, s.Name, true)
			}
			if why[path] = cmp.Or(err, why[path]); err == nil && ctx.Err() == nil {
				a.Lock()
				a.loaded[s.Name] = wanted
				a.Unlock()
			}
		}
		if err != nil {
			return
		}
	}
}

func (a *Adapter) toggle(ctx context.Context, name string, on bool) error {
	return a.ask(ctx, "mcp_toggle", map[string]any{"serverName": name, "enabled": on}, nil)
}

// reconnect has the turn that comes find Paddock's own tools.
func (a *Adapter) reconnect(ctx context.Context) {
	t := a.launch.ToolServer
	if t == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var reply struct{ MCPServers []mcpStatus }
	err := a.ask(ctx, "mcp_status", nil, &reply)
	connected := func(s mcpStatus) bool { return s.Name == t.Name && s.Status == "connected" }
	if err == nil && !slices.ContainsFunc(reply.MCPServers, connected) {
		a.ask(ctx, "mcp_reconnect", map[string]any{"serverName": t.Name}, nil)
	}
}

// install changes the marketplaces and plugins that differ. It notes what a command says against it, and the facts
// tell afterwards whether that matters. A marketplace that is added again under its name keeps its plugins.
func (a *Adapter) install(ctx context.Context, want, last *corev1.Config, had map[string]any, why adapter.Refused) {
	replaced := map[string]bool{}
	for _, m := range want.Marketplaces {
		path := "marketplaces." + m.Name
		instead, differs := had[path]
		if !differs {
			continue
		}
		name, err := a.plugin(ctx, "marketplace", "add", m.Source, "--scope", "user")
		if why[path] = err; name != "" && name != m.Name {
			a.plugin(ctx, "marketplace", "remove", name)
			why[path] = fmt.Errorf("claudeadapter: the marketplace at %s is named %s, not %s", m.Source, name, m.Name)
		}
		replaced[m.Name] = instead != nil
	}
	run := func(path string, args ...string) {
		_, err := a.plugin(ctx, append(args, "-s", "user")...)
		why[path] = cmp.Or(why[path], err)
	}
	for _, p := range want.Plugins {
		path, id := "plugins."+p.Name, pluginID(p.Name, p.Source)
		instead, differs := had[path]
		old, _ := instead.(*corev1.LivePlugin)
		if old != nil && p.Source != nil && old.Source != nil && *p.Source != *old.Source {
			run(path, "uninstall", pluginID(old.Name, old.Source))
			old = nil
		}
		anew := differs && old == nil || replaced[p.GetSource()]
		if anew {
			run(path, "install", id, "-y")
		}
		switch {
		case !p.Enabled && (anew || differs):
			run(path, "disable", id)
		case differs && !anew:
			run(path, "enable", id)
		}
	}
	for _, p := range last.Plugins {
		if old, _ := had["plugins."+p.Name].(*corev1.LivePlugin); old != nil && named(want.Plugins, p.Name) == nil {
			run("plugins."+p.Name, "uninstall", pluginID(old.Name, old.Source))
		}
	}
	for _, m := range last.Marketplaces {
		if path := "marketplaces." + m.Name; had[path] != nil && named(want.Marketplaces, m.Name) == nil {
			_, why[path] = a.plugin(ctx, "marketplace", "remove", m.Name)
		}
	}
}

type pluginInfo struct{ Name, Source, Version string }

// plugins are the loaded ones and those that the home's settings switch off.
func plugins(loaded []pluginInfo, enabled map[string]any) *corev1.LivePluginList {
	out, seen := &corev1.LivePluginList{}, map[string]bool{}
	add := func(p pluginInfo, on bool) {
		name, market, _ := strings.Cut(p.Source, "@")
		out.Values = append(out.Values, &corev1.LivePlugin{Name: cmp.Or(name, p.Name), Enabled: on,
			Version: optional(p.Version), Source: optional(market)})
		seen[p.Source] = true
	}
	for _, p := range loaded {
		add(p, true)
	}
	for _, id := range slices.Sorted(maps.Keys(enabled)) {
		if enabled[id] != true && !seen[id] {
			add(pluginInfo{Source: id}, false)
		}
	}
	return out
}

func pluginID(name string, source *string) string {
	if source == nil || *source == "" {
		return name
	}
	return name + "@" + *source
}

// plugin runs a command of Claude Code, whose answer is a line of JSON. A marketplace that it added has a name.
func (a *Adapter) plugin(ctx context.Context, args ...string) (marketplace string, err error) {
	args = append([]string{"plugin"}, append(args, "--json")...)
	out, err := a.launch.Command("Claude Code", "claude", a.own, args...).Output(ctx)
	var said struct{ Outcome, FailureCode, Message, Marketplace string }
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "{") {
			_ = json.Unmarshal([]byte(l), &said)
			break
		}
	}
	if err == nil && said.Outcome == "failed" {
		err = errors.New(cmp.Or(said.Message, said.FailureCode))
	} else if err != nil {
		err = fmt.Errorf("%w: %s", err, cmp.Or(said.Message, said.FailureCode, "command failed"))
	}
	if err != nil {
		err = fmt.Errorf("claudeadapter: claude %s: %w", strings.Join(args[:3], " "), err)
	}
	return said.Marketplace, err
}

type marketSource struct{ Path, Repo, URL, Package, Ref string }

// words are the settings' own for this source if they mean the same: Claude Code keeps a path as an absolute one, and
// the rest in its parts.
func (a *Adapter) words(s marketSource, settings string) *string {
	have, means := cmp.Or(s.Path, s.Repo, s.URL, s.Package), settings
	if s.Ref != "" {
		have += "#" + s.Ref
	}
	if s.Path == "" {
		plain := strings.NewReplacer(".git", "", "@", "#")
		means, s.Path = plain.Replace(settings), plain.Replace(have)
	} else if rest, home := strings.CutPrefix(settings, "~/"); home {
		means = filepath.Join(a.own["HOME"], rest)
	} else if !filepath.IsAbs(settings) {
		means = filepath.Join(resolve(a.launch.WorkDir), settings)
	} else {
		means = filepath.Clean(settings)
	}
	if means == s.Path {
		have = settings
	}
	return optional(have)
}
