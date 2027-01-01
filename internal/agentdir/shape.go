// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"cmp"
	_ "embed"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed paddock.schema.json
var published []byte

var schema = sync.OnceValue(func() *shape {
	var root shape
	if err := yaml.Unmarshal(published, &root); err != nil {
		panic("agentdir: paddock.schema.json: " + err.Error())
	}
	return &root
})

type shape struct {
	Ref        string            `yaml:"$ref"`
	Defs       map[string]*shape `yaml:"$defs"`
	Type       names             `yaml:"type"`
	Enum       names             `yaml:"enum"`
	Pattern    *regexp.Regexp    `yaml:"pattern"`
	MinLength  int               `yaml:"minLength"`
	MaxLength  int               `yaml:"maxLength"`
	Minimum    int64             `yaml:"minimum"`
	Default    any               `yaml:"default"`
	Properties map[string]*shape `yaml:"properties"`
	Required   []string          `yaml:"required"`
	Names      *shape            `yaml:"propertyNames"`
	Values     *shape            `yaml:"additionalProperties"`
	Items      *shape            `yaml:"items"`
	Is         string            `yaml:"x-is"`
	Rule       string            `yaml:"x-rule"`
	Twice      string            `yaml:"x-twice"`
	Path       string            `yaml:"x-path"`

	name   string
	fields []string
}

func (s *shape) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	if properties := value(n, "properties"); properties != nil {
		s.fields = keys(properties)
	}
	type plain shape
	return n.Decode((*plain)(s))
}

func (s *shape) follow() *shape {
	name := strings.TrimPrefix(s.Ref, "#/$defs/")
	def, ok := schema().Defs[name]
	if !ok {
		return s
	}
	own := *def
	own.name, own.Is = name, cmp.Or(s.Is, def.Is)
	return &own
}

type names []string

func (w *names) UnmarshalYAML(n *yaml.Node) error {
	for _, e := range append(n.Content, n) {
		if e.Kind == yaml.ScalarNode && e.Value != "null" {
			*w = append(*w, e.Value)
		}
	}
	return nil
}
