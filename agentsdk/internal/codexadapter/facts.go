// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func (a *Adapter) Facts(ctx context.Context) (*corev1.LiveFacts, error) {
	f := &corev1.LiveFacts{Commands: &corev1.CommandList{}}
	if a.Process == nil {
		return f, nil
	}
	model, effort, err := a.has(ctx)
	if err == nil {
		f.Model, f.Effort = &model, &effort
	}
	errs := []error{err, nil, nil, nil, nil, nil}
	if effort != "" && !slices.Contains(types.Efforts, types.Effort(effort)) {
		f.Effort, errs[0] = nil, fmt.Errorf("codexadapter: Codex reports effort %q", effort)
	}
	a.Lock()
	speed, mode, tier := a.speed(), a.mode, a.tier
	f.Context = &corev1.LiveContext{UsedTokens: a.context.UsedTokens, WindowTokens: a.context.WindowTokens,
		AutoCompact: &corev1.AutoCompact{Running: a.packing}, MemoryFiles: a.memory}
	a.Unlock()
	f.Speed = &speed
	if speed == "" {
		f.Speed, errs[1] = nil, fmt.Errorf("codexadapter: Codex reports service tier %q", *tier)
	}
	f.SmallModel, f.PermissionMode, f.Rules, f.Env = proto.String(""), &mode, a.rules, a.variables()
	cfg, err := a.config(ctx)
	errs[2] = err
	if err == nil {
		f.McpServers, errs[3] = a.servers(ctx, cfg.Config)
	}
	offers, err := a.marketplaces(ctx)
	errs[4] = err
	if err == nil {
		f.Marketplaces, f.Plugins = cfg.Config.marketplaces(offers), plugins(offers)
	}
	f.Skills, errs[5] = a.skills(ctx, false)
	return f, errors.Join(errs...)
}

// variables are those of Codex's commands, but for the adapter's own.
func (a *Adapter) variables() *corev1.NullableStringMap {
	return adaptercore.EnvFact(a.env, slices.Collect(maps.Keys(tokensOf(a.launch)))...)
}

func (a *Adapter) read(ctx context.Context, id string) (threadInfo, error) {
	var got struct{ Thread threadInfo }
	err := a.ask(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}, &got)
	if err == nil && got.Thread.ID != id {
		err = errors.New("codexadapter: thread/read did not return the loaded thread")
	}
	return got.Thread, err
}

// has says which model and effort the conversation has.
func (a *Adapter) has(ctx context.Context) (model, effort string, err error) {
	t, err := a.read(ctx, a.main.id)
	switch {
	case err != nil:
	case !t.rests() && !t.runs():
		err = errors.New("codexadapter: thread/read did not confirm a loaded thread")
	case t.Model == "":
		err = errors.New("codexadapter: thread/read returned no model")
	case t.ReasoningEffort != "none":
		effort = t.ReasoningEffort
	}
	return t.Model, effort, err
}

// rests says whether nothing runs in Codex and nothing will by itself: no turn, no command, no message that waits and
// no goal that goes on.
func (a *Adapter) rests(ctx context.Context) (bool, error) {
	ids, err := a.loaded(ctx)
	if err != nil || !slices.Contains(ids, a.main.id) {
		return false, err
	}
	for _, id := range ids {
		t, err := a.read(ctx, id)
		if err != nil || !t.rests() {
			return false, err
		}
		for _, list := range []string{"thread/backgroundTerminals/list", "thread/queue/list"} {
			left, err := pages[json.RawMessage](ctx, a, list, map[string]any{"threadId": id})
			if err != nil || len(left) > 0 {
				return false, err
			}
		}
		var says struct{ Goal json.RawMessage }
		if err := a.ask(ctx, "thread/goal/get", map[string]any{"threadId": id}, &says); err != nil {
			return false, err
		}
		var goal struct{ ThreadID, Status string }
		_ = json.Unmarshal(says.Goal, &goal)
		over := goal.ThreadID == id && slices.Contains([]string{"paused", "blocked", "usageLimited", "budgetLimited", "complete"}, goal.Status)
		if string(says.Goal) != "null" && !over {
			return false, nil
		}
	}
	return true, nil
}

func (a *Adapter) loaded(ctx context.Context) ([]string, error) {
	return pages[string](ctx, a, "thread/loaded/list", map[string]any{})
}

type terminal struct{ ItemID, ProcessID, Command string }

// Work asks Codex, which does not tell of every start and end of a child or of a command that goes on. What it cannot
// say of one is as the adapter knows it.
func (a *Adapter) Work(ctx context.Context) (*corev1.LiveWork, error) {
	ids, err := a.loaded(ctx)
	infos := map[string]threadInfo{}
	for _, id := range ids {
		if info, no := a.read(ctx, id); no == nil && id != a.main.id {
			infos[id] = info
		}
	}
	a.Lock()
	answered := cmp.Or(err, ctx.Err()) == nil && !a.Over()
	for _, id := range slices.Sorted(maps.Keys(infos)) {
		parent := a.threads[infos[id].ParentThreadID]
		if answered && infos[id].runs() && a.threads[id] == nil && parent != nil {
			a.spawn(parent, id, "", nil)
		}
	}
	heard, threads, listed := a.heard, append([]*thread{a.main}, a.order...), map[*thread][]terminal{}
	a.Unlock()
	for _, t := range threads {
		list, no := []terminal(nil), err
		if slices.Contains(ids, t.id) {
			list, no = pages[terminal](ctx, a, "thread/backgroundTerminals/list", map[string]any{"threadId": t.id})
		}
		if no == nil {
			listed[t] = list
		} else if t == a.main {
			err = no
		}
	}
	err = cmp.Or(err, ctx.Err())
	if err != nil && !errors.Is(err, adapter.ErrEnded) {
		return nil, err
	}
	a.Lock()
	defer a.Unlock()
	out := &corev1.LiveWork{Threads: []*corev1.LiveThread{a.MainThread(a.model, a.main.Usage)}}
	for _, t := range threads[1:] {
		info, is := infos[t.id]
		t.Model = cmp.Or(adaptercore.Optional(info.Model), t.Model)
		says := proto.CloneOf(t.LiveThread)
		says.Running = t.Running && (!answered || slices.Contains(ids, t.id) && (!is || info.runs()))
		out.Threads = append(out.Threads, says)
	}
	for _, t := range threads {
		for _, found := range listed[t] {
			if i := a.itemOf(t, found.ItemID, command); i != nil && !i.told && !i.task && a.heard == heard && !a.Over() {
				i.told, i.command, i.process = true, found.Command, found.ProcessID
				a.startTask(i)
			}
		}
	}
	for _, i := range a.tasks {
		list, asked := listed[i.thread]
		if i.runs && (!asked || slices.ContainsFunc(list, func(t terminal) bool { return t.ItemID == i.id })) {
			out.Tasks = append(out.Tasks, &corev1.LiveTask{Id: i.id})
		}
	}
	return out, nil
}

type serverStatus struct {
	Name, RuntimeStatus, PluginID, ToolsError string
	Tools                                     map[string]json.RawMessage
	ServerInfo                                map[string]any
}

func (c config) server(name string, state types.MCPState) *corev1.LiveMCPServer {
	s, ours := c.Servers[name]
	if !ours {
		return &corev1.LiveMCPServer{Name: name, State: string(state)}
	}
	return adaptercore.ServerFact(&corev1.MCPServerConfig{Name: name, Command: s.Command, Args: &corev1.StringList{Values: s.Args},
		Env: &corev1.StringMap{Values: s.Env}, Url: s.URL, Headers: &corev1.StringMap{Values: s.Headers}}, state, types.ScopeHome)
}

// servers are those of the files, whatever became of them.
func (c config) servers() *corev1.LiveMCPServerList {
	out := &corev1.LiveMCPServerList{}
	for _, name := range slices.Sorted(maps.Keys(c.Servers)) {
		state := types.MCPLoaded
		if on := c.Servers[name].Enabled; on != nil && !*on {
			state = types.MCPDisabled
		}
		out.Values = append(out.Values, c.server(name, state))
	}
	return out
}

// servers are those that Codex has started or could not start.
func (a *Adapter) servers(ctx context.Context, cfg config) (*corev1.LiveMCPServerList, error) {
	all, err := pages[serverStatus](ctx, a, "mcpServerStatus/list", map[string]any{"threadId": a.main.id})
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		if !slices.ContainsFunc(all, func(s serverStatus) bool { return s.Name == name }) {
			all = append(all, serverStatus{Name: name})
		}
	}
	out := &corev1.LiveMCPServerList{}
	for _, s := range all {
		f := cfg.server(s.Name, types.MCPLoaded)
		switch {
		case s.RuntimeStatus == "connected" || s.RuntimeStatus == "" && s.ToolsError == "" && s.ServerInfo != nil:
		case s.RuntimeStatus == "disabled":
			f.State = string(types.MCPDisabled)
		default:
			f.State = string(types.MCPFailed)
			f.Error = proto.String(cmp.Or(s.ToolsError, s.RuntimeStatus, "Codex reports no state for the server"))
		}
		if s.PluginID != "" {
			f.Scope = proto.String(string(types.ScopePlugin))
		}
		if s.Tools != nil {
			f.Tools = &corev1.StringList{Values: slices.Sorted(maps.Keys(s.Tools))}
		}
		out.Values = append(out.Values, f)
	}
	return out, nil
}

type marketplace struct {
	Name    string
	Path    *string
	Plugins []plugin
}

type plugin struct {
	ID, Name           string
	Installed, Enabled bool
	LocalVersion       *string
}

func (a *Adapter) marketplaces(ctx context.Context) ([]marketplace, error) {
	var says struct{ Marketplaces []marketplace }
	err := a.ask(ctx, "plugin/list", map[string]any{"cwds": []string{a.launch.WorkDir}}, &says)
	return says.Marketplaces, err
}

// marketplaces are those that Codex has, each with what it was added from, or else where it is.
func (c config) marketplaces(offers []marketplace) *corev1.LiveMarketplaceList {
	out := &corev1.LiveMarketplaceList{}
	for _, m := range offers {
		source := m.Path
		if from, ours := c.Marketplaces[m.Name]; ours && from.Ref != "" {
			source = proto.String(from.Source + "#" + from.Ref)
		} else if ours {
			source = &from.Source
		}
		out.Values = append(out.Values, &corev1.LiveMarketplace{Name: m.Name, Source: source})
	}
	return out
}

func plugins(offers []marketplace) *corev1.LivePluginList {
	out := &corev1.LivePluginList{}
	for _, m := range offers {
		for _, p := range m.Plugins {
			if p.Installed {
				out.Values = append(out.Values, &corev1.LivePlugin{Name: p.Name, Version: p.LocalVersion, Enabled: p.Enabled, Source: &m.Name})
			}
		}
	}
	return out
}

var scopes = map[string]types.Scope{"user": types.ScopeHome, "repo": types.ScopeProject}

func (a *Adapter) skills(ctx context.Context, reload bool) (*corev1.LiveSkillList, error) {
	var says struct {
		Data []struct {
			Skills []struct {
				Name, Description, Scope, PluginID string
				Enabled                            bool
			}
		}
	}
	if err := a.ask(ctx, "skills/list", map[string]any{"cwds": []string{a.launch.WorkDir}, "forceReload": reload}, &says); err != nil {
		return nil, err
	}
	out := &corev1.LiveSkillList{}
	for _, dir := range says.Data {
		for _, s := range dir.Skills {
			scope := string(cmp.Or(scopes[s.Scope], types.ScopeBuiltin))
			if s.PluginID != "" {
				scope = string(types.ScopePlugin)
			}
			out.Values = append(out.Values, &corev1.LiveSkill{
				Name: s.Name, Description: adaptercore.Optional(s.Description), Scope: &scope, Enabled: s.Enabled})
		}
	}
	return out, nil
}

const readDelay, readTimeout = 200 * time.Millisecond, 10 * time.Second

// readAgain reports a list of which Codex says that it has changed. It says so for each of several changes, so the
// list is read a moment later.
func (a *Adapter) readAgain(list string) {
	if a.due[list] {
		return
	}
	a.due[list] = true
	time.AfterFunc(readDelay, func() {
		a.Lock()
		delete(a.due, list)
		ready := a.main.id != ""
		a.Unlock()
		if !ready {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
		defer cancel()
		sections, err := &corev1.HarnessSections{}, error(nil)
		if list == "skills" {
			sections.Skills, err = a.skills(ctx, false)
		} else {
			cfg, _ := a.config(ctx)
			sections.McpServers, err = a.servers(ctx, cfg.Config)
		}
		a.Lock()
		defer a.Unlock()
		if err == nil && !a.Over() {
			a.Changed(sections)
		}
	})
}
