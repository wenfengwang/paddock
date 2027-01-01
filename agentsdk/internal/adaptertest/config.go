// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// settings are one of each kind, by its path.
var settings = map[string]func(now *corev1.Config){
	"model":          func(now *corev1.Config) { now.Model = proto.String("conformance-model") },
	"smallModel":     func(now *corev1.Config) { now.SmallModel = proto.String("conformance-small") },
	"permissionMode": func(now *corev1.Config) { now.PermissionMode = proto.String(string(types.PermissionBypass)) },
	"speed":          func(now *corev1.Config) { now.Speed = proto.String(string(types.SpeedFast)) },
	"rules":          func(now *corev1.Config) { now.Rules = &corev1.Rules{Allow: []string{"conformance"}} },
	"env":            func(now *corev1.Config) { now.Env = map[string]string{"PADDOCK_CONFORMANCE": "1"} },
	"mcpServers.conformance": func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{{Name: "conformance", Kind: string(types.MCPStdio), Command: "true", Enabled: true}}
	},
	"marketplaces.conformance": func(now *corev1.Config) {
		now.Marketplaces = []*corev1.MarketplaceConfig{{Name: "conformance", Source: "/nonexistent"}}
	},
	"plugins.conformance": func(now *corev1.Config) {
		now.Plugins = []*corev1.PluginConfig{{Name: "conformance", Enabled: true}}
	},
	"skills.conformance": func(now *corev1.Config) {
		now.Skills = []*corev1.SkillConfig{{Name: "conformance", Enabled: true, Files: map[string][]byte{"SKILL.md": []byte("---\nname: conformance\n---\n")}}}
	},
}

// set changes the settings, and has the harness say what it has in place of each one that it refuses.
func (s *suite) set(change func(now *corev1.Config)) adapter.Refused {
	s.t.Helper()
	runs := s.Adapter
	refused := s.Set(change)
	for path := range refused {
		if _, told := s.Had[path]; !told && s.Adapter == runs {
			s.t.Errorf("Set refuses %s, and does not say what the harness has instead", path)
		}
	}
	return refused
}

func (s *suite) config() {
	t := s.t
	for path, set := range settings {
		now := &corev1.Config{}
		set(now)
		never, want := errors.Is(s.Config.Refuse(now)[path], types.ErrUnsupported), slices.Contains(s.h.Unsupported, path)
		if never != want {
			t.Errorf("the harness never takes %s: %t, want %t", path, never, want)
		}
	}
	if _, err := s.Settle(); err != nil {
		t.Fatal(err)
	}
	EqualSets(t, s.Now, s.Adapter)
	before := s.Now
	refused := s.set(func(now *corev1.Config) {
		for _, path := range s.h.Unsupported {
			settings[path](now)
		}
	})
	for _, path := range s.h.Unsupported {
		if !errors.Is(refused[path], types.ErrUnsupported) {
			t.Errorf("%s = %v, want ErrUnsupported", path, refused[path])
		}
	}
	f := s.Live()
	if slices.Contains(s.h.Unsupported, "smallModel") && (f.SmallModel == nil || f.GetSmallModel() != "") {
		t.Errorf("the small model of a harness without one = %v, want an empty one", deref(f.SmallModel))
	}
	if slices.Contains(s.h.Unsupported, "rules") && (f.Rules == nil || len(f.Rules.Allow) > 0 || len(f.Rules.Deny) > 0) {
		t.Errorf("the rules of a harness without rules = %v, want empty ones", f.Rules)
	}
	if slices.Contains(s.h.Unsupported, "marketplaces.conformance") && (f.Marketplaces == nil || len(f.Marketplaces.Values) > 0) {
		t.Errorf("the marketplaces of a harness without marketplaces = %v, want an empty list", f.Marketplaces)
	}
	s.Set(func(now *corev1.Config) { proto.Reset(now); proto.Merge(now, before) })
	if err := s.SetPermissionMode(types.PermissionBypass); err != nil {
		t.Errorf("SetPermissionMode(bypass) = %v", err)
	}
	EqualSets(t, s.Now, s.Adapter)
	for _, m := range s.h.UnsupportedModes {
		if err := s.SetPermissionMode(m); !errors.Is(err, types.ErrPermissionModeUnsupported) {
			t.Errorf("SetPermissionMode(%s) = %v, want ErrPermissionModeUnsupported", m, err)
		}
	}
	s.levels()
	if env := s.Env(); env[SecretVar] != secretPlaceholder || env["PATH"] == "" {
		t.Errorf("Env: %s is %q and PATH is %q; want %q and PATH from the process environment", SecretVar, env[SecretVar], env["PATH"], secretPlaceholder)
	}
	EqualSets(t, s.Now, s.Adapter)
	s.credential()
	s.noConversation()
}

func (s *suite) noConversation() {
	t := s.t
	if n := s.Count(onMain[threadStarted]); n > 0 {
		t.Errorf("%d main ThreadStarted without a turn: the harness has no conversation before its first turn", n)
	}
	if main := s.Thread(types.MainThreadID); main == nil || main.Running {
		t.Errorf("the main thread before any turn is %v, want one that rests", main)
	}
}

func (s *suite) credential() {
	c, now := s.h.UseEndpoint(s.t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: credentialValue})
	env := NewSession(s.t, c, adapter.Options{}, now).Env()
	if _, held := env[s.h.Credential]; held || env[SecretVar] != secretPlaceholder {
		s.t.Errorf("Env with the model endpoint: %s is there: %t, and %s is %q; want no credential and %q", s.h.Credential, held, SecretVar, env[SecretVar], secretPlaceholder)
	}
}

func (s *suite) levels() {
	t := s.t
	if err := s.SetEffort(s.h.Effort); err != nil {
		t.Errorf("SetEffort(%s) = %v", s.h.Effort, err)
	}
	if e := s.Live().GetEffort(); e != string(s.h.Effort) {
		t.Errorf("the effort after SetEffort(%s) = %q", s.h.Effort, e)
	}
	EqualSets(t, s.Now, s.Adapter)
	if err := s.SetEffort(s.h.NoEffort); err == nil {
		t.Errorf("SetEffort(%s) of a level the model does not offer = nil, want an error", s.h.NoEffort)
	}
	if e := s.Live().GetEffort(); e != string(s.h.Effort) {
		t.Errorf("the effort after a refused SetEffort = %q, want %s", e, s.h.Effort)
	}
	if err := s.SetSpeed(types.SpeedStandard); err != nil {
		t.Errorf("SetSpeed(standard) = %v", err)
	}
	want, err := types.SpeedStandard, s.SetSpeed(types.SpeedFast)
	switch {
	case s.h.Fast && err != nil:
		t.Errorf("SetSpeed(fast) = %v", err)
	case s.h.Fast:
		want = types.SpeedFast
	case err == nil:
		t.Error("SetSpeed(fast) on a model without the fast speed = nil, want an error")
	}
	if v := s.Live().GetSpeed(); v != string(want) {
		t.Errorf("the speed = %q, want %q", v, want)
	}
}

// EqualSets gives an adapter the settings that it already has, three times. That changes nothing, and nothing of them
// is refused.
func EqualSets(t *testing.T, now *corev1.Config, a interface {
	Set(ctx context.Context, now *corev1.Config) (map[string]any, adapter.Refused, bool, error)
}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for range 3 {
		had, refused, reopen, err := a.Set(ctx, now)
		if err != nil || reopen || len(had)+len(refused) > 0 {
			t.Errorf("Set of the same settings = %v, refused %v, reopen %t, %v", had, refused, reopen, err)
		}
	}
}
