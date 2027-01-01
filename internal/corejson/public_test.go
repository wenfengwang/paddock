// SPDX-License-Identifier: AGPL-3.0-only

package corejson

import (
	"bytes"
	"slices"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func TestTurnModelMessageStopsAreAnObject(t *testing.T) {
	for _, msg := range []proto.Message{&publicv1.Turn{}, &publicv1.TurnHead{}} {
		if got := roundTrip(t, msg, false); !bytes.Contains(got, []byte(`"modelMessageStops":{}`)) {
			t.Errorf("%T: %s", msg, got)
		}
		if err := Unmarshal([]byte(`{"modelMessageStops":null}`), msg); err == nil {
			t.Errorf("%T accepted a null map", msg)
		}
	}
}

func TestLayerEntryIsEnabledOnlyExactlyWhenItHasNoOtherKey(t *testing.T) {
	for _, tt := range []struct {
		json        string
		enabledOnly bool
	}{
		{`{"name":"docs","kind":"http","url":"https://docs.example.com/mcp","enabled":true}`, false},
		{`{"name":"gh","kind":"stdio","command":"npx"}`, false},
		{`{"name":"docs","enabled":false}`, true},
		{`{"name":"docs"}`, true},
	} {
		e := &corev1.LayerMCPServer{}
		if err := Unmarshal([]byte(tt.json), e); err != nil {
			t.Errorf("%s: %v", tt.json, err)
			continue
		}
		if got := e.GetEnabledOnly() != nil; got != tt.enabledOnly {
			t.Errorf("%s: enabled-only %v, want %v", tt.json, got, tt.enabledOnly)
		}
	}
	e := &corev1.LayerMCPServer{}
	if err := Unmarshal([]byte(`{"name":"docs","kind":"http","url":"https://docs.example.com/mcp"}`), e); err != nil || e.GetFull().GetUrl() != "https://docs.example.com/mcp" {
		t.Errorf("full entry: %v %v", e, err)
	}
	if err := Unmarshal([]byte(`{"name":"docs","enabled":true,"bogus":1}`), &corev1.LayerPlugin{}); err == nil {
		t.Error("an unknown key decoded")
	}
	stored := &corev1.LayerConfig{}
	if err := UnmarshalStored([]byte(`{"outbox":[],"plugins":[{"name":"docs","enabled":true,"bogus":null}]}`), stored); err != nil || !stored.GetPlugins()[0].GetEnabledOnly().GetEnabled() {
		t.Errorf("a stored enabled-only entry with an unknown key: %v %v", stored, err)
	}
}

func TestPatchKeepsNullApartFromLeftOut(t *testing.T) {
	for _, tt := range []struct {
		json  string
		nulls []string
	}{
		{`{}`, nil},
		{`{"model":null}`, []string{"model"}},
		{`{"model":"m","speed":null,"askUserTimeout":null}`, []string{"askUserTimeout", "speed"}},
	} {
		p := &publicv1.ConfigPatch{}
		if err := Unmarshal([]byte(tt.json), p); err != nil {
			t.Fatalf("%s: %v", tt.json, err)
		}
		got := slices.Clone(p.GetNulls())
		slices.Sort(got)
		if !slices.Equal(got, tt.nulls) {
			t.Errorf("%s: nulls %v, want %v", tt.json, got, tt.nulls)
		}
		b, err := Marshal(p)
		if err != nil || string(b) != tt.json {
			t.Errorf("%s: wrote %s, %v", tt.json, b, err)
		}
	}
	u := &publicv1.UpdateAgentRequest{}
	if err := Unmarshal([]byte(`{"idleSleepSeconds":null,"selfEdit":false}`), u); err != nil {
		t.Fatal(err)
	}
	if u.IdleSleepSeconds != nil || !slices.Equal(u.GetNulls(), []string{"idleSleepSeconds"}) || u.SelfEdit == nil || u.GetSelfEdit() {
		t.Errorf("decoded %v", u)
	}
	if err := Unmarshal([]byte(`{"nulls":["model"]}`), &publicv1.ConfigPatch{}); err == nil {
		t.Error("a nulls key decoded")
	}
}
