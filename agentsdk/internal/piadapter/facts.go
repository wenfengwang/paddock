// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type state struct {
	Model struct {
		ID, Provider  string
		ContextWindow int64
	}
	ThinkingLevel                       string
	IsCompacting, AutoCompactionEnabled bool
}

func (a *Adapter) state(ctx context.Context) (s state, err error) {
	if err = a.ask(ctx, "get_state", nil, &s); err == nil {
		a.Lock()
		defer a.Unlock()
		a.known = s
	}
	return s, err
}

func (a *Adapter) Facts(ctx context.Context) (*corev1.LiveFacts, error) {
	none, standard, bypass := "", string(types.SpeedStandard), string(types.PermissionBypass)
	f := &corev1.LiveFacts{SmallModel: &none, Speed: &standard, PermissionMode: &bypass, Rules: &corev1.Rules{},
		Marketplaces: &corev1.LiveMarketplaceList{}, Env: adaptercore.EnvFact(a.env, endpointTokenEnv)}
	errs := make([]error, 5)
	s, err := a.state(ctx)
	if errs[0] = err; err == nil {
		f.Model = &s.Model.ID
		f.Effort, errs[0] = effort(s.ThinkingLevel)
		f.Context, errs[1] = a.context(ctx, s)
	}
	f.Commands, f.Skills, errs[2] = a.commands(ctx)
	f.Plugins, errs[3] = a.plugins()
	a.Lock()
	defer a.Unlock()
	f.McpServers, errs[4] = a.servers()
	return f, errors.Join(errs...)
}

func effort(level string) (*string, error) {
	if level == "off" {
		level = ""
	}
	if level != "" && !slices.Contains(types.Efforts, types.Effort(level)) {
		return nil, fmt.Errorf("piadapter: pi reports thinking level %q", level)
	}
	return &level, nil
}

func (a *Adapter) context(ctx context.Context, s state) (*corev1.LiveContext, error) {
	var stats struct {
		ContextUsage struct {
			Tokens        *int64
			ContextWindow int64
		}
	}
	if err := a.ask(ctx, "get_session_stats", nil, &stats); err != nil {
		return nil, err
	}
	return &corev1.LiveContext{
		UsedTokens: stats.ContextUsage.Tokens, WindowTokens: cmp.Or(stats.ContextUsage.ContextWindow, s.Model.ContextWindow),
		AutoCompact: &corev1.AutoCompact{Enabled: &s.AutoCompactionEnabled, Running: &s.IsCompacting}, MemoryFiles: memoryFiles(a.launch.Home, a.launch.WorkDir),
	}, nil
}

// memoryFiles are the instructions that Pi reads: home's, and those of each directory from the root to the work directory.
func memoryFiles(home, workDir string) *corev1.MemoryFileList {
	dirs := []string{workDir}
	if abs, err := filepath.Abs(workDir); err == nil {
		dirs[0] = abs
	}
	for up := filepath.Dir(dirs[0]); up != dirs[len(dirs)-1]; up = filepath.Dir(up) {
		dirs = append(dirs, up)
	}
	slices.Reverse(dirs)
	out := &corev1.MemoryFileList{}
	for _, dir := range append([]string{home}, dirs...) {
		for _, name := range []string{"AGENTS.override.md", "AGENTS.md", "AGENTS.MD", "CLAUDE.md", "CLAUDE.MD"} {
			path := filepath.Join(dir, name)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			out.Values = append(out.Values, &corev1.MemoryFile{Path: path})
			break
		}
	}
	return out
}

// commands are what Pi has loaded, and the skills of the settings that are off.
func (a *Adapter) commands(ctx context.Context) (*corev1.CommandList, *corev1.LiveSkillList, error) {
	var got struct {
		Commands []struct {
			Name, Description, Source string
			SourceInfo                struct{ Path, Scope string }
		}
	}
	if err := a.ask(ctx, "get_commands", nil, &got); err != nil {
		return nil, nil, err
	}
	scopes, home := map[string]types.Scope{"project": types.ScopeProject, "temporary": types.ScopeBuiltin}, string(types.ScopeHome)
	commands, skills, seen := &corev1.CommandList{}, &corev1.LiveSkillList{}, map[string]bool{}
	for _, c := range got.Commands {
		command := &corev1.Command{Name: c.Name, Description: adaptercore.Optional(c.Description)}
		scope := cmp.Or(string(scopes[c.SourceInfo.Scope]), home)
		if c.SourceInfo.Scope != "" {
			command.Scope = &scope
		}
		commands.Values = append(commands.Values, command)
		if c.Source != "skill" {
			continue
		}
		skill := &corev1.LiveSkill{Name: strings.TrimPrefix(c.Name, "skill:"), Description: command.Description, Scope: &scope, Enabled: true}
		seen[skill.Name] = true
		skills.Values = append(skills.Values, skill)
	}
	a.Lock()
	defer a.Unlock()
	for _, s := range a.settings.Skills {
		if !s.Enabled && !seen[s.Name] && a.failed["skills."+s.Name] == nil {
			skills.Values = append(skills.Values, &corev1.LiveSkill{Name: s.Name, Scope: &home})
		}
	}
	return commands, skills, nil
}

func (a *Adapter) plugins() (*corev1.LivePluginList, error) {
	all, out := map[string]pack{}, &corev1.LivePluginList{}
	for _, path := range a.files("settings.json") {
		have, err := packages(path)
		if err != nil {
			return nil, err
		}
		maps.Copy(all, have)
	}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		p := all[name]
		out.Values = append(out.Values, &corev1.LivePlugin{Name: name, Enabled: p.on, Source: &p.source})
	}
	return out, nil
}

// servers are those of Pi's files. An entry of the project's own stands for the one of home, or only switches it. The
// caller holds the lock.
func (a *Adapter) servers() (*corev1.LiveMCPServerList, error) {
	all, scopes, out := map[string]*corev1.LiveMCPServer{}, []types.Scope{types.ScopeHome, types.ScopeProject}, &corev1.LiveMCPServerList{}
	loaded, disabled, failed := string(types.MCPLoaded), string(types.MCPDisabled), string(types.MCPFailed)
	for i, path := range a.files("mcp.json") {
		var file struct{ McpServers map[string]json.RawMessage }
		if err := adaptercore.ReadJSON(path, &file); err != nil {
			return nil, err
		}
		for name, raw := range file.McpServers {
			var s server
			_ = json.Unmarshal(raw, &s)
			if all[name] == nil || s.Command+s.URL+s.Type != "" {
				all[name] = adaptercore.ServerFact(&corev1.MCPServerConfig{Name: name, Command: s.Command, Args: &corev1.StringList{Values: s.Args},
					Env: &corev1.StringMap{Values: s.Env}, Url: s.URL, Headers: &corev1.StringMap{Values: s.Headers}}, types.MCPLoaded, scopes[i])
			}
			if s.Enabled != nil {
				all[name].State = map[bool]string{true: loaded, false: disabled}[*s.Enabled]
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		s := all[name]
		if why, down := a.down[name]; down && s.State == loaded {
			s.State, s.Error = failed, &why
		}
		out.Values = append(out.Values, s)
	}
	return out, nil
}
