// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

const styled = `# The maintainer.
# It keeps two repositories.

name: maintainer   # its template
harness: "claude-code"

instructions: AGENTS.md

config:
  # the big one
  model: claude-opus-5-6   # do not change

  env:
    B: "two"
    A: 'one'   # first

  # what it can use
  skills:
    # ships
    - name: release
      path: skills/release   # the scripts too

    # sorts
    - name: triage
      path: shared/triage
      enabled: false
  mcp_servers:
    - name: github
      kind: http
      url: https://api.githubcopilot.com/mcp/
      headers: { Authorization: "Bearer ${secrets.GITHUB_TOKEN}" }  # its own

# the names only
secrets:
  - name: GITHUB_TOKEN

inbox:
  github: inbox/github.ts
`

func edit(t *testing.T, tree Tree, changes, enabled string) (map[string][]byte, error) {
	t.Helper()
	c := map[string]json.RawMessage{}
	var e map[string]bool
	for raw, into := range map[string]any{changes: &c, enabled: &e} {
		if err := json.Unmarshal([]byte(raw), into); raw != "" && err != nil {
			t.Fatal(err)
		}
	}
	for path, on := range e {
		_, name, _ := strings.Cut(path, ".")
		c[path] = fmt.Appendf(nil, `{"name":%q,"enabled":%t}`, name, on)
	}
	return Edit(tree, mustRead(t, tree), c)
}

func difference(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	common := make([][]int, len(x)+1)
	for i := range common {
		common[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			common[i][j] = max(common[i+1][j], common[i][j+1])
			if x[i] == y[j] {
				common[i][j] = common[i+1][j+1] + 1
			}
		}
	}
	var out strings.Builder
	for i, j := 0, 0; i < len(x) || j < len(y); {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			i, j = i+1, j+1
		case j == len(y) || i < len(x) && common[i+1][j] >= common[i][j+1]:
			fmt.Fprintf(&out, "-%d %s\n", i+1, x[i])
			i++
		default:
			fmt.Fprintf(&out, "+%d %s\n", j+1, y[j])
			j++
		}
	}
	return out.String()
}

func TestEditChangesOnlyWhatItIsAskedTo(t *testing.T) {
	for _, tc := range []struct{ name, changes, enabled, want string }{
		{"a value", `{"model":"claude-sonnet-5-6"}`, "", `
-11   model: claude-opus-5-6   # do not change
+11   model: claude-sonnet-5-6 # do not change
`},
		{"the value it has", `{"model":"claude-opus-5-6"}`, "", ``},
		{"a value taken out", `{"model":null}`, "", `
-10   # the big one
-11   model: claude-opus-5-6   # do not change
-12 
`},
		{"a new value in its place", `{"effort":"high"}`, "", `
+12   effort: high
`},
		{"a number", `{"askUserTimeout":600}`, "", `
+32   ask_user_timeout: 600
`},
		{"rules", `{"rules":{"allow":["Bash(git:*)"],"deny":[]}}`, "", `
+12   rules:
+13     allow:
+14       - Bash(git:*)
`},
		{"variables", `{"env":{"A":"one","B":"3","C":"new: x","D":"true"}}`, "", `
-14     B: "two"
+14     B: "3"
+16     C: 'new: x'
+17     D: "true"
`},
		{"no variables", `{"env":{}}`, "", `
-13   env:
-14     B: "two"
-15     A: 'one'   # first
-16 
`},
		{"a skill turned off", "", `{"skills.release":false}`, `
+22       enabled: false
`},
		{"a skill turned on", "", `{"skills.triage":true}`, `
-26       enabled: false
`},
		{"a skill that is on already", "", `{"skills.release":true}`, ``},
		{"a skill taken out", `{"skills.triage":null}`, "", `
-23     # sorts
-24     - name: triage
-25       path: shared/triage
-26       enabled: false
`},
		{"the last server taken out", `{"mcpServers.github":null}`, "", `
-27   mcp_servers:
-28     - name: github
-29       kind: http
-30       url: https://api.githubcopilot.com/mcp/
-31       headers: { Authorization: "Bearer ${secrets.GITHUB_TOKEN}" }  # its own
`},
		{"a server that is not there taken out", `{"mcpServers.x":null}`, "", ``},
		{"a server as it is read", `{"mcpServers.github":{"name":"github","kind":"http","url":"https://api.githubcopilot.com/mcp/","headers":{"Authorization":"Bearer paddock-placeholder-GITHUB_TOKEN"},"enabled":true}}`, "", ``},
		{"a server's address", `{"mcpServers.github":{"name":"github","kind":"http","url":"https://api.githubcopilot.com/x/","headers":{"Authorization":"Bearer paddock-placeholder-GITHUB_TOKEN"}}}`, "", `
-30       url: https://api.githubcopilot.com/mcp/
+30       url: https://api.githubcopilot.com/x/
`},
		{"a server of another kind", `{"mcpServers.github":{"name":"github","kind":"stdio","command":"gh-mcp","enabled":false}}`, "", `
-29       kind: http
-30       url: https://api.githubcopilot.com/mcp/
-31       headers: { Authorization: "Bearer ${secrets.GITHUB_TOKEN}" }  # its own
+29       kind: stdio
+30       command: gh-mcp
+31       enabled: false
`},
		{"a new server", `{"mcpServers.files":{"name":"files","kind":"stdio","command":"npx","args":["mcp-files","${HOME}"],"env":{"X":"1"}}}`, "", `
+32     - name: files
+33       kind: stdio
+34       command: npx
+35       args:
+36         - mcp-files
+37         - $${HOME}
+38       env:
+39         X: "1"
`},
		{"new servers that refer to secrets", `{"mcpServers.docs":{"name":"docs","kind":"http","url":"${secrets.DOCS_URL}","headers":{"Authorization":"Bearer ${secrets.DOCS}"}},
			"mcpServers.files":{"name":"files","kind":"stdio","command":"npx","args":["${HOME}/${secrets.DIR}","${KEY:-${secrets.KEY}}"],"env":{"PRICE":"$${secrets.PRICE}","TOKEN":"${secrets.TOKEN}"}}}`, "", `
+32     - name: docs
+33       kind: http
+34       url: ${secrets.DOCS_URL}
+35       headers:
+36         Authorization: Bearer ${secrets.DOCS}
+37     - name: files
+38       kind: stdio
+39       command: npx
+40       args:
+41         - $${HOME}/${secrets.DIR}
+42         - $${KEY:-${secrets.KEY}}
+43       env:
+44         PRICE: $$${secrets.PRICE}
+45         TOKEN: ${secrets.TOKEN}
`},
		{"a plugin and its marketplace", `{"plugins.fmt":{"name":"fmt","source":"acme"},"marketplaces.acme":{"name":"acme","source":"acme/plugins"}}`, "", `
+32   plugins:
+33     - name: fmt
+34       source: acme
+35   marketplaces:
+36     - name: acme
+37       source: acme/plugins
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := edit(t, yamlTree(styled), tc.changes, tc.enabled)
			if err != nil {
				t.Fatal(err)
			}
			text, ok := got[FileName]
			if ok != (tc.want != "") || len(got) > 1 {
				t.Fatalf("changed files %v", slices.Collect(maps.Keys(got)))
			}
			if d := difference(styled, string(text)); ok && "\n"+d != tc.want {
				t.Errorf("\n got%s\nwant%s", "\n"+d, tc.want)
			}
		})
	}
}

func TestEditInEveryStyle(t *testing.T) {
	const on, off = `{"model":"b","env":{"A":"1"},"plugins.p":{"name":"p"}}`, `{"model":null,"env":null,"plugins.p":null}`
	for _, tc := range []struct{ name, doc, with, without string }{
		{"empty", "", "config:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\n", ""},
		{"a comment", "# later\n", "# later\nconfig:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\n", ""},
		{"in its place", "instructions: AGENTS.md\ninbox: {}\n", "instructions: AGENTS.md\nconfig:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\ninbox: {}\n", ""},
		{"no newline at the end", "name: x", "name: x\nconfig:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\n", ""},
		{"nothing set", "config:\n  # none yet\n  model:\n  env: {}\nname: x\n", "config:\n  # none yet\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\nname: x\n", "name: x\n"},
		{"in braces", "config: {model: a, env: {B: x}} # short\nname: x\n", "config: {model: b, env: {A: \"1\"}, plugins: [{name: p}]} # short\nname: x\n", "name: x\n"},
		{"all in braces", "{name: x, config: {model: a}}\n", "{name: x, config: {model: b, env: {A: \"1\"}, plugins: [{name: p}]}}\n", "{name: x}\n"},
		{"dashes under the key", "config:\n  plugins:\n  - name: q\n  # more\nname: x\n", "config:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n  - name: q\n  - name: p\n  # more\nname: x\n", ""},
		{"wide", "config:\n        model: a\n        env:\n                B: x\n", "config:\n        model: b\n        env:\n                A: \"1\"\n        plugins:\n          - name: p\n", ""},
		{"text of many lines", "config:\n  env:\n    A: |\n      one\n\n      # two\n  model: a\n", "config:\n  env:\n    A: \"1\"\n  model: b\n  plugins:\n    - name: p\n", ""},
		{"document marks", "---\nconfig:\n  model: a\n...\n", "---\nconfig:\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\n...\n", "---\n...\n"},
		{"Windows lines", "name: x\r\nconfig:\r\n  model: a\r\n", "name: x\r\nconfig:\r\n  model: b\n  env:\n    A: \"1\"\n  plugins:\n    - name: p\n", "name: x\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := edit(t, yamlTree(tc.doc), on, "")
			if err != nil || string(got[FileName]) != tc.with {
				t.Fatalf("%v\n got %q\nwant %q", err, got[FileName], tc.with)
			}
			if tc.without == "" {
				return
			}
			if got, err = edit(t, yamlTree(tc.doc), off, ""); err != nil || string(got[FileName]) != tc.without {
				t.Errorf("taken out: %v\n got %q\nwant %q", err, got[FileName], tc.without)
			}
		})
	}
}

const byHand = `# as people write it
"name": 'x'
description: >+
  folded
  text

  # no comment

# the agent
harness: &h claude-code
config: # its settings
  "model": "a"   # do not change

  env: &vars
    'A': |2-
        # no comment

      b: c
    # before B
    B: "one
      two"
  rules: # what it may do
    allow: [Read, "Bash(ls:*)",   # and listing
      Glob]   # that is all
  plugins: # three
  # the first
  - name: p

  # the second
  -   name: q   # its name
      # where from
      source: acme
  -
    # the third
    name: r
secrets: [{name: T}]
`

func TestEditLeavesTheOtherLinesAsTheyAre(t *testing.T) {
	for _, tc := range []struct{ name, do, on, undo, off, want string }{
		{"a value", `{"model":"b"}`, "", "", "", `
-12   "model": "a"   # do not change
+12   "model": b # do not change
`},
		{"a text of many lines", `{"env":{"A":"1","B":"one two"}}`, "", "", "", `
-15     'A': |2-
-16         # no comment
-17 
-18       b: c
+15     'A': "1"
`},
		{"a list in brackets", `{"rules":{"allow":["Read"]}}`, "", "", "", `
-23     allow: [Read, "Bash(ls:*)",   # and listing
-24       Glob]   # that is all
+23     allow: # that is all
+24       - Read
`},
		{"a value with nothing in it", `{"rules":{}}`, "", "", "", `
-22   rules: # what it may do
-23     allow: [Read, "Bash(ls:*)",   # and listing
-24       Glob]   # that is all
+22   rules: {} # what it may do
`},
		{"an entry with its own indent", "", `{"plugins.q":false}`, "", `{"plugins.q":true}`, `
+33       enabled: false
`},
		{"an entry that begins with a line of its own", `{"plugins.r":{"name":"r","source":"acme"}}`, "", `{"plugins.r":{"name":"r"}}`, "", `
+36     source: acme
`},
		{"the last entry", `{"plugins.s":{"name":"s"}}`, "", `{"plugins.s":null}`, "", `
+36   - name: s
`},
		{"a new value", `{"effort":"high"}`, "", `{"effort":null}`, "", `
+13   effort: high
`},
	} {
		for _, end := range []string{"\n", "\r\n"} {
			was := strings.ReplaceAll(byHand, "\n", end)
			got, err := edit(t, yamlTree(was), tc.do, tc.on)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			text := string(got[FileName])
			if d := difference(byHand, strings.ReplaceAll(text, "\r", "")); "\n"+d != tc.want {
				t.Errorf("%s, lines that end with %q:\n got%s\nwant%s", tc.name, end, "\n"+d, tc.want)
			}
			if tc.undo+tc.off == "" {
				continue
			}
			if got, err = edit(t, yamlTree(text), tc.undo, tc.off); err != nil || string(got[FileName]) != was {
				t.Errorf("%s, and back: %v\n%s", tc.name, err, difference(was, string(got[FileName])))
			}
		}
	}
}

func TestEditWritesSkills(t *testing.T) {
	tree := yamlTree(styled).(memory)
	for p, b := range map[string]string{"AGENTS.md": "x", "skills/release/SKILL.md": "one", "skills/release/run.sh": "true", "skills/release/old/a.md": "x", "skills/release-notes/SKILL.md": "x", "shared/triage/SKILL.md": "x"} {
		tree = Map(maps.Collect(func(yield func(string, []byte) bool) {
			for q, c := range tree.content {
				if !yield(q, c) {
					return
				}
			}
			yield(p, []byte(b))
		})).(memory)
	}
	for _, tc := range []struct{ name, changes, want string }{
		{"new", `{"skills.docs":{"name":"docs","files":{"SKILL.md":"eA==","a/b.sh":"eQ=="}}}`, `paddock.yaml skills/docs/SKILL.md="x" skills/docs/a/b.sh="y"`},
		{"with other files", `{"skills.release":{"name":"release","files":{"SKILL.md":"b25l","run.sh":"ZmFsc2U="}}}`, `skills/release/old/a.md deleted skills/release/run.sh="false"`},
		{"as it is", `{"skills.release":{"name":"release","files":{"SKILL.md":"b25l","run.sh":"dHJ1ZQ==","old/a.md":"eA=="}}}`, ``},
		{"moved to its own directory", `{"skills.triage":{"name":"triage","files":{"SKILL.md":"eA=="},"enabled":false}}`, `paddock.yaml skills/triage/SKILL.md="x"`},
		{"taken out", `{"skills.release":null}`, `paddock.yaml skills/release/SKILL.md deleted skills/release/old/a.md deleted skills/release/run.sh deleted`},
		{"taken out of a directory that is not its own", `{"skills.triage":null}`, `paddock.yaml`},
	} {
		got, err := edit(t, tree, tc.changes, "")
		var said []string
		for _, p := range slices.Sorted(maps.Keys(got)) {
			switch {
			case p == FileName:
			case got[p] == nil:
				p += " deleted"
			default:
				p += fmt.Sprintf("=%q", got[p])
			}
			said = append(said, p)
		}
		if err != nil || strings.Join(said, " ") != tc.want {
			t.Errorf("%s: %v\n got %s\nwant %s", tc.name, err, strings.Join(said, " "), tc.want)
		}
	}
	got, err := edit(t, tree, `{"skills.triage":{"name":"triage","files":{"SKILL.md":"eA=="}}}`, "")
	if d := mustRead(t, yamlTree(string(got[FileName]))); err != nil || d.SkillPaths["triage"] != "skills/triage" || !d.Config.GetSkills()[1].GetEnabled() {
		t.Errorf("%v %v", err, d)
	}
}

func TestUnlist(t *testing.T) {
	for _, c := range []struct{ was, is string }{
		{"instructions: AGENTS.md\n\n# events\ninbox:\n  # issues\n  github: inbox/github.ts\n  daily: inbox/daily.ts # at nine\n\n# models\nconfig:\n  model: claude-opus-5-6\n",
			"instructions: AGENTS.md\n\n# models\nconfig:\n  model: claude-opus-5-6\n"},
		{"inbox: {github: inbox/github.ts}\ninstructions: AGENTS.md\n", "instructions: AGENTS.md\n"},
		{"{instructions: AGENTS.md, inbox: {github: inbox/github.ts}}\n", "{instructions: AGENTS.md}\n"},
		{"inbox:\n  github: inbox/github.ts\n", "\n"},
		{"instructions: AGENTS.md\ninbox: {}\n", ""},
		{"instructions: AGENTS.md\ninbox:\n", ""},
		{"instructions: AGENTS.md\n", ""},
	} {
		files, err := Unlist(Map(map[string][]byte{FileName: []byte(c.was), "AGENTS.md": nil, "inbox/github.ts": nil, "inbox/daily.ts": nil}))
		if err != nil || len(files) > 1 || string(files[FileName]) != c.is {
			t.Errorf("%q without its entries is %q, want %q: %v", c.was, files, c.is, err)
		}
	}
}

func TestEditRefuses(t *testing.T) {
	tree := functions(FileName, styled, "skills/release/SKILL.md", "x")
	for _, tc := range []struct{ name, changes, enabled, want string }{
		{"an unknown field", `{"modle":"x"}`, "", "modle: is not a field of the config"},
		{"a list as a whole", `{"skills":[]}`, "", "skills: is a list: name an entry of it, as skills.<name>"},
		{"an entry of a value", `{"model.x":"y"}`, "", "model.x: is not a field of the config"},
		{"a wrong type", `{"model":{"a":1}}`, "", "model: "},
		{"an entry that is no object", `{"plugins.x":"y"}`, "", "plugins.x: "},
		{"an entry of another name", `{"plugins.x":{"name":"y"}}`, "", `plugins.x: the entry is named "y"`},
		{"a name", `{"plugins.x y":{"name":"x y"}}`, "", `plugins.x y: "x y" cannot be a name here: `},
		{"a skill without its file", `{"skills.x":{"name":"x","files":{"a.md":"eA=="}}}`, "", "skills.x: a skill needs a file SKILL.md"},
		{"a skill's path", `{"skills.x":{"name":"x","files":{"SKILL.md":"eA==","../../AGENTS.md":"eA=="}}}`, "", `skills.x: "../../AGENTS.md" cannot be the path of a file in a skill`},
		{"git's directory in a skill", `{"skills.x":{"name":"x","files":{"SKILL.md":"eA==",".git/config":"eA=="}}}`, "", `skills.x: ".git/config" cannot be the path of a file in a skill`},
		{"turning a value off", "", `{"model":false}`, "model: "},
		{"turning a marketplace off", "", `{"marketplaces.acme":false}`, "marketplaces.acme: "},
	} {
		got, err := edit(t, tree, tc.changes, tc.enabled)
		var invalid *InvalidChange
		if got != nil || !errors.As(err, &invalid) || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
	}
	if _, err := edit(t, tree, "", `{"skills.docs":true}`); !errors.Is(err, ErrNoEntry) {
		t.Errorf("turning on what is not there: %v", err)
	}
}

func TestEditOfAFileWithOtherLineEnds(t *testing.T) {
	for name, other := range map[string]string{"carriage return": "\r", "next line": "\u0085", "line separator": "\u2028", "paragraph separator": "\u2029"} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"A": "one" + other + "two", "B": other}
			change, err := json.Marshal(map[string]any{"env": env})
			if err != nil {
				t.Fatal(err)
			}
			set, err := edit(t, yamlTree(styled), string(change), "")
			if err != nil {
				t.Fatal(err)
			}
			if d, problems, err := Read(yamlTree(string(set[FileName]))); err != nil || len(problems) > 0 || !maps.Equal(d.Config.Env, env) {
				t.Fatalf("set as a value: %v %v\n%q", problems, err, set[FileName])
			}
			for end, was := range map[string]string{"\n": string(set[FileName]), other: strings.ReplaceAll(styled, "\n", other)} {
				got, err := edit(t, yamlTree(was), `{"model":"b"}`, "")
				want := strings.Replace(was, "claude-opus-5-6   # do not change"+end, "b # do not change\n", 1)
				if want = strings.TrimSuffix(want, "\n") + "\n"; err != nil || string(got[FileName]) != want {
					t.Errorf("another field: %v\n got %q\nwant %q", err, got[FileName], want)
				}
				got, err = Unlist(yamlTree(was))
				if want := was[:strings.Index(was, "inbox:"+end)]; err != nil || string(got[FileName]) != want {
					t.Errorf("without its inbox: %v\n got %q\nwant %q", err, got[FileName], want)
				}
			}
		})
	}
}
