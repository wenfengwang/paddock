// SPDX-License-Identifier: AGPL-3.0-only

// Package configmerge works with configs by the paths of what they set: a field by its name, such as model, and an entry of
// a list by the list's and its own, such as mcpServers.github.
package configmerge

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// entry is one of a list's: in a session's own config the full or the enabled-only one that it holds.
func entry(v protoreflect.Value) protoreflect.Message {
	m := v.Message()
	if of := m.Descriptor().Oneofs(); of.Len() > 0 && !of.Get(0).IsSynthetic() && m.WhichOneof(of.Get(0)) != nil {
		return m.Get(m.WhichOneof(of.Get(0))).Message()
	}
	return m
}

func name(v protoreflect.Value) string {
	named, _ := entry(v).Interface().(interface{ GetName() string })
	if named == nil {
		return ""
	}
	return named.GetName()
}

func entries(m protoreflect.Message, f protoreflect.FieldDescriptor) []protoreflect.Value {
	out := make([]protoreflect.Value, m.Get(f).List().Len())
	for i := range out {
		out[i] = m.Get(f).List().Get(i)
	}
	return out
}

func set(m protoreflect.Message, f protoreflect.FieldDescriptor, list []protoreflect.Value) {
	m.Clear(f)
	for _, e := range list {
		m.Mutable(f).List().Append(e)
	}
}

// Paths are what a config sets, in order. Each entry of a list needs a name of its own.
func Paths(c proto.Message) ([]string, error) {
	var out []string
	var err error
	m := c.ProtoReflect()
	m.Range(func(f protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if !f.IsList() {
			out = append(out, f.JSONName())
			return true
		}
		for _, e := range entries(m, f) {
			path := f.JSONName() + "." + name(e)
			switch {
			case name(e) == "":
				err = fmt.Errorf("%s: an entry has no name", f.JSONName())
			case slices.Contains(out, path):
				err = fmt.Errorf("%s: two entries are named %q", f.JSONName(), name(e))
			}
			out = append(out, path)
		}
		return err == nil
	})
	slices.Sort(out)
	return out, err
}

// field is what a path names, and the entry of it. A path that names nothing has none.
func field(m protoreflect.Message, path string) (protoreflect.FieldDescriptor, string) {
	list, name, _ := strings.Cut(path, ".")
	f := m.Descriptor().Fields().ByJSONName(list)
	if f == nil || f.IsList() != (name != "") {
		return nil, ""
	}
	return f, name
}

// Entry is the entry of a list at a path, or nil.
func Entry(c proto.Message, path string) proto.Message {
	m := c.ProtoReflect()
	if f, of := field(m, path); of != "" {
		for _, e := range entries(m, f) {
			if name(e) == of {
				return entry(e).Interface()
			}
		}
	}
	return nil
}

// At is what a config has at a path: an entry of a list, or a field's message or text. It is nil for nothing.
func At(c proto.Message, path string) any {
	m := c.ProtoReflect()
	switch f, of := field(m, path); {
	case of != "":
		if e := Entry(c, path); e != nil {
			return e
		}
	case f == nil || f.IsMap() || !m.Has(f):
	case f.Message() != nil:
		return m.Get(f).Message().Interface()
	default:
		return m.Get(f).String()
	}
	return nil
}

// Differ are the paths at which one config has something else than the other.
func Differ(a, b *corev1.Config) []string {
	in, _ := Paths(a)
	or, _ := Paths(b)
	return slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(slices.Concat(in, or)))), func(path string) bool {
		x, y := &corev1.Config{}, &corev1.Config{}
		Take(x, a, path)
		Take(y, b, path)
		return proto.Equal(x, y)
	})
}

// Take gives c what from has at the paths, and nothing where from has nothing.
func Take[C proto.Message](c, from C, paths ...string) {
	to, m := c.ProtoReflect(), proto.Clone(from).ProtoReflect()
	for _, path := range paths {
		f, of := field(to, path)
		switch {
		case f == nil:
		case of != "":
			other := func(e protoreflect.Value) bool { return name(e) != of }
			kept := slices.DeleteFunc(entries(to, f), func(e protoreflect.Value) bool { return !other(e) })
			set(to, f, inOrder(append(kept, slices.DeleteFunc(entries(m, f), other)...)))
		case m.Has(f):
			to.Set(f, m.Get(f))
		default:
			to.Clear(f)
		}
	}
}

// WithoutFiles is a config that names its skills without their files.
func WithoutFiles[C proto.Message](c C) C {
	out := proto.Clone(c).ProtoReflect()
	for _, e := range entries(out, out.Descriptor().Fields().ByName("skills")) {
		if skill, full := entry(e).Interface().(*corev1.SkillConfig); full {
			skill.Files = nil
		}
	}
	return out.Interface().(C)
}

func inOrder(list []protoreflect.Value) []protoreflect.Value {
	slices.SortStableFunc(list, func(a, b protoreflect.Value) int { return cmp.Compare(name(a), name(b)) })
	return list
}

// Merge is a config with a session's own on top: a field replaces the one below, a variable of env and an entry of a list
// the one of its name. An enabled-only entry switches the entry below, and does nothing without one. What is below may be
// a session's own config too, which has its entries by name and keeps such an entry.
func Merge[C *corev1.Config | *corev1.LayerConfig](below C, own *corev1.LayerConfig) C {
	out := proto.Clone(any(below).(proto.Message)).ProtoReflect()
	own = proto.Clone(own).(*corev1.LayerConfig)
	own.ProtoReflect().Range(func(from protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		f := out.Descriptor().Fields().ByName(from.Name())
		switch {
		case f.IsMap():
			v.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool { out.Mutable(f).Map().Set(k, v); return true })
		case f.IsList():
			list := entries(out, f)
			for _, e := range entries(own.ProtoReflect(), from) {
				list = lay(list, e, from.Message() == f.Message())
			}
			if _, layer := any(below).(*corev1.LayerConfig); layer {
				inOrder(list)
			}
			set(out, f, list)
		default:
			out.Set(f, v)
		}
		return true
	})
	return out.Interface().(C)
}

func lay(list []protoreflect.Value, e protoreflect.Value, alike bool) []protoreflect.Value {
	only, switches := entry(e).Interface().(*corev1.EnabledOnlyEntry)
	i := slices.IndexFunc(list, func(below protoreflect.Value) bool { return name(below) == name(e) })
	if !alike {
		e = protoreflect.ValueOfMessage(entry(e))
	}
	switch {
	case switches && i >= 0:
		below := entry(list[i])
		below.Set(below.Descriptor().Fields().ByName("enabled"), protoreflect.ValueOfBool(only.Enabled))
	case i >= 0:
		list[i] = e
	case alike || !switches:
		list = append(list, e)
	}
	return list
}
