// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

const (
	corePackage   = "paddock.core.v1"
	publicPackage = "paddock.public.v1"

	structName   = "google.protobuf.Struct"
	valueName    = "google.protobuf.Value"
	emptyName    = "google.protobuf.Empty"
	httpBodyName = "google.api.HttpBody"

	eventName     = corePackage + ".Event"
	eventDataName = corePackage + ".EventData"
	messageName   = corePackage + ".Message"
)

var options = map[protoreflect.FullName]map[protoreflect.Name]protoreflect.Value{}

func flag(d protoreflect.Descriptor, name protoreflect.Name) bool {
	v, ok := options[d.FullName()][name]
	return ok && v.Bool()
}

func option(d protoreflect.Descriptor, name protoreflect.Name) string {
	if v, ok := options[d.FullName()][name]; ok {
		return v.String()
	}
	return ""
}

func values(fd protoreflect.FieldDescriptor) []string {
	if all := option(fd, "values"); all != "" {
		return strings.Split(all, "|")
	}
	return nil
}

const timePattern = `^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}Z$`

type model struct {
	files       *protoregistry.Files
	ops         []*operation
	services    []protoreflect.ServiceDescriptor
	components  []protoreflect.MessageDescriptor
	component   map[protoreflect.FullName]bool
	requestOnly map[protoreflect.FullName]bool
	events      []eventCase
}

type eventCase struct {
	field protoreflect.FieldDescriptor
	typ   string
}

func newModel(protos []*descriptorpb.FileDescriptorProto) (*model, error) {
	files, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: protos})
	if err != nil {
		return nil, fmt.Errorf("descriptors: %w", err)
	}
	m := &model{files: files, component: map[protoreflect.FullName]bool{}}
	if err := m.loadOptions(); err != nil {
		return nil, err
	}
	if err := m.loadEvents(); err != nil {
		return nil, err
	}
	if err := m.loadOperations(); err != nil {
		return nil, err
	}
	if err := m.loadComponents(); err != nil {
		return nil, err
	}
	m.loadDirections()
	return m, nil
}

func (m *model) loadOptions() error {
	types := dynamicpb.NewTypes(m.files)
	var err error
	read := func(d protoreflect.Descriptor) {
		opts := d.Options()
		if err != nil || !opts.ProtoReflect().IsValid() {
			return
		}
		b, e := proto.Marshal(opts)
		parsed := opts.ProtoReflect().New()
		if e == nil {
			e = proto.UnmarshalOptions{Resolver: types}.Unmarshal(b, parsed.Interface())
		}
		if e != nil {
			err = fmt.Errorf("the options of %s: %w", d.FullName(), e)
			return
		}
		said := map[protoreflect.Name]protoreflect.Value{}
		parsed.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			said[fd.Name()] = v
			return true
		})
		options[d.FullName()] = said
	}
	var walk func(protoreflect.MessageDescriptors)
	walk = func(mds protoreflect.MessageDescriptors) {
		for _, md := range each(mds) {
			read(md)
			for _, fd := range each(md.Fields()) {
				read(fd)
			}
			walk(md.Messages())
		}
	}
	m.files.RangeFiles(func(f protoreflect.FileDescriptor) bool {
		walk(f.Messages())
		for _, sd := range each(f.Services()) {
			for _, md := range each(sd.Methods()) {
				read(md)
			}
		}
		return err == nil
	})
	return err
}

func (m *model) message(name protoreflect.FullName) protoreflect.MessageDescriptor {
	d, err := m.files.FindDescriptorByName(name)
	if err != nil {
		return nil
	}
	md, _ := d.(protoreflect.MessageDescriptor)
	return md
}

func eventType(caseName protoreflect.Name, jsonName string) (string, error) {
	if strings.Contains(jsonName, ".") {
		if strings.ReplaceAll(jsonName, ".", "_") != string(caseName) {
			return "", fmt.Errorf("event type %q does not match case %s", jsonName, caseName)
		}
		return jsonName, nil
	}
	n := 2
	if strings.HasPrefix(string(caseName), "message_") {
		n = 1
	}
	return strings.Replace(string(caseName), "_", ".", n), nil
}

func (m *model) loadEvents() error {
	md := m.message(eventDataName)
	if md == nil {
		return fmt.Errorf("no %s", eventDataName)
	}
	for _, fd := range casesOf(md) {
		typ, err := eventType(fd.Name(), fd.JSONName())
		if err != nil {
			return err
		}
		m.events = append(m.events, eventCase{field: fd, typ: typ})
	}
	return nil
}

func isWrapper(md protoreflect.MessageDescriptor) bool {
	if pkg := md.ParentFile().Package(); pkg != corePackage && pkg != publicPackage {
		return false
	}
	name := string(md.Name())
	if !strings.HasSuffix(name, "List") && !strings.HasSuffix(name, "Map") {
		return false
	}
	return md.Fields().Len() == 1 && md.Fields().Get(0).Name() == "values"
}

func nullsOf(md protoreflect.MessageDescriptor) protoreflect.FieldDescriptor {
	if pkg := md.ParentFile().Package(); pkg != corePackage && pkg != publicPackage {
		return nil
	}
	fd := md.Fields().ByName("nulls")
	if fd == nil || !fd.IsList() || fd.Kind() != protoreflect.StringKind {
		return nil
	}
	return fd
}

func each[T any](l interface {
	Len() int
	Get(int) T
}) []T {
	out := make([]T, l.Len())
	for i := range out {
		out[i] = l.Get(i)
	}
	return out
}

func inOneof(fd protoreflect.FieldDescriptor) bool {
	return fd.ContainingOneof() != nil && !fd.ContainingOneof().IsSynthetic()
}

func casesOf(md protoreflect.MessageDescriptor) []protoreflect.FieldDescriptor {
	return slices.DeleteFunc(each(md.Fields()), func(fd protoreflect.FieldDescriptor) bool { return !inOneof(fd) })
}

func isEventData(fd protoreflect.FieldDescriptor) bool {
	return fd != nil && fd.Kind() == protoreflect.MessageKind && fd.Message().FullName() == eventDataName
}

func (m *model) isFrame(md protoreflect.MessageDescriptor) bool {
	return len(casesOf(md)) > 0 && md.FullName() != eventDataName && !flag(md, "untagged") && m.unionOf(md) == nil
}

func unrouted(f protoreflect.FileDescriptor) bool {
	return f.Package() == publicPackage && f.Services().Len() == 0
}

func isInput(md protoreflect.MessageDescriptor) bool {
	name := string(md.Name())
	return strings.HasSuffix(name, "Request") || strings.HasSuffix(name, "Input") || strings.HasSuffix(name, "Patch")
}

func isTag(fd protoreflect.FieldDescriptor) bool {
	return fd.Name() == "kind" && len(values(fd)) == 1
}

type union struct {
	md                 protoreflect.MessageDescriptor
	tag, data, message protoreflect.FieldDescriptor
	tagName, key       string
	members            []member
}

type member struct {
	name, kind string
	md         protoreflect.MessageDescriptor
}

func (m *model) unionOf(md protoreflect.MessageDescriptor) *union {
	u := &union{md: md, tag: md.Fields().ByName("kind"), data: md.Fields().ByName("data"), tagName: "kind", key: "data"}
	name := string(md.Name())
	if isEventData(u.data) {
		u.tag, u.tagName, u.message = md.Fields().ByName("type"), "type", md.Fields().ByName("message")
		for _, ev := range m.events {
			if types := values(u.tag); types == nil || slices.Contains(types, ev.typ) {
				data := ev.field.Message()
				u.members = append(u.members, member{strings.TrimSuffix(string(data.Name()), "Data") + name, ev.typ, data})
			}
		}
		return u
	}
	cases := casesOf(md)
	if len(cases) == 0 || u.tag == nil && option(md, "union_tag") == "" {
		return nil
	}
	if u.data = cases[0]; md.FullName() == messageName {
		u.key = ""
	} else {
		u.key = string(cases[0].ContainingOneof().Name())
	}
	if u.tag == nil {
		for _, fd := range cases {
			u.members = append(u.members, member{string(fd.Message().Name()), option(fd.Message().Fields().ByName("kind"), "values"), fd.Message()})
		}
		return u
	}
	for _, kind := range values(u.tag) {
		for _, fd := range cases {
			if slices.Contains(strings.Split(option(fd, "kinds"), "|"), kind) || string(fd.Name()) == strings.ReplaceAll(kind, "-", "_") {
				u.members = append(u.members, member{camel(kind) + name, kind, fd.Message()})
			}
		}
	}
	return u
}

func (u *union) fields(members ...member) (out []protoreflect.FieldDescriptor) {
	for _, fd := range each(u.md.Fields()) {
		switch {
		case fd != u.data && inOneof(fd):
		case fd != u.data || u.key != "":
			out = append(out, fd)
		default:
			for _, mb := range members {
				if mb.md != nil {
					out = append(out, each(mb.md.Fields())...)
				}
			}
		}
	}
	return out
}

func (u *union) kindsWith(field protoreflect.Name) (kinds []string) {
	for _, mb := range u.members {
		if mb.md.Fields().ByName(field) != nil {
			kinds = append(kinds, mb.kind)
		}
	}
	return kinds
}

func (u *union) text(name, kind string) string {
	noun, article, lower := string(u.md.Name()), "a", u.key == "" || isEventData(u.data)
	if lower {
		noun = strings.ToLower(noun)
	}
	if noun == "event" || noun == "item" {
		article = "an"
	}
	switch {
	case kind == "":
		return fmt.Sprintf("%s is %s %s of a %s this version does not know.", name, article, noun, u.tagName)
	case kind == "*":
		return fmt.Sprintf("%s is %s %s of a %s this version knows.", name, article, noun, u.tagName)
	case lower:
		return fmt.Sprintf("%s is a %s %s.", name, kind, noun)
	}
	return fmt.Sprintf("%s is the %s kind of %s.", name, kind, noun)
}

func (m *model) special(md protoreflect.MessageDescriptor) bool {
	switch md.FullName() {
	case structName, valueName, emptyName, httpBodyName, eventDataName:
		return true
	}
	content := func(fd protoreflect.FieldDescriptor) bool { return fd.Message() == md }
	return isWrapper(md) || m.isFrame(md) || valueOrNull(md) != nil || slices.ContainsFunc(casesOf(m.message(messageName)), content)
}

// valueOrNull is the field of a scalar message that may be null. Such a message is no type of its own: it is
// written as its value or null.
func valueOrNull(md protoreflect.MessageDescriptor) protoreflect.FieldDescriptor {
	if flag(md, "scalar") && md.Fields().Get(0).HasOptionalKeyword() {
		return md.Fields().Get(0)
	}
	return nil
}

func (m *model) loadComponents() error {
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if md == nil || m.component[md.FullName()] {
			return
		}
		if !m.special(md) {
			m.component[md.FullName()] = true
			m.components = append(m.components, md)
		}
		if md.FullName() == structName || md.FullName() == valueName || md.FullName() == httpBodyName {
			return
		}
		for _, fd := range each(md.Fields()) {
			if fd.IsMap() {
				fd = fd.MapValue()
			}
			if fd.Kind() == protoreflect.MessageKind {
				walk(fd.Message())
			}
		}
	}
	walk(m.message(publicPackage + ".ErrorResponse"))
	m.files.RangeFilesByPackage(publicPackage, func(f protoreflect.FileDescriptor) bool {
		if unrouted(f) {
			for _, md := range each(f.Messages()) {
				walk(md)
			}
		}
		return true
	})
	for _, op := range m.ops {
		for _, md := range op.messages() {
			walk(md)
		}
	}
	slices.SortFunc(m.components, func(a, b protoreflect.MessageDescriptor) int {
		return strings.Compare(string(a.Name()), string(b.Name()))
	})
	for i := 1; i < len(m.components); i++ {
		if m.components[i].Name() == m.components[i-1].Name() {
			return fmt.Errorf("two components named %s", m.components[i].Name())
		}
	}
	return nil
}

func reach(roots []protoreflect.MessageDescriptor) map[protoreflect.FullName]bool {
	out := map[protoreflect.FullName]bool{}
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if md == nil || out[md.FullName()] {
			return
		}
		out[md.FullName()] = true
		for _, fd := range each(md.Fields()) {
			if fd.IsMap() {
				fd = fd.MapValue()
			}
			if fd.Kind() == protoreflect.MessageKind {
				walk(fd.Message())
			}
		}
	}
	for _, md := range roots {
		walk(md)
	}
	return out
}

func (m *model) loadDirections() {
	var requests, responses []protoreflect.MessageDescriptor
	m.files.RangeFilesByPackage(corePackage, func(f protoreflect.FileDescriptor) bool {
		responses = append(responses, each(f.Messages())...)
		return true
	})
	responses = append(responses, m.message(publicPackage+".ErrorResponse"))
	routed := map[protoreflect.FullName]bool{}
	for _, op := range m.ops {
		requests = append(requests, op.requestMessages()...)
		responses = append(responses, op.responseMessages()...)
		for _, md := range append(op.requestMessages(), op.responseMessages()...) {
			for name := range reach([]protoreflect.MessageDescriptor{md}) {
				routed[name] = true
			}
		}
	}
	m.files.RangeFilesByPackage(publicPackage, func(f protoreflect.FileDescriptor) bool {
		if !unrouted(f) {
			return true
		}
		for _, md := range each(f.Messages()) {
			switch {
			case routed[md.FullName()]:
			case isInput(md):
				requests = append(requests, md)
			default:
				responses = append(responses, md)
			}
		}
		return true
	})
	written := reach(responses)
	m.requestOnly = map[protoreflect.FullName]bool{}
	for name := range reach(requests) {
		if !written[name] {
			m.requestOnly[name] = true
		}
	}
}

func comment(d protoreflect.Descriptor) string {
	loc := d.ParentFile().SourceLocations().ByDescriptor(d)
	var parts []string
	for _, c := range []string{loc.LeadingComments, loc.TrailingComments} {
		var lines []string
		for _, l := range strings.Split(c, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) > 0 {
			parts = append(parts, strings.Join(lines, " "))
		}
	}
	return strings.Join(parts, " ")
}

func nullable(fd protoreflect.FieldDescriptor) bool {
	if flag(fd, "omit_unset") {
		return false
	}
	return fd.HasOptionalKeyword() || (fd.Kind() == protoreflect.MessageKind && fd.Message().FullName() == valueName)
}

func isTime(fd protoreflect.FieldDescriptor) bool {
	return fd.Kind() == protoreflect.StringKind && strings.HasSuffix(string(fd.Name()), "_at")
}

func camel(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' {
			up = true
			continue
		}
		if up {
			b.WriteString(strings.ToUpper(string(r)))
			up = false
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
