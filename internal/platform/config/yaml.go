// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"bytes"
	"io"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

func decodeYAML(data []byte) (value any, root *yaml.Node, ps Problems) {
	var doc, next yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err == io.EOF {
		return map[string]any{}, nil, nil
	} else if err != nil {
		ps.add("", "%s", strings.TrimPrefix(err.Error(), "yaml: "))
		return nil, nil, ps
	}
	if err := dec.Decode(&next); err == nil {
		ps.add("", "line %d: the file holds more than one YAML document", next.Line)
	} else if err != io.EOF {
		ps.add("", "invalid trailing YAML")
	}
	root = doc.Content[0]
	if value = plain(root, "", &ps); value == nil {
		value = map[string]any{}
	}
	return value, root, ps
}

// plain is a node as JSON would have it. What JSON cannot have is a problem.
func plain(n *yaml.Node, path string, ps *Problems) any {
	switch n.Kind {
	case yaml.MappingNode:
		out := map[string]any{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			at := strings.TrimPrefix(path+"."+k.Value, ".")
			if k.ShortTag() == "!!merge" {
				ps.add("", "line %d: merge keys are not supported", k.Line)
				continue
			} else if k.Kind != yaml.ScalarNode {
				ps.add("", "line %d: a key must be a string", k.Line)
			} else if _, twice := out[k.Value]; twice {
				ps.add(at, "appears more than once")
			}
			out[k.Value] = plain(n.Content[i+1], at, ps)
		}
		return out
	case yaml.SequenceNode:
		out := make([]any, len(n.Content))
		for i, item := range n.Content {
			out[i] = plain(item, path+"["+strconv.Itoa(i)+"]", ps)
		}
		return out
	case yaml.ScalarNode:
		var v any
		switch n.ShortTag() {
		case "!!null", "!!bool", "!!int", "!!float":
			if n.Decode(&v) != nil {
				return n.Value
			}
			if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<63 {
				return int(f)
			}
			return v
		}
		return n.Value
	}
	ps.add("", "line %d: anchors and aliases are not supported", n.Line)
	return nil
}

func lookup(value any, path ...string) any {
	for _, name := range path {
		switch v := value.(type) {
		case map[string]any:
			value = v[name]
		case []any:
			i, err := strconv.Atoi(name)
			if err != nil || i < 0 || i >= len(v) {
				return nil
			}
			value = v[i]
		default:
			return nil
		}
	}
	return value
}

// display is a place in the file as its reader writes it: models.providers[1].name.
func display(value any, path []string) string {
	var b strings.Builder
	for i, name := range path {
		if _, list := lookup(value, path[:i]...).([]any); list {
			b.WriteString("[" + name + "]")
		} else {
			b.WriteString("." + name)
		}
	}
	return strings.TrimPrefix(b.String(), ".")
}
