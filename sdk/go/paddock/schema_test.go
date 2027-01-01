// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestSandboxProviderReadTypesHoldNoSecret(t *testing.T) {
	b, err := os.ReadFile("../../../api/schema/v1/paddock.public.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Defs map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	secrets := []string{"apiKey", "privateKey"}
	configs := map[string]bool{}
	for _, member := range []string{"E2bSandboxProvider", "InstaboxSandboxProvider", "SshSandboxProvider"} {
		def, ok := doc.Defs[member]
		if !ok {
			t.Fatalf("no $defs/%s", member)
		}
		var config struct {
			Ref string `json:"$ref"`
		}
		if err := json.Unmarshal(def.Properties["config"], &config); err != nil || config.Ref == "" {
			t.Fatalf("$defs/%s has no config reference: %v", member, err)
		}
		configs[strings.TrimPrefix(config.Ref, "#/$defs/")] = true
	}
	for name := range configs {
		for prop := range doc.Defs[name].Properties {
			if slices.Contains(secrets, prop) {
				t.Errorf("the read type %s has the secret field %s", name, prop)
			}
		}
	}
	for input, secret := range map[string]string{
		"E2BProviderConfigInput":       "apiKey",
		"InstaboxProviderConfigInput":  "apiKey",
		"SSHProviderConfigInput":       "privateKey",
		"E2BProviderConfigUpdate":      "apiKey",
		"InstaboxProviderConfigUpdate": "apiKey",
		"SSHProviderConfigUpdate":      "privateKey",
	} {
		if _, ok := doc.Defs[input].Properties[secret]; !ok {
			t.Errorf("the write type %s has no %s", input, secret)
		}
	}
	if len(configs) != 3 {
		t.Errorf("the read types are %v, want three", configs)
	}
}

func TestTurnHeadIsTurnWithoutItems(t *testing.T) {
	b, err := os.ReadFile("../../../api/schema/v1/paddock.public.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type def struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	var doc struct {
		Defs map[string]def `json:"$defs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	turn, head := doc.Defs["Turn"], doc.Defs["TurnHead"]
	if _, ok := turn.Properties["items"]; !ok {
		t.Fatal("Turn has no items")
	}
	delete(turn.Properties, "items")
	turn.Required = slices.DeleteFunc(turn.Required, func(s string) bool { return s == "items" })
	if !slices.Equal(turn.Required, head.Required) {
		t.Errorf("required: Turn without items %v, TurnHead %v", turn.Required, head.Required)
	}
	if len(turn.Properties) != len(head.Properties) {
		t.Errorf("Turn without items has %d properties, TurnHead %d", len(turn.Properties), len(head.Properties))
	}
	for name, want := range turn.Properties {
		if got, ok := head.Properties[name]; !ok || string(got) != string(want) {
			t.Errorf("TurnHead.%s = %s, want %s", name, got, want)
		}
	}
}
