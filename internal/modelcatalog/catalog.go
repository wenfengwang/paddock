// SPDX-License-Identifier: AGPL-3.0-only

package modelcatalog

import (
	_ "embed"
	"encoding/json"
	"reflect"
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

var kindProtocol = map[string]string{
	"anthropic": "anthropic",
	"openai":    "openai",
	"gemini":    "gemini",
}

func KindProtocol(kind string) string { return kindProtocol[kind] }

func PiProtocol(kind string) string {
	if p := KindProtocol(kind); p != "gemini" {
		return p
	}
	return "openai"
}

type Provider struct {
	Name   string
	Kind   string
	Models []string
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
			d.providers = append(d.providers, Provider{Name: p.Name, Kind: string(p.Kind), Models: ids})
		}
	}
	return d
}

func (m Metadata) clone() Metadata {
	m.Efforts, m.Speeds = slices.Clone(m.Efforts), slices.Clone(m.Speeds)
	if m.Reasoning != nil {
		v := *m.Reasoning
		m.Reasoning = &v
	}
	return m
}

func (d Deployment) Equal(other Deployment) bool { return reflect.DeepEqual(d, other) }

func (d Deployment) Lookup(id string) (Metadata, bool) {
	m, ok := d.models[id]
	return m.clone(), ok
}

func (d Deployment) Providers() []Provider {
	ps := slices.Clone(d.providers)
	for i := range ps {
		ps[i].Models = slices.Clone(ps[i].Models)
	}
	return ps
}

func (d Deployment) Route(model string) (name, kind string, ok bool) {
	i, ok := d.byName[d.models[model].Provider]
	if !ok {
		return "", "", false
	}
	p := d.providers[i]
	return p.Name, p.Kind, true
}
