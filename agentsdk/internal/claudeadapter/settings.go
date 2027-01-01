// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	haikuKey      = "ANTHROPIC_DEFAULT_HAIKU_MODEL"
	smallFastKey  = "ANTHROPIC_SMALL_FAST_MODEL"
	authTokenKey  = "ANTHROPIC_AUTH_TOKEN"
	headersKey    = "ANTHROPIC_CUSTOM_HEADERS"
	todoToolsKey  = "CLAUDE_CODE_ENABLE_TODO_TOOLS"
	maxContextKey = "CLAUDE_CODE_MAX_CONTEXT_TOKENS"
	maxOutputKey  = "CLAUDE_CODE_MAX_OUTPUT_TOKENS"
	memoryOffKey  = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"
	timersOffKey  = "CLAUDE_CODE_DISABLE_CRON"
)

func LoadsMemory(env map[string]string) bool {
	off := strings.ToLower(strings.TrimSpace(env[memoryOffKey]))
	return !slices.Contains([]string{"1", "true", "yes", "on"}, off)
}

func environment(l adaptercore.Launch) map[string]string {
	own := map[string]string{todoToolsKey: cmp.Or(os.Getenv(todoToolsKey), "1"), "CLAUDE_CONFIG_DIR": l.Home}
	return adaptercore.Environment(own, l.Env, fixed(l))
}

// fixed are the variables that only the adapter sets. The process starts without those that are empty here.
func fixed(l adaptercore.Launch) map[string]string {
	e := l.Model
	if e == nil {
		return nil
	}
	env := map[string]string{
		"ANTHROPIC_BASE_URL": e.BaseURL, authTokenKey: e.Token, headersKey: "",
		maxContextKey: "", maxOutputKey: "",
		"CLAUDE_CODE_SKIP_FAST_MODE_ORG_CHECK": "1", "CLAUDE_CODE_MODEL_CAPABILITIES": capabilities(e.Models),
	}
	if e.Session != "" {
		env[headersKey] = "Paddock-Session: " + e.Session
	}
	return env
}

// capabilities says what each model offers, which Claude Code would else judge from its name.
func capabilities(models map[string]adapter.ModelInfo) string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(models)) {
		m := models[name]
		out = append(out, name+"="+strings.Join([]string{
			capability("effort", len(m.Efforts) > 0),
			capability("xhigh_effort", slices.Contains(m.Efforts, types.EffortXHigh)),
			capability("max_effort", slices.Contains(m.Efforts, types.EffortMax)),
			capability("fast_mode", m.Fast),
		}, ","))
	}
	return strings.Join(out, ";")
}

func capability(name string, on bool) string {
	if on {
		return name
	}
	return "-" + name
}

// layerEnv are the variables that no settings file changes: whether Claude Code has a memory of its own, that it has no
// timers, which nothing wakes, and the limits of the model. Claude Code knows the window of a model of Anthropic's, and
// has "" for its default.
func layerEnv(l adaptercore.Launch, model string) map[string]string {
	env := map[string]string{memoryOffKey: "1", timersOffKey: "1"}
	if l.Memory != "" {
		env[memoryOffKey] = ""
	}
	if l.Model != nil {
		m := l.Model.Models[model]
		window := m.Window()
		if m.Protocol == "anthropic" {
			window = 0
		}
		env[maxContextKey], env[maxOutputKey] = tokens(window), tokens(m.MaxOutputTokens)
	}
	return env
}

func tokens(n int64) string {
	if n > 0 {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

// variables are those of the settings, and the small model is one of them.
func variables(s *corev1.Config) map[string]string {
	env := map[string]string{}
	maps.Copy(env, s.Env)
	if s.GetSmallModel() != "" {
		env[haikuKey] = s.GetSmallModel()
	}
	return env
}

var claudeModes = map[types.PermissionMode]string{
	types.PermissionBypass:    "bypassPermissions",
	types.PermissionAuto:      "auto",
	types.PermissionWorkspace: "default",
}

func claudeMode(s *corev1.Config) string {
	return cmp.Or(claudeModes[types.PermissionMode(s.GetPermissionMode())], claudeModes[types.PermissionBypass])
}

var takes = adaptercore.Takes{Name: "claudeadapter", Fast: "fast mode",
	SmallModel: true, Rules: true, Marketplaces: true, Plugins: true}

func Refuse(l adaptercore.Launch, s *corev1.Config) adapter.Refused {
	refused := takes.Refuse(s, fixed(l), cmp.Or(l.Model, &adapter.ModelEndpoint{}).Models)
	if mode := s.GetPermissionMode(); mode != "" && claudeModes[types.PermissionMode(mode)] == "" {
		refused["permissionMode"] = fmt.Errorf("claudeadapter: %w: %q", types.ErrPermissionModeUnsupported, mode)
	}
	return refused
}

// plan reads the settings: asked has the mode that they mean, and want has what Claude Code runs with now in place of
// what it can never take, which is refused.
func (a *Adapter) plan(now *corev1.Config) (asked, want *corev1.Config, refused adapter.Refused) {
	if asked = proto.CloneOf(now); asked.PermissionMode == nil {
		asked.PermissionMode = optional(string(types.PermissionBypass))
	}
	want, refused = proto.CloneOf(asked), Refuse(a.launch, now)
	if refused["env"] != nil {
		want.Env = a.now.Env
	}
	if refused["effort"] != nil {
		want.Effort = a.now.Effort
	}
	if refused["speed"] != nil {
		want.Speed = nil
	}
	if refused["permissionMode"] != nil {
		want.PermissionMode = a.now.PermissionMode
	}
	want.McpServers = nil
	for _, s := range asked.McpServers {
		if refused["mcpServers."+s.Name] != nil {
			s = named(a.now.McpServers, s.Name)
		}
		if s != nil {
			want.McpServers = append(want.McpServers, s)
		}
	}
	return asked, want, refused
}

func named[T interface {
	comparable
	GetName() string
}](list []T, name string) (entry T) {
	if i := slices.IndexFunc(list, func(e T) bool { return e.GetName() == name }); i >= 0 {
		entry = list[i]
	}
	return entry
}

func (a *Adapter) Set(ctx context.Context, now *corev1.Config) (map[string]any, adapter.Refused, bool, error) {
	had, refused, err := a.set(ctx, now)
	if err == nil {
		a.reconnect(ctx)
	}
	return had, refused, false, err
}

// set has the process go by now. had is what it had instead of what was asked for, or has now of what it does not
// take. When nothing in now is new, it looks only at what a message to Claude Code can change.
func (a *Adapter) set(ctx context.Context, now *corev1.Config) (had map[string]any, refused adapter.Refused, err error) {
	asked, want, refused := a.plan(now)
	all := a.refused == nil || !proto.Equal(want, a.now)
	if !all {
		maps.Copy(refused, a.refused)
	}
	before, theirs, unknown := a.facts(ctx, all, a.theirs)
	if !told(before, unknown) {
		return nil, refused, unknown
	}
	last, why, had := a.now, adapter.Refused{}, a.differ(asked, a.now, before, theirs)
	if want.Model == nil {
		delete(had, "model")
	}
	if !all && len(had) == 0 {
		a.theirs = theirs
		return had, refused, nil
	}
	both := proto.CloneOf(want)
	both.Rules = nil
	proto.Merge(both, last)
	a.Lock()
	a.now = both
	a.Unlock()
	a.file(want, last, refused)
	if had["model"] != nil {
		why["model"] = a.setModel(ctx, want.GetModel())
	}
	if had["model"] != nil || had["permissionMode"] != nil { // a model that has no auto ends it
		why["permissionMode"] = a.setMode(ctx, claudeMode(want))
	}
	if err := cmp.Or(a.giveUp(ctx, variables(want), variables(last)), a.apply(ctx, want, had)); err != nil {
		return nil, refused, err
	}
	if all {
		a.install(ctx, want, last, adaptercore.Had(want, last, before, adaptercore.SkillIn(a.homeFile("skills"))), why)
		a.switchServers(ctx, want, last, why)
	}
	after, theirs, err := a.facts(ctx, all, nil)
	if !told(after, err) {
		return nil, refused, err
	}
	news := &corev1.HarnessSections{
		Model: after.Model, McpServers: after.McpServers, Skills: after.Skills, Plugins: after.Plugins}
	if err != nil {
		after.McpServers, after.Marketplaces = &corev1.LiveMCPServerList{}, &corev1.LiveMarketplaceList{}
		after.Plugins, after.Skills = &corev1.LivePluginList{}, &corev1.LiveSkillList{}
	}
	rules, read := want.GetRules(), after.Rules
	no := cmp.Or(unread("allow", rules.GetAllow(), read.Allow), unread("deny", rules.GetDeny(), read.Deny))
	if no != nil {
		refused["rules"], want.Rules = no, last.Rules
		if err := a.apply(ctx, want, had); err != nil {
			return nil, refused, err
		}
	}
	why["effort"] = fmt.Errorf("claudeadapter: model %s does not offer effort %s: %w",
		after.GetModel(), want.GetEffort(), adapter.ErrEffortUnsupported)
	lists := &corev1.Config{McpServers: last.McpServers, Marketplaces: last.Marketplaces,
		Plugins: last.Plugins, Skills: last.Skills}
	for path, instead := range a.differ(asked, lists, after, theirs) {
		if path == "env" || path == "rules" {
			continue
		}
		if had[path] = instead; refused[path] == nil {
			refused[path] = cmp.Or(why[path], err, unknown, errors.New("Claude Code did not take it"))
		}
	}
	a.Lock()
	defer a.Unlock()
	a.now, a.theirs = want, theirs
	a.Changed(news)
	if all {
		a.refused = maps.Clone(refused)
		maps.DeleteFunc(a.refused, func(path string, _ error) bool {
			return !strings.Contains(path, ".") && path != "speed"
		})
	}
	return had, refused, nil
}

// told says whether f is all that a Set has to know. Claude Code can refuse to tell its lists. Then their entries are
// refused, and the rest goes on.
func told(f *corev1.LiveFacts, err error) bool {
	refusal := (*adaptercore.Refusal)(nil)
	return err == nil || f != nil && errors.As(err, &refusal)
}

// giveUp has the variables that the settings no longer name go back to the sandbox's own. Claude Code keeps one that
// leaves its settings. So Paddock's own give it that value, and then lose it, for the repository's to name it.
func (a *Adapter) giveUp(ctx context.Context, now, last map[string]string) error {
	env := map[string]string{}
	for k := range last {
		if _, still := now[k]; !still {
			env[k] = a.own[k]
		}
	}
	if len(env) == 0 {
		return nil
	}
	a.Lock()
	delete(a.sent, "env")
	a.Unlock()
	return cmp.Or(a.flags(ctx, map[string]any{"env": env}), a.flags(ctx, map[string]any{"env": nil}))
}

func (a *Adapter) flags(ctx context.Context, settings map[string]any) error {
	return a.ask(ctx, "apply_flag_settings", map[string]any{"settings": settings}, nil)
}

func (a *Adapter) setModel(ctx context.Context, model string) error {
	err := a.ask(ctx, "set_model", map[string]any{"model": model}, nil)
	a.Lock()
	defer a.Unlock()
	if err == nil {
		a.model = model
	}
	return err
}

func (a *Adapter) setMode(ctx context.Context, mode string) error {
	reply := struct{ Mode string }{mode}
	if err := a.ask(ctx, "set_permission_mode", map[string]any{"mode": mode}, &reply); err != nil {
		return err
	}
	a.Lock()
	defer a.Unlock()
	if a.mode = reply.Mode; a.mode != mode {
		return fmt.Errorf("claudeadapter: Claude Code set permission mode %s, not %s", a.mode, mode)
	}
	return nil
}

// layer is what Paddock puts above the settings files. A nil takes its key out.
func (a *Adapter) layer(want *corev1.Config) map[string]any {
	allow, sandbox := []string{}, map[string]any{"enabled": false}
	left := want.GetPermissionMode() != string(types.PermissionWorkspace) && !a.sandboxed()
	if a.mode == claudeModes[types.PermissionWorkspace] && !left {
		allow = append(allow, "Read", "WebFetch", "WebSearch")
		for _, dir := range append([]string{a.launch.WorkDir}, a.launch.WritableDirs...) {
			for _, d := range []string{dir, resolve(dir)} {
				if rule := "Edit(/" + d + "/**)"; d != "" && !slices.Contains(allow, rule) {
					allow = append(allow, rule)
				}
			}
		}
		sandbox = map[string]any{"enabled": true, "autoAllowBashIfSandboxed": true, "failIfUnavailable": true,
			"allowUnsandboxedCommands": false, "network": map[string]any{"allowedDomains": []string{"*"}}}
	}
	permissions := map[string][]string{
		"allow": append(allow, want.GetRules().GetAllow()...),
		"deny":  append([]string{}, want.GetRules().GetDeny()...),
	}
	layer := map[string]any{"env": layerEnv(a.launch, a.model), "effortLevel": want.Effort, "fastMode": nil,
		"permissions": permissions, "sandbox": sandbox}
	if want.Speed != nil {
		layer["fastMode"] = want.GetSpeed() == string(types.SpeedFast)
	}
	return layer
}

var layerPaths = map[string]string{
	"env": "env", "effortLevel": "effort", "fastMode": "speed", "permissions": "rules", "sandbox": "permissionMode"}

// apply sends what is new in the layer. With it Claude Code reads the settings files again at once.
func (a *Adapter) apply(ctx context.Context, want *corev1.Config, had map[string]any) error {
	a.Lock()
	layer := a.layer(want)
	maps.DeleteFunc(layer, func(key string, v any) bool {
		return had[layerPaths[key]] == nil && reflect.DeepEqual(v, a.sent[key])
	})
	for key := range layer {
		delete(a.sent, key)
	}
	a.Unlock()
	if err := a.flags(ctx, layer); err != nil {
		return err
	}
	a.Lock()
	defer a.Unlock()
	maps.Copy(a.sent, layer)
	if _, sent := layer["fastMode"]; sent {
		a.fast = ""
	}
	return nil
}

func (a *Adapter) sandboxed() bool {
	sandbox, _ := a.sent["sandbox"].(map[string]any)
	return sandbox["enabled"] == true
}

// unread names a rule that Claude Code left out, which it does without a word when it cannot read one.
func unread(list string, rules, taken []string) error {
	i := slices.IndexFunc(rules, func(r string) bool { return !slices.Contains(taken, r) })
	if i < 0 {
		return nil
	}
	return fmt.Errorf("Claude Code cannot read the %s rule `%s`. A rule of Claude Code is the name of a tool, "+
		"alone or with what it applies to in parentheses, such as `Bash(git push:*)`", list, rules[i])
}

// file writes the settings that a `claude` of the agent's own is to find, too, and takes out what only last had put
// there. All other entries stay.
func (a *Adapter) file(want, last *corev1.Config, refused adapter.Refused) {
	_, err := adaptercore.EditJSON(a.launch.User, a.homeFile("settings.json"), 0o600, func(file map[string]any) error {
		env, err := adaptercore.Object(file, "env")
		skills, skillsErr := adaptercore.Object(file, "skillOverrides")
		if err := cmp.Or(err, skillsErr); err != nil {
			return err
		}
		for k := range variables(last) {
			delete(env, k)
		}
		for k, v := range fixed(a.launch) {
			if v != "" {
				delete(env, k)
			}
		}
		for k, v := range variables(want) {
			env[k] = v
		}
		for i, s := range slices.Concat(last.Skills, want.Skills) {
			if delete(skills, s.Name); i >= len(last.Skills) && !s.Enabled {
				skills[s.Name] = "off"
			}
		}
		for key, entries := range map[string]map[string]any{"env": env, "skillOverrides": skills} {
			if len(entries) == 0 {
				delete(file, key)
			}
		}
		return nil
	})
	if err != nil && len(want.Env)+len(last.Env) > 0 {
		refused["env"] = err
	}
	if err != nil && want.SmallModel != nil {
		refused["smallModel"] = err
	}
	for _, s := range want.Skills {
		if err != nil && !s.Enabled {
			refused["skills."+s.Name] = err
		}
	}
	adaptercore.WriteSkills(a.launch.User, a.homeFile("skills"), want.Skills, last.Skills, refused)
}

func (a *Adapter) homeFile(name ...string) string {
	return filepath.Join(append([]string{a.launch.Home}, name...)...)
}
