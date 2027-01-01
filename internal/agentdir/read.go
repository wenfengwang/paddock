// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"gopkg.in/yaml.v3"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func Read(t Tree) (*Definition, []string, error) {
	d := &Definition{Definition: &linkv1.Definition{Config: &corev1.Config{}}, unread: map[string]bool{"": true}}
	x := indexOf(t)
	f, ok := x.at[FileName]
	switch {
	case !ok:
		return d, []string{"There is no paddock.yaml. Add it: it lists everything that is on, and without it nothing is."}, nil
	case f.Mode == ModeLink:
		return d, []string{"paddock.yaml is a symbolic link. Make it a file of its own."}, nil
	case f.Size > maxDocument:
		return d, []string{fmt.Sprintf("paddock.yaml is %s, more than the %s it may be. Move long texts into files of their own.", size(f.Size), size(maxDocument))}, nil
	}
	raw, err := x.Read(FileName)
	if err != nil {
		return nil, nil, fmt.Errorf("agentdir: read paddock.yaml: %w", err)
	}
	root, problem := parse(raw)
	if problem != "" {
		return d, []string{problem}, nil
	}
	r := &reader{unread: map[string]bool{}, env: map[string]bool{}, secrets: map[string]bool{}, skills: map[string]string{}}
	doc := r.object("", root, schema().follow())
	environment, _ := doc["environment"].(map[string]any)
	doc["setup"], doc["skill_paths"] = environment["setup"], r.skills
	if raw, err = json.Marshal(doc); err == nil {
		err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, d.Definition)
	}
	if err != nil {
		return d, []string{fmt.Sprintf("paddock.yaml cannot be read: %v.", err)}, nil
	}
	d.root, d.unread = root, r.unread
	slices.SortStableFunc(r.problems, func(a, b problemAt) int { return a.line - b.line })
	problems := make([]string, len(r.problems))
	for i, p := range r.problems {
		problems[i] = p.text
	}
	return d, limited(problems), nil
}

var yamlErrorRE = regexp.MustCompile(`^yaml: (?:line (\d+): )?(.*)$`)

func parse(raw []byte) (*yaml.Node, string) {
	var doc, more yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	empty := &yaml.Node{Kind: yaml.MappingNode, Line: 1}
	err := dec.Decode(&doc)
	if errors.Is(err, io.EOF) {
		return empty, ""
	}
	if err == nil {
		if err = dec.Decode(&more); err == nil {
			return nil, fmt.Sprintf("paddock.yaml:%d: a second YAML document starts here. Keep one, without a line ---.", more.Line)
		}
	}
	if !errors.Is(err, io.EOF) {
		at, what := "paddock.yaml", err.Error()
		if g := yamlErrorRE.FindStringSubmatch(what); g != nil {
			if what = g[2]; g[1] != "" {
				at += ":" + g[1]
			}
		}
		return nil, at + ": this is not valid YAML: " + what + "."
	}
	if isNull(doc.Content[0]) {
		return empty, ""
	}
	return doc.Content[0], ""
}

type problemAt struct {
	line int
	text string
}

type reader struct {
	problems     []problemAt
	unread       map[string]bool
	env, secrets map[string]bool
	skills       map[string]string
}

func (r *reader) fail(at string, n *yaml.Node, format string, args ...any) {
	r.problems = append(r.problems, problemAt{n.Line, fmt.Sprintf("paddock.yaml:%d: %s %s", n.Line, at, fmt.Sprintf(format, args...))})
}

func isNull(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null" }

func join(at, name string) string { return strings.TrimPrefix(at+"."+name, ".") }

func (r *reader) value(at string, n *yaml.Node, s *shape) (v any) {
	s = s.follow()
	before := len(r.problems)
	switch kind := cmp.Or(s.Type...); {
	case n.Kind == yaml.AliasNode:
		r.fail(at, n, "is a YAML alias, *%s, which is not supported. Write the value out.", n.Value)
	case kind == "object":
		v = r.object(at, n, s)
	case kind == "array":
		v = r.array(at, n, s)
	case kind == "integer":
		v = r.integer(at, n, s)
	case kind == "boolean":
		var on bool
		if n.ShortTag() != "!!bool" || n.Decode(&on) != nil {
			r.fail(at, n, "must be true or false.")
			break
		}
		v = on
	default:
		v = r.text(at, n, s)
	}
	if len(r.problems) > before {
		r.unread[at] = true
	}
	return v
}

func (r *reader) object(at string, n *yaml.Node, s *shape) map[string]any {
	out, lines := map[string]any{}, map[string]int{}
	if at == "inbox" && n.Kind == yaml.SequenceNode {
		r.fail(at, n, "is a list, but it maps each entry's name to its function's file, as in github: inbox/github.ts. README.md has examples of the functions.")
		return out
	}
	if n.Kind != yaml.MappingNode {
		r.fail(cmp.Or(at, "the file"), n, "must be %s.", s.Is)
		return out
	}
	place := func(pair []*yaml.Node) int { return slices.Index(s.fields, pair[0].Value) }
	inOrder := func(a, b []*yaml.Node) int { return place(a) - place(b) }
	for _, pair := range slices.SortedStableFunc(slices.Chunk(n.Content, 2), inOrder) {
		k, v := pair[0], pair[1]
		name, field, first := join(at, k.Value), s.Properties[k.Value], lines[k.Value]
		lines[k.Value] = cmp.Or(first, k.Line)
		switch {
		case k.Kind != yaml.ScalarNode:
			r.fail(cmp.Or(at, FileName), k, "has a name that is not a plain word. Write it as name: value.")
		case k.ShortTag() == "!!merge":
			r.fail(cmp.Or(at, FileName), k, "uses the YAML merge key <<, which is not supported. Write the fields out.")
		case first > 0:
			r.fail(name, k, "is written twice, on line %d too. Keep one of the two.", first)
		case s.fields != nil && field == nil:
			r.problems = append(r.problems, problemAt{k.Line, unknown(at, k.Value, s.fields)})
		case isNull(v) && field != nil:
		case s.Names != nil && !s.Names.follow().Pattern.MatchString(k.Value):
			r.fail(at, k, "has %s, but %s.", quote(k.Value), s.Names.follow().Rule)
		default:
			if at == "config.env" {
				r.variable(at, k.Value, v.Value, k, r.env)
			}
			if read := r.value(name, v, cmp.Or(field, s.Values)); read != nil && (field == nil || read != "") {
				out[k.Value] = read
			}
		}
	}
	for _, name := range s.Required {
		if out[name] == nil && !r.unread[join(at, name)] {
			r.fail(at, n, "has no %s, which it needs.", name)
		}
	}
	for name, field := range s.Properties {
		if byDefault := field.follow().Default; out[name] == nil && byDefault != nil {
			out[name] = byDefault
		}
	}
	switch name, _ := out["name"].(string); {
	case s.name == "MCPServer":
		r.server(at, n, out)
	case name == "":
	case s.name == "Secret":
		r.variable(at+".name", name, "", n, r.secrets)
	case s.name == "Skill" && r.skills[name] == "":
		r.skills[name], _ = out["path"].(string)
	}
	return out
}

func unknown(at, name string, fields []string) string {
	full := join(at, name)
	switch {
	case full == "scheduler":
		return fmt.Sprintf("paddock.yaml has no field %q. A schedule is an inbox entry: list its function under inbox, as in weekly: inbox/weekly.ts. README.md has an example of the function.", full)
	case at == "" && schema().Defs["Config"].Properties[name] != nil:
		return fmt.Sprintf("paddock.yaml has no field %q. Write it under config, as config.%s.", full, name)
	}
	return fmt.Sprintf("paddock.yaml has no field %q. Fields: %s", full, strings.Join(fields, ", "))
}

func (r *reader) variable(at, name, value string, n *yaml.Node, among map[string]bool) {
	if err := CheckVariable(at, name, value); err != nil {
		r.problems = append(r.problems, problemAt{n.Line, fmt.Sprintf("paddock.yaml:%d: %v.", n.Line, err)})
	} else if r.env[name] || r.secrets[name] {
		r.fail(at, n, "is %s, which is there twice. A name is in config.env or in secrets, once.", name)
	}
	among[name] = true
}

func (r *reader) server(at string, n *yaml.Node, m map[string]any) {
	if m["name"] == "paddock" {
		r.fail(at, n, "is called paddock, the name of the server every session has. Give it another name.")
	}
	needs, takes, not := "command", "command, args and env", []string{"url", "headers"}
	if m["kind"] == "http" {
		needs, takes, not = "url", "url and headers", []string{"command", "args", "env"}
	}
	if given, _ := m[needs].(string); m["kind"] != nil && strings.TrimSpace(given) == "" && !r.unread[at+"."+needs] {
		r.fail(at, n, "has no %s, which it needs.", needs)
	}
	for _, name := range not {
		if m["kind"] != nil && value(n, name) != nil {
			r.fail(at, n, "has %s, but its kind is %s, which takes %s.", name, m["kind"], takes)
		}
	}
	for _, name := range []string{"args", "env", "headers"} {
		if v := reflect.ValueOf(m[name]); v.IsValid() && v.Len() > 0 {
			m[name] = map[string]any{"values": m[name]}
		} else {
			delete(m, name)
		}
	}
}

func (r *reader) array(at string, n *yaml.Node, s *shape) any {
	if n.Kind != yaml.SequenceNode {
		r.fail(at, n, "must be a list, with %s behind each \"-\".", cmp.Or(s.Is, "a string"))
		return nil
	}
	out, names := []any{}, map[any]bool{}
	for i, item := range n.Content {
		name := fmt.Sprintf("%s[%d]", at, i)
		v := r.value(name, item, s.Items)
		if entry, ok := v.(map[string]any); ok && s.Twice != "" && entry["name"] != nil {
			if names[entry["name"]] {
				r.fail(name, item, "is called %s, like another one before it. %s", entry["name"], s.Twice)
				v = map[string]any{}
			}
			names[entry["name"]] = true
		}
		if v != nil {
			out = append(out, v)
		}
	}
	return out
}

func (r *reader) integer(at string, n *yaml.Node, s *shape) any {
	var v int64
	if n.ShortTag() == "!!int" && n.Decode(&v) == nil && v >= s.Minimum {
		return v
	}
	r.fail(at, n, "must be a whole number of %s, %d or more.", s.Is, s.Minimum)
	return nil
}

func (r *reader) text(at string, n *yaml.Node, s *shape) any {
	v, tag, length := n.Value, n.ShortTag(), utf8.RuneCountInString(n.Value)
	want := cmp.Or(s.Is, "a string")
	if s.Path != "" && s.Is == "" {
		want = "the path of a file, such as " + strings.ReplaceAll(at, ".", "/") + ".ts"
	}
	switch {
	case s.Enum != nil && n.Kind != yaml.ScalarNode:
		r.fail(at, n, "must be one of %s.", strings.Join(s.Enum, ", "))
	case s.Enum != nil && !slices.Contains(s.Enum, v):
		r.fail(at, n, "must be one of %s, not %s.", strings.Join(s.Enum, ", "), quote(v))
	case s.Enum != nil:
		return v
	case s.Path == "" && (tag == "!!int" || tag == "!!float" || tag == "!!bool"):
		r.fail(at, n, "must be %s. Put %s in quotes to make it a string.", want, v)
	case n.Kind != yaml.ScalarNode || tag != "!!str" && (tag != "!!timestamp" || s.Path != "") || length < s.MinLength:
		r.fail(at, n, "must be %s.", want)
	case strings.ContainsRune(v, 0):
		r.fail(at, n, "must not have a NUL character in it.")
	case s.Path != "":
		return r.path(at, n, want, s.Path == "module")
	case s.MaxLength > 0 && length > s.MaxLength:
		r.fail(at, n, "has %s characters, more than %s.", count(length), count(s.MaxLength))
	case s.Pattern != nil && !s.Pattern.MatchString(v):
		r.fail(at, n, "is %s, but %s.", quote(v), s.Rule)
	default:
		return r.referring(at, n)
	}
	return nil
}

func (r *reader) path(at string, n *yaml.Node, want string, module bool) any {
	v, p := n.Value, path.Clean(n.Value)
	root, out := ignored(p)
	_, such, _ := strings.Cut(want, "such as ")
	switch {
	case strings.HasPrefix(v, "/") || strings.HasPrefix(v, "~"):
		r.fail(at, n, "is %s, but a path here is relative to paddock.yaml, such as %s.", quote(v), such)
	case strings.Contains(v, `\`):
		r.fail(at, n, "is %s. Write the path with /, such as %s.", quote(v), such)
	case p == ".." || strings.HasPrefix(p, "../"):
		r.fail(at, n, "is %s, which is outside this directory. Move it inside, and give its new path.", quote(v))
	case !usablePath(p):
		r.fail(at, n, "must be %s.", want)
	case out:
		r.fail(at, n, "is %s, but git ignores %s here, so no commit can have it. Move it, and give its new path.", quote(v), root)
	case module && !isModule(p, entryModules):
		r.fail(at, n, "is %s, but a function is a TypeScript or JavaScript module: a file ending in %s.", quote(p), strings.Join(entryModules, ", "))
	default:
		return p
	}
	return nil
}

var referringRE = regexp.MustCompile(`^config\.mcp_servers\[\d+\]\.(args|env|headers|url)`)

func (r *reader) referring(at string, n *yaml.Node) string {
	of := referringRE.FindStringSubmatch(at)
	if of == nil {
		return n.Value
	}
	_, err := expand(n.Value, func(kind, name string) string {
		if kind == "env" {
			r.fail(at, n, "uses ${env.%s}, which an MCP server cannot. Write the value itself.", name)
		}
		return ""
	})
	switch {
	case err != nil:
		r.fail(at, n, "%v.", err)
	case of[1] == "url" && CheckServerURL(n.Value) != nil:
		r.fail(at, n, "%v.", errServerURL)
	}
	return placeholders(n.Value)
}
