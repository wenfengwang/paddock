// SPDX-License-Identifier: AGPL-3.0-only

package configapi

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/apierror"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

func patch(body string) (map[string]json.RawMessage, error) {
	in := &publicv1.ConfigPatch{}
	if err := corejson.Unmarshal([]byte(body), in); err != nil {
		return nil, apierror.BadJSON(err)
	}
	return Patch(in)
}

func create(body string) (map[string]json.RawMessage, error) {
	in := &publicv1.LayerConfigInput{}
	if err := corejson.Unmarshal([]byte(body), in); err != nil {
		return nil, apierror.BadJSON(err)
	}
	return Create(in)
}

func TestEntries(t *testing.T) {
	for _, tc := range []struct {
		list, body, want string
	}{
		{"mcpServers", `{"kind":"http","url":"https://mcp.example.com/","headers":null}`, `{"enabled":true,"headers":null,"kind":"http","name":"x.y","url":"https://mcp.example.com/"}`},
		{"mcpServers", `{"kind":"stdio","command":"srv","args":null,"env":null}`, `{"args":null,"command":"srv","enabled":true,"env":null,"kind":"stdio","name":"x.y"}`},
		{"mcpServers", `{"kind":"http","url":"${secrets.HOST}/mcp","headers":{"Authorization":"Bearer ${secrets.TOKEN}"}}`,
			`{"enabled":true,"headers":{"Authorization":"Bearer ${secrets.TOKEN}"},"kind":"http","name":"x.y","url":"${secrets.HOST}/mcp"}`},
		{"mcpServers", `{"kind":"stdio","command":"srv","args":["${secrets.ORG}"],"env":{"TOKEN":"${secrets.TOKEN}"}}`,
			`{"args":["${secrets.ORG}"],"command":"srv","enabled":true,"env":{"TOKEN":"${secrets.TOKEN}"},"kind":"stdio","name":"x.y"}`},
		{"mcpServers", `{"enabled":false}`, `{"enabled":false,"name":"x.y"}`},
		{"plugins", `{"source":null}`, `{"enabled":true,"name":"x.y","source":null}`},
		{"plugins", `{"source":"fmt@acme","enabled":false}`, `{"enabled":false,"name":"x.y","source":"fmt@acme"}`},
		{"skills", `{"files":{"SKILL.md":"IyBY"}}`, `{"enabled":true,"files":{"SKILL.md":"IyBY"},"name":"x.y"}`},
		{"marketplaces", `{"source":"acme/plugins"}`, `{"name":"x.y","source":"acme/plugins"}`},
		{"marketplaces", `null`, `null`},
		{"skills", `null`, `null`},
	} {
		body := fmt.Sprintf(`{%q:{"x.y":%s}}`, tc.list, tc.body)
		changes, err := patch(body)
		if got := string(changes[tc.list+".x.y"]); err != nil || got != tc.want || len(changes) != 1 {
			t.Errorf("%s: %v\n got %s\nwant %s", body, err, got, tc.want)
		}
		if tc.body == "null" {
			continue
		}
		if changes, err := create(body); err != nil || string(changes[tc.list+".x.y"]) != tc.want || len(changes) != 1 {
			t.Errorf("a create with %s: %v, %s", body, err, changes)
		}
	}
}

func TestNullRemovesInAPatchAndSaysNothingInACreate(t *testing.T) {
	changes, err := patch(`{"model":null,"effort":"high","env":{}}`)
	if err != nil || string(changes["model"]) != "null" || string(changes["effort"]) != `"high"` || string(changes["env"]) != "{}" || len(changes) != 3 {
		t.Errorf("patch: %v, %s", err, changes)
	}
	changes, err = create(`{"model":null,"effort":"high","env":{}}`)
	if err != nil || string(changes["effort"]) != `"high"` || len(changes) != 1 {
		t.Errorf("create: %v, %s", err, changes)
	}
}

func TestWhatIsRefusedIsNamed(t *testing.T) {
	for body, field := range map[string]string{
		`{"model":"x","author":{"id":"u1"}}`:              "author",
		`{"harness":"codex"}`:                             "harness",
		`{"systemPrompt":"x"}`:                            "systemPrompt",
		`{"nulls":["model"]}`:                             "nulls",
		`{}`:                                              "body",
		`{"plugins":[]}`:                                  "plugins",
		`{"plugins":null}`:                                "plugins",
		`{"plugins":{"":{"source":null}}}`:                "plugins",
		`{"plugins":{"x":{}}}`:                            "plugins.x.enabled",
		`{"plugins":{"x":{"source":"a","url":"b"}}}`:      "plugins.x.url",
		`{"plugins":{"x":{"name":"y","enabled":true}}}`:   "plugins.x.source",
		`{"plugins":{"x":{"source":"a","enabled":null}}}`: "plugins.x.enabled",
		`{"mcpServers":{"x":{"command":"srv"}}}`:          "mcpServers.x.kind",
		`{"mcpServers":{"x":{"kind":"stdio"}}}`:           "mcpServers.x.command",
		`{"mcpServers":{"x":{"kind":"http"}}}`:            "mcpServers.x.url",
		`{"mcpServers":{"x":{"kind":"http","url":"http://mcp.example.com/"}}}`:                           "mcpServers.x.url",
		`{"mcpServers":{"x":{"kind":"http","url":"https://mcp.example.com/","enabled":null}}}`:           "mcpServers.x.enabled",
		`{"mcpServers":{"x":{"enabled":null}}}`:                                                          "mcpServers.x.enabled",
		`{"skills":{"x":{"files":{"SKILL.md":"IyBY"},"enabled":null}}}`:                                  "skills.x.enabled",
		`{"skills":{"x":{"files":{"SKILL.md":"#"}}}}`:                                                    "skills.x.files.SKILL.md",
		`{"marketplaces":{"x":{}}}`:                                                                      "marketplaces.x.source",
		`{"marketplaces":{"x":{"source":"a","enabled":false}}}`:                                          "marketplaces.x.enabled",
		`{"mcpServers":{"a":{"kind":"stdio","command":"srv"},"b":{"kind":"http","url":"ftp://x.test"}}}`: "mcpServers.b.url",
	} {
		_, err := patch(body)
		if e, ok := apierror.Of(err); !ok || e.Status != 400 || e.Details.GetField() != field {
			t.Errorf("%s: %v, want an error on %s", body, err, field)
		}
	}
	_, err := create(`{"mcpServers":{"x":{"kind":"http","url":"http://mcp.example.com/"}}}`)
	if e, ok := apierror.Of(err); !ok || e.Details.GetField() != "config.mcpServers.x.url" {
		t.Errorf("a create: %v", err)
	}
}
