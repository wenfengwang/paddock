// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"
)

func Field(mapping *yaml.Node, name string) *yaml.Node {
	if mapping != nil && mapping.Kind == yaml.MappingNode {
		for i := 0; i < len(mapping.Content); i += 2 {
			if mapping.Content[i].Value == name {
				return mapping.Content[i+1]
			}
		}
	}
	return nil
}

// orderCatalog makes a list of the catalog, in the order of the file.
func orderCatalog(value any, root *yaml.Node) {
	models, _ := lookup(value, "models").(map[string]any)
	var ordered []any
	if node := Field(Field(root, "models"), "catalog"); node != nil {
		for i := 0; i < len(node.Content); i += 2 {
			id := node.Content[i].Value
			m := lookup(models, "catalog", id).(map[string]any)
			m["id"] = id
			ordered = append(ordered, m)
		}
	}
	models["catalog"] = ordered
}

func ValidProviderName(name string) bool {
	ok, _ := regexp.MatchString(lookup(schemaDoc(), "$defs", "name", "pattern").(string), name)
	return ok
}

func ValidateCatalog(entries map[string]any, providers map[string]int) (ps Problems) {
	validate(map[string]any{"models": map[string]any{"catalog": entries}}, &ps)
	checkCatalog(entries, providers, &ps)
	return ps.sorted()
}

func checkCatalog(catalog any, providers map[string]int, ps *Problems) {
	entries, _ := catalog.(map[string]any)
	order := lookup(schemaDoc(), "$defs", "effort", "enum").([]any)
	for id, m := range entries {
		at := "models.catalog." + id + "."
		if name, named := lookup(m, "provider").(string); named && providers != nil {
			if _, known := providers[name]; !known {
				ps.add(at+"provider", "not in models.providers")
			}
		}
		levels, known := lookup(m, "efforts").([]any)
		for i, level := range levels {
			if rank := slices.Index(order, level); i > 0 && rank >= 0 && rank < slices.Index(order, levels[i-1]) {
				ps.add(at+"efforts", "must be in order from lowest to highest")
			}
		}
		def, _ := lookup(m, "default_effort").(string)
		if known && def != "" && !slices.Contains(levels, any(def)) {
			ps.add(at+"default_effort", "not in efforts")
		}
		if lookup(m, "reasoning") == false && (len(levels) > 0 || def != "") {
			ps.add(at+"reasoning", "cannot be false with reasoning levels")
		}
		most, _ := lookup(m, "max_output_tokens").(int)
		if whole, _ := lookup(m, "non_streaming_max_output_tokens").(int); most > 0 && whole > most {
			ps.add(at+"non_streaming_max_output_tokens", "exceeds max_output_tokens")
		}
	}
}
