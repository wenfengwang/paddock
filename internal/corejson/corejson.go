// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"
)

const timeLayout = "2006-01-02T15:04:05.000Z"

func FormatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

func ParseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("corejson: time %q: %w", s, err)
	}
	return t, nil
}

const (
	corePackage   = "paddock.core.v1"
	publicPackage = "paddock.public.v1"
	valueName     = "google.protobuf.Value"
	eventDataName = corePackage + ".EventData"
	messageName   = corePackage + ".Message"
)

func omitUnset(fd protoreflect.FieldDescriptor) bool {
	return proto.GetExtension(fd.Options(), optionspb.E_OmitUnset).(bool)
}

func untagged(md protoreflect.MessageDescriptor) bool {
	return proto.GetExtension(md.Options(), optionspb.E_Untagged).(bool)
}

func unionTag(md protoreflect.MessageDescriptor) string {
	return proto.GetExtension(md.Options(), optionspb.E_UnionTag).(string)
}

// bare says that a message is written as the value of its one field.
func bare(md protoreflect.MessageDescriptor) bool {
	return proto.GetExtension(md.Options(), optionspb.E_Scalar).(bool) ||
		md.Fields().Len() == 1 && md.Fields().Get(0).Name() == "values"
}

func isEventData(fd protoreflect.FieldDescriptor) bool {
	return fd.Message() != nil && fd.Message().FullName() == eventDataName
}

func isTime(fd protoreflect.FieldDescriptor) bool {
	return fd.Kind() == protoreflect.StringKind && fd.ParentFile().Package() == corePackage && strings.HasSuffix(string(fd.Name()), "_at")
}

func nullable(fd protoreflect.FieldDescriptor) bool {
	return !omitUnset(fd) && (fd.HasOptionalKeyword() || fd.Message() != nil && fd.Message().FullName() == valueName && !fd.IsList() && !fd.IsMap())
}

func inUnion(fd protoreflect.FieldDescriptor) bool {
	return fd.ContainingOneof() != nil && !fd.ContainingOneof().IsSynthetic()
}

// unionOf gives the union of a message, nil for one that has none. The set case is written alone, the fields of a message's
// content beside its id, and every other case under the union's name beside the kind that names it.
func unionOf(md protoreflect.MessageDescriptor) protoreflect.OneofDescriptor {
	if all := md.Oneofs(); all.Len() > 0 && !all.Get(0).IsSynthetic() {
		return all.Get(0)
	}
	return nil
}

func alone(md protoreflect.MessageDescriptor) bool {
	return md.FullName() == eventDataName || untagged(md) || unionTag(md) != ""
}

func kindsOf(fd protoreflect.FieldDescriptor) []string {
	if fd.Parent().FullName() == eventDataName {
		return []string{caseType(fd)}
	}
	if kinds := proto.GetExtension(fd.Options(), optionspb.E_Kinds).(string); kinds != "" {
		return strings.Split(kinds, "|")
	}
	return []string{fd.JSONName()}
}

func caseOf(union protoreflect.OneofDescriptor, kind string) protoreflect.FieldDescriptor {
	for i := range union.Fields().Len() {
		if fd := union.Fields().Get(i); slices.Contains(kindsOf(fd), kind) {
			return fd
		}
	}
	return nil
}

func caseType(fd protoreflect.FieldDescriptor) string {
	if strings.Contains(fd.JSONName(), ".") {
		return fd.JSONName()
	}
	return strings.Replace(string(fd.Name()), "_", ".", 2)
}

func EventData(data proto.Message) *corev1.EventData {
	out := &corev1.EventData{}
	m := out.ProtoReflect()
	cases := m.Descriptor().Fields()
	for i := range cases.Len() {
		if cases.Get(i).Message() == data.ProtoReflect().Descriptor() {
			m.Set(cases.Get(i), protoreflect.ValueOfMessage(data.ProtoReflect()))
		}
	}
	return out
}

func EventType(d *corev1.EventData) string {
	m := d.ProtoReflect()
	if fd := m.WhichOneof(unionOf(m.Descriptor())); fd != nil {
		return caseType(fd)
	}
	return ""
}

func Marshal(m proto.Message) ([]byte, error) {
	e := &encoder{}
	e.plain = json.NewEncoder(&e.buf)
	e.plain.SetEscapeHTML(false)
	if err := e.message(m.ProtoReflect()); err != nil {
		return nil, fmt.Errorf("corejson: %w", err)
	}
	return e.buf.Bytes(), nil
}

type encoder struct {
	buf   bytes.Buffer
	plain *json.Encoder
}

func (e *encoder) any(v any) error {
	err := e.plain.Encode(v)
	e.buf.Truncate(max(0, e.buf.Len()-1))
	return err
}

// next begins another value of an array or an object.
func (e *encoder) next() {
	if last := e.buf.Bytes()[e.buf.Len()-1]; last != '[' && last != '{' {
		e.buf.WriteByte(',')
	}
}

func (e *encoder) key(name string) {
	e.next()
	_ = e.any(name)
	e.buf.WriteByte(':')
}

func (e *encoder) message(m protoreflect.Message) error {
	md := m.Descriptor()
	switch v := m.Interface().(type) {
	case *structpb.Value:
		return e.any(v.AsInterface())
	case *structpb.Struct:
		return e.any(v.AsMap())
	}
	if bare(md) {
		return e.field(m, md.Fields().Get(0))
	}
	if union := unionOf(md); union != nil {
		set := m.WhichOneof(union)
		switch {
		case set == nil:
			return fmt.Errorf("%s has no case set", md.FullName())
		case alone(md):
			return e.message(m.Get(set).Message())
		case !slices.Contains(kindsOf(set), m.Get(md.Fields().ByName("kind")).String()):
			return fmt.Errorf("%s of the kind %q has %s", md.FullName(), m.Get(md.Fields().ByName("kind")), set.Name())
		}
	}
	e.buf.WriteByte('{')
	if err := e.fields(m); err != nil {
		return err
	}
	e.buf.WriteByte('}')
	return nil
}

func (e *encoder) fields(m protoreflect.Message) error {
	md := m.Descriptor()
	nulls := md.Fields().ByName("nulls")
	for i := range md.Fields().Len() {
		fd := md.Fields().Get(i)
		var err error
		switch {
		case fd == nulls, (omitUnset(fd) || inUnion(fd)) && !m.Has(fd),
			nulls != nil && nullable(fd) && !m.Has(fd) && !lists(m.Get(nulls).List(), fd.JSONName()):
		case inUnion(fd) && md.FullName() == messageName:
			err = e.fields(m.Get(fd).Message())
		case inUnion(fd):
			e.key(string(fd.ContainingOneof().Name()))
			err = e.field(m, fd)
		case isEventData(fd) && EventType(m.Get(fd).Message().Interface().(*corev1.EventData)) != m.Get(md.Fields().ByName("type")).String():
			err = fmt.Errorf("the type %q does not match its data", m.Get(md.Fields().ByName("type")))
		default:
			e.key(fd.JSONName())
			err = e.field(m, fd)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func lists(names protoreflect.List, name string) bool {
	for i := range names.Len() {
		if names.Get(i).String() == name {
			return true
		}
	}
	return false
}

func (e *encoder) field(m protoreflect.Message, fd protoreflect.FieldDescriptor) error {
	v := m.Get(fd)
	switch {
	case fd.IsList():
		e.buf.WriteByte('[')
		for i := range v.List().Len() {
			e.next()
			if err := e.single(fd, v.List().Get(i)); err != nil {
				return err
			}
		}
		e.buf.WriteByte(']')
		return nil
	case fd.IsMap():
		values := map[string]protoreflect.Value{}
		v.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
			values[k.String()] = v
			return true
		})
		e.buf.WriteByte('{')
		for _, k := range slices.Sorted(maps.Keys(values)) {
			e.key(k)
			if err := e.single(fd.MapValue(), values[k]); err != nil {
				return err
			}
		}
		e.buf.WriteByte('}')
		return nil
	case nullable(fd) && !m.Has(fd):
		return e.any(nil)
	}
	return e.single(fd, v)
}

func (e *encoder) single(fd protoreflect.FieldDescriptor, v protoreflect.Value) error {
	if fd.Message() != nil {
		return e.message(v.Message())
	}
	if isTime(fd) {
		if err := checkTime(v.String()); err != nil {
			return fmt.Errorf("%s: %w", fd.FullName(), err)
		}
	}
	return e.any(v.Interface())
}

func checkTime(s string) error {
	t, err := ParseTime(s)
	if err == nil && FormatTime(t) != s {
		err = fmt.Errorf("the time %q is not in the log's form", s)
	}
	return err
}

func Unmarshal(b []byte, m proto.Message) error {
	proto.Reset(m)
	return decoder{}.message(b, m.ProtoReflect(), "")
}

func UnmarshalStored(b []byte, m proto.Message) error {
	proto.Reset(m)
	return decoder{stored: true}.message(b, m.ProtoReflect(), "")
}

func UnmarshalEventData(eventType string, b []byte) (*corev1.EventData, error) {
	d := &corev1.EventData{}
	if err := (decoder{}).message(b, d.ProtoReflect(), eventType); err != nil {
		return nil, err
	}
	return d, nil
}

type FieldError struct {
	Path    string
	Problem string
}

func (e *FieldError) Error() string {
	if e.Path == "" {
		return "corejson: the value " + e.Problem
	}
	return "corejson: " + e.Path + " " + e.Problem
}

func within(key string, err error) error {
	var fe *FieldError
	if !errors.As(err, &fe) {
		return err
	}
	if fe.Path != "" {
		key += "." + fe.Path
	}
	return &FieldError{Path: key, Problem: fe.Problem}
}

func isNull(b []byte) bool {
	return bytes.Equal(bytes.TrimSpace(b), []byte("null"))
}

func word(obj map[string]json.RawMessage, key string) (string, error) {
	var s string
	if err := json.Unmarshal(obj[key], &s); err != nil {
		return "", &FieldError{Path: key, Problem: "wants a string"}
	}
	return s, nil
}

type decoder struct{ stored bool }

func (d decoder) message(b []byte, m protoreflect.Message, eventType string) error {
	md := m.Descriptor()
	switch v := m.Interface().(type) {
	case *structpb.Value, *structpb.Struct:
		if err := protojson.Unmarshal(b, v); err != nil {
			return &FieldError{Problem: "is not valid JSON"}
		}
		return nil
	}
	if bare(md) {
		return d.field(m, md.Fields().Get(0), b)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
		return &FieldError{Problem: "wants an object"}
	}
	if name := missing(md, obj); name != "" {
		return &FieldError{Path: name, Problem: "is required"}
	}
	union, beside := unionOf(md), protoreflect.Name("")
	var set protoreflect.FieldDescriptor
	if union != nil {
		if beside = union.Name(); alone(md) || md.FullName() == messageName || obj[string(beside)] != nil {
			var err error
			if set, err = d.caseIn(union, obj, eventType); err != nil {
				return err
			}
		}
		switch {
		case alone(md):
			return d.message(b, m.Mutable(set).Message(), "")
		case md.FullName() == messageName:
			m.Mutable(set)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		to, fd := m, md.Fields().ByJSONName(k)
		switch {
		case union == nil || fd != nil && !inUnion(fd):
		case md.FullName() == messageName:
			to = m.Mutable(set).Message()
			fd = to.Descriptor().Fields().ByJSONName(k)
		case k == string(beside):
			fd = set
		default:
			fd = nil
		}
		nulls := md.Fields().ByName("nulls")
		if fd == nil && d.stored {
			continue
		}
		if fd == nil || fd == nulls {
			return &FieldError{Path: k, Problem: "is not a field of this object"}
		}
		var err error
		switch {
		case nulls != nil && nullable(fd) && isNull(obj[k]):
			m.Mutable(nulls).List().Append(protoreflect.ValueOfString(k))
		case isEventData(fd):
			var typ string
			if typ, err = word(obj, "type"); err != nil {
				return err
			}
			err = d.message(obj[k], to.Mutable(fd).Message(), typ)
		default:
			err = d.field(to, fd, obj[k])
		}
		if err != nil {
			return within(k, err)
		}
	}
	return nil
}

// missing names a field that the object has to have and has not: an event's data, or what a request has to give. A list
// that is left out is empty.
func missing(md protoreflect.MessageDescriptor, obj map[string]json.RawMessage) string {
	request := md.ParentFile().Package() == publicPackage
	for i := range md.Fields().Len() {
		fd := md.Fields().Get(i)
		needed := isEventData(fd) && !omitUnset(fd) || request && !fd.IsList() && proto.GetExtension(fd.Options(), optionspb.E_Required).(bool)
		if needed && obj[fd.JSONName()] == nil {
			return fd.JSONName()
		}
	}
	return ""
}

// caseIn finds the case of a union that an object is.
func (d decoder) caseIn(union protoreflect.OneofDescriptor, obj map[string]json.RawMessage, eventType string) (protoreflect.FieldDescriptor, error) {
	md := union.Parent().(protoreflect.MessageDescriptor)
	if untagged(md) {
		first, last := union.Fields().Get(0), union.Fields().Get(union.Fields().Len()-1)
		for k := range obj {
			if last.Message().Fields().ByJSONName(k) == nil && (!d.stored || first.Message().Fields().ByJSONName(k) != nil) {
				return first, nil
			}
		}
		return last, nil
	}
	if md.FullName() == eventDataName {
		if fd := caseOf(union, eventType); fd != nil {
			return fd, nil
		}
		return nil, &FieldError{Problem: fmt.Sprintf("is data of the unknown event type %q", eventType)}
	}
	kind, err := word(obj, "kind")
	if err != nil {
		return nil, err
	}
	if fd := caseOf(union, kind); fd != nil {
		return fd, nil
	}
	return nil, &FieldError{Path: "kind", Problem: fmt.Sprintf("%q is not a known kind", kind)}
}

func (d decoder) field(m protoreflect.Message, fd protoreflect.FieldDescriptor, b []byte) error {
	if isNull(b) {
		if fd.IsList() || fd.IsMap() || !nullable(fd) {
			return &FieldError{Problem: "cannot be null"}
		}
		return nil
	}
	switch {
	case fd.IsList():
		var items []json.RawMessage
		if err := json.Unmarshal(b, &items); err != nil {
			return &FieldError{Problem: "wants an array"}
		}
		l := m.Mutable(fd).List()
		for i, item := range items {
			v, err := d.single(fd, item, l.NewElement)
			if err != nil {
				return within(strconv.Itoa(i), err)
			}
			l.Append(v)
		}
		return nil
	case fd.IsMap():
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(b, &obj); err != nil {
			return &FieldError{Problem: "wants an object"}
		}
		mp := m.Mutable(fd).Map()
		for k, item := range obj {
			v, err := d.single(fd.MapValue(), item, mp.NewValue)
			if err != nil {
				return within(k, err)
			}
			mp.Set(protoreflect.ValueOfString(k).MapKey(), v)
		}
		return nil
	}
	v, err := d.single(fd, b, func() protoreflect.Value { return m.NewField(fd) })
	if err == nil {
		m.Set(fd, v)
	}
	return err
}

func (d decoder) single(fd protoreflect.FieldDescriptor, b []byte, newMessage func() protoreflect.Value) (v protoreflect.Value, err error) {
	switch fd.Kind() {
	case protoreflect.MessageKind:
		v = newMessage()
		return v, d.message(b, v.Message(), "")
	case protoreflect.StringKind:
		if v, err = decodePlain(b, "a string", protoreflect.ValueOfString); err == nil && isTime(fd) && checkTime(v.String()) != nil {
			err = &FieldError{Problem: "is not a time in the log's form"}
		}
		return v, err
	case protoreflect.BoolKind:
		return decodePlain(b, "a boolean", protoreflect.ValueOfBool)
	case protoreflect.Int32Kind:
		return decodePlain(b, "an integer", protoreflect.ValueOfInt32)
	case protoreflect.Int64Kind:
		return decodePlain(b, "an integer", protoreflect.ValueOfInt64)
	case protoreflect.DoubleKind:
		return decodePlain(b, "a number", protoreflect.ValueOfFloat64)
	case protoreflect.BytesKind:
		if b[0] == '"' {
			return decodePlain(b, "base64 text", protoreflect.ValueOfBytes)
		}
		return v, &FieldError{Problem: "wants base64 text"}
	}
	return v, fmt.Errorf("corejson: %s: kind %s has no JSON form", fd.FullName(), fd.Kind())
}

func decodePlain[T any](b []byte, kind string, value func(T) protoreflect.Value) (protoreflect.Value, error) {
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return protoreflect.Value{}, &FieldError{Problem: "wants " + kind}
	}
	return value(v), nil
}
