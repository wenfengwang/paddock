// SPDX-License-Identifier: AGPL-3.0-only

// Package configapi reads the config of a request as changes by path, such as model or mcpServers.github. What is
// null is removed, and an entry of its name and enabled alone turns the one of that name on or off.
package configapi

import (
	"encoding/json"
	"maps"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/configmerge"
	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

var lists = map[string]bool{"mcpServers": true, "plugins": true, "marketplaces": true, "skills": true}

// Patch reads the body of PATCH …/config.
func Patch(p *publicv1.ConfigPatch) (map[string]json.RawMessage, error) {
	changes, err := read("", p, p.GetEnv().GetValues())
	if err == nil && len(changes) == 0 {
		err = apierror.Invalid("body", "no field to change")
	}
	return changes, err
}

// Create reads the config of a create.
func Create(c *publicv1.LayerConfigInput) (map[string]json.RawMessage, error) {
	changes, err := read("config.", c, c.GetEnv())
	maps.DeleteFunc(changes, func(_ string, v json.RawMessage) bool { return string(v) == "null" || string(v) == "{}" })
	return changes, err
}

func read(at string, m proto.Message, env map[string]string) (map[string]json.RawMessage, error) {
	for name, value := range env {
		if err := agentdir.CheckVariable(at+"env", name, value); err != nil {
			return nil, apierror.Invalid(at+"env."+name, "%v", err)
		}
	}
	raw, err := corejson.Marshal(m)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	changes := map[string]json.RawMessage{}
	for field, v := range fields {
		if !lists[field] {
			changes[field] = v
			continue
		}
		var entries map[string]map[string]json.RawMessage
		if err := json.Unmarshal(v, &entries); err != nil {
			return nil, err
		}
		for name, e := range entries {
			if name == "" {
				return nil, apierror.Invalid(at+field, "an entry needs a name")
			}
			path := field + "." + name
			if changes[path], err = entry(field, name, e); err != nil {
				return nil, apierror.Invalid(at+path+".url", "%v", err)
			}
		}
	}
	return changes, nil
}

// entry is an entry as the config has it, with its name and enabled. Null stays null.
func entry(list, name string, e map[string]json.RawMessage) (json.RawMessage, error) {
	if e == nil {
		return json.RawMessage("null"), nil
	}
	if raw, ok := e["url"]; ok {
		var url string
		if err := json.Unmarshal(raw, &url); err != nil {
			return nil, err
		}
		if err := agentdir.CheckServerURL(url); err != nil && !strings.HasPrefix(url, secretenv.Placeholder("")) {
			return nil, err
		}
	}
	e["name"], _ = json.Marshal(name)
	if _, given := e["enabled"]; !given && list != "marketplaces" {
		e["enabled"] = json.RawMessage("true")
	}
	return json.Marshal(e)
}

// Own is what changes do to a session's own config: the paths that they clear first, and the values that they then set.
// What turns an entry on or off clears nothing.
func Own(changes map[string]json.RawMessage) (unset []string, set *corev1.LayerConfig, err error) {
	fields, entries := map[string]json.RawMessage{}, map[string][]json.RawMessage{}
	for path, value := range changes {
		list, _, entry := strings.Cut(path, ".")
		switch {
		case string(value) == "null":
		case entry:
			entries[list] = append(entries[list], value)
		default:
			fields[path] = value
		}
	}
	for list, values := range entries {
		if fields[list], err = json.Marshal(values); err != nil {
			return nil, nil, err
		}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	set = &corev1.LayerConfig{}
	if err := corejson.Unmarshal(raw, set); err != nil {
		return nil, nil, err
	}
	for path := range changes {
		if _, switches := configmerge.Entry(set, path).(*corev1.EnabledOnlyEntry); !switches {
			unset = append(unset, path)
		}
	}
	return unset, set, nil
}
