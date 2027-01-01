// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"go.paddockai.dev/paddock"
)

const (
	ofWhom     = " (--agent AGENT [--reset-sessions]|--session SESSION) [--json]"
	removeNote = "Removes the entry. When a session's own goes, full or enabled-only, the agent's of the name applies again."
	switchNote = "Switches the entry. On a session, for a name only the agent has, it writes an entry of only the switch,\n" +
		"which keeps following the agent's definition."
)

var configCommands = slices.Concat([]command{
	ofLayer("get (--agent AGENT|--session SESSION) [--json]",
		"Prints the merged config and, for each field and entry, whose it is: the agent's or the session's own.",
		func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) { return h.Get(c.ctx) }),
	ofLayer("set FIELD=VALUE..."+ofWhom,
		"Sets fields that are not lists. VALUE is JSON, or else a string. A write on an agent is a commit, and\n"+
			"keeps the sessions' own values of the same fields, unless --reset-sessions.", changeFields("set", "FIELD=VALUE")),
	ofLayer("unset FIELD..."+ofWhom,
		"Removes the values of the fields. A session follows its agent again, and an agent uses the defaults.", changeFields("unset", "FIELD")),
},
	entryCommands("mcp", func(h *paddock.ConfigHandle) *paddock.ToggleableConfigEntries[paddock.MCPServerInput] {
		return h.MCPServers
	}),
	entryCommands("plugin", func(h *paddock.ConfigHandle) *paddock.ToggleableConfigEntries[paddock.PluginInput] { return h.Plugins }),
	entryCommands("skill", func(h *paddock.ConfigHandle) *paddock.ToggleableConfigEntries[paddock.SkillInput] { return h.Skills }),
	[]command{
		ofLayer("marketplace set NAME SOURCE"+ofWhom, "", func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
			return h.Marketplaces.Set(c.ctx, c.args[0], paddock.MarketplaceInput{Source: c.args[1]})
		}),
		ofLayer("marketplace remove NAME"+ofWhom, removeNote, func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
			return h.Marketplaces.Remove(c.ctx, c.args[0])
		}),
	})

func ofLayer(line, note string, do func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error)) command {
	return cmd("config "+line, note, func(c *call) (*paddock.ConfigLayers, error) {
		agent, session, reset := c.value("agent"), c.value("session"), c.on("reset-sessions")
		switch {
		case agent != "" && session != "":
			return nil, usageError("name one of --agent and --session")
		case session != "" && reset:
			return nil, usageError("--reset-sessions is for agent writes only")
		case session != "":
			return do(c, c.Session(session).Config)
		case agent != "" && reset:
			return do(c, c.Agent(agent).Config.ResetSessions())
		case agent != "":
			return do(c, c.Agent(agent).Config.ConfigHandle)
		}
		return nil, usageError("say whose config it is with --agent AGENT or --session SESSION")
	}, showLayers)
}

func entryCommands[S any](kind string, entries func(h *paddock.ConfigHandle) *paddock.ToggleableConfigEntries[S]) []command {
	turn := func(on bool) func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
		return func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
			return entries(h).SetEnabled(c.ctx, c.args[0], on)
		}
	}
	return []command{
		ofLayer(kind+" set NAME JSON|@FILE"+ofWhom, "Sets the full definition of the entry, from JSON or a JSON file.",
			func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
				text, err := textOrFile(c.args[1])
				if err != nil {
					return nil, err
				}
				var in S
				if err := decodeInput(text, &in); err != nil {
					return nil, usageError(fmt.Sprintf("the entry is not valid JSON of a %s entry: %v", kind, err))
				}
				return entries(h).Set(c.ctx, c.args[0], in)
			}),
		ofLayer(kind+" remove NAME"+ofWhom, removeNote, func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
			return entries(h).Remove(c.ctx, c.args[0])
		}),
		ofLayer(kind+" enable NAME"+ofWhom, switchNote, turn(true)),
		ofLayer(kind+" disable NAME"+ofWhom, switchNote, turn(false)),
	}
}

func textOrFile(arg string) ([]byte, error) {
	if file, ok := strings.CutPrefix(arg, "@"); ok {
		return os.ReadFile(file)
	}
	return []byte(arg), nil
}

// decodeInput decodes JSON that a person wrote. encoding/json drops a field that the type does not have without a word,
// so what is left of the input is held against it.
func decodeInput(b []byte, in any) error {
	if err := json.Unmarshal(b, in); err != nil {
		return err
	}
	left, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var wrote, kept any
	if err := errors.Join(json.Unmarshal(b, &wrote), json.Unmarshal(left, &kept)); err != nil {
		return err
	}
	if field := dropped(wrote, kept); field != "" {
		return fmt.Errorf("there is no field %q", field)
	}
	return nil
}

func dropped(wrote, kept any) string {
	w, _ := wrote.(map[string]any)
	k, _ := kept.(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(w)) {
		v, ok := k[name]
		if !ok && w[name] != nil {
			return name
		}
		if field := dropped(w[name], v); field != "" {
			return name + "." + field
		}
	}
	return ""
}

func changeFields(verb, want string) func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
	return func(c *call, h *paddock.ConfigHandle) (*paddock.ConfigLayers, error) {
		var known []string
		for _, f := range reflect.VisibleFields(reflect.TypeFor[paddock.ConfigPatch]()) {
			if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); f.Type.Kind() != reflect.Map {
				known = append(known, name)
			}
		}
		fields := map[string]any{}
		for _, arg := range c.args {
			name, value, hasValue := strings.Cut(arg, "=")
			if name == "" || hasValue != (verb == "set") {
				return nil, usageError(fmt.Sprintf("%q: want %s", arg, want))
			}
			if !slices.Contains(known, name) {
				return nil, usageError(fmt.Sprintf("no field %q to %s. Fields: %s", name, verb, strings.Join(known, ", ")))
			}
			if fields[name] = nil; hasValue {
				fields[name] = jsonOrText(value)
			}
		}
		b, _ := json.Marshal(fields)
		var patch paddock.ConfigPatch
		if err := decodeInput(b, &patch); err != nil {
			return nil, usageError(err.Error())
		}
		return h.Update(c.ctx, patch)
	}
}

type layer struct {
	name    string
	fields  map[string]json.RawMessage
	entries map[string][]map[string]any
}

var entryKinds = [][2]string{{"mcp", "mcpServers"}, {"plugin", "plugins"}, {"skill", "skills"}, {"marketplace", "marketplaces"}}

func layerOf(name string, config any) layer {
	l := layer{name: name, entries: map[string][]map[string]any{}}
	b, _ := json.Marshal(config)
	_ = json.Unmarshal(b, &l.fields)
	for _, kind := range entryKinds {
		var entries []map[string]any
		_ = json.Unmarshal(l.fields[kind[1]], &entries)
		l.entries[kind[0]] = entries
		delete(l.fields, kind[1])
	}
	maps.DeleteFunc(l.fields, func(_ string, v json.RawMessage) bool { return string(v) == "null" || string(v) == "{}" })
	return l
}

func showLayers(c *call, config *paddock.ConfigLayers) {
	layers, merged := []layer{layerOf("agent", config.Agent)}, layerOf("", config.Merged)
	if c.value("session") != "" {
		layers = append(layers, layerOf("session", config.Session))
	}
	var rows [][]string
	for _, field := range slices.Sorted(maps.Keys(merged.fields)) {
		from := ""
		for _, l := range layers {
			if _, has := l.fields[field]; has {
				from = l.name
			}
		}
		rows = append(rows, []string{field, string(merged.fields[field]), from})
	}
	for _, kind := range entryKinds {
		from, state := map[string][]string{}, map[string]string{}
		for _, l := range layers {
			for _, e := range l.entries[kind[0]] {
				name, label := fmt.Sprint(e["name"]), l.name
				if _, switches := e["enabled"]; switches && len(e) == 2 {
					label += " (enabled only)"
				}
				from[name] = append(from[name], label)
			}
		}
		for _, e := range merged.entries[kind[0]] {
			state[fmt.Sprint(e["name"])] = map[any]string{nil: "defined", true: "enabled", false: "disabled"}[e["enabled"]]
		}
		for _, name := range slices.Sorted(maps.Keys(from)) {
			rows = append(rows, []string{kind[0] + " " + name, orDash(optional(state[name])), strings.Join(from[name], ", ")})
		}
	}
	list("No config.", "FIELD\tVALUE\tFROM", func(_ *call, row []string) []string { return row })(c, rows)
}
