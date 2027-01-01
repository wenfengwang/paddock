// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

type schemaDef struct {
	Required   []string                   `json:"required"`
	Properties map[string]json.RawMessage `json:"properties"`
}

type constProp struct {
	Const string `json:"const"`
	Ref   string `json:"$ref"`
}

func coreSchemaDefs(t *testing.T) map[string]schemaDef {
	t.Helper()
	b, err := os.ReadFile(schemaDir + "paddock.core.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]schemaDef `json:"$defs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Defs
}

func prop(t *testing.T, def schemaDef, name string) constProp {
	t.Helper()
	var p constProp
	if err := json.Unmarshal(def.Properties[name], &p); err != nil {
		t.Fatalf("property %s: %v", name, err)
	}
	return p
}

func defMessage(t *testing.T, def schemaDef, name string) protoreflect.MessageDescriptor {
	t.Helper()
	switch {
	case def.Properties["replyTo"] != nil:
		return (&corev1.Message{}).ProtoReflect().Descriptor()
	case def.Properties["data"] != nil && def.Properties["seq"] != nil:
		return (&corev1.Event{}).ProtoReflect().Descriptor()
	}
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(corePackage + "." + name))
	if err != nil {
		t.Fatalf("$defs/%s names no message of %s", name, corePackage)
	}
	return d.(protoreflect.MessageDescriptor)
}

// written are the fields that the codec writes of a message: the ones of its set case beside its own.
func written(md protoreflect.MessageDescriptor, set protoreflect.FieldDescriptor) []protoreflect.FieldDescriptor {
	var out []protoreflect.FieldDescriptor
	for i := range md.Fields().Len() {
		switch fd := md.Fields().Get(i); {
		case !inUnion(fd):
			out = append(out, fd)
		case fd == set:
			out = append(out, written(fd.Message(), nil)...)
		}
	}
	return out
}

func TestGeneratedSchemaFollowsTheCodec(t *testing.T) {
	contents := unionOf((&corev1.Message{}).ProtoReflect().Descriptor())
	datas := unionOf((&corev1.EventData{}).ProtoReflect().Descriptor())
	var kinds, types []string
	for name, def := range coreSchemaDefs(t) {
		if def.Properties == nil {
			continue
		}
		md := defMessage(t, def, name)
		var set protoreflect.FieldDescriptor
		switch md.FullName() {
		case messageName:
			if kind := prop(t, def, "kind").Const; kind != "" {
				kinds = append(kinds, kind)
				if set = caseOf(contents, kind); set == nil {
					t.Errorf("$defs/%s: kind %s has no content in the codec", name, kind)
				}
			}
		case eventName:
			if typ := prop(t, def, "type").Const; typ != "" {
				types = append(types, typ)
				if fd := caseOf(datas, typ); fd == nil || prop(t, def, "data").Ref != "#/$defs/"+string(fd.Message().Name()) {
					t.Errorf("$defs/%s: data is %s, the codec decodes %v", name, prop(t, def, "data").Ref, fd)
				}
			}
		}
		fields := written(md, set)
		if len(def.Properties) != len(fields) {
			t.Errorf("$defs/%s has %d properties, the codec writes %d", name, len(def.Properties), len(fields))
		}
		for _, fd := range fields {
			key := fd.JSONName()
			if def.Properties[key] == nil {
				t.Errorf("$defs/%s has no property %s for %s", name, key, fd.FullName())
			} else if got := slices.Contains(def.Required, key); got == omitUnset(fd) {
				t.Errorf("$defs/%s: %s is required: %v; the codec writes it when unset: %v", name, key, got, !omitUnset(fd))
			}
		}
	}
	var codecKinds []string
	for i := range contents.Fields().Len() {
		codecKinds = append(codecKinds, kindsOf(contents.Fields().Get(i))...)
	}
	slices.Sort(kinds)
	slices.Sort(codecKinds)
	if !slices.Equal(kinds, codecKinds) {
		t.Errorf("the schema's message kinds %v, the codec's %v", kinds, codecKinds)
	}
	if got, want := len(types), datas.Fields().Len(); got != want {
		t.Errorf("the schema has %d event types, EventData has %d cases", got, want)
	}
}
