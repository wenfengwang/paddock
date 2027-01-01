// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
)

// The library that writes YAML gets some texts wrong in the style that it
// chooses for them.
func TestAnEditWritesEveryText(t *testing.T) {
	texts := []string{"", " ", "~", "null", "0x1", "# a", "a: b", "- a", "---", "\n", "\n\n", " one\n", "one\n\n", "\tone\n", "a\u2028b\n", "\ufeff\n"}
	pieces := []string{"\n", "\t", " ", "a", "é", "#", ": ", "- ", "~", "null", "0x1", "\r", "\u0085", "\u2028", "\ufeff", `"`, "'", `\`, "|", "%"}
	names := strings.Split("!#$%&'*+.^_`|~-0xA", "")
	r := rand.New(rand.NewPCG(1, 1))
	random := func(of []string) (text string) {
		for range 1 + r.IntN(6) {
			text += of[r.IntN(len(of))]
		}
		return text
	}
	for range 200 {
		texts = append(texts, random(pieces))
	}
	for _, text := range texts {
		env := map[string]string{"A": text, "null": text, "yes": text}
		headers := map[string]string{"~": text, "null": text, "0x1": text, "#": text, "---": text, random(names): text}
		web := map[string]any{"name": "a", "kind": "http", "url": "https://mcp.example.com", "headers": headers, "enabled": true}
		program := map[string]any{"name": "b", "kind": "stdio", "command": "c", "args": []string{text, "d", text}, "env": env, "enabled": true}
		changes, _ := json.Marshal(map[string]any{"env": env, "mcpServers.a": web, "mcpServers.b": program})
		for _, doc := range []string{"config:\n  model: |\n    a", "config:\n  model: |\n    a\n", "# one\nconfig:\n  model:   a   # two\n"} {
			want := &corev1.Config{}
			config, _ := json.Marshal(map[string]any{"model": mustRead(t, yamlTree(doc)).Config.GetModel(), "env": env, "mcpServers": []any{web, program}})
			if err := corejson.Unmarshal(config, want); err != nil {
				t.Fatal(err)
			}
			got, err := edit(t, yamlTree(doc), string(changes), "")
			if err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			now := string(got[FileName])
			if is := mustRead(t, yamlTree(now)).Config; !proto.Equal(is, want) {
				t.Errorf("%q is read as\n%v\nin\n%s", text, is, now)
			}
			if strings.HasSuffix(doc, "\n") && !strings.HasPrefix(now, doc) {
				t.Errorf("%q changes the lines before it:\n%s", text, now)
			}
		}
	}
}

func TestAnEditSaysWhenATreeCannotBeRead(t *testing.T) {
	gone := errors.New("the database is gone")
	tree := functions(FileName, styled, "skills/release/SKILL.md", "one", "skills/release/run.sh", "true")
	got, err := edit(t, unreadable{tree, "skills/release/run.sh", gone},
		`{"skills.release":{"name":"release","files":{"SKILL.md":"dHdv","run.sh":"ZmFsc2U="}}}`, "")
	if got != nil || !errors.Is(err, gone) {
		t.Errorf("%v %v", got, err)
	}
}
