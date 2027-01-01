// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	providerName     = "paddock"
	endpointTokenEnv = "PADDOCK_MODEL_TOKEN"
)

//go:embed ask_user.js
var askUserExtension []byte

var takes = adaptercore.Takes{
	Name:    "piadapter",
	Plugins: true,
	Modes:   fmt.Errorf("%w: pi has no permission system; only %s", types.ErrPermissionModeUnsupported, types.PermissionBypass),
	Speeds:  fmt.Errorf("%w: pi has only the %s speed", types.ErrUnsupported, types.SpeedStandard),
}

func Refuse(l adaptercore.Launch, s *corev1.Config) adapter.Refused {
	refused := takes.Refuse(s, fixedEnv(l), nil)
	if _, err := endpointAPI(l.Model, s.GetModel()); err != nil {
		refused["model"] = err
	}
	return refused
}

// fixedEnv is what only the adapter sets. Pi does not get a variable that is empty here.
func fixedEnv(l adaptercore.Launch) map[string]string {
	env := map[string]string{"PI_CODING_AGENT_DIR": l.Home, "PI_CODING_AGENT_SESSION_DIR": "",
		"PI_OFFLINE": "1", "PI_SKIP_VERSION_CHECK": "1", "PI_TELEMETRY": "0"}
	if l.Model != nil {
		env[endpointTokenEnv] = l.Model.Token
	}
	return env
}

func environment(l adaptercore.Launch, s *corev1.Config) map[string]string {
	return adaptercore.Environment(s.Env, l.Env, fixedEnv(l))
}

// wanted are the settings with the model that Pi has, when they name none or one that it can never take.
func (a *Adapter) wanted(now *corev1.Config) *corev1.Config {
	if now.Model != nil && Refuse(a.launch, now)["model"] == nil {
		return now
	}
	now = proto.CloneOf(now)
	now.Model = a.settings.Model
	return now
}

// filed is what of the settings Pi reads only when it starts.
func filed(s *corev1.Config) *corev1.Config {
	return &corev1.Config{Model: s.Model, Env: s.Env, McpServers: s.McpServers, Plugins: s.Plugins, Skills: s.Skills}
}

func (a *Adapter) Set(ctx context.Context, now *corev1.Config) (had map[string]any, refused adapter.Refused, reopen bool, err error) {
	f, _ := a.Facts(ctx)
	s, err := a.state(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	if proto.Equal(filed(a.wanted(now)), filed(a.settings)) {
		f.Env, f.McpServers, f.Plugins, f.Skills = nil, nil, nil, nil
	}
	there := adaptercore.SkillIn(filepath.Join(a.launch.Home, "skills"))
	had = adaptercore.Had(now, a.settings, f, func(s *corev1.SkillConfig) bool {
		return there(s) || !s.Enabled && slices.ContainsFunc(a.settings.Skills, func(had *corev1.SkillConfig) bool { return proto.Equal(had, s) })
	})
	refused, reopen, err = a.apply(ctx, now, s)
	return had, refused, reopen, err
}

// apply writes the settings for the next process, and gives this one its effort.
func (a *Adapter) apply(ctx context.Context, now *corev1.Config, s state) (refused adapter.Refused, reopen bool, err error) {
	want, failed := a.wanted(now), a.failed
	if !proto.Equal(filed(want), filed(a.settings)) {
		if failed, err = a.configure(ctx, want, a.settings); err != nil {
			return nil, false, err
		}
	}
	a.Lock()
	a.settings, a.failed = want, failed
	a.Unlock()
	refused = Refuse(a.launch, now)
	maps.Copy(refused, failed)
	reopen = !proto.Equal(filed(want), a.started)
	switch no := a.runs(s, want.GetModel()); {
	case no == nil:
		a.took = true
		err = a.think(ctx, s, now.GetEffort(), refused)
	case a.took || want.GetModel() != a.started.GetModel():
		reopen = true
	case refused["model"] == nil:
		refused["model"] = no
	}
	return refused, reopen, err
}

// runs says why Pi does not have the model, or without one, why it has none that it may run.
func (a *Adapter) runs(s state, model string) (err error) {
	m, e := s.Model, a.launch.Model
	switch ours := m.Provider == providerName; {
	case e == nil && (model == "" || m.ID == model || m.Provider+"/"+m.ID == model), ours && m.ID == model:
	case ours && model == "":
		_, err = endpointAPI(e, m.ID)
	case model == "":
		err = errors.New("piadapter: the model endpoint needs a model; set one before the first turn")
	case m.ID == "":
		err = fmt.Errorf("piadapter: pi did not take model %s (no model reported)", model)
	default:
		err = fmt.Errorf("piadapter: pi did not take model %s (it runs %q on %q)", model, m.ID, m.Provider)
	}
	return err
}

// think asks for the levels first, because Pi takes any level and then runs with one that the model has.
func (a *Adapter) think(ctx context.Context, s state, level string, refused adapter.Refused) error {
	if level == "" {
		return nil
	}
	var offers struct{ Levels []string }
	err := a.ask(ctx, "get_available_thinking_levels", nil, &offers)
	switch {
	case err != nil:
	case offers.Levels == nil:
		refused["effort"] = errors.New("piadapter: cannot verify available thinking levels")
	case !slices.Contains(offers.Levels, level):
		refused["effort"] = fmt.Errorf("piadapter: the model does not offer thinking level %s (it offers %v): %w", level, offers.Levels, adapter.ErrEffortUnsupported)
	case s.ThinkingLevel != level:
		err = a.ask(ctx, "set_thinking_level", map[string]any{"level": level}, nil)
	}
	if no := (*adaptercore.Refusal)(nil); errors.As(err, &no) {
		refused["effort"] = err
		return nil
	}
	return err
}

// files are home's file of this name and the project's own.
func (a *Adapter) files(name string) []string {
	return []string{filepath.Join(a.launch.Home, name), filepath.Join(a.launch.WorkDir, ".pi", name)}
}

type server struct {
	Type     string            `json:"type,omitempty"`
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Exposure string            `json:"exposure,omitempty"`
	Enabled  *bool             `json:"enabled,omitempty"`
}

// configure writes the settings for the next start of Pi, after it took out what only last had put there. What others
// have in the same files stays. Pi takes the project's own entry over the one of home, so that one is switched, too.
func (a *Adapter) configure(ctx context.Context, now, last *corev1.Config) (adapter.Refused, error) {
	files, refused, on := a.files("mcp.json"), Refuse(a.launch, now), map[string]bool{}
	for _, s := range last.McpServers {
		on[s.Name] = true
	}
	for _, s := range now.McpServers {
		on[s.Name] = s.Enabled
	}
	_, err := adaptercore.EditJSON(a.launch.User, files[0], 0o644, func(file map[string]any) error {
		servers, err := adaptercore.Object(file, "mcpServers")
		if err != nil {
			return err
		}
		for name := range on {
			delete(servers, name)
		}
		for _, s := range now.McpServers {
			e := server{Command: s.Command, Args: s.Args.GetValues(), Env: s.Env.GetValues()}
			if s.Kind == string(types.MCPHTTP) {
				e = server{URL: s.Url, Headers: s.Headers.GetValues()}
			}
			if !s.Enabled {
				e.Enabled = &s.Enabled
			}
			if refused["mcpServers."+s.Name] == nil {
				servers[s.Name] = e
			}
		}
		if t := a.launch.ToolServer; t != nil {
			servers[t.Name] = server{URL: t.URL, Headers: map[string]string{"Authorization": "Bearer " + t.Token}, Exposure: "direct"}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	_, err = adaptercore.EditJSON(a.launch.User, files[1], 0o644, func(file map[string]any) error {
		servers, _ := file["mcpServers"].(map[string]any)
		for name, on := range on {
			if s, is := servers[name].(map[string]any); is && on != (s["enabled"] != false) {
				s["enabled"] = on
			}
		}
		return nil
	})
	for _, s := range now.McpServers {
		if err != nil && !s.Enabled {
			refused["mcpServers."+s.Name] = err
		}
	}
	a.installPlugins(ctx, now, last, refused)
	enabled := slices.DeleteFunc(slices.Clone(now.Skills), func(s *corev1.SkillConfig) bool { return !s.Enabled })
	all := slices.Concat(last.Skills, now.Skills)
	adaptercore.WriteSkills(a.launch.User, filepath.Join(a.launch.Home, "skills"), enabled, all, refused)
	return refused, nil
}

// installPlugins has Pi download the packages. One that is off stays, with none of its resources.
func (a *Adapter) installPlugins(ctx context.Context, now, last *corev1.Config, refused adapter.Refused) {
	files, on := a.files("settings.json"), map[string]bool{}
	home, err := packages(files[0])
	own, ownErr := packages(files[1])
	if err := cmp.Or(err, ownErr); err != nil {
		for _, p := range now.Plugins {
			refused["plugins."+p.Name] = err
		}
		return
	}
	pi := func(p *corev1.PluginConfig, command, source string) {
		if _, err := a.launch.Command("Pi", "pi", environment(a.launch, now), command, source).Output(ctx); err != nil {
			refused["plugins."+p.Name] = fmt.Errorf("piadapter: pi %s: %w", command, err)
		}
	}
	for _, p := range now.Plugins {
		source := cmp.Or(p.GetSource(), p.Name)
		name := packageName(source)
		on[name] = p.Enabled
		if have := home[name].source; have == "" && own[name].source == "" || have != "" && p.Source != nil && have != source {
			pi(p, "install", source)
		}
	}
	for _, p := range last.Plugins {
		name := packageName(cmp.Or(p.GetSource(), p.Name))
		if _, wanted := on[name]; wanted {
			continue
		}
		if have := home[name].source; have != "" {
			pi(p, "remove", have)
		}
		on[name] = true
	}
	for _, path := range files {
		_, err := adaptercore.EditJSON(a.launch.User, path, 0o644, func(file map[string]any) error {
			list, _ := file["packages"].([]any)
			for i, entry := range list {
				p := parsePackage(entry)
				should, ours := on[packageName(p.source)]
				if !ours || p.on == should {
					continue
				}
				list[i] = p.source
				if !should {
					list[i] = map[string]any{"source": p.source, "extensions": []any{}, "skills": []any{}, "prompts": []any{}, "themes": []any{}}
				}
			}
			return nil
		})
		for _, p := range now.Plugins {
			if err != nil {
				refused["plugins."+p.Name] = err
			}
		}
	}
}

type pack struct {
	source string
	on     bool
}

// packages are those of one of Pi's settings files by name.
func packages(path string) (map[string]pack, error) {
	var file struct{ Packages []any }
	out, err := map[string]pack{}, adaptercore.ReadJSON(path, &file)
	for _, entry := range file.Packages {
		if p := parsePackage(entry); p.source != "" {
			out[packageName(p.source)] = p
		}
	}
	return out, err
}

// parsePackage reads a source, or an object with the source and what Pi loads of each kind, which is all of it unless
// the object says otherwise.
func parsePackage(entry any) (p pack) {
	filter, is := entry.(map[string]any)
	if !is {
		p.source, _ = entry.(string)
		p.on = true
		return p
	}
	p.source, _ = filter["source"].(string)
	for _, kind := range []string{"extensions", "skills", "prompts", "themes"} {
		list, is := filter[kind].([]any)
		p.on = p.on || !is || len(list) > 0
	}
	return p
}

// packageName is a source without its version. A path is its own name.
func packageName(source string) string {
	name := strings.TrimPrefix(strings.TrimPrefix(source, "npm:"), "git:")
	if i := strings.LastIndex(name, "@"); i > 0 && i > strings.LastIndex(name, "/") {
		return name[:i]
	}
	return name
}

var protocols = map[string]string{"anthropic": "anthropic-messages", "openai": "openai-responses"}

// endpointAPI is Pi's word for the protocol in which the model endpoint serves the model.
func endpointAPI(e *adapter.ModelEndpoint, model string) (string, error) {
	if e == nil || model == "" {
		return "", nil
	}
	api, who := protocols[e.Models[model].Protocol], "it"
	if provider, id, ok := strings.Cut(model, "/"); ok {
		api, who = protocols[e.ProviderProtocols[provider]], fmt.Sprintf("provider %q", provider)
		if id == "" {
			api = ""
		}
	}
	if api == "" {
		return "", fmt.Errorf("piadapter: model %s: the model endpoint names no protocol for %s", model, who)
	}
	return api, nil
}

// register gives Pi the model as the model endpoint serves it. Without one, the model that Pi has goes on at the
// address and for the session of now: a fork's conversation comes with those of another.
func (a *Adapter) register(model string) (changed bool, err error) {
	e := a.launch.Model
	api, err := endpointAPI(e, model)
	if e == nil || err != nil {
		return false, err
	}
	return adaptercore.EditJSON(a.launch.User, a.files("models.json")[0], 0o644, func(file map[string]any) error {
		providers, _ := file["providers"].(map[string]any)
		provider, _ := providers[providerName].(map[string]any)
		if model != "" {
			provider = map[string]any{"api": api, "apiKey": "$" + endpointTokenEnv, "authHeader": true,
				"compat": map[string]any{"supportsDeveloperRole": false, "supportsStrictMode": true}, "models": []any{endpointModel(model, api, e.Models[model])}}
		}
		if len(provider) == 0 {
			return nil
		}
		provider["baseUrl"] = e.BaseURL
		if provider["api"] == protocols["openai"] {
			provider["baseUrl"] = strings.TrimSuffix(e.BaseURL, "/") + "/v1"
		}
		if e.Session != "" {
			provider["headers"] = map[string]string{"Paddock-Session": e.Session}
		}
		providers, err := adaptercore.Object(file, "providers")
		if err == nil {
			providers[providerName] = provider
		}
		return err
	})
}

func endpointModel(model, api string, info adapter.ModelInfo) map[string]any {
	m := map[string]any{"id": model, "api": api}
	if window := info.Window(); window > 0 {
		m["contextWindow"] = window
	}
	if info.MaxOutputTokens > 0 {
		m["maxTokens"] = info.MaxOutputTokens
	}
	if len(info.Efforts) == 0 {
		return m
	}
	levels := map[string]any{"off": nil, "minimal": nil}
	for _, e := range types.Efforts {
		levels[string(e)] = nil
		if slices.Contains(info.Efforts, e) {
			levels[string(e)] = e
		}
	}
	m["reasoning"], m["thinkingLevelMap"] = true, levels
	if api == protocols["anthropic"] {
		m["compat"] = map[string]any{"forceAdaptiveThinking": true, "supportsMidConvoEffort": true}
	}
	return m
}
