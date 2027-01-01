// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

type refFunc func(protoreflect.MessageDescriptor) string

type dialect int

const (
	jsonSchemaDialect dialect = iota
	openAPIDialect
)

func describe(s *obj, text string) *obj {
	if text != "" {
		s.set("description", text)
	}
	return s
}

func (m *model) schemas(defs *obj, ref refFunc, d dialect, md protoreflect.MessageDescriptor) error {
	if u := m.unionOf(md); u != nil {
		return m.unionSchemas(defs, ref, d, u)
	}
	var s *obj
	var err error
	switch {
	case flag(md, "untagged"):
		var refs []any
		for _, fd := range casesOf(md) {
			refs = append(refs, newObj().set("$ref", ref(fd.Message())))
		}
		s = describe(newObj(), comment(md)).set("anyOf", refs)
	case flag(md, "scalar"):
		if s, err = m.single(ref, md.Fields().Get(0)); err == nil {
			describe(s, comment(md))
		}
	default:
		if s, err = m.objectSchema(ref, md, each(md.Fields()), nil); err == nil {
			err = m.stateCases(ref, md, s)
		}
	}
	defs.set(string(md.Name()), s)
	return err
}

func (m *model) stateCases(ref refFunc, md protoreflect.MessageDescriptor, s *obj) error {
	var fd protoreflect.FieldDescriptor
	for _, f := range each(md.Fields()) {
		if option(f, "by_state") != "" {
			if fd != nil {
				return fmt.Errorf("%s: two fields with (paddock.by_state)", md.FullName())
			}
			fd = f
		}
	}
	if fd == nil {
		return nil
	}
	state := md.Fields().ByName("state")
	if state == nil {
		return fmt.Errorf("%s: (paddock.by_state) in a message with no state", fd.FullName())
	}
	states := values(state)
	if fd.Kind() != protoreflect.StringKind || !fd.HasOptionalKeyword() {
		return fmt.Errorf("%s: (paddock.by_state) needs an optional string field", fd.FullName())
	}
	cases := map[string]*obj{}
	for _, pair := range strings.Split(option(fd, "by_state"), ";") {
		st, v, ok := strings.Cut(pair, "=")
		if !ok || !slices.Contains(states, st) || cases[st] != nil {
			return fmt.Errorf("%s: (paddock.by_state) pair %q", fd.FullName(), pair)
		}
		if v == "*" {
			cases[st] = newObj().set("type", "string")
			continue
		}
		vm := m.message(protoreflect.FullName(string(md.ParentFile().Package()) + "." + v))
		if vm == nil || !flag(vm, "scalar") {
			return fmt.Errorf("%s: (paddock.by_state) names %q, no scalar message", fd.FullName(), v)
		}
		cases[st] = newObj().set("$ref", ref(vm))
	}
	branch := func(st, val *obj) *obj {
		return newObj().set("type", "object").set("required", []any{state.JSONName(), fd.JSONName()}).
			set("properties", newObj().set(state.JSONName(), st).set(fd.JSONName(), val))
	}
	var rest, out []any
	for _, st := range states {
		if cases[st] == nil {
			rest = append(rest, st)
		}
	}
	if len(rest) > 0 {
		out = append(out, branch(newObj().set("type", "string").set("enum", rest), newObj().set("type", "null")))
	}
	for _, st := range states {
		if v := cases[st]; v != nil {
			out = append(out, branch(newObj().set("type", "string").set("const", st), v))
		}
	}
	s.set("oneOf", out)
	return nil
}

// override says of a field of a union's member its key ("" leaves it out) and its schema: nil as it is declared, one
// that the member always has, true for the declared one always, or false for a field that the member never has.
type override func(fd protoreflect.FieldDescriptor) (key string, schema any)

func (m *model) objectSchema(ref refFunc, md protoreflect.MessageDescriptor, fields []protoreflect.FieldDescriptor, over override) (*obj, error) {
	props := newObj()
	var required []any
	nulls := nullsOf(md)
	for _, fd := range fields {
		key, schema := fd.JSONName(), any(nil)
		if over != nil {
			key, schema = over(fd)
		}
		if key == "" || fd == nulls {
			continue
		}
		if schema != false && (schema != nil || nulls == nil && m.required(md, fd)) {
			required = append(required, key)
		}
		if schema == nil || schema == true {
			if inOneof(fd) {
				return nil, fmt.Errorf("%s: oneof %s has no JSON form", md.FullName(), fd.ContainingOneof().Name())
			}
			var err error
			if schema, err = m.fieldSchema(ref, fd); err != nil {
				return nil, err
			}
		}
		props.set(key, schema)
	}
	s := describe(newObj(), comment(md)).set("type", "object")
	if len(required) > 0 {
		s.set("required", required)
	}
	return s.set("properties", props), nil
}

func (m *model) required(md protoreflect.MessageDescriptor, fd protoreflect.FieldDescriptor) bool {
	if flag(fd, "omit_unset") {
		return false
	}
	return !m.requestOnly[md.FullName()] || flag(fd, "required") || inOneof(fd) || !fd.HasPresence() && !fd.IsList() && !fd.IsMap()
}

func (m *model) fieldSchema(ref refFunc, fd protoreflect.FieldDescriptor) (*obj, error) {
	var s *obj
	var err error
	switch {
	case fd.IsList():
		var items *obj
		if items, err = m.single(ref, fd); err != nil {
			return nil, err
		}
		s = newObj().set("type", "array").set("items", items)
	case fd.IsMap():
		var vals *obj
		if vals, err = m.single(ref, fd.MapValue()); err != nil {
			return nil, err
		}
		s = newObj().set("type", "object").set("additionalProperties", vals)
	case fd.Kind() == protoreflect.MessageKind && isWrapper(fd.Message()):
		if s, err = m.fieldSchema(ref, fd.Message().Fields().Get(0)); err != nil {
			return nil, err
		}
	default:
		if s, err = m.single(ref, fd); err != nil {
			return nil, err
		}
	}
	if nullable(fd) {
		s = nullOf(s)
	}
	text := comment(fd)
	if text == "" {
		return s, nil
	}
	if _, isRef := s.get("$ref"); isRef {
		return newObj().set("description", text).set("allOf", []any{s}), nil
	}
	out := describe(newObj(), text)
	for _, k := range s.keys {
		out.set(k, s.vals[k])
	}
	return out, nil
}

func nullOf(s *obj) *obj {
	if len(s.keys) == 0 {
		return s
	}
	t, ok := s.get("type")
	_, isRef := s.get("$ref")
	if isRef || !ok || hasAnyOfValues(s) {
		return newObj().set("anyOf", []any{s, newObj().set("type", "null")})
	}
	out := newObj()
	for _, k := range s.keys {
		out.set(k, s.vals[k])
	}
	out.set("type", []any{t, "null"})
	if e, ok := s.get("enum"); ok {
		out.set("enum", append(slices.Clone(e.([]any)), nil))
	}
	return out
}

func hasAnyOfValues(s *obj) bool {
	v, ok := s.get("additionalProperties")
	if !ok {
		return false
	}
	o, ok := v.(*obj)
	if !ok {
		return false
	}
	_, ok = o.get("anyOf")
	return ok
}

func (m *model) single(ref refFunc, fd protoreflect.FieldDescriptor) (*obj, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		s := newObj().set("type", "string")
		vals := values(fd)
		if isTag(fd) {
			return s.set("const", vals[0]), nil
		}
		if vals != nil {
			e := make([]any, len(vals))
			for i, v := range vals {
				e[i] = v
			}
			s.set("enum", e)
		}
		if isTime(fd) {
			s.set("pattern", timePattern)
		}
		return s, nil
	case protoreflect.BoolKind:
		return newObj().set("type", "boolean"), nil
	case protoreflect.Int32Kind, protoreflect.Int64Kind:
		s := newObj().set("type", "integer").set("format", fd.Kind().String())
		if most, ok := options[fd.FullName()]["most"]; ok {
			s.set("minimum", 1).set("maximum", int(most.Int()))
		}
		if unset, ok := options[fd.FullName()]["unset"]; ok {
			s.set("default", int(unset.Int()))
		}
		return s, nil
	case protoreflect.DoubleKind:
		return newObj().set("type", "number").set("format", "double"), nil
	case protoreflect.BytesKind:
		return newObj().set("type", "string").set("contentEncoding", "base64"), nil
	case protoreflect.MessageKind:
		md := fd.Message()
		switch md.FullName() {
		case valueName:
			return newObj(), nil
		case structName:
			return newObj().set("type", "object").set("additionalProperties", true), nil
		}
		if value := valueOrNull(md); value != nil {
			s, err := m.single(ref, value)
			return newObj().set("anyOf", []any{s, newObj().set("type", "null")}), err
		}
		if !m.component[md.FullName()] {
			return nil, fmt.Errorf("%s: %s is not a component", fd.FullName(), md.FullName())
		}
		if kind := option(fd, "kinds"); kind != "" {
			md = namedRef{md, camel(kind) + string(md.Name())}
		}
		return newObj().set("$ref", ref(md)), nil
	}
	return nil, fmt.Errorf("%s: kind %s has no JSON form", fd.FullName(), fd.Kind())
}

func unknownSchema(d dialect, u *union) *obj {
	var known []any
	var quoted []string
	for _, mb := range u.members {
		known, quoted = append(known, mb.kind), append(quoted, regexp.QuoteMeta(mb.kind))
	}
	s := newObj().set("type", "string")
	if d == openAPIDialect {
		s.set("pattern", "^(?!(?:"+strings.Join(quoted, "|")+")$)")
	}
	return s.set("not", newObj().set("enum", known))
}

func (m *model) unionSchemas(defs *obj, ref refFunc, d dialect, u *union) error {
	if u.tag != nil && values(u.tag) != nil && len(values(u.tag)) != len(u.members) {
		return fmt.Errorf("%s: a %s has no case", u.md.FullName(), u.tag.Name())
	}
	name, members := string(u.md.Name()), u.members
	if u.message != nil {
		members = append([]member{{name: "Message" + name, kind: "message"}}, members...)
	}
	refTo := func(name string) *obj { return newObj().set("$ref", ref(namedRef{u.md, name})) }
	var refs []any
	mapping := newObj()
	for _, mb := range members {
		refs = append(refs, refTo(mb.name))
		mapping.set(mb.kind, ref(namedRef{u.md, mb.name}))
		if u.tag != nil {
			if err := m.memberSchema(defs, ref, d, u, mb); err != nil {
				return err
			}
		}
	}
	all, text := name, comment(u.md)
	if !m.requestOnly[u.md.FullName()] {
		if err := m.memberSchema(defs, ref, d, u, member{name: "Unknown" + name}); err != nil {
			return err
		}
		defs.set(name, describe(newObj(), text).set("oneOf", []any{refTo("Known" + name), refTo("Unknown" + name)}))
		all = "Known" + name
		text = u.text(all, "*")
	}
	s := describe(newObj(), text).set("oneOf", refs)
	if d == openAPIDialect && u.message == nil {
		s.set("discriminator", newObj().set("propertyName", u.tagName).set("mapping", mapping))
	}
	defs.set(all, s)
	return nil
}

func (m *model) memberSchema(defs *obj, ref refFunc, d dialect, u *union, mb member) error {
	tag, data := unknownSchema(d, u), newObj()
	if mb.md != nil {
		tag = newObj().set("type", "string").set("const", mb.kind)
		data.set("$ref", ref(mb.md))
	}
	s := newObj().set("type", "object").set("required", []any{"kind"}).set("properties", newObj().set("kind", tag))
	if u.tag != nil {
		isMessage := u.message != nil && mb.kind == "message"
		var err error
		s, err = m.objectSchema(ref, u.md, u.fields(mb), func(fd protoreflect.FieldDescriptor) (string, any) {
			switch {
			case fd == u.message:
				return fd.JSONName(), isMessage
			case isMessage && (fd == u.tag || fd == u.data):
				return fd.JSONName(), false
			case fd == u.tag:
				return fd.JSONName(), tag
			case fd == u.data:
				return u.key, data
			}
			return fd.JSONName(), nil
		})
		if err != nil {
			return err
		}
	}
	defs.set(mb.name, s.set("title", mb.name).set("description", u.text(mb.name, mb.kind)))
	return nil
}

type namedRef struct {
	protoreflect.MessageDescriptor
	name string
}

func (n namedRef) Name() protoreflect.Name { return protoreflect.Name(n.name) }

func (n namedRef) FullName() protoreflect.FullName {
	return protoreflect.FullName(string(n.MessageDescriptor.ParentFile().Package()) + "." + n.name)
}
