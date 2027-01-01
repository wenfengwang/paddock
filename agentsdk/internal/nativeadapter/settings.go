// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

var takes = adaptercore.Takes{Name: "native", Modes: types.ErrPermissionModeUnsupported, Speeds: types.ErrUnsupported}

func Refuse(l adaptercore.Launch, s *corev1.Config) adapter.Refused {
	models := cmp.Or(l.Model, &adapter.ModelEndpoint{}).Models
	refused := takes.Refuse(s, fixedEnv(l), models)
	if _, known := models[s.GetModel()]; s.GetEffort() != "" && !known {
		refused["effort"] = fmt.Errorf("native: no effort information for model %q", s.GetModel())
	}
	if t := l.ToolServer; t != nil && slices.ContainsFunc(s.McpServers, func(m *corev1.MCPServerConfig) bool { return m.Name == t.Name }) {
		refused["mcpServers."+t.Name] = fmt.Errorf("native: invalid MCP server name %q", t.Name)
	}
	return refused
}

// fixedEnv is what only the adapter sets. The worker takes the tokens out of its environment.
func fixedEnv(l adaptercore.Launch) map[string]string {
	env := map[string]string{"PWD": l.WorkDir, modelToken: "", toolToken: ""}
	if l.Model != nil {
		env[modelToken] = l.Model.Token
	}
	if l.ToolServer != nil {
		env[toolToken] = l.ToolServer.Token
	}
	return env
}

func environment(l adaptercore.Launch, s *corev1.Config) map[string]string {
	return adaptercore.Environment(l.Env, s.Env, fixedEnv(l))
}

// take has the settings now for the next turn. When nothing may run with them, the refusal of the one that is to blame
// has the *types.TurnError that says so.
func (a *Adapter) take(now *corev1.Config) adapter.Refused {
	refused, had := Refuse(a.launch, now), &corev1.Config{Model: now.Model, Effort: adaptercore.Optional(a.effort)}
	a.settings, a.barred = now, nil
	if refused["effort"] == nil {
		a.effort = now.GetEffort()
	} else if Refuse(a.launch, had)["effort"] != nil {
		a.effort = ""
	}
	path, why := "model", &types.TurnError{Type: types.ErrorHarnessFailed}
	switch e := a.launch.Model; {
	case a.probe:
		why.Message = "native: a probe cannot run a turn"
	case now.GetPermissionMode() != string(types.PermissionBypass):
		path, why.Message = "permissionMode", "native requires explicit permissionMode bypass"
	case strings.TrimSpace(now.GetModel()) == "":
		why.Type, why.Message = types.ErrorModelUnavailable, "native requires an explicit model"
	case e == nil || e.BaseURL == "" || e.Token == "":
		why.Message = "native: a model endpoint is required"
	default:
		return refused
	}
	a.barred, refused[path] = why, errors.Join(refused[path], why)
	return refused
}

// filed is what of the settings the worker reads only when it starts.
func filed(s *corev1.Config) *corev1.Config {
	return &corev1.Config{Env: s.Env, McpServers: s.McpServers, Skills: s.Skills}
}

// Set takes the model from a harness for which nothing may run any more, so that it begins no turn of its own.
func (a *Adapter) Set(ctx context.Context, now *corev1.Config) (had map[string]any, refused adapter.Refused, reopen bool, err error) {
	a.Lock()
	had = adaptercore.Had(now, a.settings, a.given(), func(s *corev1.SkillConfig) bool {
		return slices.ContainsFunc(a.started.Skills, func(has *corev1.SkillConfig) bool { return proto.Equal(has, s) })
	})
	refused = a.take(now)
	reopen = (a.Process != nil) != (a.barred == nil) || !proto.Equal(filed(now), filed(a.started))
	next := harness.Command{Op: "set"}
	if a.barred == nil {
		next.Model, next.Effort = now.GetModel(), a.effort
	}
	a.Unlock()
	if a.Process != nil {
		_, err = a.ask(ctx, next)
	}
	return had, refused, reopen, err
}

func (a *Adapter) config(o adapter.Options) *harness.Config {
	e, now := a.launch.Model, a.started
	cfg := &harness.Config{Dir: a.launch.WorkDir, Home: a.launch.Home, ResumeID: a.Conversation, PermissionMode: now.GetPermissionMode(),
		Instructions: o.SystemPrompt, Model: now.GetModel(), Effort: a.effort, BaseURL: e.BaseURL,
		Headers: map[string]string{"Paddock-Session": e.Session}, Models: map[string]core.ModelInfo{}}
	for id, m := range e.Models {
		info := core.ModelInfo{ContextWindow: m.ContextWindow, MaxInputTokens: m.MaxInputTokens, MaxOutputTokens: m.MaxOutputTokens}
		for _, effort := range m.Efforts {
			info.Efforts = append(info.Efforts, string(effort))
		}
		cfg.Models[id] = info
	}
	if t := a.launch.ToolServer; t != nil {
		cfg.Servers = append(cfg.Servers, mcp.Server{Name: t.Name, Kind: string(types.MCPHTTP), URL: t.URL})
	}
	for _, s := range now.McpServers {
		if s.Enabled && a.left["mcpServers."+s.Name] == nil {
			cfg.Servers = append(cfg.Servers, mcp.Server{Name: s.Name, Kind: s.Kind, URL: s.Url, Command: s.Command,
				Args: s.Args.GetValues(), Env: s.Env.GetValues(), Headers: s.Headers.GetValues()})
		}
	}
	for _, s := range now.Skills {
		if s.Enabled && a.left["skills."+s.Name] == nil {
			cfg.Skills = append(cfg.Skills, core.Skill{Name: s.Name, Files: s.Files})
		}
	}
	return cfg
}
