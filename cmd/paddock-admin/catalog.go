// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/platform/config"
)

type draft struct {
	Sources map[string]string   `yaml:"sources"`
	Local   map[string]any      `yaml:"local"`
	Exclude map[string][]string `yaml:"exclude"`
}

func decode(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func readDraft(path string, providers map[string]int) (*draft, error) {
	var d draft
	if err := decode(path, &d); err != nil {
		return nil, err
	}
	known := func(name string) bool {
		_, given := providers[name]
		return given || providers == nil && config.ValidProviderName(name)
	}
	for name := range d.Sources {
		if !known(name) {
			return nil, fmt.Errorf("sources.%s: unknown provider", name)
		}
	}
	for name, ids := range d.Exclude {
		if !known(name) {
			return nil, fmt.Errorf("exclude.%s: unknown provider", name)
		}
		for i, id := range ids {
			if id == "" || strings.ContainsAny(id, "/ \t\r\n") || slices.Contains(ids[:i], id) {
				return nil, fmt.Errorf("exclude.%s[%d]: expected a unique bare model id", name, i)
			}
		}
	}
	if ps := config.ValidateCatalog(d.Local, providers); len(ps) > 0 {
		return nil, ps
	}
	return &d, nil
}

func build(path, source string, providers map[string]int) ([]byte, error) {
	d, err := readDraft(path, providers)
	if err != nil {
		return nil, err
	}
	var snapshot map[string]json.RawMessage
	if source != "" {
		data, err := os.ReadFile(source)
		if err == nil {
			err = json.Unmarshal(data, &snapshot)
		}
		if err != nil {
			return nil, fmt.Errorf("--source: %w", err)
		}
	} else if len(d.Sources) > 0 {
		return nil, errors.New("--source is required for sources")
	}
	entries, offers := map[string]any{}, map[string][]string{}
	offer := func(id, name string) {
		if name != "" && !slices.Contains(d.Exclude[name], id) && !slices.Contains(offers[id], name) {
			offers[id] = append(offers[id], name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Sources)) {
		key := d.Sources[name]
		var provider struct {
			ID     string
			Models map[string]sourceModel
		}
		if err := json.Unmarshal(snapshot[key], &provider); err != nil || len(provider.Models) == 0 || provider.ID != "" && provider.ID != key {
			return nil, errors.Join(fmt.Errorf("--source: %s.models: missing or invalid provider", key), err)
		}
		for id, m := range provider.Models {
			facts, err := m.facts()
			if err != nil || m.ID != "" && m.ID != id {
				return nil, errors.Join(fmt.Errorf("--source: %s.models.%s: invalid model", key, id), err)
			}
			if facts == nil {
				continue
			}
			if _, seen := entries[id]; !seen || !slices.Contains(d.Exclude[name], id) {
				entries[id] = facts
			}
			offer(id, name)
		}
	}
	for id, local := range d.Local {
		m, _ := entries[id].(map[string]any)
		if m == nil {
			m = map[string]any{"efforts": nil, "speeds": nil}
			entries[id] = m
		}
		maps.Copy(m, local.(map[string]any))
		name, _ := m["provider"].(string)
		offer(id, name)
		delete(m, "provider")
	}
	for _, id := range slices.Sorted(maps.Keys(offers)) {
		if names := offers[id]; len(names) > 1 {
			slices.Sort(names)
			return nil, fmt.Errorf("models.catalog.%s.provider: offered by %s", id, strings.Join(names, ", "))
		}
		entries[id].(map[string]any)["provider"] = offers[id][0]
	}
	if ps := config.ValidateCatalog(entries, providers); len(ps) > 0 {
		return nil, ps
	}
	catalog, err := json.Marshal(entries)
	return append(catalog, '\n'), err
}

// sourceModel is what models.dev says about a model and the catalog can use.
type sourceModel struct {
	ID, Status string
	ToolCall   *bool `json:"tool_call"`
	Modalities struct{ Input, Output []string }
	Limit      struct{ Context, Input, Output *int }
	Reasoning  *bool
	Options    []struct {
		Type   string
		Values []any
	} `json:"reasoning_options"`
	Experimental struct{ Modes map[string]struct{} }
}

func (m sourceModel) facts() (map[string]any, error) {
	input, output := m.Modalities.Input, m.Modalities.Output
	switch {
	case m.Status == "deprecated":
		return nil, nil
	case len(input) == 0 || len(output) == 0:
		return nil, errors.New("modalities: expected nonempty input and output lists")
	case m.ToolCall != nil && !*m.ToolCall, !slices.Contains(input, "text"), !slices.Equal(output, []string{"text"}):
		return nil, nil
	}
	facts := map[string]any{"efforts": nil, "speeds": nil}
	for name, limit := range map[string]*int{"context_window": m.Limit.Context, "max_input_tokens": m.Limit.Input, "max_output_tokens": m.Limit.Output} {
		if limit != nil {
			facts[name] = *limit
		}
	}
	if m.Reasoning != nil {
		facts["reasoning"] = *m.Reasoning
	}
	for _, option := range m.Options {
		if option.Type == "effort" {
			facts["efforts"] = option.Values
		}
	}
	speeds := []any{"standard"}
	for _, speed := range []string{"fast", "ultrafast"} {
		if _, offered := m.Experimental.Modes[speed]; offered {
			speeds = append(speeds, speed)
		}
	}
	if len(speeds) > 1 {
		facts["speeds"] = speeds
	}
	return facts, nil
}
