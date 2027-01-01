// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"slices"
	"strings"
	"testing"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func yamlTree(doc string) Tree { return Map(map[string][]byte{FileName: []byte(doc)}) }

func mustRead(t *testing.T, tree Tree) *Definition {
	t.Helper()
	d, problems, err := Read(tree)
	if err != nil || len(problems) > 0 {
		t.Fatalf("Read: %v\n%s", err, strings.Join(problems, "\n"))
	}
	return d
}

const full = `# What runs
name: code-maintainer
description: Keeps the repositories tidy.
harness: claude-code
instructions: ./AGENTS.md
environment:
  setup: setup.sh
config:
  model: claude-opus-5-6
  small_model: claude-haiku-5-5
  effort: high
  speed: fast
  permission_mode: workspace
  rules:
    allow: ["Bash(git push:*)"]
    deny:
      - WebFetch
  env:
    TASKS_URL: https://tasks.example.com
    SINCE: 2027-01-05
  mcp_servers:
    - name: github
      kind: http
      url: https://api.githubcopilot.com/mcp/
      headers:
        Authorization: Bearer ${secrets.GITHUB_TOKEN}
    - name: files
      kind: stdio
      command: npx
      args: [mcp-files, "$${HOME}"]
      env: { TOKEN: "${secrets.FILES_TOKEN}" }
      enabled: false
  plugins:
    - name: code-review
      source: acme
      enabled: false
    - name: fmt
  marketplaces:
    - name: acme
      source: acme/plugins
  skills:
    - name: release
      path: skills/release/
    - { name: triage, path: shared/triage, enabled: false }
  ask_user_timeout: 600
secrets:
  - name: GITHUB_TOKEN
    description: Reads and writes the repositories.
  - name: SLACK_TOKEN
inbox:
  github: inbox/github.ts
  weekly: ./inbox/weekly.mjs
`

func TestReadKeepsEveryField(t *testing.T) {
	d := mustRead(t, yamlTree(full))
	want := `{"model":"claude-opus-5-6","smallModel":"claude-haiku-5-5","effort":"high","speed":"fast","permissionMode":"workspace",
"rules":{"allow":["Bash(git push:*)"],"deny":["WebFetch"]},"env":{"TASKS_URL":"https://tasks.example.com","SINCE":"2027-01-05"},
"mcpServers":[
 {"name":"github","kind":"http","url":"https://api.githubcopilot.com/mcp/","headers":{"values":{"Authorization":"Bearer paddock-placeholder-GITHUB_TOKEN"}},"enabled":true},
 {"name":"files","kind":"stdio","command":"npx","args":{"values":["mcp-files","${HOME}"]},"env":{"values":{"TOKEN":"paddock-placeholder-FILES_TOKEN"}}}],
"plugins":[{"name":"code-review","source":"acme"},{"name":"fmt","enabled":true}],"marketplaces":[{"name":"acme","source":"acme/plugins"}],
"skills":[{"name":"release","enabled":true},{"name":"triage"}],"askUserTimeout":"600"}`
	config := &corev1.Config{}
	if err := protojson.Unmarshal([]byte(want), config); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(d.Config, config) {
		t.Errorf("config\n%v\nwant\n%v", protojson.Format(d.Config), protojson.Format(config))
	}
	if d.Name != "code-maintainer" || d.Description != "Keeps the repositories tidy." || d.Harness != "claude-code" || d.Instructions != "AGENTS.md" || d.Setup != "setup.sh" {
		t.Errorf("%+v", d)
	}
	if len(d.SkillPaths) != 2 || d.SkillPaths["release"] != "skills/release" || d.SkillPaths["triage"] != "shared/triage" {
		t.Errorf("skill paths %v", d.SkillPaths)
	}
	if len(d.Secrets) != 2 || d.Secrets[0].Name != "GITHUB_TOKEN" || d.Secrets[0].Description != "Reads and writes the repositories." || d.Secrets[1].Name != "SLACK_TOKEN" || d.Secrets[1].Description != "" {
		t.Errorf("secrets %v", d.Secrets)
	}
	if len(d.Inbox) != 2 || d.Inbox["github"] != "inbox/github.ts" || d.Inbox["weekly"] != "inbox/weekly.mjs" {
		t.Errorf("inbox %v", d.Inbox)
	}
}

func TestReadTakesASmallFile(t *testing.T) {
	for name, doc := range map[string]string{
		"a bare agent's":     "instructions: AGENTS.md\n",
		"nothing":            "",
		"only a comment":     "# nothing yet\n",
		"emptied sections":   "config:\n  skills:\n  # - name: x\ninbox:\n  # github: inbox/github.ts\nsecrets: []\n",
		"no harness":         "name: x\nconfig: {}\n",
		"an empty rule list": "config:\n  rules: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			d := mustRead(t, yamlTree(doc))
			if d.Config == nil || len(d.Config.GetSkills()) > 0 || len(d.Inbox) > 0 {
				t.Errorf("%+v", d)
			}
			if (d.Config.GetRules() != nil) != strings.Contains(doc, "rules") {
				t.Errorf("rules %v", d.Config.GetRules())
			}
		})
	}
}

func TestReadSaysWhatIsWrong(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"an unknown field", "config:\n  modle: x\n", `paddock.yaml has no field "config.modle". Fields: model, small_model, effort, speed, permission_mode, rules, env, mcp_servers, plugins, marketplaces, skills, ask_user_timeout`},
		{"an unknown field at the top", "nmae: x\n", `paddock.yaml has no field "nmae". Fields: name, description, harness, instructions, environment, config, secrets, inbox`},
		{"an outbox", "outbox:\n  - name: slack\n    target: http\n", `paddock.yaml has no field "outbox". Fields: name, description, harness, instructions, environment, config, secrets, inbox`},
		{"a sandbox", "sandbox:\n  e2b: {}\n", `paddock.yaml has no field "sandbox". Fields: name, description, harness, instructions, environment, config, secrets, inbox`},
		{"a config field at the top", "model: x\n", `paddock.yaml has no field "model". Write it under config, as config.model.`},
		{"an unknown field of an entry", "config:\n  skills:\n    - name: a\n      pth: b\n      path: c\n", `paddock.yaml has no field "config.skills[0].pth". Fields: name, path, enabled`},
		{"the old scheduler", "scheduler:\n  - name: x\n", `paddock.yaml has no field "scheduler". A schedule is an inbox entry: list its function under inbox, as in weekly: inbox/weekly.ts. README.md has an example of the function.`},
		{"the old inbox", "inbox:\n  - name: github\n    source: github\n", `paddock.yaml:2: inbox is a list, but it maps each entry's name to its function's file, as in github: inbox/github.ts. README.md has examples of the functions.`},
		{"an entry that is no path", "inbox:\n  github: { file: x }\n", `paddock.yaml:2: inbox.github must be the path of a file, such as inbox/github.ts.`},
		{"an entry without a file", "inbox:\n  github:\n", `paddock.yaml:2: inbox.github must be the path of a file, such as inbox/github.ts.`},
		{"an entry's name", "inbox:\n  GitHub_1: inbox/github.ts\n", `paddock.yaml:2: inbox has GitHub_1, but a name is 1 to 64 of a-z, 0-9 and "-", and neither starts nor ends with "-".`},
		{"an entry that is no module", "inbox:\n  github: inbox/github.py\n", `paddock.yaml:2: inbox.github is inbox/github.py, but a function is a TypeScript or JavaScript module: a file ending in .ts, .mts, .js, .mjs.`},
		{"an entry twice", "inbox:\n  a: inbox/a.ts\n  a: inbox/b.ts\n", `paddock.yaml:3: inbox.a is written twice, on line 2 too. Keep one of the two.`},
		{"an absolute path", "instructions: /home/user/.paddock/AGENTS.md\n", `paddock.yaml:1: instructions is /home/user/.paddock/AGENTS.md, but a path here is relative to paddock.yaml, such as AGENTS.md.`},
		{"a path that leaves", "environment:\n  setup: ../setup.sh\n", `paddock.yaml:2: environment.setup is ../setup.sh, which is outside this directory. Move it inside, and give its new path.`},
		{"a path git ignores", "instructions: memory/MEMORY.md\n", `paddock.yaml:1: instructions is memory/MEMORY.md, but git ignores memory here, so no commit can have it. Move it, and give its new path.`},
		{"a value outside its list", "config:\n  effort: hgh\n", `paddock.yaml:2: config.effort must be one of low, medium, high, xhigh, max, not hgh.`},
		{"a harness", "harness: claude\n", `paddock.yaml:1: harness must be one of claude-code, codex, pi, native, not claude.`},
		{"a number as a string", "config:\n  env:\n    PORT: 8080\n", `paddock.yaml:3: config.env.PORT must be a string. Put 8080 in quotes to make it a string.`},
		{"a string as a number", "config:\n  ask_user_timeout: soon\n", `paddock.yaml:2: config.ask_user_timeout must be a whole number of seconds, 1 or more.`},
		{"a flag", "config:\n  plugins:\n    - name: x\n      enabled: \"yes\"\n", `paddock.yaml:4: config.plugins[0].enabled must be true or false.`},
		{"skills as a mapping", "config:\n  skills:\n    release: skills/release\n", `paddock.yaml:3: config.skills must be a list, with a skill's name and path behind each "-".`},
		{"a skill as a string", "config:\n  skills:\n    - release\n", `paddock.yaml:3: config.skills[0] must be a mapping, such as {name: release, path: skills/release}.`},
		{"a skill without a path", "config:\n  skills:\n    - name: release\n", `paddock.yaml:3: config.skills[0] has no path, which it needs.`},
		{"a skill twice", "config:\n  skills:\n    - {name: a, path: b}\n    - {name: a, path: c}\n", `paddock.yaml:4: config.skills[1] is called a, like another one before it. Give it a name of its own.`},
		{"a secret as a string", "secrets: [GITHUB_TOKEN]\n", `paddock.yaml:1: secrets[0] must be a mapping, such as name: GITHUB_TOKEN.`},
		{"a secret's value", "secrets:\n  - name: A\n    value: b\n", `paddock.yaml has no field "secrets[0].value". Fields: name, description`},
		{"a variable's name", "config:\n  env:\n    MY-VAR: x\n", `paddock.yaml:3: config.env has MY-VAR, but the name of an environment variable is up to 128 letters, digits and _, and does not start with a digit.`},
		{"paddock's variable", "secrets:\n  - name: PADDOCK_SESSION_ID\n", `paddock.yaml:2: secrets[0].name is PADDOCK_SESSION_ID, which paddock sets itself. Use another name.`},
		{"paddock's variable in env", "config:\n  env:\n    HOME: /srv\n", `paddock.yaml:3: config.env is HOME, which paddock sets itself. Use another name.`},
		{"a long value", "config:\n  env:\n    A: " + strings.Repeat("x", 17<<10) + "\n", `paddock.yaml:3: config.env.A is 17 KiB, more than the 16 KiB a value may be. Put it in a file.`},
		{"a variable twice", "config:\n  env:\n    A: x\nsecrets:\n  - name: A\n", `paddock.yaml:5: secrets[0].name is A, which is there twice. A name is in config.env or in secrets, once.`},
		{"a secret in a variable", "config:\n  env:\n    TOKEN: ${secrets.GITHUB_TOKEN}\n", `paddock.yaml:3: config.env.TOKEN refers to the secret GITHUB_TOKEN, but env holds plain text. Take it out: every secret is already an environment variable of its own name, here $GITHUB_TOKEN.`},
		{"a secret as GitHub Actions has it", "config:\n  env:\n    AUTH: Bearer ${{ secrets.GITHUB_TOKEN }}\n", `paddock.yaml:3: config.env.AUTH refers to the secret GITHUB_TOKEN, but env holds plain text. Take it out: every secret is already an environment variable of its own name, here $GITHUB_TOKEN.`},
		{"a server without a kind", "config:\n  mcp_servers:\n    - name: a\n      command: b\n", `paddock.yaml:3: config.mcp_servers[0] has no kind, which it needs.`},
		{"a server's address", "config:\n  mcp_servers:\n    - name: a\n      kind: http\n      url: http://example.com\n", `paddock.yaml:5: config.mcp_servers[0].url must be an https URL, or an http URL of localhost, 127.0.0.1 or ::1.`},
		{"a server of two kinds", "config:\n  mcp_servers:\n    - name: a\n      kind: http\n      url: https://example.com\n      command: npx\n", `paddock.yaml:3: config.mcp_servers[0] has command, but its kind is http, which takes url and headers.`},
		{"paddock's server", "config:\n  mcp_servers:\n    - {name: paddock, kind: stdio, command: x}\n", `paddock.yaml:3: config.mcp_servers[0] is called paddock, the name of the server every session has. Give it another name.`},
		{"a reference to env", "config:\n  mcp_servers:\n    - name: a\n      kind: stdio\n      command: b\n      args: [\"${env.HOST}\"]\n", `paddock.yaml:6: config.mcp_servers[0].args[0] uses ${env.HOST}, which an MCP server cannot. Write the value itself.`},
		{"a shell variable", "config:\n  mcp_servers:\n    - name: a\n      kind: stdio\n      command: b\n      args: [\"${HOME}/x\"]\n", `paddock.yaml:6: config.mcp_servers[0].args[0] has ${HOME}, which is not ${secrets.NAME}. For a literal ${, write $${.`},
		{"a marketplace's source", "config:\n  marketplaces:\n    - {name: a, source: ./plugins}\n", `paddock.yaml:3: config.marketplaces[0].source is ./plugins, but a source is a public Git repository: owner/repo on GitHub, or its URL, such as https://github.com/acme/plugins.`},
		{"a repository without its scheme", "config:\n  marketplaces:\n    - name: a\n      source: github.com/acme/plugins\n", `paddock.yaml:4: config.marketplaces[0].source is github.com/acme/plugins, but a source is a public Git repository: owner/repo on GitHub, or its URL, such as https://github.com/acme/plugins.`},
		{"a long description", "description: " + strings.Repeat("é", 1001) + "\n", `paddock.yaml:1: description has 1,001 characters, more than 1,000.`},
		{"an alias", "config:\n  model: &m x\n  small_model: *m\n", `paddock.yaml:3: config.small_model is a YAML alias, *m, which is not supported. Write the value out.`},
		{"a merge key", "config:\n  <<: {model: x}\n", `paddock.yaml:2: config uses the YAML merge key <<, which is not supported. Write the fields out.`},
		{"no mapping", "- a\n", `paddock.yaml:1: the file must be a mapping of fields, such as instructions: AGENTS.md.`},
		{"no YAML", "config:\n  model: a: b\n", `paddock.yaml:2: this is not valid YAML: mapping values are not allowed in this context.`},
		{"two documents", "name: a\n---\nname: b\n", `paddock.yaml:2: a second YAML document starts here. Keep one, without a line ---.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, problems, err := Read(yamlTree(tc.doc))
			if err != nil || len(problems) != 1 || problems[0] != tc.want {
				t.Errorf("%v\n got %s\nwant %s", err, strings.Join(problems, "\n     "), tc.want)
			}
		})
	}
}

// What Claude Code 2.1.352 or Codex 0.179.0 takes as a source, and what neither of them does.
func TestAMarketplaceHasASourceThatAHarnessTakes(t *testing.T) {
	takes := strings.Fields(`acme/plugins acme/plugins#v1 acme/plugins@a/b 1_a-b/.c_d.git https://git.example.com/plugins.git#v1 http://localhost/plugins
		ssh://git@git.example.com:22/plugins git@github.com:acme/plugins.git org-1@github.com:acme/plugins`)
	refuses := strings.Fields(`github.com/acme/plugins github.com/acme github:acme/plugins acme/plugins/sub acme/ acme -a/plugins git://git.example.com/plugins
		git+https://git.example.com/plugins git.example.com:plugins git@github.com/acme/plugins`)
	for i, source := range slices.Concat(takes, refuses) {
		_, problems, err := Read(yamlTree("config:\n  marketplaces:\n    - {name: a, source: \"" + source + "\"}\n"))
		if err != nil || (len(problems) == 0) != (i < len(takes)) {
			t.Errorf("%s: %v %v", source, problems, err)
		}
	}
}

func TestReadReportsEverythingInOrder(t *testing.T) {
	tree := yamlTree("name: Bad Name\nharness: codex\nconfig:\n  modle: x\n  effort: very\n  skills:\n    - {name: ok, path: skills/ok}\n    - {name: ok, path: skills/ok}\ninbox:\n  a: a.txt\n  b: inbox/b.ts\n")
	d, problems, err := Read(tree)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"paddock.yaml:1: name", `paddock.yaml has no field "config.modle"`, "paddock.yaml:5: config.effort", "paddock.yaml:8: config.skills[1]", "paddock.yaml:10: inbox.a"}
	if len(problems) != len(want) {
		t.Fatalf("%d problems:\n%s", len(problems), strings.Join(problems, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(problems[i], w) {
			t.Errorf("problem %d is %q, want %s", i, problems[i], w)
		}
	}
	if d.Harness != "codex" || d.Inbox["b"] != "inbox/b.ts" || d.SkillPaths["ok"] != "skills/ok" {
		t.Errorf("what can be read is not: %+v", d)
	}
	if got, err := Unlisted(tree, d, []string{"inbox/c.ts", "skills/x/SKILL.md"}, map[string][]string{"inbox/b.ts": {"inbox/b.ts"}}); len(got) != 0 || err != nil {
		t.Errorf("a list with a mistake in it says nothing about other files: %v %v", got, err)
	}
}

func TestReadWithoutAFile(t *testing.T) {
	for name, tree := range map[string]Tree{
		"none":      Map(nil),
		"a link":    fake{{"paddock.yaml", ModeLink, "a.yaml"}, {"a.yaml", ModeFile, "name: x\n"}},
		"too large": yamlTree("# " + strings.Repeat("x", maxDocument)),
	} {
		d, problems, err := Read(tree)
		if len(problems) != 1 || err != nil || !proto.Equal(d.Definition, &linkv1.Definition{Config: &corev1.Config{}}) {
			t.Errorf("%s: %v %v %v", name, d, problems, err)
		}
		if _, err := Check(tree, d); err != nil {
			t.Errorf("%s: Check: %v", name, err)
		}
		if more, err := CheckTemplate(tree, d); len(more) != 0 || err != nil {
			t.Errorf("%s: CheckTemplate: %v %v", name, more, err)
		}
		if more, err := Unlisted(tree, d, []string{"AGENTS.md", "inbox/a.ts", "skills/a/SKILL.md"}, nil); len(more) != 0 || err != nil {
			t.Errorf("%s: Unlisted: %v %v", name, more, err)
		}
	}
}
