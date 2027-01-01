// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Takes says which settings a harness takes at all.
type Takes struct {
	Name                                     string
	SmallModel, Rules, Marketplaces, Plugins bool
	Fast                                     string // what it calls its fast speed
	Modes, Speeds                            error  // why it has only the mode bypass and the standard speed, or nil
}

// Refuse finds the settings that the harness cannot take, whatever it runs now. Only the adapter sets the variables
// in fixed. A model that is not in models, which are those of the model endpoint, can have any effort and speed.
func (t Takes) Refuse(s *corev1.Config, fixed map[string]string, models map[string]adapter.ModelInfo) adapter.Refused {
	out := adapter.Refused{}
	refuse := func(is bool, path string, err error) {
		if is && err != nil {
			out[path] = err
		}
	}
	effort, fast, mode := types.Effort(s.GetEffort()), s.GetSpeed() == string(types.SpeedFast), s.GetPermissionMode()
	refuse(!t.SmallModel && s.GetSmallModel() != "", "smallModel", types.ErrUnsupported)
	refuse(!t.Rules && len(s.GetRules().GetAllow())+len(s.GetRules().GetDeny()) > 0, "rules", types.ErrUnsupported)
	refuse(mode != "" && mode != string(types.PermissionBypass), "permissionMode", t.Modes)
	if m, known := models[s.GetModel()]; known {
		refuse(effort != "" && !slices.Contains(m.Efforts, effort), "effort",
			fmt.Errorf("%s: model %s does not offer effort %s: %w", t.Name, s.GetModel(), effort, adapter.ErrEffortUnsupported))
		refuse(fast && !m.Fast, "speed", fmt.Errorf("%s: model %s has no %s", t.Name, s.GetModel(), t.Fast))
	}
	refuse(fast, "speed", t.Speeds)
	var env []error
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		if !validEnv(k, s.Env[k]) {
			env = append(env, fmt.Errorf("%s: bad env key %q", t.Name, k))
		}
		if _, reserved := fixed[k]; reserved {
			env = append(env, fmt.Errorf("%s: env %s is set by the adapter and cannot be changed", t.Name, k))
		}
	}
	refuse(true, "env", errors.Join(env...))
	for _, m := range s.McpServers {
		path, name := "mcpServers."+m.Name, t.Name+": MCP server "+m.Name
		stdio, http := m.Kind == string(types.MCPStdio), m.Kind == string(types.MCPHTTP)
		refuse(!stdio && !http, path, fmt.Errorf("%s: unknown MCP server kind %q", name, m.Kind))
		refuse(stdio && m.Command == "", path, fmt.Errorf("%s: stdio needs a command", name))
		refuse(http && m.Url == "", path, fmt.Errorf("%s: http needs a url", name))
	}
	for _, m := range s.Marketplaces {
		refuse(!t.Marketplaces, "marketplaces."+m.Name, types.ErrUnsupported)
	}
	for _, p := range s.Plugins {
		refuse(!t.Plugins, "plugins."+p.Name, types.ErrUnsupported)
	}
	for _, k := range s.Skills {
		refuse(true, "skills."+k.Name, checkSkill(k))
	}
	return out
}

func validEnv(k, v string) bool {
	return k != "" && !strings.ContainsAny(k, "=\x00") && !strings.Contains(v, "\x00")
}

// Environment is this process's own environment with each of sets over it. An empty value takes the variable out.
func Environment(sets ...map[string]string) map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			env[k] = v
		}
	}
	for _, set := range sets {
		for k, v := range set {
			if delete(env, k); v != "" && validEnv(k, v) {
				env[k] = v
			}
		}
	}
	return env
}

// Had is what the harness has instead at each path where it does not have what now asks for, or still has what only
// last asked for: a fact as LiveFacts has it, for env the variables in question, nil for nothing. What the facts do
// not say is left out. files says whether the harness has a skill with its files.
func Had(now, last *corev1.Config, f *corev1.LiveFacts, files func(*corev1.SkillConfig) bool) map[string]any {
	had := map[string]any{}
	hadOne(had, "model", now.GetModel(), last.GetModel(), f.Model)
	hadOne(had, "smallModel", now.GetSmallModel(), last.GetSmallModel(), f.SmallModel)
	hadOne(had, "effort", now.GetEffort(), last.GetEffort(), f.Effort)
	hadOne(had, "speed", now.GetSpeed(), last.GetSpeed(), f.Speed)
	hadOne(had, "permissionMode", now.GetPermissionMode(), last.GetPermissionMode(), f.PermissionMode)
	if r, want, before := f.Rules, now.GetRules(), last.GetRules(); r != nil &&
		!(inForce(want.GetAllow(), before.GetAllow(), r.Allow) && inForce(want.GetDeny(), before.GetDeny(), r.Deny)) {
		had["rules"] = r
	}
	env := map[string]*string{}
	for _, k := range slices.Concat(slices.Collect(maps.Keys(last.Env)), slices.Collect(maps.Keys(now.Env))) {
		if have := f.GetEnv().GetValues()[k]; have.GetValue() != now.Env[k] {
			env[k] = Optional(have.GetValue())
		}
	}
	if f.Env != nil && len(env) > 0 {
		had["env"] = env
	}
	if f.McpServers != nil {
		hadList(had, "mcpServers", now.McpServers, last.McpServers, f.McpServers.Values, sameServer)
	}
	if f.Marketplaces != nil {
		hadList(had, "marketplaces", now.Marketplaces, last.Marketplaces, f.Marketplaces.Values, sameMarketplace)
	}
	if f.Plugins != nil {
		hadList(had, "plugins", now.Plugins, last.Plugins, f.Plugins.Values, samePlugin)
	}
	if f.Skills != nil {
		hadList(had, "skills", now.Skills, last.Skills, f.Skills.Values, func(s *corev1.SkillConfig, f *corev1.LiveSkill) bool {
			return s.Enabled == f.Enabled && files(s)
		})
	}
	return had
}

func hadOne(had map[string]any, path, now, last string, fact *string) {
	if fact != nil && *fact != now && now+last != "" {
		had[path] = *fact
	}
}

type entry interface{ GetName() string }

func hadList[S, F entry](had map[string]any, path string, now, last []S, facts []F, same func(S, F) bool) {
	asked := map[string]bool{}
	for i, s := range slices.Concat(now, last) {
		name, wanted := s.GetName(), i < len(now)
		fact := slices.IndexFunc(facts, func(f F) bool { return f.GetName() == name })
		switch {
		case !wanted && asked[name]:
		case fact < 0 && wanted:
			had[path+"."+name] = nil
		case fact >= 0 && !(wanted && same(s, facts[fact])):
			had[path+"."+name] = facts[fact]
		}
		asked[name] = true
	}
}

func same(fact *string, want string) bool { return fact == nil || *fact == want }

// inForce says whether have has all of want, and nothing that only last asked for. Whatever else it has comes from
// elsewhere.
func inForce(want, last, have []string) bool {
	missing := func(rule string) bool { return !slices.Contains(have, rule) }
	left := func(rule string) bool { return !missing(rule) && !slices.Contains(want, rule) }
	return !slices.ContainsFunc(want, missing) && !slices.ContainsFunc(last, left)
}

func sameServer(s *corev1.MCPServerConfig, f *corev1.LiveMCPServer) bool {
	return s.Enabled == (f.State != string(types.MCPDisabled)) &&
		same(f.Kind, s.Kind) && same(f.Command, s.Command) && same(f.Url, s.Url) &&
		(f.Args == nil || slices.Equal(f.Args.Values, s.Args.GetValues())) &&
		(f.Env == nil || maps.Equal(f.Env.Values, s.Env.GetValues())) &&
		(f.Headers == nil || maps.Equal(f.Headers.Values, s.Headers.GetValues()))
}

func sameMarketplace(s *corev1.MarketplaceConfig, f *corev1.LiveMarketplace) bool {
	return same(f.Source, s.Source)
}

func samePlugin(s *corev1.PluginConfig, f *corev1.LivePlugin) bool {
	return s.Enabled == f.Enabled && (s.Source == nil || same(f.Source, *s.Source))
}

// ServerFact is a server with the fields of its kind.
func ServerFact(s *corev1.MCPServerConfig, state types.MCPState, scope types.Scope) *corev1.LiveMCPServer {
	f := &corev1.LiveMCPServer{Name: s.Name, State: string(state), Scope: Optional(string(scope))}
	switch {
	case s.Url != "":
		f.Kind, f.Url, f.Headers = Optional(string(types.MCPHTTP)), &s.Url, s.Headers
	case s.Command != "":
		f.Kind, f.Command, f.Args, f.Env = Optional(string(types.MCPStdio)), &s.Command, s.Args, s.Env
	}
	return f
}

// EnvFact is the environment that a harness runs with, but for what is paddock's own.
func EnvFact(env map[string]string, own ...string) *corev1.NullableStringMap {
	out := &corev1.NullableStringMap{Values: map[string]*corev1.NullableString{}}
	for k, v := range env {
		if v != "" && !slices.Contains(own, k) {
			out.Values[k] = &corev1.NullableString{Value: &v}
		}
	}
	return out
}

// ReadJSON reads the file at path into v. One that is not there or empty changes nothing.
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err == nil {
		err = decodeJSON(data, v)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

func decodeJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	err := d.Decode(v)
	if err == nil && d.More() {
		err = errors.New("there is something after its end")
	}
	return err
}

// EditJSON changes the object in the file at path, and says whether edit changed anything. A file that it writes has
// the mode perm. An error of edit leaves the file as it is.
func EditJSON(u *adapter.User, path string, perm os.FileMode, edit func(map[string]any) error) (bool, error) {
	var obj map[string]any
	if err := ReadJSON(path, &obj); err != nil {
		return false, err
	}
	if obj == nil {
		obj = map[string]any{}
	}
	before, _ := json.Marshal(obj)
	if err := edit(obj); err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	data, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return false, err
	}
	var after map[string]any
	_ = decodeJSON(data, &after)
	if sorted, _ := json.Marshal(after); bytes.Equal(before, sorted) {
		return false, nil
	}
	return true, WriteFileAtomic(u, path, append(data, '\n'), perm)
}

// Object is the object at key of parent, which gets an empty one when it has nothing there.
func Object(parent map[string]any, key string) (map[string]any, error) {
	child, is := parent[key].(map[string]any)
	if !is && parent[key] != nil {
		return nil, fmt.Errorf("%s is not an object", key)
	}
	if !is {
		child = map[string]any{}
		parent[key] = child
	}
	return child, nil
}

// WriteSkills puts the skills of now into dir, and takes those that only last has out of it.
func WriteSkills(u *adapter.User, dir string, now, last []*corev1.SkillConfig, refused adapter.Refused) {
	stays, is := map[string]bool{}, SkillIn(dir)
	for _, s := range now {
		stays[s.Name] = true
		err := checkSkill(s)
		if err == nil && !is(s) {
			err = writeSkill(u, filepath.Join(dir, s.Name), s.Files)
		}
		if err != nil {
			refused["skills."+s.Name] = err
		}
	}
	for _, s := range last {
		if stays[s.Name] || validSkillName(s.Name) != nil {
			continue
		}
		if err := As(u, func() error { return os.RemoveAll(filepath.Join(dir, s.Name)) }); err != nil {
			refused["skills."+s.Name] = err
		}
	}
}
