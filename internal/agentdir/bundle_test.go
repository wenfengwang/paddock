// SPDX-License-Identifier: AGPL-3.0-only

package agentdir

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func functions(pairs ...string) fake {
	f := make(fake, len(pairs)/2)
	for i := range f {
		f[i].path, f[i].mode, f[i].content = pairs[2*i], ModeFile, pairs[2*i+1]
	}
	return f
}

func mustBundle(t *testing.T, tree Tree, file string) *Module {
	t.Helper()
	m, problems, err := Bundle(tree, file)
	if err != nil || len(problems) > 0 {
		t.Fatalf("Bundle: %v\n%s", err, strings.Join(problems, "\n"))
	}
	return m
}

func node(t *testing.T, code []byte, script string) string {
	t.Helper()
	bin, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("PADDOCK_REQUIRE_NODE") != "" {
			t.Fatal(err)
		}
		t.Skip("no node here")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "module.mjs"), code, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--enable-source-maps", "--input-type=module", "-e", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return string(out)
}

func TestBundleRunsInNode(t *testing.T) {
	tree := functions(
		"inbox/gh.ts", `import { createHmac } from "node:crypto";
import fs from "fs";
import * as sources from "@paddockai/primitives/sources";
import { greet } from "../lib/greet.js";
import data from "../lib/data.json";
import text from "../lib/note.md";
const legacy = require("../lib/legacy.cjs");
export default async (name: string) => {
  const { late } = await import("../lib/late");
  return [greet(name), data.n, text.trim(), legacy, late, typeof sources, typeof fs.readFileSync, createHmac("sha256", "k").update("v").digest("hex").length].join(" ");
};
export const fail = () => greet("");
`,
		"lib/greet.ts", `interface Named { name: string }

export function greet(name: string): string {
  const it: Named = { name };
  if (!it.name) throw new Error("nobody");
  return "hello " + it.name;
}
`,
		"lib/data.json", `{"n": 3}`,
		"lib/note.md", "a note\n",
		"lib/legacy.cjs", "module.exports = 'old';\n",
		"lib/late.ts", "export const late: string = 'late';\n",
	)
	m := mustBundle(t, tree, "inbox/gh.ts")
	out := node(t, m.Code, `const m = await import("./module.mjs"); console.log(await m.default("you")); try { m.fail() } catch (e) { console.log(e.stack) }`)
	first, stack, _ := strings.Cut(out, "\n")
	if first != "hello you 3 a note old late object function 64" {
		t.Errorf("the function says %q", first)
	}
	if !strings.Contains(stack, "lib/greet.ts:5:") || !strings.Contains(stack, "inbox/gh.ts:12:") {
		t.Errorf("the stack does not name the repository's lines:\n%s", stack)
	}
	if want := []string{"inbox/gh.ts", "lib/data.json", "lib/greet.ts", "lib/late.ts", "lib/legacy.cjs", "lib/note.md"}; !slices.Equal(m.Inputs, want) {
		t.Errorf("inputs %v, want %v", m.Inputs, want)
	}
	if len(m.Packages) > 0 {
		t.Errorf("packages %v", m.Packages)
	}
}

const lockFile = `{"packages": {"": {}, "node_modules/zod": {}, "node_modules/@octokit/webhooks": {}, "node_modules/a/node_modules/deep": {}}}`

func TestBundleSaysWhatIsWrong(t *testing.T) {
	packages := functions("package.json", "{}", "package-lock.json", lockFile)
	for _, tc := range []struct {
		name string
		code string
		more fake
		want string
	}{
		{"a syntax error", "export default async (req) => {\n  const x = 1;\n  if (await agent.session(\"a\") { }\n};\n", nil, `inbox/a.ts:3:32 Expected ")" but found "{"`},
		{"a syntax error in what it imports", "import \"../lib/b\";\nexport default 1;\n", functions("lib/b.ts", "let = = 1;\n"), `lib/b.ts:1:7 Unexpected "="`},
		{"no default export", "export const run = 1;\n", nil, "inbox/a.ts has no default export, so there is nothing to run. Write export default in front of the function."},
		{"an empty file", "", nil, "inbox/a.ts has no default export, so there is nothing to run. Write export default in front of the function."},
		{"an export that is not there", "import { c } from \"../lib/b\";\nexport default c;\n", functions("lib/b.ts", "export const b = 1;\n"), `inbox/a.ts:1:10 No matching export in "lib/b.ts" for import "c"`},
		{"a missing file", "import \"./b\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 No file matches "./b". Add it, or correct the path.`},
		{"a file elsewhere", "import \"./b\";\nexport default 1;\n", files("lib/b"), `inbox/a.ts:1:8 No file matches "./b". Add it, or correct the path. Did you mean lib/b?`},
		{"a file outside", "import \"../../b\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "../../b" is outside this directory. Move the file inside, and import it from there.`},
		{"an absolute path", "import \"/etc/passwd\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "/etc/passwd" is an absolute path. Import a file of this directory by its path from this file, such as "./lib/github.ts".`},
		{"a URL", "import \"https://esm.sh/zod\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "https://esm.sh/zod" cannot be imported. A function imports files of this directory, npm packages, @paddockai/primitives/sources and Node's own modules.`},
		{"code in a URL", "import \"data:text/javascript,1\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "data:text/javascript,1" cannot be imported. A function imports files of this directory, npm packages, @paddockai/primitives/sources and Node's own modules.`},
		{"a style sheet", "import \"./a.css\";\nexport default 1;\n", files("inbox/a.css"), `inbox/a.ts:1:8 inbox/a.css cannot be imported. A function imports .cts, .cjs, .ts, .mts, .js, .mjs, .json, .md and .txt files.`},
		{"a path known only later", "export default (x) => import(`./${x}.ts`);\n", files("inbox/b.ts"), "inbox/a.ts:1:23 This import() has a path that is known only when it runs, so the file cannot be made part of the function. Write the path out as a string."},
		{"a required path known only later", "export default (x) => require(\"./\" + x);\n", files("inbox/b.ts"), "inbox/a.ts:1:23 This require() has a path that is known only when it runs, so the file cannot be made part of the function. Write the path out as a string."},
		{"a test helper", "import \"@paddockai/primitives/testing\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "@paddockai/primitives/testing" is for tests and cannot be part of a function.`},
		{"a part of primitives that is not there", "import \"@paddockai/primitives/slack\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 There is no "@paddockai/primitives/slack". There is @paddockai/primitives/sources.`},
		{"primitives itself", "import \"@paddockai/primitives\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 There is no "@paddockai/primitives". There is @paddockai/primitives/sources.`},
		{"a package without package.json", "import \"zod/v4\";\nexport default 1;\n", nil, `inbox/a.ts:1:8 "zod" is an npm package, and there is no package.json. Run npm install zod, and commit package.json and package-lock.json.`},
		{"a package without a lock file", "import \"zod\";\nexport default 1;\n", files("package.json"), `inbox/a.ts:1:8 "zod" is an npm package, and there is no package-lock.json, which says what to install. Run npm install zod, and commit package.json and package-lock.json.`},
		{"a package with a broken lock file", "import \"zod\";\nexport default 1;\n", files("package.json", "package-lock.json"), `inbox/a.ts:1:8 "zod" is an npm package, and package-lock.json is not valid JSON. Run npm install zod, and commit package.json and package-lock.json.`},
		{"a package that is not installed", "import \"@octokit/rest/x\";\nexport default 1;\n", packages, `inbox/a.ts:1:8 "@octokit/rest" is an npm package that package-lock.json does not have. Run npm install @octokit/rest, and commit package.json and package-lock.json.`},
		{"a package that only another one has", "import \"deep\";\nexport default 1;\n", packages, `inbox/a.ts:1:8 "deep" is an npm package that package-lock.json does not have. Run npm install deep, and commit package.json and package-lock.json.`},
		{"too much code", "import \"./b\";\nexport default 1;\n", functions("inbox/b.ts", "//"+strings.Repeat("x", maxSource)), `inbox/a.ts:1:8 The function and what it imports are more than 2 MiB. Take out what it does not need.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, problems, err := Bundle(functions("inbox/a.ts", tc.code).with(tc.more), "inbox/a.ts")
			if err != nil || m != nil || len(problems) != 1 || problems[0] != tc.want {
				t.Errorf("%v\n got %s\nwant %s", err, strings.Join(problems, "\n     "), tc.want)
			}
		})
	}
}

func TestBundleReportsEveryProblem(t *testing.T) {
	_, problems, err := Bundle(functions("inbox/a.ts", "import \"./b\";\nimport \"./c\";\nimport \"../lib/d\";\nexport default 1;\n", "lib/d.ts", "import \"./e\";\n"), "inbox/a.ts")
	if err != nil || len(problems) != 3 {
		t.Errorf("%v\n%s", err, strings.Join(problems, "\n"))
	}
}

func TestBundleReadsNothingFromTheDisk(t *testing.T) {
	disk := t.TempDir()
	secret := filepath.Join(disk, "secret.json")
	if err := os.WriteFile(secret, []byte(`{"version":3,"sources":["TOPSECRET.ts"],"sourcesContent":["TOPSECRET"],"mappings":"AAAA","names":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disk, "tsconfig.json"), []byte(`{"compilerOptions":{"jsxFactory":"TOPSECRET"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(disk)
	for name, tree := range map[string]fake{
		"a source map":          functions("inbox/a.ts", "export default 1;\n//# sourceMappingURL=file://"+secret+"\n"),
		"a source map, old":     functions("inbox/a.ts", "export default 1;\n//@ sourceMappingURL="+secret+"\n"),
		"a source map, block":   functions("inbox/a.ts", "export default 1;\n/*# sourceMappingURL="+secret+" */\n"),
		"a source map imported": functions("inbox/a.ts", "import './b.js';\nexport default 1;\n", "inbox/b.js", "globalThis.x = 1;\n//# sourceMappingURL=../secret.json\n"),
	} {
		m := mustBundle(t, tree, "inbox/a.ts")
		_, comment, _ := strings.Cut(string(m.Code), "base64,")
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(comment))
		if err != nil || strings.Contains(string(raw), "TOPSECRET") || strings.Contains(string(m.Code), "TOPSECRET") {
			t.Errorf("%s: %v %s", name, err, raw)
		}
	}
	for _, link := range []string{secret, "../../" + strings.TrimPrefix(secret, "/")} {
		tree := functions("inbox/a.ts", "import x from \"./b.json\";\nexport default x;\n").with(links("inbox/b.json", link))
		if _, problems, err := Bundle(tree, "inbox/a.ts"); err != nil || len(problems) != 1 || !strings.Contains(problems[0], `No file matches "./b.json"`) {
			t.Errorf("a link to %s: %v %v", link, problems, err)
		}
	}
}

func TestBundleKeepsASourceMapWordInAString(t *testing.T) {
	m := mustBundle(t, functions("inbox/a.ts", "export default () => \"//# sourceMappingURL=x\";\n"), "inbox/a.ts")
	if out := node(t, m.Code, `console.log((await import("./module.mjs")).default())`); out != "//# sourceMappingURL=x\n" {
		t.Errorf("the function says %q", out)
	}
}

func TestBundleListsPackages(t *testing.T) {
	tree := functions("package.json", "{}", "package-lock.json", lockFile, "inbox/a.ts",
		"import { z } from \"zod/v4\";\nimport type { Schema } from \"not-installed\";\nimport \"../lib/b\";\nexport default (x: Schema) => z.parse(x);\n", "lib/b.ts", "export * from \"@octokit/webhooks\";\n")
	m := mustBundle(t, tree, "inbox/a.ts")
	if want := []string{"@octokit/webhooks", "zod"}; !slices.Equal(m.Packages, want) {
		t.Errorf("packages %v, want %v", m.Packages, want)
	}
	for _, kept := range []string{`from "zod/v4"`, `"@octokit/webhooks"`} {
		if !strings.Contains(string(m.Code), kept) {
			t.Errorf("the bundle has no import of %s", kept)
		}
	}
	if want := []string{"inbox/a.ts", "lib/b.ts"}; !slices.Equal(m.Inputs, want) {
		t.Errorf("inputs %v, want %v", m.Inputs, want)
	}
}

func TestBundleDigest(t *testing.T) {
	base := functions("inbox/a.ts", "import { b } from \"../lib/b\";\nexport default () => b;\n", "lib/b.ts", "export const b = 1;\n", "package.json", "{}", "package-lock.json", lockFile)
	digest := func(tree Tree) string { return mustBundle(t, tree, "inbox/a.ts").Digest }
	if digest(base) == digest(base.change("inbox/a.ts", "import \"zod\";\nexport default 1;\n")) {
		t.Error("two functions have one digest")
	}
	for _, tc := range []struct {
		name  string
		a, b  fake
		equal bool
	}{
		{"a comment", base, base.change("lib/b.ts", "// one\nexport const b = 1;\n"), true},
		{"a type", base, base.change("lib/b.ts", "export type T = 1;\nexport const b = 1;\n"), true},
		{"a value", base, base.change("lib/b.ts", "export const b = 2;\n"), false},
		{"another file", base, base.with(files("lib/c.ts")), true},
		{"packages it does not use", base, base.change("package-lock.json", "{}"), true},
	} {
		if (digest(tc.a) == digest(tc.b)) != tc.equal {
			t.Errorf("%s: equal is %v, want %v", tc.name, !tc.equal, tc.equal)
		}
	}
}

func TestBundleSourceMap(t *testing.T) {
	const source = "import { b } from \"../b\";\nexport default (x: number) => b + x; //# sourceMappingURL=y\n"
	m := mustBundle(t, functions("inbox/a.ts", source).with(links("b.ts", "lib/b.ts"), functions("lib/b.ts", "export const b: number = 1;\n")), "inbox/a.ts")
	_, comment, _ := strings.Cut(string(m.Code), "\n//# sourceMappingURL=data:application/json;base64,")
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(comment))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Sources, SourcesContent []string }
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if want := []string{"lib/b.ts", "inbox/a.ts"}; !slices.Equal(got.Sources, want) || got.SourcesContent[1] != source {
		t.Errorf("%v %q", got.Sources, got.SourcesContent)
	}
	if want := []string{"b.ts", "inbox/a.ts", "lib/b.ts"}; !slices.Equal(m.Inputs, want) {
		t.Errorf("inputs %v, want %v", m.Inputs, want)
	}
}
