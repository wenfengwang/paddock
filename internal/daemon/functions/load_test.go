// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func (s *sandbox) load(files map[string]string) *linkv1.LoadedEntries {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tree, err := agentdir.Dir(s.export(strconv.Itoa(len(files))+s.t.Name(), files))
	if err != nil {
		s.t.Fatal(err)
	}
	return s.Load(ctx, tree, &linkv1.Definition{Inbox: inboxOf(files)})
}

const (
	form      = ". Write export default async (req, agent) => { … }"
	schedules = "import { schedule } from '@paddockai/primitives/sources';\n"
)

func TestLoad(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		want       *linkv1.LoadedEntry
	}{
		{"a function", `import { a } from "../lib/a"; export default () => a;`, &linkv1.LoadedEntry{Inputs: []string{"inbox/github.ts", "lib/a.ts"}}},
		{"a cron", `export default { schedule: { cron: "0 9 * * 1", timezone: "America/New_York" }, fetch() {} };`,
			&linkv1.LoadedEntry{Schedule: &linkv1.EntrySchedule{Cron: "0 9 * * 1", Timezone: "America/New_York"}}},
		{"a moment", `export default { schedule: { at: "2027-03-01T09:00:00-05:00" }, fetch() {} };`,
			&linkv1.LoadedEntry{Schedule: &linkv1.EntrySchedule{At: "2027-03-01T09:00:00-05:00"}}},
		{"schedule", schedules + "export default schedule({ at: '2027-03-01T09:00:00-05:00' }, () => {});",
			&linkv1.LoadedEntry{Schedule: &linkv1.EntrySchedule{At: "2027-03-01T09:00:00-05:00"}}},
		{"a source", `export default new (class { open() {} close() {} fetch() {} })();`, &linkv1.LoadedEntry{Connects: true}},
		{"a source without open", `export default { fetch() {} };`, &linkv1.LoadedEntry{}},

		{"a syntax error", "import { a } from '../lib/a';\nexport default async (req, agent) => {\n  if (a) { console.log(a };\n};",
			&linkv1.LoadedEntry{Error: `inbox/github.ts:3:26 Expected ")" but found "}"`}},
		{"a syntax error in a helper", `import "../lib/broken"; export default () => {};`, &linkv1.LoadedEntry{Error: `lib/broken.ts:2:8 Unexpected "a"`}},
		{"a missing file", "\nimport a from '../lib/none'; export default a;", &linkv1.LoadedEntry{Error: `inbox/github.ts:2:15 No file matches "../lib/none". Add it, or correct the path.`}},
		{"it throws", "const a: any = undefined;\nexport const b = a.b;\nexport default () => {};",
			&linkv1.LoadedEntry{Error: "inbox/github.ts:2:20 TypeError: Cannot read properties of undefined (reading 'b')"}},
		{"it throws Error", "throw new Error('STRIPE_KEY is not set');\nexport default () => {};", &linkv1.LoadedEntry{Error: "inbox/github.ts:1:7 STRIPE_KEY is not set"}},
		{"it throws in a helper", "import { f } from '../lib/a';\nf();\nexport default () => {};", &linkv1.LoadedEntry{Error: "lib/a.ts:2:32 no"}},
		{"it throws a string", "throw 'no';\nexport default () => {};", &linkv1.LoadedEntry{Error: "inbox/github.ts threw a string, not an Error: no"}},
		{"it ends the process", "process.exit(1);\nexport default () => {};", &linkv1.LoadedEntry{Error: "inbox/github.ts:1:9 process.exit(1) was called while it was loading"}},
		{"it waits for nothing", "await new Promise(() => {});\nexport default () => {};",
			&linkv1.LoadedEntry{Error: "inbox/github.ts never finishes loading: a top-level await waits for a promise that nothing settles"}},
		{"it takes too long", "await new Promise((r) => setTimeout(r, 60_000));\nexport default () => {};",
			&linkv1.LoadedEntry{Error: "inbox/github.ts did not finish loading in 10 seconds"}},

		{"no default export", "export const handler = () => {};",
			&linkv1.LoadedEntry{Error: "inbox/github.ts has no default export, so there is nothing to run. Write export default in front of the function."}},
		{"nothing as default export", "export default undefined;", &linkv1.LoadedEntry{Error: "inbox/github.ts has undefined as its default export" + form}},
		{"a class", "export default class { fetch() {} }", &linkv1.LoadedEntry{Error: "inbox/github.ts has a class as its default export" + form}},
		{"a number", "export default 5;", &linkv1.LoadedEntry{Error: "inbox/github.ts has a number as its default export" + form}},
		{"an array", "export default [() => {}];", &linkv1.LoadedEntry{Error: "inbox/github.ts has an object without a fetch function as its default export" + form}},
		{"an object", "export default { handle() {} };", &linkv1.LoadedEntry{Error: "inbox/github.ts has an object without a fetch function as its default export" + form}},
		{"open is no function", "export default { open: true, fetch() {} };",
			&linkv1.LoadedEntry{Error: "inbox/github.ts exports a source whose open is a boolean, not a function"}},
		{"a schedule in a string", "export default { schedule: '* * * * *', fetch() {} };",
			&linkv1.LoadedEntry{Error: "inbox/github.ts exports a source whose schedule is a string, not { cron, timezone } or { at }"}},
		{"a moment as a Date", "export default { schedule: { at: new Date() }, fetch() {} };",
			&linkv1.LoadedEntry{Error: "inbox/github.ts exports a source whose schedule.at is an object, not a string"}},
		{"schedule without a time zone", schedules + "export default schedule(\n  { cron: '0 9 * * 1' },\n  async (tick, agent) => {},\n);",
			&linkv1.LoadedEntry{Error: `inbox/github.ts:2:16 a cron needs a timezone, an IANA name such as "Europe/Berlin"`}},
		{"schedule without a function", schedules + "const weekly = { cron: '0 9 * * 1', timezone: 'UTC' };\nexport default schedule(weekly);",
			&linkv1.LoadedEntry{Error: "inbox/github.ts:3:16 schedule() takes { cron, timezone } or { at }, and then the function to run"}},
		{"an empty schedule", "export default { schedule: { timezone: 'UTC' }, fetch() {} };",
			&linkv1.LoadedEntry{Error: "inbox/github.ts exports a source whose schedule has neither cron nor at"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			out := s.load(map[string]string{
				"inbox/github.ts": tc.code,
				"lib/a.ts":        "export const a = 1;\nexport const f = () => { throw new Error('no'); };",
				"lib/broken.ts":   "\nexport a ;",
			})
			if out.GetError() != "" || len(out.GetEntries()) != 1 {
				t.Fatalf("loaded %v", out)
			}
			got := out.GetEntries()[0]
			bundled := !slices.ContainsFunc([]string{"Unexpected", "Expected", "No file", "nothing to run"}, func(s string) bool { return strings.Contains(tc.want.Error, s) })
			if bundled != strings.HasPrefix(got.GetDigest(), "sha256:") || bundled != (len(got.GetInputs()) > 0) {
				t.Errorf("digest %q, inputs %v", got.GetDigest(), got.GetInputs())
			}
			tc.want.Name, tc.want.File, tc.want.Digest = "github", "inbox/github.ts", got.GetDigest()
			if tc.want.Inputs == nil {
				tc.want.Inputs = got.GetInputs()
			}
			if !proto.Equal(got, tc.want) {
				t.Errorf("loaded\n got %v\nwant %v", got, tc.want)
			}
		})
	}
}

func TestLoadHasTheEnvironmentOfTheCommit(t *testing.T) {
	s := newSandbox(t)
	tree := agentdir.Map(map[string][]byte{"inbox/github.ts": []byte(`if (process.env.FROM_CONFIG !== "yes") throw new Error("no"); export default () => {};`)})
	def := &linkv1.Definition{Config: &corev1.Config{Env: map[string]string{"FROM_CONFIG": "yes"}}, Inbox: map[string]string{"github": "inbox/github.ts"}}
	if out := s.Load(t.Context(), tree, def); len(out.GetEntries()) != 1 || out.GetEntries()[0].GetError() != "" {
		t.Errorf("loaded %v", out)
	}
}

func TestLoadCallsNothingAndLoadsACodeOnce(t *testing.T) {
	s := newSandbox(t)
	mark := filepath.Join(s.root, "mark")
	files := map[string]string{
		"inbox/a.ts": `import { appendFileSync } from "node:fs"; appendFileSync(` + strconv.Quote(mark) + `, "a"); export default () => { throw new Error("called"); };`,
		"inbox/b.ts": `import { appendFileSync } from "node:fs"; appendFileSync(` + strconv.Quote(mark) + `, "b"); export default () => {};`,
	}
	before := s.load(files)
	files["inbox/b.ts"] += "\nconsole.log(1);"
	after := s.load(files)
	if len(before.GetEntries()) != 2 || !proto.Equal(before.GetEntries()[0], after.GetEntries()[0]) || before.GetEntries()[1].GetDigest() == after.GetEntries()[1].GetDigest() {
		t.Errorf("loaded\n%v\n%v", before, after)
	}
	b, err := os.ReadFile(mark)
	loads := strings.Split(string(b), "")
	slices.Sort(loads)
	if err != nil || strings.Join(loads, "") != "abb" {
		t.Errorf("loaded %q, %v, want a once and b twice", b, err)
	}
}

func tarball(t *testing.T, files map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for name, text := range files {
		if err := w.WriteHeader(&tar.Header{Name: "package/" + name, Mode: 0o644, Size: int64(len(text)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, text)
	}
	if w.Close() != nil || z.Close() != nil {
		t.Fatal("tar")
	}
	return b.String()
}

func withPackage(t *testing.T, code string) map[string]string {
	return map[string]string{
		"inbox/github.ts": code,
		"vendor/greet-1.0.0.tgz": tarball(t, map[string]string{
			"package.json": `{"name":"greet","version":"1.0.0","type":"module","main":"index.js","scripts":{"install":"node -e \"require('fs').appendFileSync(process.env.HOME + '/installs', JSON.stringify([process.cwd(), Object.keys(process.env).filter((k) => k.startsWith('PADDOCK_'))]) + '\\n')\""}}`,
			"index.js":     "export const greet = (name) => `hello ${name}`;\nexport const fail = () => { throw new Error('from a package'); };\n",
		}),
		"package.json": `{"dependencies":{"greet":"file:vendor/greet-1.0.0.tgz"}}`,
		"package-lock.json": `{"lockfileVersion":3,"requires":true,"packages":{"":{"dependencies":{"greet":"file:vendor/greet-1.0.0.tgz"}},
			"node_modules/greet":{"version":"1.0.0","resolved":"file:vendor/greet-1.0.0.tgz","hasInstallScript":true}}}`,
	}
}

func TestPackages(t *testing.T) {
	t.Setenv("PADDOCK_CREDENTIAL", "the daemon's own")
	s := newSandbox(t)
	files := withPackage(t, `import { greet, fail } from "greet";
export default async (req) => {
  if (req.method === "PUT") fail();
  return new Response(greet(await req.text()));
};`)
	files["inbox/other.ts"] = `import { greet } from "greet"; greet("x"); export default () => {};`
	files["inbox/plain.ts"] = `export default () => {};`
	loaded := s.load(files)
	for _, e := range loaded.GetEntries() {
		if e.GetError() != "" {
			t.Fatalf("loaded %v", loaded)
		}
	}
	s.use(first, files)
	if res := s.run(post("github", 1, "you")); string(res.GetResponse().GetBody()) != "hello you" {
		t.Errorf("a package: %v", res)
	}
	put := post("github", 2, "you")
	put.GetRequest().Method = "PUT"
	want := "Error: from a package\n    at fail (node_modules/greet/index.js:2:35)\n    at inbox/github.ts:3:29"
	if e := s.run(put).GetError(); e.GetMessage() != want || e.GetFile() != "inbox/github.ts" || e.GetLine() != 3 {
		t.Errorf("an error in a package\n got %v\nwant %s", e, want)
	}
	b, err := os.ReadFile(filepath.Join(s.root, "home", "installs"))
	if err != nil || strings.Count(string(b), "\n") != 1 || !strings.HasSuffix(string(b), `/node_modules/greet",[]]`+"\n") || strings.Contains(string(b), ".paddock") {
		t.Errorf("installs %s, %v, want one", b, err)
	}
}

func TestPackagesThatDoNotLoad(t *testing.T) {
	missing := withPackage(t, "import { greet, bye } from \"greet\";\nexport default () => greet(bye);")
	broken := withPackage(t, `import "greet"; export default () => {};`)
	broken["vendor/greet-1.0.0.tgz"] = tarball(t, map[string]string{"package.json": `{"name":"greet","version":"1.0.0","type":"module","main":"index.js"}`, "index.js": "export const a = ;\n"})
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"no such export": {missing, "inbox/github.ts:1:17 SyntaxError: The requested module 'greet' does not provide an export named 'bye'"},
		"a syntax error": {broken, "a package that inbox/github.ts imports does not load: SyntaxError: Unexpected token ';'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := newSandbox(t).load(tc.files)
			if len(out.GetEntries()) != 1 || out.GetEntries()[0].GetError() != tc.want {
				t.Errorf("loaded %v\nwant %s", out, tc.want)
			}
		})
	}
}

func TestPackagesThatCannotBeInstalled(t *testing.T) {
	s := newSandbox(t)
	files := withPackage(t, `import { greet } from "greet"; export default () => new Response(greet("you"));`)
	files["inbox/plain.ts"] = `export default () => new Response("fine");`
	tgz := files["vendor/greet-1.0.0.tgz"]
	delete(files, "vendor/greet-1.0.0.tgz")
	want := "npm ci failed: npm error code ENOENT\n"
	onlyGithubFails := func(l *linkv1.LoadedEntries) {
		t.Helper()
		if e := l.GetEntries(); len(e) != 2 || !strings.HasPrefix(e[0].GetError(), want) || !strings.Contains(e[0].GetError(), "greet-1.0.0.tgz") ||
			strings.Contains(e[0].GetError(), "complete log") || e[1].GetError() != "" {
			t.Errorf("loaded %v", l)
		}
	}
	onlyGithubFails(s.load(files))
	if left := s.installedPackages(); len(left) != 0 {
		t.Errorf("a failed install left %q", left)
	}

	s.use(second, files, func(v *linkv1.Version) {
		for _, e := range v.Inbox {
			e.Digest = ""
		}
	})
	s.gw.wait(t, "report", func() bool { return len(s.gw.reported) == 1 })
	onlyGithubFails(s.gw.reported[0].GetLoaded())
	for name, fails := range map[string]bool{"github": true, "plain": false} {
		ev := post(name, 1, "")
		ev.Commit = second
		if res := s.run(ev); (res.GetError() != nil) != fails || fails && !strings.HasPrefix(res.GetError().GetMessage(), want) {
			t.Errorf("%s: %v", name, res)
		}
	}

	files["vendor/greet-1.0.0.tgz"] = tgz
	if out := s.load(files); out.GetEntries()[0].GetError() != "" {
		t.Errorf("loaded again %v", out)
	}
}

func withoutNpm(t *testing.T) string {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin
}

func TestPackagesWithoutNpm(t *testing.T) {
	out := newSandbox(t, withoutNpm(t)).load(withPackage(t, `import "greet"; export default () => {};`))
	if want := "npm packages need npm, and there is no npm on the PATH of this sandbox. Install it, or put it on the PATH"; out.GetEntries()[0].GetError() != want {
		t.Errorf("loaded %v, want %s", out, want)
	}
}

func TestAFunctionChangesWithWhatNpmReads(t *testing.T) {
	s := newSandbox(t, withoutNpm(t))
	files := map[string]string{
		"inbox/github.ts": `import "greet"; import "own"; export default () => {};`,
		"inbox/plain.ts":  `export default () => {};`,
		"package.json":    "{}",
		"package-lock.json": `{"packages":{"node_modules/greet":{"resolved":"file:vendor/greet.tgz"},
			"node_modules/own":{"resolved":"vendor/own","link":true},"vendor/own":{}}}`,
		"vendor/greet.tgz":    "",
		"vendor/own/index.js": "",
	}
	before := s.load(files).GetEntries()
	inputs := []string{"inbox/github.ts", ".npmrc", "package-lock.json", "package.json", "vendor/greet.tgz", "vendor/own"}
	if !slices.Equal(before[0].GetInputs(), inputs) {
		t.Errorf("inputs %q, want %q", before[0].GetInputs(), inputs)
	}
	for _, file := range []string{".npmrc", "package-lock.json", "package.json", "vendor/greet.tgz", "vendor/own/index.js"} {
		changed := maps.Clone(files)
		changed[file] += "\n"
		if after := s.load(changed).GetEntries(); after[0].GetDigest() == before[0].GetDigest() || !proto.Equal(after[1], before[1]) {
			t.Errorf("after a change of %s: %v", file, after)
		}
	}
}

func (s *sandbox) installedPackages() []string {
	s.t.Helper()
	var names []string
	dirs, err := os.ReadDir(filepath.Join(s.root, "functions", "packages"))
	if err != nil {
		s.t.Fatal(err)
	}
	for _, d := range dirs {
		names = append(names, d.Name())
	}
	return names
}

func (s *sandbox) later(c *clock.Fake, what string, ok func() bool) {
	s.t.Helper()
	s.gw.wait(s.t, what, func() bool {
		c.Advance(lastReload)
		time.AfterFunc(20*time.Millisecond, s.gw.cond.Broadcast)
		return ok()
	})
}

func TestAnEntryThatDidNotLoadIsLoadedAgain(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Date(2027, 1, 8, 14, 0, 0, 0, time.UTC))
	s.restart(c)
	s.use(first, map[string]string{"inbox/weekly.ts": `import { readFileSync } from "node:fs";
const cron = readFileSync(process.env.HOME + "/cron", "utf8");
export default { schedule: { cron, timezone: "UTC" }, fetch() {} };`}, unknown)
	s.gw.wait(t, "report", func() bool { return len(s.gw.reported) == 1 })
	if l := s.gw.reports()[0].GetLoaded().GetEntries(); len(l) != 1 || !strings.HasPrefix(l[0].GetError(), "inbox/weekly.ts:2:14 ENOENT") || l[0].GetSchedule() != nil {
		t.Fatalf("reported %v", l)
	}
	if err := os.WriteFile(filepath.Join(s.root, "home", "cron"), []byte("0 9 * * 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.later(c, "second report", func() bool { return len(s.gw.reported) == 2 })
	if l := s.gw.reports()[1].GetLoaded().GetEntries(); len(l) != 1 || l[0].GetError() != "" || l[0].GetSchedule().GetCron() != "0 9 * * 1" {
		t.Errorf("reported %v", l)
	}
}

func TestPackagesOfARegistryThatIsBackAgain(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Date(2027, 1, 8, 14, 0, 0, 0, time.UTC))
	s.restart(c)
	files := withPackage(t, `import { greet } from "greet";
export default {
  schedule: { cron: "0 9 * * 1", timezone: "UTC" },
  open: () => ({ greeting: greet("open") }),
  fetch: (req, agent, { state }) => Response.json([greet("you"), state]),
};`)
	tgz := files["vendor/greet-1.0.0.tgz"]
	delete(files, "vendor/greet-1.0.0.tgz")
	var up atomic.Bool
	var asked atomic.Int32
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if !up.Load() {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, tgz)
	}))
	defer registry.Close()
	files["package.json"] = strings.ReplaceAll(files["package.json"], "file:vendor/greet-1.0.0.tgz", "1.0.0")
	files["package-lock.json"] = strings.ReplaceAll(strings.Replace(files["package-lock.json"], `"greet":"file:vendor/greet-1.0.0.tgz"`, `"greet":"1.0.0"`, 1),
		"file:vendor", registry.URL)
	s.use(first, files, unknown)
	s.later(c, "report of the error", func() bool { return len(s.gw.reported) == 1 })
	if l := s.gw.reports()[0].GetLoaded().GetEntries(); len(l) != 1 || !strings.HasPrefix(l[0].GetError(), "npm ci failed: npm error code E404\n") {
		t.Fatalf("reported %v", l)
	}
	if res := s.run(post("github", 1, "")); !strings.HasPrefix(res.GetError().GetMessage(), "npm ci failed: npm error code E404\n") {
		t.Errorf("a run without its packages: %v", res)
	}
	tried := asked.Load()
	s.later(c, "another try", func() bool { return asked.Load() > tried+1 })
	if r := s.gw.reports(); len(r) != 1 {
		t.Errorf("the same error was reported again: %v", r)
	}

	up.Store(true)
	if res := s.run(post("github", 2, "")); string(res.GetResponse().GetBody()) != `["hello you",null]` {
		t.Errorf("a run when the registry is back: %v", res)
	}
	s.later(c, "reports", func() bool { return len(s.gw.reported) == 3 })
	if l := s.gw.reports()[1].GetLoaded().GetEntries(); len(l) != 1 || l[0].GetError() != "" || l[0].GetSchedule().GetCron() != "0 9 * * 1" || !l[0].GetConnects() {
		t.Errorf("reported %v", l)
	}
	if l := s.gw.reports()[2].GetConnections(); len(l) != 1 || l[0].GetName() != "github" || l[0].GetError() != "" {
		t.Errorf("reported %v", l)
	}
	if res := s.run(post("github", 3, "")); string(res.GetResponse().GetBody()) != `["hello you",{"greeting":"hello open"}]` {
		t.Errorf("a run of the source that is open: %v", res)
	}
	tried = asked.Load()
	c.Advance(lastReload)
	time.Sleep(50 * time.Millisecond)
	if n, r := asked.Load(), s.gw.reports(); n != tried || len(r) != 3 {
		t.Errorf("the registry was asked %d times more, reports %v", n-tried, r)
	}
}

func TestWhatNothingUsesGoes(t *testing.T) {
	s := newSandbox(t)
	functions := filepath.Join(s.root, "functions")
	left := func(pattern string) (out []string) {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(functions, pattern))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	age := func() {
		t.Helper()
		old := time.Now().Add(-2 * keepUnused)
		for _, path := range slices.Concat(left("code/*"), left("packages/*/*.mjs"), left("packages/*")) {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	files := withPackage(t, `import { greet } from "greet"; export default () => new Response(greet("you"));`)
	files["inbox/hub.ts"] = hub
	s.use(first, files, unconnected)
	s.settle(first)
	if code, packages := left("code/*"), left("packages/*"); len(code) != 1 || len(packages) != 1 || len(left("packages/*/*.mjs")) != 1 {
		t.Fatalf("code %q, packages %q", code, packages)
	}
	source := left("code/*")[0]
	for _, dir := range []string{"packages/half", "packages/half/node_modules", "packages/young"} {
		if err := os.Mkdir(filepath.Join(functions, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.calls()
	age()
	now := time.Now()
	if err := os.Chtimes(filepath.Join(functions, "packages", "young"), now, now); err != nil {
		t.Fatal(err)
	}

	s.use(second, map[string]string{"inbox/hub.ts": "export default {", "inbox/plain.ts": "export default () => {};"})
	s.settle(second)
	s.restart(nil)
	if code := left("code/*"); len(code) != 2 || !slices.Contains(code, source) {
		t.Errorf("code %q, want that of the source and of the new entry", code)
	}
	if packages := left("packages/*"); len(packages) != 1 || filepath.Base(packages[0]) != "young" {
		t.Errorf("packages %q", packages)
	}

	age()
	s.use(third, nil)
	s.settle(third)
	if got, want := s.calls(), `["close",{"hook":1,"secret":"s3"}]`+"\n"; got != want {
		t.Errorf("calls %s, want %s", got, want)
	}
	s.restart(nil)
	if code := slices.Concat(left("code/*"), left("packages/*")); len(code) != 0 {
		t.Errorf("left %q", code)
	}
}

func TestOldPackagesGoWhileTheDaemonRuns(t *testing.T) {
	s := newSandbox(t)
	version := func(name, code string) map[string]string {
		files := withPackage(t, code)
		files["package.json"] = strings.Replace(files["package.json"], "{", `{"description":"`+name+`",`, 1)
		return files
	}
	versions := map[string]map[string]string{
		"one": version("one", `import { existsSync, writeFileSync } from "node:fs";
export default async () => {
  writeFileSync(process.env.HOME + "/begun", "");
  while (!existsSync(process.env.HOME + "/go")) await new Promise((r) => setTimeout(r, 5));
  return new Response((await import("greet")).greet("you"));
};`),
		"two": version("two", `import "greet"; export default () => {};`), "three": version("three", `import "greet"; export default () => {};`),
		"refused": version("refused", `import "greet"; throw new Error("no"); export default () => {};`),
	}
	folders := map[string]string{}
	left := func() (names []string) {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(s.root, "functions", "packages", "*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, folder := range found {
			b, _ := os.ReadFile(filepath.Join(folder, "package.json"))
			for name := range versions {
				if strings.Contains(string(b), `"`+name+`"`) {
					names, folders[name] = append(names, name), folder
				}
			}
		}
		slices.Sort(names)
		return names
	}
	age := func(names ...string) {
		t.Helper()
		old := time.Now().Add(-2 * keepUnused)
		left()
		for _, name := range names {
			if err := os.Chtimes(folders[name], old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	stays := func(want ...string) {
		t.Helper()
		within(t, "removal", func() bool { return slices.Equal(left(), want) })
	}
	s.use(first, versions["one"])
	s.settle(first)
	age("one")
	s.Run(post("github", 1, ""))
	home := filepath.Join(s.root, "home")
	within(t, "run", func() bool { _, err := os.Stat(filepath.Join(home, "begun")); return err == nil })
	s.use(second, versions["two"])
	s.settle(second)
	age("two")
	s.use(third, versions["three"])
	s.settle(third)
	stays("one", "three")
	if err := os.WriteFile(filepath.Join(home, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := s.finished(post("github", 1, "").GetRef()); string(res.GetResponse().GetBody()) != "hello you" {
		t.Errorf("a run while its packages are not those of the live version: %v", res)
	}

	age("one", "three")
	if out := s.load(versions["refused"]); out.GetEntries()[0].GetError() == "" {
		t.Errorf("loaded %v", out)
	}
	stays("refused", "three")
}

func TestWhatAKilledWriteLeftGoes(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/hub.ts": hub}, unconnected)
	s.settle(first)
	var left []string
	for _, name := range []string{"functions/.runner.mjs-1", "functions/code/.a.mjs-22", "functions/packages/.a.ok-333", "inbox/.hub.json-4444"} {
		left = append(left, filepath.Join(s.root, name))
		if err := os.WriteFile(left[len(left)-1], []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s.restart(nil)
	for _, name := range left {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
