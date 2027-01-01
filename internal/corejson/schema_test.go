// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const schemaDir = "../../api/schema/v1/"

func schemaCompiler(t *testing.T) *jsonschema.Compiler {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	names, err := filepath.Glob(schemaDir + "*.schema.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no generated schema in %s: %v", schemaDir, err)
	}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := c.AddResource("https://api.paddockai.dev/schema/v1/"+filepath.Base(name), doc); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func TestGoldenExamplesMatchTheGeneratedSchema(t *testing.T) {
	c := schemaCompiler(t)
	for i, msg := range goldenMessages() {
		name := string(msg.ProtoReflect().Descriptor().Name())
		s, err := c.Compile("https://api.paddockai.dev/schema/v1/paddock.core.v1.schema.json#/$defs/" + name)
		if err != nil {
			t.Fatalf("example %d: %v", i, err)
		}
		b, err := Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		v, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(v); err != nil {
			t.Errorf("example %d (%s) does not match its generated schema: %v", i, name, err)
		}
	}
}

func TestAKnownEventTypeIsNeverUnknown(t *testing.T) {
	s, err := schemaCompiler(t).Compile("https://api.paddockai.dev/schema/v1/paddock.core.v1.schema.json#/$defs/Event")
	if err != nil {
		t.Fatal(err)
	}
	event := func(typ, data string) any {
		v, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"id":"evt_1","seq":1,"type":"` + typ + `","agentId":"agt_1","sessionId":"ses_1","threadId":null,"turnId":null,"actor":{"kind":"system","id":"","name":""},"cause":null,"occurredAt":"2026-12-03T10:00:00.000Z","recordedAt":"2026-12-03T10:00:00.000Z","data":` + data + `}`))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := s.Validate(event("agent.future.thing", `{"anything":1}`)); err != nil {
		t.Errorf("an unknown type is refused: %v", err)
	}
	if err := s.Validate(event("session.turn.ended", `{}`)); err == nil {
		t.Error("session.turn.ended without its data's fields validates")
	}
	if err := s.Validate(event("session.model_message.stopped", `{"modelMessageId":"m1"}`)); err == nil {
		t.Error("session.model_message.stopped without stopReason validates")
	}
}
