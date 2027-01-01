// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"cmp"
	"context"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

// snapshot is empty without a process.
func (a *Adapter) snapshot(ctx context.Context) (s core.Snapshot, err error) {
	if a.Process == nil {
		return s, nil
	}
	f, err := a.ask(ctx, harness.Command{Op: "snapshot"})
	if f.Snapshot != nil {
		s = *f.Snapshot
	}
	return s, err
}

func (a *Adapter) Facts(ctx context.Context) (*corev1.LiveFacts, error) {
	s, err := a.snapshot(ctx)
	a.Lock()
	defer a.Unlock()
	f := a.given()
	if err != nil {
		f.Model, f.Effort = nil, nil
		return f, err
	}
	if s.Model != "" {
		f.Model, f.Effort = &s.Model, &s.Effort
	}
	f.Context = a.context(s.Context)
	return f, nil
}

// given are the facts that the adapter knows by itself, with the model and the effort of the next turn.
func (a *Adapter) given() *corev1.LiveFacts {
	mode, home := "", string(types.ScopeHome)
	if a.settings.GetPermissionMode() == string(types.PermissionBypass) {
		mode = string(types.PermissionBypass)
	}
	skills := &corev1.LiveSkillList{}
	for _, s := range a.started.Skills {
		if a.left["skills."+s.Name] == nil {
			skills.Values = append(skills.Values, &corev1.LiveSkill{Name: s.Name, Scope: &home, Enabled: s.Enabled})
		}
	}
	return &corev1.LiveFacts{Model: proto.String(a.settings.GetModel()), Effort: proto.String(a.effort), PermissionMode: &mode,
		SmallModel: proto.String(""), Speed: proto.String(string(types.SpeedStandard)), Rules: &corev1.Rules{},
		Env: adaptercore.EnvFact(a.env, modelToken, toolToken), McpServers: a.mcpServers(), Skills: skills,
		Marketplaces: &corev1.LiveMarketplaceList{}, Plugins: &corev1.LivePluginList{}, Commands: &corev1.CommandList{},
		Subagents: &corev1.SubagentList{Values: []*corev1.Subagent{{Name: core.GeneralPurpose}}}}
}

func (a *Adapter) mcpServers() *corev1.LiveMCPServerList {
	specs, out := map[string]*corev1.MCPServerConfig{}, &corev1.LiveMCPServerList{}
	for _, s := range a.started.McpServers {
		specs[s.Name] = s
	}
	if t := a.launch.ToolServer; t != nil {
		specs[t.Name] = &corev1.MCPServerConfig{Name: t.Name, Url: t.URL, Headers: &corev1.StringMap{Values: map[string]string{"Authorization": "[redacted]"}}}
	}
	for _, s := range a.servers {
		f := adaptercore.ServerFact(specs[s.Name], types.MCPState(s.State), "")
		if f.Error = adaptercore.Optional(s.Error); s.Tools != nil {
			f.Tools = &corev1.StringList{Values: s.Tools}
		}
		out.Values = append(out.Values, f)
	}
	for _, s := range a.started.McpServers {
		if !s.Enabled && a.left["mcpServers."+s.Name] == nil {
			out.Values = append(out.Values, adaptercore.ServerFact(s, types.MCPDisabled, types.ScopeHome))
		}
	}
	return out
}

func (a *Adapter) context(c core.Context) *corev1.LiveContext {
	out := &corev1.LiveContext{}
	if a.Process == nil {
		return out
	}
	enabled := c.ThresholdTokens != nil
	out.WindowTokens, out.UsedTokens = c.WindowTokens, c.UsedTokens
	out.AutoCompact = &corev1.AutoCompact{ThresholdTokens: c.ThresholdTokens, Enabled: &enabled, Running: &c.Compacting}
	if len(a.files) > 0 {
		out.MemoryFiles = &corev1.MemoryFileList{}
	}
	for _, path := range a.files {
		out.MemoryFiles.Values = append(out.MemoryFiles.Values, &corev1.MemoryFile{Path: path})
	}
	return out
}

func (a *Adapter) Work(ctx context.Context) (*corev1.LiveWork, error) {
	s, err := a.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	a.Lock()
	defer a.Unlock()
	out := &corev1.LiveWork{Threads: []*corev1.LiveThread{a.MainThread(cmp.Or(s.Model, a.settings.GetModel()), nil)}}
	for _, t := range s.Threads {
		out.Threads = append(out.Threads, &corev1.LiveThread{Id: t.ID, Running: t.State == running, Model: &t.Model, Usage: usage(t.Usage)})
	}
	for _, t := range s.Tasks {
		if t.State == running {
			out.Tasks = append(out.Tasks, &corev1.LiveTask{Id: t.ID, Output: output(t.Output)})
		}
	}
	return out, nil
}

func usage(u *core.Usage) *corev1.Usage {
	if u == nil {
		return nil
	}
	return &corev1.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadTokens, CacheWriteTokens: u.CacheWriteTokens}
}

func output(o *core.TaskOutput) *corev1.TaskOutput {
	if o == nil {
		return nil
	}
	return &corev1.TaskOutput{Text: o.Text, TotalBytes: o.TotalBytes, Truncated: o.Truncated}
}
