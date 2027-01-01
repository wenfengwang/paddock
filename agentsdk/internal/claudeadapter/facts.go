// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"bytes"
	"cmp"
	"context"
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

func (a *Adapter) Facts(ctx context.Context) (*corev1.LiveFacts, error) {
	f, _, err := a.facts(ctx, true, nil)
	if f == nil {
		return nil, err
	}
	errs := []error{err, nil, nil, nil}
	f.Rules, errs[1] = a.rules(ctx)
	f.Context, errs[2] = a.contextUsage(ctx)
	if e := f.GetEffort(); e != "" && !slices.Contains(types.Efforts, types.Effort(e)) {
		f.Effort, errs[3] = nil, fmt.Errorf("claudeadapter: Claude Code reports effort %q", e)
	}
	a.Lock()
	defer a.Unlock()
	a.Changed(&corev1.HarnessSections{McpServers: f.McpServers, Skills: f.Skills, Plugins: f.Plugins})
	return f, errors.Join(errs...)
}

// facts are what a message to Claude Code can change, and with all what it loads, too. The rules are those that it
// could read of what Paddock sent it. theirs are the variables and the plugins, by their ids, that the repository's
// settings name, which go before the home's. A variable of was that is not among them any more has that value still.
func (a *Adapter) facts(
	ctx context.Context, all bool, was map[string]any,
) (f *corev1.LiveFacts, theirs map[string]any, err error) {
	var says struct {
		Applied   struct{ Model, Effort string }
		Effective struct {
			Env      map[string]any
			FastMode bool
		}
		Sources []struct {
			Source   string
			Settings struct {
				Permissions         *corev1.Rules
				Env, EnabledPlugins map[string]any
			}
		}
	}
	if err := a.ask(ctx, "get_settings", nil, &says); err != nil {
		return nil, nil, err
	}
	f, theirs = &corev1.LiveFacts{Effort: &says.Applied.Effort, Rules: &corev1.Rules{}}, map[string]any{}
	for _, s := range says.Sources {
		switch s.Source {
		case "userSettings":
		case "flagSettings":
			f.Rules = cmp.Or(s.Settings.Permissions, f.Rules)
		default:
			maps.Copy(theirs, s.Settings.Env)
			maps.Copy(theirs, s.Settings.EnabledPlugins)
		}
	}
	a.Lock()
	a.model = cmp.Or(says.Applied.Model, a.model)
	model, mode, speed := a.model, a.permissionMode(), string(types.SpeedStandard)
	if a.fast == "on" || a.fast == "" && says.Effective.FastMode {
		speed = string(types.SpeedFast)
	}
	env := maps.Clone(a.own)
	for k := range variables(a.now) {
		if v, is := says.Effective.Env[k].(string); is {
			env[k] = v
		}
	}
	for k, v := range was {
		if s, is := v.(string); is && theirs[k] == nil {
			env[k] = s
		}
	}
	for _, k := range []string{memoryOffKey, timersOffKey} {
		if v, is := a.now.Env[k]; is {
			env[k] = v
		}
	}
	a.Unlock()
	small, token := cmp.Or(env[haikuKey], env[smallFastKey]), ""
	if a.launch.Model != nil {
		token = authTokenKey
	}
	f.Model, f.SmallModel, f.Speed, f.PermissionMode = &model, &small, &speed, &mode
	f.Env = adaptercore.EnvFact(env, token)
	if all {
		err = a.lists(ctx, f)
	}
	return f, theirs, err
}

// lists has Claude Code read its files again, and adds to f what it has loaded and what is switched off.
func (a *Adapter) lists(ctx context.Context, f *corev1.LiveFacts) error {
	var loaded struct {
		Commands []struct {
			Name, Description, ArgumentHint string
			Builtin                         bool
		}
		Agents     []struct{ Name, Description string }
		Plugins    []pluginInfo
		MCPServers []mcpStatus
	}
	var skills struct{ Skills []skillInfo }
	if err := cmp.Or(a.ask(ctx, "reload_plugins", nil, &loaded), a.ask(ctx, "reload_skills", nil, &skills)); err != nil {
		return err
	}
	var home struct{ EnabledPlugins, SkillOverrides map[string]any }
	_ = adaptercore.ReadJSON(a.homeFile("settings.json"), &home)
	var markets map[string]struct{ Source marketSource }
	_ = adaptercore.ReadJSON(a.homeFile("plugins", "known_marketplaces.json"), &markets)
	f.Commands, f.Subagents = &corev1.CommandList{}, &corev1.SubagentList{}
	for _, c := range loaded.Commands {
		command := &corev1.Command{
			Name: c.Name, Description: optional(c.Description), ArgumentHint: optional(c.ArgumentHint)}
		if c.Builtin {
			command.Scope = ptr(string(types.ScopeBuiltin))
		}
		f.Commands.Values = append(f.Commands.Values, command)
	}
	for _, s := range loaded.Agents {
		agent := &corev1.Subagent{Name: s.Name, Description: optional(s.Description)}
		f.Subagents.Values = append(f.Subagents.Values, agent)
	}
	f.Plugins, f.Skills = plugins(loaded.Plugins, home.EnabledPlugins), a.skills(skills.Skills, home.SkillOverrides)
	a.Lock()
	defer a.Unlock()
	f.McpServers, f.Marketplaces = a.servers(loaded.MCPServers), &corev1.LiveMarketplaceList{}
	for _, name := range slices.Sorted(maps.Keys(markets)) {
		words := a.words(markets[name].Source, named(a.now.Marketplaces, name).GetSource())
		f.Marketplaces.Values = append(f.Marketplaces.Values, &corev1.LiveMarketplace{Name: name, Source: words})
	}
	return nil
}

// differ is adaptercore.Had for what Claude Code makes of the settings. What the repository's say of a variable or a
// plugin goes before ours, and is no difference. A server of the repository goes before ours of the same name, which
// then only switches it, and one that we took out stays in the list, switched off.
func (a *Adapter) differ(want, last *corev1.Config, f *corev1.LiveFacts, theirs map[string]any) map[string]any {
	had := adaptercore.Had(want, last, f, adaptercore.SkillIn(a.homeFile("skills")))
	env, _ := had["env"].(map[string]*string)
	maps.DeleteFunc(env, func(k string, _ *string) bool {
		return theirs[k] != nil || k == haikuKey && want.SmallModel != nil
	})
	maps.DeleteFunc(had, func(path string, instead any) bool {
		kind, name, _ := strings.Cut(path, ".")
		switch p := named(want.Plugins, name); {
		case kind == "env":
			return len(env) == 0
		case kind == "smallModel":
			return theirs[haikuKey] != nil
		case kind == "plugins" && p != nil:
			on := theirs[pluginID(p.Name, p.Source)]
			return on != nil && (on != false) != p.Enabled
		}
		s, is := instead.(*corev1.LiveMCPServer)
		if !is {
			return false
		}
		ours, on := s.GetScope() == string(types.ScopeHome), s.State != string(types.MCPDisabled)
		if wanted := named(want.McpServers, s.Name); wanted != nil {
			return !ours && wanted.Enabled == on
		}
		return ours != on
	})
	return had
}

// permissionMode is "" when Claude Code runs in a mode that is none of Paddock's. The caller holds the lock.
func (a *Adapter) permissionMode() string {
	for mode, name := range claudeModes {
		if name == a.mode && (mode == types.PermissionWorkspace) == a.sandboxed() {
			return string(mode)
		}
	}
	return ""
}

// rules are all that hold now, but for those that Paddock adds itself.
func (a *Adapter) rules(ctx context.Context) (*corev1.Rules, error) {
	var says struct {
		State struct {
			Rules []struct {
				Behavior, Source, Rule string
				NotInEffect            bool
			}
		}
	}
	if err := a.ask(ctx, "list_permission_rules", nil, &says); err != nil {
		return nil, err
	}
	a.Lock()
	defer a.Unlock()
	sent, _ := a.sent["permissions"].(map[string][]string)
	asked := map[string][]string{"allow": a.now.GetRules().GetAllow(), "deny": a.now.GetRules().GetDeny()}
	out := map[string][]string{"allow": {}, "deny": {}}
	for _, r := range says.State.Rules {
		own := r.Source == "cliArg" || r.Source == "flagSettings" && slices.Contains(sent[r.Behavior], r.Rule)
		wanted := slices.Contains(asked[r.Behavior], r.Rule)
		if list, is := out[r.Behavior]; is && !r.NotInEffect && (wanted || !own) && !slices.Contains(list, r.Rule) {
			out[r.Behavior] = append(list, r.Rule)
		}
	}
	return &corev1.Rules{Allow: out["allow"], Deny: out["deny"]}, nil
}

type skillInfo struct{ Name, Description string }

// skills are the folders of the home and of the project, whose names are the skills' own, and what else is loaded.
func (a *Adapter) skills(loaded []skillInfo, overrides map[string]any) *corev1.LiveSkillList {
	out, seen := &corev1.LiveSkillList{}, map[string]bool{}
	add := func(s *corev1.LiveSkill) {
		if !seen[s.Name] {
			seen[s.Name] = true
			out.Values = append(out.Values, s)
		}
	}
	from := []types.Scope{types.ScopeHome, types.ScopeProject}
	for i, dir := range []string{a.homeFile("skills"), filepath.Join(a.launch.WorkDir, ".claude", "skills")} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if file, err := os.ReadFile(filepath.Join(dir, e.Name(), "SKILL.md")); err == nil {
				add(&corev1.LiveSkill{Name: e.Name(), Description: optional(description(file)),
					Scope: ptr(string(from[i])), Enabled: overrides[e.Name()] != "off"})
			}
		}
	}
	for _, s := range loaded {
		add(&corev1.LiveSkill{Name: s.Name, Description: optional(s.Description), Enabled: true})
	}
	return out
}

// description is the one in the front matter of a SKILL.md.
func description(file []byte) string {
	for i, l := range bytes.Split(file, []byte("\n")) {
		switch line := strings.TrimSpace(string(l)); {
		case (line == "---") != (i == 0):
			return ""
		case bytes.HasPrefix(l, []byte("description:")):
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "description:")), `"'`)
		}
	}
	return ""
}

func (a *Adapter) contextUsage(ctx context.Context) (*corev1.LiveContext, error) {
	var says struct {
		TotalTokens          *int64
		MaxTokens            int64
		AutoCompactThreshold *int64
		IsAutoCompactEnabled *bool
		Categories           []*corev1.ContextCategory
		MemoryFiles          []*corev1.MemoryFile
	}
	if err := a.ask(ctx, "get_context_usage", map[string]any{"detail": "summary"}, &says); err != nil {
		return nil, err
	}
	a.Lock()
	defer a.Unlock()
	auto := &corev1.AutoCompact{
		ThresholdTokens: says.AutoCompactThreshold, Enabled: says.IsAutoCompactEnabled, Running: ptr(a.compacting)}
	c := &corev1.LiveContext{UsedTokens: says.TotalTokens, WindowTokens: says.MaxTokens, AutoCompact: auto}
	if says.Categories != nil {
		c.Breakdown = &corev1.ContextCategoryList{Values: says.Categories}
	}
	if says.MemoryFiles != nil {
		c.MemoryFiles = &corev1.MemoryFileList{Values: says.MemoryFiles}
	}
	return c, nil
}
