// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"gopkg.in/yaml.v3"

	"github.com/wenfengwang/paddock/internal/corejson"
)

var ErrNoEntry = errors.New("there is no entry to turn on or off")

type InvalidChange struct {
	Path    string
	Message string
}

func (e *InvalidChange) Error() string { return e.Path + ": " + e.Message }

// Edit changes values of the config by path. Null removes one, and an entry of its name and enabled alone turns
// the one of that name on or off.
func Edit(t Tree, d *Definition, changes map[string]json.RawMessage) (map[string][]byte, error) {
	x := indexOf(t)
	doc, err := openDocument(x)
	if err != nil {
		return nil, err
	}
	e := &editor{x: x, d: d, config: value(doc.root, "config"), files: map[string][]byte{}}
	if e.config == nil || len(e.config.Content) == 0 {
		e.config = &yaml.Node{Kind: yaml.MappingNode}
	}
	for _, p := range slices.Sorted(maps.Keys(changes)) {
		if err := e.change(p, changes[p]); err != nil {
			return nil, err
		}
	}
	if len(e.config.Content) > 0 {
		set(doc.root, "config", e.config, schema().follow().fields)
	} else if was := value(doc.was, "config"); was != nil && len(was.Content) > 0 {
		drop(doc.root, "config")
	}
	if !same(doc.was, doc.root, false) {
		if e.files[FileName], err = doc.text(); err != nil {
			return nil, err
		}
	}
	return e.files, nil
}

// Unlist takes every entry out of the inbox. The files of the entries stay.
func Unlist(t Tree) (map[string][]byte, error) {
	d, err := openDocument(indexOf(t))
	if err != nil {
		return nil, err
	}
	if inbox := value(d.root, "inbox"); inbox == nil || len(inbox.Content) == 0 {
		return nil, nil
	}
	drop(d.root, "inbox")
	text, err := d.text()
	return map[string][]byte{FileName: text}, err
}

type editor struct {
	x      *index
	d      *Definition
	config *yaml.Node
	files  map[string][]byte
}

func invalid(p, format string, args ...any) error {
	return &InvalidChange{Path: p, Message: fmt.Sprintf(format, args...)}
}

func (e *editor) change(p string, raw json.RawMessage) error {
	name, entry, isEntry := strings.Cut(p, ".")
	fd := (&corev1.Config{}).ProtoReflect().Descriptor().Fields().ByJSONName(name)
	switch {
	case fd == nil || isEntry && (!fd.IsList() || entry == ""):
		return invalid(p, "is not a field of the config")
	case fd.IsList() && !isEntry:
		return invalid(p, "is a list: name an entry of it, as %s.<name>", p)
	}
	key, config := string(fd.Name()), schema().Defs["Config"]
	if text := string(bytes.TrimSpace(raw)); text == "" || text == "null" {
		if isEntry {
			e.remove(key, entry)
		} else {
			drop(e.config, key)
		}
		return nil
	}
	if on, only := switches(raw); isEntry && only && fd.Message().Fields().ByName("enabled") != nil {
		items, at := e.find(key, entry)
		if at < 0 {
			return fmt.Errorf("%w: %s", ErrNoEntry, p)
		}
		turn(items.Content[at], on)
		return nil
	}
	whole := any(raw)
	if isEntry {
		whole = []json.RawMessage{raw}
	}
	body, err := json.Marshal(map[string]any{name: whole})
	if err != nil {
		return invalid(p, "is not JSON")
	}
	c := &corev1.Config{}
	var given any
	if err = corejson.Unmarshal(body, c); err == nil {
		err = json.Unmarshal(raw, &given)
	}
	if err != nil {
		return invalid(p, "%v", err)
	}
	if isEntry {
		return e.entry(p, key, entry, given.(map[string]any), c)
	}
	v := written(given, config.Properties[key], false)
	if fd.IsMap() && len(v.Content) == 0 {
		v = nil
	}
	put(e.config, key, v, config.fields, false)
	return nil
}

// switches is the enabled of an entry that says only its name besides.
func switches(raw json.RawMessage) (on, only bool) {
	var e map[string]json.RawMessage
	if json.Unmarshal(raw, &e) != nil || len(e) != 2 || e["name"] == nil || e["enabled"] == nil {
		return false, false
	}
	return string(e["enabled"]) == "true", true
}

// written says a JSON value in YAML, with an object's fields in the order of
// the schema. A field with nothing in it is left out.
func written(v any, s *shape, refers bool) *yaml.Node {
	s = s.follow()
	n := &yaml.Node{}
	switch v := v.(type) {
	case string:
		if refers {
			v = escaped(v)
		}
		n = str(v)
	case float64:
		n.Kind, n.Tag, n.Value = yaml.ScalarNode, "!!int", strconv.FormatInt(int64(v), 10)
	case []any:
		n.Kind = yaml.SequenceNode
		for _, item := range v {
			n.Content = append(n.Content, written(item, s.Items, refers))
		}
	case map[string]any:
		n.Kind = yaml.MappingNode
		names := s.fields
		if names == nil {
			names = slices.Sorted(maps.Keys(v))
		}
		for _, name := range names {
			c := written(v[name], cmp.Or(s.Properties[name], s.Values), refers || s.name == "MCPServer" && name != "command")
			if c != nil && (s.fields == nil || c.Value != "" || len(c.Content) > 0) {
				n.Content = append(n.Content, str(name), c)
			}
		}
	default:
		return nil
	}
	return n
}

// put changes only what v says in another way than what is there.
func put(m *yaml.Node, key string, v *yaml.Node, order []string, refer bool) {
	old := value(m, key)
	switch {
	case v == nil:
		drop(m, key)
	case old != nil && same(old, v, refer):
	case old != nil && old.Kind == yaml.MappingNode && v.Kind == yaml.MappingNode && len(old.Content) > 0 && len(v.Content) > 0:
		for _, k := range keys(old) {
			if value(old, k) != nil && value(v, k) == nil {
				drop(old, k)
			}
		}
		for _, k := range keys(v) {
			put(old, k, value(v, k), nil, refer)
		}
	default:
		set(m, key, v, order)
	}
}

func (e *editor) find(list, name string) (*yaml.Node, int) {
	items := value(e.config, list)
	if items == nil || len(items.Content) == 0 {
		items = &yaml.Node{Kind: yaml.SequenceNode}
	}
	return items, slices.IndexFunc(items.Content, func(n *yaml.Node) bool {
		own := value(n, "name")
		return own != nil && own.Value == name
	})
}

func (e *editor) remove(list, name string) {
	items, at := e.find(list, name)
	if at < 0 {
		return
	}
	if dir := "skills/" + name; list == "skills" && e.d.SkillPaths[name] == dir && e.skillsIn(dir, name) == "" {
		e.clear(dir)
	}
	if items.Content = slices.Delete(items.Content, at, at+1); len(items.Content) == 0 {
		drop(e.config, list)
	}
}

func (e *editor) entry(p, list, name string, given map[string]any, c *corev1.Config) error {
	config := schema().Defs["Config"]
	s := config.Properties[list].Items.follow()
	if n := s.Properties["name"].follow(); !n.Pattern.MatchString(name) {
		return invalid(p, "%s cannot be a name here: %s", quote(name), n.Rule)
	}
	if list == "skills" {
		if err := e.writeSkill(p, name, c.GetSkills()[0].GetFiles()); err != nil {
			return err
		}
		given["path"] = "skills/" + name
	}
	if own, _ := given["name"].(string); own != name {
		return invalid(p, "the entry is named %q", own)
	}
	on := given["enabled"] != false
	delete(given, "enabled")
	v := written(given, s, false)
	items, at := e.find(list, name)
	if at < 0 {
		turn(v, on)
		items.Content = append(items.Content, v)
		set(e.config, list, items, config.fields)
		return nil
	}
	for _, field := range s.fields {
		if field != "enabled" {
			put(items.Content[at], field, value(v, field), s.fields, list == "mcp_servers")
		}
	}
	turn(items.Content[at], on)
	return nil
}

func turn(item *yaml.Node, on bool) {
	old := value(item, "enabled")
	switch was := old == nil || old.Value != "false"; {
	case was == on:
	case on:
		drop(item, "enabled")
	default:
		set(item, "enabled", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}, nil)
	}
}

func (e *editor) skillsIn(dir, but string) string {
	for _, name := range slices.Sorted(maps.Keys(e.d.SkillPaths)) {
		p := e.d.SkillPaths[name]
		if name != but && (p == dir || strings.HasPrefix(p, dir+"/") || strings.HasPrefix(dir, p+"/")) {
			return name
		}
	}
	return ""
}

func (e *editor) clear(dir string) {
	if _, ok := e.x.at[dir]; ok {
		e.files[dir] = nil
	}
	for _, f := range e.x.under(dir) {
		e.files[f.Path] = nil
	}
}

func (e *editor) writeSkill(p, name string, files map[string][]byte) error {
	dir := "skills/" + name
	if _, ok := e.x.at["skills"]; ok {
		return invalid(p, "skills is not a directory, so the skill's files have no place")
	}
	if other := e.skillsIn(dir, name); other != "" {
		return invalid(p, "the skill %s is in %s already", other, dir)
	}
	if len(files["SKILL.md"]) == 0 {
		return invalid(p, "a skill needs a file SKILL.md")
	}
	e.clear(dir)
	for _, f := range slices.Sorted(maps.Keys(files)) {
		if !usablePath(f) || slices.ContainsFunc(strings.Split(f, "/"), dotGit) {
			return invalid(p, "%s cannot be the path of a file in a skill", strconv.Quote(f))
		}
		full := dir + "/" + f
		e.files[full] = files[f]
		if old, ok := e.x.at[full]; ok && old.Mode != ModeLink {
			b, err := e.x.Read(full)
			if err != nil {
				return fmt.Errorf("agentdir: read %s: %w", full, err)
			}
			if bytes.Equal(b, files[f]) {
				delete(e.files, full)
			}
		}
	}
	return nil
}
