// SPDX-License-Identifier: AGPL-3.0-only

package configapi

import (
	"cmp"
	"encoding/json"
	"strings"
	"testing"

	optionspb "go.paddockai.dev/agentsdk/proto/paddock"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestEveryFieldOfAConfigIsRead(t *testing.T) {
	config, patch := &publicv1.LayerConfigInput{}, &publicv1.ConfigPatch{}
	fill(config.ProtoReflect())
	fill(patch.ProtoReflect())
	patch.Nulls = nil
	created, err := Create(config)
	if err != nil {
		t.Fatal(err)
	}
	patched, err := Patch(patch)
	if err != nil {
		t.Fatal(err)
	}
	for m, changes := range map[proto.Message]map[string]json.RawMessage{config: created, patch: patched} {
		fields := m.ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			name := fields.Get(i).JSONName()
			if name != "nulls" && changes[name] == nil && changes[name+".k"] == nil {
				t.Errorf("%s of %s is dropped: %s", name, m.ProtoReflect().Descriptor().Name(), changes)
			}
		}
	}
}

func fill(m protoreflect.Message) {
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if o := fd.ContainingOneof(); o != nil && !o.IsSynthetic() && o.Fields().Get(0) != fd {
			continue
		}
		switch {
		case fd.IsList():
			l := m.Mutable(fd).List()
			if fd.Message() != nil {
				e := l.NewElement()
				fill(e.Message())
				l.Append(e)
			} else {
				l.Append(scalar(fd))
			}
		case fd.IsMap():
			mp := m.Mutable(fd).Map()
			if fd.MapValue().Message() != nil {
				v := mp.NewValue()
				fill(v.Message())
				mp.Set(protoreflect.ValueOfString("k").MapKey(), v)
			} else {
				mp.Set(protoreflect.ValueOfString("k").MapKey(), scalar(fd.MapValue()))
			}
		case fd.Name() == "author":
		case fd.Message() != nil:
			fill(m.Mutable(fd).Message())
		default:
			m.Set(fd, scalar(fd))
		}
	}
}

func scalar(fd protoreflect.FieldDescriptor) protoreflect.Value {
	switch fd.Kind() {
	case protoreflect.StringKind:
		first, _, _ := strings.Cut(proto.GetExtension(fd.Options(), optionspb.E_Values).(string), "|")
		return protoreflect.ValueOfString(cmp.Or(first, "x"))
	case protoreflect.Int64Kind:
		return protoreflect.ValueOfInt64(1)
	case protoreflect.BoolKind:
		return protoreflect.ValueOfBool(true)
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte("x"))
	}
	panic(fd.FullName())
}
