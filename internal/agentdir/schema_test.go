// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
	"gopkg.in/yaml.v3"
)

func editorSchema(t *testing.T) (map[string]any, *jsonschema.Schema) {
	t.Helper()
	raw, err := os.ReadFile("paddock.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("paddock.schema.json", doc); err != nil {
		t.Fatal(err)
	}
	compiled, err := c.Compile("paddock.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return doc.(map[string]any), compiled
}

func TestEveryFieldHasADescription(t *testing.T) {
	doc, _ := editorSchema(t)
	var walk func(at string, m map[string]any)
	walk = func(at string, m map[string]any) {
		for key, v := range m {
			sub, _ := v.(map[string]any)
			for name, field := range sub {
				if f, _ := field.(map[string]any); key == "properties" && f["description"] == nil {
					t.Errorf("%s: %s has no description", at, name)
				}
			}
			walk(at+"/"+key, sub)
		}
	}
	walk("", doc)
}

func TestTheSchemaHasTheFieldsOfTheAPI(t *testing.T) {
	config := schema().Defs["Config"]
	fields := func(m protoreflect.MessageDescriptor) []string {
		var out []string
		for i := range m.Fields().Len() {
			out = append(out, string(m.Fields().Get(i).Name()))
		}
		return slices.Sorted(slices.Values(out))
	}
	api := (&corev1.Config{}).ProtoReflect().Descriptor()
	if got := slices.Sorted(maps.Keys(config.Properties)); !slices.Equal(got, fields(api)) {
		t.Errorf("the config has %v, the API %v", got, fields(api))
	}
	for _, list := range []string{"mcp_servers", "plugins", "marketplaces", "skills"} {
		want := fields(api.Fields().ByName(protoreflect.Name(list)).Message())
		if list == "skills" {
			want = []string{"enabled", "name", "path"}
		}
		if got := slices.Sorted(maps.Keys(config.Properties[list].Items.follow().Properties)); !slices.Equal(got, want) {
			t.Errorf("%s: %v, the API has %v", list, got, want)
		}
	}
}

func TestTheSchemaTakesWhatTheParserTakes(t *testing.T) {
	_, compiled := editorSchema(t)
	valid := func(doc string) error {
		var v any
		if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return compiled.Validate(inst)
	}
	for _, doc := range []string{strings.Replace(full, "SINCE: 2027-01-05", `SINCE: "2027-01-05"`, 1), styled, "", "instructions: AGENTS.md\n", "name:\nconfig:\n  model:\n  skills:\ninbox:\n",
		"config: {mcp_servers: [{name: a, kind: http, command: , url: \"https://x\", headers: {X-A.b: \"\"}}]}\n",
		"secrets: [{name: _" + strings.Repeat("a", 127) + "}]\n", "config: {model: \"" + strings.Repeat("é", 128) + "\"}\n",
	} {
		mustRead(t, yamlTree(doc))
		if err := valid(doc); err != nil {
			t.Errorf("%v\n%s", err, doc)
		}
	}
	for _, doc := range []string{
		"modle: x\n", "name: Bad Name\n", "harness: claude\n", "instructions: /etc/passwd\n", "inbox: [a]\n", "inbox: {A: inbox/a.ts}\n", "inbox: {a: inbox/a.py}\n",
		"config: {effort: hgh}\n", "config: {env: {A: 1}}\n", "config: {env: {A-B: x}}\n", "config: {skills: [{name: a}]}\n", "config: {ask_user_timeout: 0}\n",
		"config: {mcp_servers: [{name: a, kind: http, url: \"https://x\", command: y}]}\n", "config: {mcp_servers: [{name: a, kind: stdio}]}\n",
		"secrets: [{name: _" + strings.Repeat("a", 128) + "}]\n", "config: {model: \"" + strings.Repeat("é", 129) + "\"}\n", "config: {model: \" \"}\n", "config: {rules: {deny: [\"\"]}}\n",
		"inbox: {a: }\n", "config: {mcp_servers: [{name: a, kind: http, url: \"https://x\", headers: {\"a b\": x}}]}\n", "config: {plugins: [{name: \"\"}]}\n",
		"secrets: [A]\n", "outbox: []\n", "sandbox: {e2b: {}}\n",
	} {
		if _, problems, _ := Read(yamlTree(doc)); len(problems) == 0 {
			t.Errorf("the parser takes %s", doc)
		}
		if valid(doc) == nil {
			t.Errorf("the schema takes %s", doc)
		}
	}
}
