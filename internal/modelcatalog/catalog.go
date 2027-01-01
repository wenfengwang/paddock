// SPDX-License-Identifier: AGPL-3.0-only

package modelcatalog

import (
	_ "embed"
	"encoding/json"
	"slices"
	"strings"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

//go:embed paddock-models.yaml
var starterDraft []byte

func Starter() string {
	var draft struct{ Local json.RawMessage }
	if err := json.Unmarshal(starterDraft, &draft); err != nil {
		panic(err)
	}
	return string(draft.Local)
}

type Metadata config.Model

var configEfforts = func() []string {
	field := (&corev1.Config{}).ProtoReflect().Descriptor().Fields().ByName("effort")
	return strings.Split(proto.GetExtension(field.Options(), optionspb.E_Values).(string), "|")
}()

func (m Metadata) ConfigEfforts() []string {
	var levels []string
	for _, level := range configEfforts {
		if slices.Contains(m.Efforts, level) {
			levels = append(levels, level)
		}
	}
	return levels
}

func (m Metadata) NonStreamingOutputLimit() int64 {
	if m.NonStreamingMaxOutputTokens != 0 {
		return m.NonStreamingMaxOutputTokens
	}
	return m.MaxOutputTokens
}

// harnesses is which protocols each harness speaks.
var harnesses = []struct {
	name   string
	speaks []string
}{
	{"claude-code", []string{config.ProtocolAnthropic}},
	{"codex", []string{config.ProtocolOpenAI}},
	{"pi", []string{config.ProtocolAnthropic, config.ProtocolOpenAI}},
	{"native", []string{config.ProtocolOpenAI}},
}

// Protocol is the one of a provider's protocols that a harness uses, "" for none.
func Protocol(harness string, served []string) string {
	for _, h := range harnesses {
		if i := slices.IndexFunc(served, func(p string) bool { return slices.Contains(h.speaks, p) }); h.name == harness && i >= 0 {
			return served[i]
		}
	}
	return ""
}

// Harnesses are those that can use a provider with these protocols.
func Harnesses(served []string) []string {
	out := []string{}
	for _, h := range harnesses {
		if Protocol(h.name, served) != "" {
			out = append(out, h.name)
		}
	}
	return out
}

type Provider struct {
	Name      string
	Protocols []string
	Models    []string
}

type Deployment struct {
	providers []Provider
	byName    map[string]int
	models    map[string]Metadata
}

func FromFile(models config.Models) Deployment {
	d := Deployment{byName: map[string]int{}, models: map[string]Metadata{}}
	bound := map[string][]string{}
	for _, m := range models.Catalog {
		d.models[m.ID] = Metadata(m).clone()
		if m.Provider != "" {
			bound[m.Provider] = append(bound[m.Provider], m.ID)
		}
	}
	for _, p := range models.Providers {
		if ids := bound[p.Name]; len(ids) != 0 {
			d.byName[p.Name] = len(d.providers)
			d.providers = append(d.providers, Provider{Name: p.Name, Protocols: slices.Clone(p.Protocols), Models: ids})
		}
	}
	return d
}

func (m Metadata) clone() Metadata {
	m.Efforts, m.Speeds = slices.Clone(m.Efforts), slices.Clone(m.Speeds)
	return m
}

func (d Deployment) Lookup(id string) (Metadata, bool) {
	m, ok := d.models[id]
	return m.clone(), ok
}

func (d Deployment) Providers() []Provider {
	ps := slices.Clone(d.providers)
	for i := range ps {
		ps[i].Protocols, ps[i].Models = slices.Clone(ps[i].Protocols), slices.Clone(ps[i].Models)
	}
	return ps
}

// Route is the name of the provider that a model is bound to.
func (d Deployment) Route(model string) (name string, ok bool) {
	i, ok := d.byName[d.models[model].Provider]
	if !ok {
		return "", false
	}
	return d.providers[i].Name, true
}
