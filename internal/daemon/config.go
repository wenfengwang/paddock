// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

func (s *session) configChanged(cause string) {
	s.rev++
	s.unblock()
	s.due = true
	if s.h != nil {
		s.cause = &cause
	}
}

// configApplied tells what the harness has now, and by path what it had where that was something else. A refusal stands as
// long as the harness repeats it, and only a new one is news.
func (d *Daemon) configApplied(s *session, config *corev1.Config, cause *string, had map[string]any, refused adapter.Refused, tell bool) bool {
	why, data := map[string]string{}, &corev1.SessionConfigAppliedData{Commit: s.h.version.Commit, Config: configmerge.WithoutFiles(config), Had: map[string]*structpb.Value{}}
	s.h.refuses = s.h.barred != nil || slices.ContainsFunc(turnSettings, func(path string) bool { return holds(refused, path) != nil })
	for path, was := range had {
		tell = tell || refused[path] == nil
		if e, is := was.(string); is && path == "effort" && !slices.Contains(types.Efforts, types.Effort(e)) {
			was = nil // a level that only the harness knows
		}
		data.Had[path] = d.hadValue(s.mask, was)
	}
	for path, err := range refused {
		if why[path] = d.redact(s, err.Error()); s.told[path] != why[path] {
			d.log.Warn("daemon: the harness refuses a setting", "session", s.id, "setting", path, "err", why[path])
		}
	}
	if tell = tell || !maps.Equal(s.told, why); !tell {
		return false
	}
	data.Refused, s.told = why, why
	has := proto.CloneOf(data.Config)
	configmerge.Take(has, s.state.GetLastApplied(), slices.Collect(maps.Keys(why))...)
	s.state.LastApplied = has
	d.store(d.event(s, nil, nil, systemActor, cause, data))
	if !d.due(s) {
		d.reportLive(s)
	}
	return true
}

// since is what a harness had by the log, at each path where now asks for something else.
func (d *Daemon) since(last, now *corev1.Config) map[string]any {
	had := map[string]any{}
	for _, path := range configmerge.Differ(cmp.Or(last, &corev1.Config{}), configmerge.WithoutFiles(now)) {
		if had[path] = configmerge.At(last, path); path != "env" {
			continue
		}
		env := map[string]*string{}
		for _, k := range slices.Concat(slices.Collect(maps.Keys(last.GetEnv())), slices.Collect(maps.Keys(now.GetEnv()))) {
			if was, is := last.GetEnv()[k]; was != now.GetEnv()[k] {
				env[k] = nil
				if is {
					env[k] = &was
				}
			}
		}
		had[path] = env
	}
	return had
}

// hadValue is what a harness had, in the form that a config has it, without what is secret. mask hides that from then on.
func (d *Daemon) hadValue(mask *errorMask, v any) *structpb.Value {
	values, hidden := d.env.Values(), d.hiddenNames()
	switch v := v.(type) {
	case string:
		if v != "" {
			return structpb.NewStringValue(v)
		}
	case map[string]*string:
		env := &structpb.Struct{Fields: map[string]*structpb.Value{}}
		for k, x := range v {
			if env.Fields[k] = structpb.NewNullValue(); x != nil && !hidden[k] {
				env.Fields[k] = structpb.NewStringValue(*x)
			}
		}
		return structpb.NewStructValue(env)
	case *corev1.Rules:
		if len(v.GetAllow())+len(v.GetDeny()) > 0 {
			return protoValue(v)
		}
	case *corev1.LiveMCPServer:
		return d.hadValue(mask, &corev1.MCPServerConfig{Name: v.Name, Kind: v.GetKind(), Command: v.GetCommand(), Args: v.Args, Env: v.Env, Url: v.GetUrl(),
			Headers: v.Headers, Enabled: v.State != string(types.MCPDisabled)})
	case *corev1.MCPServerConfig:
		if v != nil {
			v = proto.CloneOf(v)
			mask.remember(mcpValues(v.GetHeaders().GetValues(), v.GetEnv().GetValues())...)
			maskServer(values, &v.Command, &v.Url, v.Args, v.Env, v.Headers)
			return protoValue(v)
		}
	case *corev1.LiveMarketplace:
		return protoValue(&corev1.MarketplaceConfig{Name: v.Name, Source: v.GetSource()})
	case *corev1.LivePlugin:
		return protoValue(&corev1.PluginConfig{Name: v.Name, Source: v.Source, Enabled: v.Enabled})
	case *corev1.LiveSkill:
		return protoValue(&corev1.SkillConfig{Name: v.Name, Enabled: v.Enabled})
	case proto.Message:
		return protoValue(v)
	}
	return structpb.NewNullValue()
}

func protoValue(m proto.Message) *structpb.Value {
	b, err := corejson.Marshal(m)
	out := &structpb.Value{}
	if err != nil || protojson.Unmarshal(b, out) != nil {
		return structpb.NewNullValue()
	}
	return out
}

// filed is what a harness's files can hold of ours once it was given now. What it refused is there as it was, and until a
// process has read now, all that was there before can be, too.
func filed(had, now *corev1.Config, refused adapter.Refused, read bool) *corev1.Config {
	out := proto.CloneOf(now)
	if !read {
		out = proto.CloneOf(had)
		proto.Merge(out, &corev1.Config{Env: now.Env, Rules: now.Rules})
		paths, _ := configmerge.Paths(now)
		configmerge.Take(out, now, slices.DeleteFunc(paths, func(path string) bool { return !strings.Contains(path, ".") })...)
	}
	configmerge.Take(out, had, slices.Collect(maps.Keys(refused))...)
	return out
}

// filled is a config with the values of the secrets that its servers name, without the servers whose address then is one
// that no config may have. mask hides the values, and whatever else a server sends.
func (d *Daemon) filled(mask *errorMask, c *corev1.Config) (out *corev1.Config, refused adapter.Refused) {
	v, out, refused := d.env.Values(), proto.CloneOf(c), adapter.Refused{}
	out.McpServers = slices.DeleteFunc(out.McpServers, func(m *corev1.MCPServerConfig) bool {
		m.Url = v.Fill(m.Url)
		if err := agentdir.CheckServerURL(m.Url); m.Url != "" && err != nil {
			refused["mcpServers."+m.Name] = fmt.Errorf("its url %w", err)
			return true
		}
		for i, a := range m.GetArgs().GetValues() {
			m.Args.Values[i] = v.Fill(a)
		}
		for _, sent := range []*corev1.StringMap{m.Env, m.Headers} {
			for k, x := range sent.GetValues() {
				sent.Values[k] = v.Fill(x)
			}
		}
		mask.remember(mcpValues(m.GetHeaders().GetValues(), m.GetEnv().GetValues())...)
		return false
	})
	return out, refused
}

func maskServer(v secretenv.Values, command, url *string, args *corev1.StringList, sent ...*corev1.StringMap) {
	if command != nil {
		*command = v.Mask(*command)
	}
	if url != nil {
		*url = redactURL(v.Mask(*url))
	}
	for i, a := range args.GetValues() {
		args.Values[i] = v.Mask(a)
	}
	for _, m := range sent {
		for k := range m.GetValues() {
			m.Values[k] = secretenv.Redacted
		}
	}
}

type errorMask struct {
	mu     sync.Mutex
	hidden map[string]struct{}
}

func (m *errorMask) remember(values ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hidden == nil {
		m.hidden = make(map[string]struct{})
	}
	for _, v := range values {
		if v != "" {
			m.hidden[v] = struct{}{}
		}
	}
}

func (m *errorMask) values() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.hidden))
}

func (m *errorMask) text(values secretenv.Values, msg string) string {
	return values.ErrorText(msg, m.values())
}

func (m *errorMask) servers(values secretenv.Values, servers []*corev1.LiveMCPServer) {
	for _, h := range servers {
		m.remember(mcpValues(h.GetHeaders().GetValues(), h.GetEnv().GetValues())...)
	}
	for _, h := range servers {
		if h.Error != nil {
			h.Error = proto.String(m.text(values, h.GetError()))
		}
		maskServer(values, h.Command, h.Url, h.Args, h.Env, h.Headers)
	}
}

func mcpValues(maps ...map[string]string) []string {
	var out []string
	for _, m := range maps {
		for _, v := range m {
			out = append(out, v)
			if _, cred, ok := strings.Cut(v, " "); ok {
				out = append(out, strings.TrimSpace(cred))
			}
		}
	}
	return out
}

func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return secretenv.Redacted
	}
	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, p := range parts {
			if k, _, ok := strings.Cut(p, "="); ok {
				parts[i] = k + "=" + secretenv.Redacted
			} else if p != "" {
				parts[i] = secretenv.Redacted
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}
	if u.User == nil {
		return u.String()
	}
	u.User = nil
	scheme, rest, _ := strings.Cut(u.String(), "//")
	return scheme + "//" + secretenv.Redacted + "@" + rest
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
