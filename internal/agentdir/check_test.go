// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const skill = "---\nname: release\ndescription: Ships a release.\n---\nRun the script.\n"

func maintainer(more ...fake) fake {
	return fake{
		{"paddock.yaml", ModeFile, "name: maintainer\nharness: codex\ninstructions: AGENTS.md\nenvironment: {setup: setup.sh}\nconfig:\n  skills:\n    - name: release\n      path: skills/release\ninbox:\n  github: inbox/github.ts\n"},
		{"AGENTS.md", ModeFile, "Be brief.\n"},
		{"setup.sh", ModeExecutable, "true\n"},
		{"skills/release/SKILL.md", ModeFile, skill},
		{"inbox/github.ts", ModeFile, "import { text } from \"../lib/text\";\nexport default () => text;\n"},
		{"lib/text.ts", ModeFile, "export const text = 1;\n"},
	}.with(more...)
}

func (f fake) without(paths ...string) fake {
	return slices.DeleteFunc(slices.Clone(f), func(e struct {
		path    string
		mode    uint32
		content string
	}) bool {
		return slices.Contains(paths, e.path)
	})
}

func (f fake) change(path, content string) fake {
	return f.without(path).with(fake{{path, ModeFile, content}})
}

func check(t *testing.T, how func(Tree, *Definition) ([]string, error), tree Tree) []string {
	t.Helper()
	d, unreadable, err := Read(tree)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := how(tree, d)
	if err != nil {
		t.Fatal(err)
	}
	return append(unreadable, problems...)
}

func TestCheckAcceptsADirectory(t *testing.T) {
	tree := maintainer(files("notes/a.md", "status.md", "docs/README.md", "x/memory/y"), links("CLAUDE.md", "AGENTS.md", "skills/release/text.ts", "../../lib/text.ts", "gone", "nothing"))
	if got := check(t, Check, tree); len(got) > 0 {
		t.Errorf("a commit: %s", strings.Join(got, "\n"))
	}
	if got := check(t, Check, Map(map[string][]byte{"paddock.yaml": []byte("instructions: AGENTS.md\n"), "AGENTS.md": nil})); len(got) > 0 {
		t.Errorf("a bare agent: %s", strings.Join(got, "\n"))
	}
	if got := check(t, CheckTemplate, maintainer()); len(got) > 0 {
		t.Errorf("a template: %s", strings.Join(got, "\n"))
	}
}

func TestCheckSaysWhatIsWrong(t *testing.T) {
	const ignoredTail = " cannot be in a commit: git ignores it, because it is not part of your definition. Take it out with git rm -r --cached "
	for _, tc := range []struct {
		name string
		tree fake
		want string
	}{
		{"the README", maintainer(files("README.md")), "README.md" + ignoredTail + "README.md."},
		{"the README in capitals", maintainer(files("readme.MD")), "readme.MD" + ignoredTail + "readme.MD."},
		{"status", maintainer(files("status/a", "status/inbox/b", "status/c")), "status/a and 2 more in status" + ignoredTail + "status."},
		{"memory", maintainer(files("memory/MEMORY.md")), "memory/MEMORY.md" + ignoredTail + "memory."},
		{"a link in memory's place", maintainer(links("memory", "notes")), "memory" + ignoredTail + "memory."},
		{"sessions", maintainer(files("sessions/x/y")), "sessions/x/y" + ignoredTail + "sessions."},
		{"packages", maintainer(files("tools/node_modules/a/b.js", "tools/node_modules/a/c.js")), "tools/node_modules/a/b.js and 1 more in tools/node_modules cannot be in a commit: packages are installed from package.json and package-lock.json. Take it out with git rm -r --cached tools/node_modules."},
		{"a submodule", maintainer(fake{{"vendor/x", ModeSubmodule, ""}}), "vendor/x is a git submodule, which is not supported. Take it out with git rm --cached vendor/x, and commit its files instead."},
		{"an absolute link", maintainer(links("a", "/etc/passwd")), "a is a symbolic link to /etc/passwd. Make the target relative, or put the file itself there."},
		{"a link that leaves", maintainer(links("lib/a", "../../x")), "lib/a is a symbolic link to ../../x, which is outside this directory. Put the file itself there instead."},
		{"a link that leaves and comes back", maintainer(links("lib/a", "../../w/lib/text.ts")), "lib/a is a symbolic link to ../../w/lib/text.ts, which is outside this directory. Put the file itself there instead."},
		{"a link through a link", maintainer(links("a", "lib", "b", "a/text.ts")), "b is a symbolic link that goes through another one, a. Point it at the file itself."},
		{"a link to a link", maintainer(links("a", "AGENTS.md", "b", "a")), "b is a symbolic link that goes through another one, a. Point it at the file itself."},
		{"a link to itself", maintainer(links("a", "a")), "a is a symbolic link that goes through another one, a. Point it at the file itself."},
		{"git's directory", maintainer(files("lib/.git/config")), "lib/.git/config uses a name that git keeps for itself. Rename it."},
		{"git's directory in capitals", maintainer(files(".GIT/config")), ".GIT/config uses a name that git keeps for itself. Rename it."},
		{"git's directory on Windows", maintainer(files("git~1/config")), "git~1/config uses a name that git keeps for itself. Rename it."},
		{"git's directory on NTFS", maintainer(files(".git::$INDEX_ALLOCATION/config")), ".git::$INDEX_ALLOCATION/config uses a name that git keeps for itself. Rename it."},
		{"git's directory with a hidden character", maintainer(files(".g\u200cit/config")), `".g\u200cit/config" uses a name that git keeps for itself. Rename it.`},
		{"a path that leaves", maintainer(files("../x")), "../x cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it."},
		{"a control character", maintainer(files("a\nb")), `"a\nb" cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it.`},
		{"a name that is not text", maintainer(files("a\xff")), `"a\xff" cannot be the name of a file here. A name is UTF-8 text without control characters. Rename it.`},
		{"a file and a directory", maintainer(files("lib")), "lib is both a file and a directory."},
		{"no instructions", maintainer().without("AGENTS.md"), "paddock.yaml names AGENTS.md as instructions, and the commit does not have that file. Add it with git add, or correct the path."},
		{"instructions elsewhere", maintainer(files("docs/agents.md")).without("AGENTS.md"), "paddock.yaml names AGENTS.md as instructions, and the commit does not have that file. Add it with git add, or correct the path. Did you mean docs/agents.md?"},
		{"no function", maintainer().without("inbox/github.ts"), "paddock.yaml names inbox/github.ts as inbox.github, and the commit does not have that file. Add it with git add, or correct the path."},
		{"a directory for a file", maintainer(files("setup.sh/a")).without("setup.sh"), "paddock.yaml names setup.sh as environment.setup, and that is a directory. Name a file."},
		{"a link to nothing", maintainer().without("AGENTS.md").with(links("AGENTS.md", "docs/a.md")), "paddock.yaml names AGENTS.md as instructions, and that is a symbolic link to docs/a.md, which the commit does not have. Put the file itself there, or correct the link."},
		{"a skill without its file", maintainer(files("skills/release/run.sh")).without("skills/release/SKILL.md"), "The skill release needs the file skills/release/SKILL.md, and the commit does not have that file. Add it with git add, or correct the path."},
		{"a skill's file in small letters", maintainer(files("skills/release/skill.md")).without("skills/release/SKILL.md"), "The skill release needs the file skills/release/SKILL.md, and the commit does not have that file. Add it with git add, or correct the path. Did you mean skills/release/skill.md?"},
		{"a skill of another name", maintainer().change("skills/release/SKILL.md", strings.Replace(skill, "release", "ship it", 1)), `skills/release/SKILL.md calls the skill "ship it", and paddock.yaml lists it as release. Give it one name in both.`},
		{"a skill that is a file", maintainer(files("skills/release")).without("skills/release/SKILL.md"), "The path of the skill release is the file skills/release. Name the directory that holds its SKILL.md, such as skills/release."},
		{"a large skill", maintainer(fake{{"skills/release/a.bin", ModeFile, strings.Repeat("x", maxSkill)}}), "The skill release has 4 MiB of files, more than the 4 MiB a skill may have. Move large files out of skills/release."},
		{"inbox entries and no harness", maintainer().change("paddock.yaml", "inbox: {a: inbox/github.ts}\n"), "paddock.yaml lists inbox entries and no harness. A session that a function starts needs one: add harness: claude-code, or codex, pi or native."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := check(t, Check, tc.tree)
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("\n got %s\nwant %s", strings.Join(got, "\n     "), tc.want)
			}
		})
	}
}

type sized struct {
	fake
	files []File
}

func (s sized) Files() []File { return s.files }

func TestCheckLimitsTheDirectory(t *testing.T) {
	many := sized{fake: maintainer()}
	many.files = many.fake.Files()
	for i := range MaxFiles {
		many.files = append(many.files, File{Path: fmt.Sprintf("data/%05d", i), Mode: ModeFile, Size: 1})
	}
	sortFiles(many.files)
	want := "This directory has 10,006 files, more than the 10,000 it may have. Most are in data. Take out what is not needed."
	if got := check(t, Check, many); len(got) != 1 || got[0] != want {
		t.Errorf("%v, want %s", got, want)
	}
	large := sized{fake: maintainer()}
	large.files = append(large.fake.Files(), File{Path: "video.mp4", Mode: ModeFile, Size: MaxBytes})
	want = "This directory has 100 MiB of files, more than the 100 MiB it may have. The largest is video.mp4, 100 MiB. Take out what is not needed."
	if got := check(t, Check, large); len(got) != 1 || got[0] != want {
		t.Errorf("%v, want %s", got, want)
	}
	entries := "harness: pi\ninbox:\n"
	for i := range MaxEntries + 1 {
		entries += fmt.Sprintf("  e%d: inbox/github.ts\n", i)
	}
	want = "paddock.yaml lists 101 inbox entries, more than the 100 an agent may have. Take some out."
	if got := check(t, Check, maintainer().change("paddock.yaml", entries)); len(got) != 1 || got[0] != want {
		t.Errorf("%v, want %s", got, want)
	}
}

func TestCheckReportsAtMostFiftyProblems(t *testing.T) {
	doc := "config:\n"
	for i := range 80 {
		doc += fmt.Sprintf("  field%d: x\n", i)
	}
	got := check(t, Check, yamlTree(doc))
	if len(got) != maxProblems+1 || got[maxProblems] != "and 30 more problems like these." {
		t.Errorf("%d problems, the last is %q", len(got), got[len(got)-1])
	}
}

func TestCheckTemplate(t *testing.T) {
	for _, tc := range []struct {
		name string
		tree fake
		want string
	}{
		{"no name", maintainer().change("paddock.yaml", "harness: pi\n").without("AGENTS.md", "setup.sh", "skills/release/SKILL.md", "inbox/github.ts", "lib/text.ts"), "paddock.yaml has no name, which a template needs. Add it, such as name: code-maintainer."},
		{"no harness", maintainer().change("paddock.yaml", "name: a\n").without("AGENTS.md", "setup.sh", "skills/release/SKILL.md", "inbox/github.ts", "lib/text.ts"), "paddock.yaml has no harness, which a template needs. Add harness: claude-code, or codex, pi or native."},
		{"a file nothing names", maintainer(files("notes.md")), "notes.md is not part of the template: paddock.yaml does not name it, and no function imports it. Leave it out."},
		{"a missing file", maintainer().without("AGENTS.md"), "paddock.yaml names AGENTS.md as instructions, and the template does not have that file. Add it, or correct the path."},
		{"a function that is broken", maintainer().change("inbox/github.ts", "export default (\n"), "inbox github: inbox/github.ts:2:1 Unexpected end of file"},
		{"a function's missing import", maintainer().without("lib/text.ts"), `inbox github: inbox/github.ts:1:22 No file matches "../lib/text". Add it, or correct the path.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := check(t, CheckTemplate, tc.tree)
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("\n got %s\nwant %s", strings.Join(got, "\n     "), tc.want)
			}
		})
	}
}

func TestReleaseHoldsWhatTheDirectoryUses(t *testing.T) {
	tree := maintainer(
		files("notes.md", "lib/unused.ts", "skills/release/run.sh", "skills/draft/SKILL.md", "docs/style.md", "package.json", "package-lock.json", "shared/guide.md"),
		links("skills/release/style.md", "../../docs/style.md", "guide", "shared"),
	).change("inbox/github.ts", "import { text } from \"../lib/text\";\nimport type { T } from \"../lib/types\";\nimport style from \"../guide/guide.md\";\nexport default (x: T) => text + style;\n").
		change("lib/types.ts", "export type T = string;\n")
	d := mustRead(t, tree)
	held, left, problems, err := Release(tree, d)
	if err != nil || len(problems) > 0 {
		t.Fatalf("%v %v", err, problems)
	}
	want := "AGENTS.md docs/style.md guide inbox/github.ts lib/text.ts lib/types.ts package-lock.json package.json paddock.yaml setup.sh shared/guide.md skills/release/SKILL.md skills/release/run.sh skills/release/style.md"
	if got := paths(held); got != want {
		t.Errorf("holds\n%s\nwant\n%s", got, want)
	}
	if got := strings.Join(left, " "); got != "lib/unused.ts notes.md skills/draft/SKILL.md" {
		t.Errorf("leaves out %s", got)
	}
	if got := check(t, CheckTemplate, held); len(got) > 0 {
		t.Errorf("what is held is not a template: %v", got)
	}
}

func TestReleaseReportsEverything(t *testing.T) {
	doc, _ := maintainer().Read("paddock.yaml")
	tree := maintainer(files("notes.md")).without("AGENTS.md").
		change("paddock.yaml", strings.Replace(string(doc), "name: maintainer\n", "", 1)).
		change("inbox/github.ts", "export default (\n")
	want := []string{
		"paddock.yaml has no name, which a template needs. Add it, such as name: code-maintainer.",
		"paddock.yaml names AGENTS.md as instructions, and the template does not have that file. Add it, or correct the path.",
		"inbox github: inbox/github.ts:2:1 Unexpected end of file",
	}
	_, left, problems, err := Release(tree, mustRead(t, tree))
	if err != nil || !slices.Equal(problems, want) {
		t.Errorf("%v\n got %s\nwant %s", err, strings.Join(problems, "\n     "), strings.Join(want, "\n     "))
	}
	if !slices.Contains(left, "notes.md") {
		t.Errorf("leaves out %v", left)
	}
}

func TestReleaseChecksOnlyWhatItHolds(t *testing.T) {
	tree := maintainer(files("node_modules/a/b.js", "vendor/.git/config"), links("absolute", "/etc/passwd", "outside", "../x"))
	held, left, problems, err := Release(tree, mustRead(t, tree))
	if err != nil || len(problems) > 0 || paths(held) != paths(maintainer()) || len(left) != 4 {
		t.Errorf("holds %s, leaves out %v: %v %v", paths(held), left, problems, err)
	}
	const link = "skills/release/style.md is a symbolic link to ../../../style.md, which is outside this directory. Put the file itself there instead."
	tree = maintainer(links("skills/release/style.md", "../../../style.md"))
	if _, _, problems, err := Release(tree, mustRead(t, tree)); err != nil || len(problems) != 1 || problems[0] != link {
		t.Errorf("%v\n got %s\nwant %s", err, strings.Join(problems, "\n     "), link)
	}
}

func paths(t Tree) string {
	var out []string
	for _, f := range t.Files() {
		out = append(out, f.Path)
	}
	return strings.Join(out, " ")
}

func TestUnlisted(t *testing.T) {
	tree := maintainer(files("inbox/lib/verify.ts", "skills/release/more/SKILL.md", "notes.md", "inbox/README.md", "inbox/types.d.ts", "inbox/gh.ts", "skills/triage/SKILL.md"))
	inputs := map[string][]string{"inbox/github.ts": {"inbox/github.ts", "inbox/lib/verify.ts"}}
	for _, tc := range []struct {
		name  string
		added []string
		in    map[string][]string
		want  string
	}{
		{"what does something", []string{"AGENTS.md", "inbox/github.ts", "inbox/lib/verify.ts", "skills/release/SKILL.md", "skills/release/more/SKILL.md", "notes.md", "inbox/README.md", "inbox/types.d.ts"}, inputs, ""},
		{"a function", []string{"inbox/gh.ts"}, inputs, "inbox/gh.ts is new and not listed in paddock.yaml, so it would do nothing. List it under inbox, or delete it."},
		{"a function that nobody bundled yet", []string{"inbox/gh.ts"}, nil, "inbox/gh.ts is new and not listed in paddock.yaml, so it would do nothing. List it under inbox, or delete it."},
		{"a function while an entry cannot be read", []string{"inbox/gh.ts"}, map[string][]string{}, ""},
		{"a skill", []string{"skills/triage/SKILL.md"}, inputs, "skills/triage/SKILL.md is new and not listed in paddock.yaml, so it would do nothing. List it under config.skills as {name: triage, path: skills/triage}, or delete it."},
	} {
		if got := unlisted(t, tree, tc.in, tc.added...); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	for p, tree := range map[string]fake{
		"inbox/again.ts": maintainer(links("inbox/again.ts", "github.ts")),
		"inbox/table.ts": maintainer(files("inbox/table.ts")).
			change("inbox/github.ts", "import { readFileSync } from \"node:fs\";\nexport default () => readFileSync(new URL(\"./table.ts\", import.meta.url), \"utf8\");\n"),
	} {
		if got, want := unlisted(t, tree, nil, p), p+" is new and not listed in paddock.yaml, so it would do nothing. List it under inbox, or delete it."; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	want := "AGENTS.md is new and not listed in paddock.yaml, so it would do nothing. Set instructions to AGENTS.md, or delete it."
	if got := unlisted(t, files("paddock.yaml", "AGENTS.md").change("paddock.yaml", ""), nil, "AGENTS.md"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func unlisted(t *testing.T, tree Tree, imports map[string][]string, added ...string) string {
	t.Helper()
	got, err := Unlisted(tree, mustRead(t, tree), added, imports)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(got, "\n")
}

func TestWhatATemplateHoldsIsListed(t *testing.T) {
	const importing = "import text from \"%s\";\nexport default () => text;\n"
	document, _ := maintainer().Read("paddock.yaml")
	for name, tree := range map[string]fake{
		"the instructions are a link": maintainer(links("CLAUDE.md", "AGENTS.md")).
			change("paddock.yaml", strings.Replace(string(document), "AGENTS.md", "CLAUDE.md", 1)),
		"a skill behind a link": maintainer(links(".claude/skills", "../skills")).
			change("paddock.yaml", strings.Replace(string(document), "path: skills", "path: .claude/skills", 1)),
		"a skill whose directory is a link to another": maintainer(links("skills/ship", "release")).
			change("paddock.yaml", strings.Replace(string(document), "path: skills/release", "path: skills/ship", 1)),
		"a skill has a module of the inbox": maintainer(files("inbox/tool.ts"), links("skills/release/tool.ts", "../../inbox/tool.ts")),
		"a function imports a skill": maintainer(files("skills/triage/SKILL.md")).
			change("inbox/github.ts", fmt.Sprintf(importing, "../skills/triage/SKILL.md")).without("lib/text.ts"),
		"a function imports the instructions of others": maintainer(files("ABOUT.md")).
			change("paddock.yaml", strings.Replace(string(document), "AGENTS.md", "ABOUT.md", 1)).
			change("inbox/github.ts", fmt.Sprintf(importing, "../AGENTS.md")).without("lib/text.ts"),
		"a function imports a module of the inbox": maintainer().
			change("inbox/github.ts", "import { text } from \"./slack\";\nexport default () => text;\n").
			change("inbox/slack.ts", "export const text = 1;\n").without("lib/text.ts"),
	} {
		if got := check(t, CheckTemplate, tree); len(got) > 0 {
			t.Errorf("%s: not a template: %v", name, got)
		}
		if got := unlisted(t, tree, nil, strings.Fields(paths(tree))...); got != "" {
			t.Errorf("%s: %s", name, got)
		}
	}
}
