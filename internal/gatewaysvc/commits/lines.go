// SPDX-License-Identifier: AGPL-3.0-only

package commits

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/directory"
)

type difference struct {
	was, is *directory.Version
	unset   []string
	own     *corev1.LayerConfig
}

const aloneFor = ", set for it alone"

// changed says whether what the definition names at is differs from what it named at was.
func (d *difference) changed(was, is string) bool {
	return was != is || d.was.Digests[was] != d.is.Digests[is]
}

func (d *difference) lines() []string {
	var out []string
	add := func(what, format string, args ...any) { out = append(out, what+": "+fmt.Sprintf(format, args...)) }

	before, now := d.was.Definition, d.is.Definition
	switch was, is := before.Instructions, now.Instructions; {
	case is != "" && d.changed(was, is):
		add(is, "every conversation reads it from its next turn. One that runs something in the background reads it once that has ended")
	case is == "" && was != "":
		add("instructions", "no conversation reads %s from its next turn", was)
	}
	d.config(add)
	switch was, is := before.Harness, now.Harness; {
	case is == was:
	case is == "":
		add("harness", "creating a conversation has to name one")
	default:
		add("harness", "new conversations use %s", is)
	}
	switch was, is := before.Setup, now.Setup; {
	case is != "" && d.changed(was, is):
		add("environment.setup", "runs in the next sandbox. Run it yourself to have it now")
	case is == "" && was != "":
		add("environment.setup", "no script runs in the next sandbox")
	}
	d.secrets(add)
	return out
}

func (d *difference) config(add func(what, format string, args ...any)) {
	was, is := d.was.Definition.Config, d.is.Definition.Config
	for _, f := range []struct {
		name         string
		was, is, own *string
	}{
		{"model", was.Model, is.Model, d.own.Model},
		{"small_model", was.SmallModel, is.SmallModel, d.own.SmallModel},
		{"effort", was.Effort, is.Effort, d.own.Effort},
		{"speed", was.Speed, is.Speed, d.own.Speed},
		{"permission_mode", was.PermissionMode, is.PermissionMode, d.own.PermissionMode},
		{"ask_user_timeout", seconds(was.AskUserTimeout), seconds(is.AskUserTimeout), seconds(d.own.AskUserTimeout)},
	} {
		keeps := ""
		if f.own != nil {
			keeps = ". This conversation keeps " + *f.own + aloneFor
		}
		switch {
		case (f.was == nil) == (f.is == nil) && (f.is == nil || *f.was == *f.is):
		case f.is == nil:
			add(f.name, "every conversation uses the default from its next turn%s", keeps)
		default:
			add(f.name, "every conversation uses %s from its next turn%s", *f.is, keeps)
		}
	}
	if !proto.Equal(was.Rules, is.Rules) {
		if is.Rules == nil {
			add("rules", "no conversation has any from its next turn%s", keepsOwn(d.own.Rules != nil))
		} else {
			add("rules", "every conversation uses them from its next turn%s", keepsOwn(d.own.Rules != nil))
		}
	}
	for _, name := range union(was.Env, is.Env) {
		a, had := was.Env[name]
		b, has := is.Env[name]
		if had == has && a == b {
			continue
		}
		_, own := d.own.Env[name]
		d.entry(add, "env "+name, has, keepsOwn(own))
	}
	listed(d, add, "mcp_servers", "mcpServers", was.McpServers, is.McpServers, (*corev1.MCPServerConfig).GetEnabled, nil)
	listed(d, add, "plugins", "plugins", was.Plugins, is.Plugins, (*corev1.PluginConfig).GetEnabled, nil)
	listed(d, add, "marketplaces", "marketplaces", was.Marketplaces, is.Marketplaces, nil, nil)
	touched := map[string]bool{}
	for name, dir := range d.is.Definition.SkillPaths {
		touched[name] = d.changed(d.was.Definition.SkillPaths[name], dir)
	}
	listed(d, add, "skill", "skills", was.Skills, is.Skills, (*corev1.SkillConfig).GetEnabled, touched)
}

func seconds(n *int64) *string {
	if n == nil {
		return nil
	}
	s := strconv.FormatInt(*n, 10) + " seconds"
	return &s
}

func (d *difference) entry(add func(what, format string, args ...any), what string, has bool, keeps string) {
	if has {
		add(what, "every conversation has it from its next turn%s", keeps)
	} else {
		add(what, "no conversation has it from its next turn%s", keeps)
	}
}

type named interface {
	proto.Message
	GetName() string
}

func listed[T named](d *difference, add func(what, format string, args ...any), what, list string, was, is []T, enabled func(T) bool, touched map[string]bool) {
	runs := func(entries []T) map[string]T {
		on := map[string]T{}
		for _, e := range entries {
			if enabled == nil || enabled(e) {
				on[e.GetName()] = e
			}
		}
		return on
	}
	before, now := runs(was), runs(is)
	for _, name := range union(before, now) {
		a, had := before[name]
		b, has := now[name]
		if had && has && proto.Equal(a, b) && !touched[name] {
			continue
		}
		defined := slices.ContainsFunc(is, func(e T) bool { return e.GetName() == name })
		d.entry(add, what+" "+name, has, d.keepsEntry(list+"."+name, defined, has))
	}
}

func union[A, B any](a map[string]A, b map[string]B) []string {
	names := map[string]bool{}
	for n := range a {
		names[n] = true
	}
	for n := range b {
		names[n] = true
	}
	return slices.Sorted(maps.Keys(names))
}

func keepsOwn(own bool) string {
	if own {
		return ". This conversation keeps its own" + aloneFor
	}
	return ""
}

func (d *difference) keepsEntry(path string, defined, on bool) string {
	own := configmerge.Entry(d.own, path)
	switch only, switches := own.(*corev1.EnabledOnlyEntry); {
	case !switches:
		return keepsOwn(own != nil)
	case !defined || only.Enabled == on:
		return ""
	case only.Enabled:
		return ". This conversation keeps it on" + aloneFor
	}
	return ". This conversation keeps it off" + aloneFor
}

func (d *difference) secrets(add func(what, format string, args ...any)) {
	listed := func(v *directory.Version) map[string]bool {
		m := map[string]bool{}
		for _, s := range v.Definition.Secrets {
			m[s.Name] = true
		}
		return m
	}
	was, is := listed(d.was), listed(d.is)
	for _, name := range union(was, is) {
		switch {
		case was[name] == is[name]:
		case !is[name]:
			add("secret "+name, "no longer listed. Its value stays, and only the developer can delete it")
		case slices.Contains(d.unset, name):
			add("secret "+name, "has no value yet. Only the developer can set it")
		default:
			add("secret "+name, "has a value")
		}
	}
}
