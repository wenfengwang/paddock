// SPDX-License-Identifier: AGPL-3.0-only

package fakeadapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/wenfengwang/paddock/internal/configmerge"
)

// settings are what the harness runs with, and what a test has it do with those that it is given.
type settings struct {
	own     *corev1.Config // what it has without the daemon
	has     *corev1.Config
	wants   *corev1.Config // of the daemon, last
	sets    []*corev1.Config
	setErr  error
	setGate chan struct{}
	before  func()

	refuses  map[string]error
	offers   map[string][]string
	needsNew map[string]bool

	unread    map[string]error
	factsErr  error
	factsGate chan struct{}
	says      func(*corev1.LiveFacts)
}

func newSettings() settings {
	own := DefaultState()
	return settings{own: own, has: proto.CloneOf(own), wants: &corev1.Config{}, refuses: map[string]error{}, offers: map[string][]string{},
		needsNew: map[string]bool{}, unread: map[string]error{}}
}

// DefaultState is what every fake harness has of its own.
func DefaultState() *corev1.Config {
	return &corev1.Config{
		Model:          proto.String("fake-model"),
		Speed:          proto.String(string(types.SpeedStandard)),
		PermissionMode: proto.String(string(types.PermissionBypass)),
		Rules:          &corev1.Rules{Allow: []string{"Bash"}},
		Env:            map[string]string{"PATH": "/usr/bin"},
		McpServers:     []*corev1.MCPServerConfig{{Name: "fs", Enabled: true}},
		Plugins:        []*corev1.PluginConfig{{Name: "p", Enabled: true}},
	}
}

// State is what the harness runs with now.
func (a *Adapter) State() *corev1.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return proto.CloneOf(a.has)
}

// SetState has the harness change by itself.
func (a *Adapter) SetState(c *corev1.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.own, a.has = proto.CloneOf(c), proto.CloneOf(c)
}

// Refuse has the harness not take a setting, by its path or its list's name; or only the value after a "=", which for
// rules is one of them. nil has it take the setting again.
func (a *Adapter) Refuse(setting string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuses[setting] = err
}

// Offer has a model take only these efforts.
func (a *Adapter) Offer(model string, efforts ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.offers[model] = efforts
}

// NeedsNew has a setting, by its path or its list's name, wait for the next process.
func (a *Adapter) NeedsNew(setting string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.needsNew[setting] = true
}

// Sets are the settings that the harness was given since it was opened.
func (a *Adapter) Sets() []*corev1.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sets)
}

func (a *Adapter) FailSet(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setErr = err
}

func (a *Adapter) SetSetGate(g chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setGate = g
}

// BeforeSet runs f each time that the harness is given its settings.
func (a *Adapter) BeforeSet(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.before = f
}

// Unread has the harness leave out a fact, and say why. nil has it tell the fact again.
func (a *Adapter) Unread(fact string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unread[fact] = err
}

// FailFacts has the harness say nothing of what it runs with.
func (a *Adapter) FailFacts(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.factsErr = err
}

// SetFactsGate has the harness wait before it says what it runs with. One that is not asked any more by then leaves out
// the commands.
func (a *Adapter) SetFactsGate(g chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.factsGate = g
}

// Says has f change what the harness says that it runs with.
func (a *Adapter) Says(f func(*corev1.LiveFacts)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.says = f
}

func (a *Adapter) Set(ctx context.Context, now *corev1.Config) (map[string]any, adapter.Refused, bool, error) {
	a.from("Set")
	a.mu.Lock()
	a.sets = append(a.sets, proto.CloneOf(now))
	gate, before := a.setGate, a.before
	a.mu.Unlock()
	if before != nil {
		before()
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.closed:
		return nil, nil, false, adapter.ErrEnded
	case a.setErr != nil:
		return nil, nil, false, a.setErr
	}
	had, refused, waits := a.take(now, a.needsNew)
	a.file(now, nil, refused)
	return had, refused, waits, nil
}

// start has a new process take all its settings, and what the files still have.
func (a *Adapter) start() adapter.Refused {
	a.mu.Lock()
	defer a.mu.Unlock()
	had, _ := configmerge.Paths(a.Last)
	configmerge.Take(a.own, &corev1.Config{}, slices.DeleteFunc(had, func(path string) bool { return !strings.Contains(path, ".") })...)
	a.has = proto.CloneOf(a.own)
	_, refused, _ := a.take(a.Now, nil)
	kept := a.file(a.Now, a.Last, refused)
	a.has.Rules = both(a.has.Rules, kept.Rules)
	for k, v := range kept.Env {
		if _, is := a.Now.GetEnv()[k]; !is {
			a.has.Env[k] = v
		}
	}
	return refused
}

// take goes by the settings, but for those that it refuses or that wait for the next process. The model comes first, because
// another one can take away an effort. What is refused stays asked for as it was.
func (a *Adapter) take(now *corev1.Config, needsNew map[string]bool) (had map[string]any, refused adapter.Refused, waits bool) {
	had, refused = map[string]any{}, adapter.Refused{}
	for _, model := range []bool{true, false} {
		for _, path := range configmerge.Differ(a.has, now) {
			if model == (path == "model") && a.takeOne(path, now, needsNew, had, refused) {
				waits = true
			}
		}
	}
	asked := proto.CloneOf(now)
	configmerge.Take(asked, a.wants, slices.Collect(maps.Keys(refused))...)
	a.wants = asked
	return had, refused, waits
}

func (a *Adapter) takeOne(path string, now *corev1.Config, needsNew map[string]bool, had map[string]any, refused adapter.Refused) (waits bool) {
	list, _, _ := strings.Cut(path, ".")
	env := a.variables(now)
	switch {
	case path == "env" && len(env) > 0:
		had[path] = env
	case path == "env" || configmerge.At(now, path) == nil && configmerge.At(a.wants, path) == nil:
		return false
	default:
		had[path] = a.fact(path)
	}
	why := cmp.Or(a.refuses[path], a.refuses[list])
	for _, v := range valuesOf(now, path) {
		why = cmp.Or(why, a.refuses[path+"="+v])
	}
	if levels, few := a.offers[a.has.GetModel()]; path == "effort" && now.Effort != nil && few && !slices.Contains(levels, now.GetEffort()) {
		why = cmp.Or(why, fmt.Errorf("fakeadapter: %w: %s does not take %s", adapter.ErrEffortUnsupported, a.has.GetModel(), now.GetEffort()))
	}
	switch {
	case why != nil:
		refused[path] = why
	case needsNew[path] || needsNew[list]:
		if same(a.wants, now, path) {
			delete(had, path)
		}
		return true
	case path == "env":
		for k := range env {
			if v, is := now.Env[k]; is {
				a.has.Env[k] = v
			} else if v, is := a.own.Env[k]; is {
				a.has.Env[k] = v
			} else {
				delete(a.has.Env, k)
			}
		}
	case configmerge.At(now, path) != nil:
		configmerge.Take(a.has, now, path)
	default:
		configmerge.Take(a.has, a.own, path)
	}
	if levels, few := a.offers[a.has.GetModel()]; path == "model" && few && !slices.Contains(levels, a.has.GetEffort()) {
		a.has.Effort = nil
	}
	return false
}

func same(a, b *corev1.Config, path string) bool {
	x, y := &corev1.Config{}, &corev1.Config{}
	configmerge.Take(x, a, path)
	configmerge.Take(y, b, path)
	return proto.Equal(x, y)
}

func valuesOf(c *corev1.Config, path string) []string {
	switch v := configmerge.At(c, path).(type) {
	case string:
		return []string{v}
	case *corev1.Rules:
		return slices.Concat(v.GetAllow(), v.GetDeny())
	}
	return nil
}

// variables are those that now sets or gives up and that the process has otherwise, as it has them.
func (a *Adapter) variables(now *corev1.Config) map[string]*string {
	env := map[string]*string{}
	for _, c := range []*corev1.Config{a.wants, now} {
		for k := range c.GetEnv() {
			was, is := a.has.Env[k]
			if want, wanted := now.Env[k]; was == want && is == wanted {
				continue
			}
			if env[k] = nil; is {
				env[k] = &was
			}
		}
	}
	return env
}

// file puts the rules and the variables into the harness's own files, which outlive its process, and gives what they have
// then: also whatever an earlier process was given, but for what last has.
func (a *Adapter) file(now, last *corev1.Config, refused adapter.Refused) *corev1.Config {
	path, kept := filepath.Join(a.Launch.Home, "fake-files.json"), &corev1.Config{}
	if b, err := os.ReadFile(path); err == nil {
		_ = protojson.Unmarshal(b, kept)
	}
	maps.DeleteFunc(kept.Env, func(k, _ string) bool { _, is := last.GetEnv()[k]; return is })
	kept.Rules = &corev1.Rules{Allow: without(kept.GetRules().GetAllow(), last.GetRules().GetAllow()), Deny: without(kept.GetRules().GetDeny(), last.GetRules().GetDeny())}
	if refused["rules"] == nil {
		kept.Rules = both(kept.Rules, now.Rules)
	}
	if refused["env"] == nil {
		proto.Merge(kept, &corev1.Config{Env: now.Env})
	}
	if b, err := protojson.Marshal(kept); err == nil && os.MkdirAll(a.Launch.Home, 0o755) == nil {
		_ = os.WriteFile(path, b, 0o600)
	}
	return kept
}

func without(list, gone []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return slices.Contains(gone, s) })
}

func both(a, b *corev1.Rules) *corev1.Rules {
	return &corev1.Rules{Allow: append(slices.Clone(a.GetAllow()), without(b.GetAllow(), a.GetAllow())...),
		Deny: append(slices.Clone(a.GetDeny()), without(b.GetDeny(), a.GetDeny())...)}
}

func (a *Adapter) Facts(ctx context.Context) (*corev1.LiveFacts, error) {
	a.from("Facts")
	a.mu.Lock()
	gate := a.factsGate
	a.mu.Unlock()
	var late error
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			late = ctx.Err()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.closed:
		return nil, adapter.ErrEnded
	case a.factsErr != nil:
		return nil, a.factsErr
	}
	f := a.facts()
	if a.says != nil {
		a.says(f)
	}
	unread := maps.Clone(a.unread)
	if late != nil {
		unread["commands"] = late
	}
	var why []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		if unread[name] != nil {
			m := f.ProtoReflect()
			m.Clear(m.Descriptor().Fields().ByJSONName(name))
			why = append(why, unread[name])
		}
	}
	return f, errors.Join(why...)
}

func (a *Adapter) facts() *corev1.LiveFacts {
	c := a.has
	f := &corev1.LiveFacts{
		Model: proto.String(c.GetModel()), SmallModel: proto.String(c.GetSmallModel()), Effort: proto.String(c.GetEffort()),
		Speed: proto.String(cmp.Or(c.GetSpeed(), string(types.SpeedStandard))), PermissionMode: proto.String(c.GetPermissionMode()),
		Rules:      &corev1.Rules{Allow: slices.Clone(c.GetRules().GetAllow()), Deny: slices.Clone(c.GetRules().GetDeny())},
		McpServers: &corev1.LiveMCPServerList{}, Marketplaces: &corev1.LiveMarketplaceList{}, Plugins: &corev1.LivePluginList{},
		Skills: &corev1.LiveSkillList{}, Env: &corev1.NullableStringMap{Values: map[string]*corev1.NullableString{}},
		Context:   &corev1.LiveContext{UsedTokens: proto.Int64(10), WindowTokens: 100, AutoCompact: &corev1.AutoCompact{}, MemoryFiles: a.memoryFiles()},
		Commands:  &corev1.CommandList{Values: []*corev1.Command{{Name: "review"}}},
		Subagents: &corev1.SubagentList{Values: []*corev1.Subagent{{Name: "reviewer"}}},
	}
	for _, m := range c.McpServers {
		f.McpServers.Values = append(f.McpServers.Values, LiveServer(m))
	}
	for _, m := range c.Marketplaces {
		f.Marketplaces.Values = append(f.Marketplaces.Values, &corev1.LiveMarketplace{Name: m.Name, Source: &m.Source})
	}
	for _, p := range c.Plugins {
		f.Plugins.Values = append(f.Plugins.Values, &corev1.LivePlugin{Name: p.Name, Source: p.Source, Enabled: p.Enabled})
	}
	for _, s := range c.Skills {
		f.Skills.Values = append(f.Skills.Values, &corev1.LiveSkill{Name: s.Name, Enabled: s.Enabled})
	}
	for k, v := range c.Env {
		f.Env.Values[k] = &corev1.NullableString{Value: &v}
	}
	return proto.CloneOf(f)
}

// LiveServer is a server that runs as the config has it.
func LiveServer(m *corev1.MCPServerConfig) *corev1.LiveMCPServer {
	out := &corev1.LiveMCPServer{Name: m.Name, State: string(types.MCPLoaded), Args: m.Args, Env: m.Env, Headers: m.Headers}
	if !m.Enabled {
		out.State = string(types.MCPDisabled)
	}
	for to, from := range map[**string]string{&out.Kind: m.Kind, &out.Command: m.Command, &out.Url: m.Url} {
		if from != "" {
			*to = &from
		}
	}
	return proto.CloneOf(out)
}

// fact is what the harness says that it has at a path of the config.
func (a *Adapter) fact(path string) any {
	f := a.facts().ProtoReflect()
	list, name, entry := strings.Cut(path, ".")
	field := f.Descriptor().Fields().ByJSONName(list)
	switch {
	case entry:
		values := f.Get(field).Message()
		for v := range entriesOf(values) {
			if named, _ := v.(interface{ GetName() string }); named != nil && named.GetName() == name {
				return v
			}
		}
		return nil
	case field.Message() != nil:
		return f.Get(field).Message().Interface()
	}
	return f.Get(field).String()
}

func entriesOf(list protoreflect.Message) func(func(proto.Message) bool) {
	values := list.Get(list.Descriptor().Fields().ByName("values")).List()
	return func(yield func(proto.Message) bool) {
		for i := range values.Len() {
			if !yield(values.Get(i).Message().Interface()) {
				return
			}
		}
	}
}
