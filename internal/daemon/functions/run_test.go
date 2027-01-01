// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

func whence(number int64, name string) string {
	return fmt.Sprintf("[inbox %s, event %06d: ~/.paddock/status/inbox/%s/%06d.json]\n", name, number, name, number)
}

func sample(t *testing.T, containing string) string {
	t.Helper()
	spec, err := os.ReadFile("../../../design/spec/351-agent-directory.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile("(?s)```ts\n(.*?)```").FindAllStringSubmatch(string(spec), -1) {
		if strings.Contains(m[1], containing) {
			return m[1]
		}
	}
	t.Fatalf("design/spec/351 has no code with %s", containing)
	return ""
}

func TestTheWebhookOfTheSpec(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": sample(t, "x-github-event")})

	res := s.run(post("github", 2, `{"pull_request": {"number": 57}, "comment": {"body": "this misses the empty case"}}`,
		"x-github-event", "pull_request_review_comment"))
	if res.GetError() != nil || res.GetResponse() != nil || len(res.GetMessages()) != 1 || res.GetCommit() != first {
		t.Fatalf("result %v", res)
	}
	if m := res.GetMessages()[0]; m.GetSession() != "pr-57" || m.GetId() != "" ||
		m.GetText() != whence(2, "github")+"Answer the review comment on PR 57: this misses the empty case" {
		t.Errorf("message %v", m)
	}

	res = s.run(post("github", 3, `{"check_run": {"conclusion": "failure", "pull_requests": []}}`, "x-github-event", "check_run"))
	want := &linkv1.InboxError{Message: "TypeError: Cannot read properties of undefined (reading 'number')\n    at inbox/github.ts:10:43",
		File: "inbox/github.ts", Line: 10, Column: 43}
	if e := res.GetError(); e.GetMessage() != want.GetMessage() || e.GetFile() != want.GetFile() || e.GetLine() != 10 || e.GetColumn() != 43 {
		t.Errorf("error %v, want %v", e, want)
	}
	if len(res.GetMessages()) != 0 {
		t.Errorf("messages of a failed run: %v", res.GetMessages())
	}

	if res = s.run(post("github", 4, `{}`, "x-github-event", "ping")); res.GetError() != nil || len(res.GetMessages()) != 0 || res.GetResponse() != nil {
		t.Errorf("an ignored event: %v", res)
	}
}

func TestTheDeployHookOfTheReadme(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/deploys.ts": sample(t, "// inbox/deploys.ts")})
	for number, id := range map[int64]string{1: `"d-9"`, 2: `4711`} {
		res := s.run(post("deploys", number, `{"id": `+id+`, "app": "shop", "status": "failed"}`))
		id = strings.Trim(id, `"`)
		if len(res.GetMessages()) != 1 {
			t.Fatalf("result %v", res)
		}
		if m := res.GetMessages()[0]; m.GetSession() != "deploy-"+id || m.GetId() != id || !strings.HasSuffix(m.GetText(), "\nThe deploy of shop failed. Find out why.") {
			t.Errorf("message %v", m)
		}
	}
}

func TestSlackOfTheSpec(t *testing.T) {
	s := newSandbox(t, "SLACK_SIGNING_SECRET=8f742231b10e8888abcd99yyyzzz85a5")
	s.use(first, map[string]string{"inbox/slack.ts": sample(t, "x-slack-signature")})
	signed := func(number int64, body string) *linkv1.InboxEvent {
		mac := hmac.New(sha256.New, []byte("8f742231b10e8888abcd99yyyzzz85a5"))
		mac.Write([]byte("v0:1531420618:" + body))
		return post("slack", number, body, "x-slack-request-timestamp", "1531420618", "x-slack-signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	}
	res := s.run(signed(1, `{"type":"url_verification","challenge":"3eZbrw1aB"}`)).GetResponse()
	if res.GetStatus() != 200 || string(res.GetBody()) != "3eZbrw1aB" {
		t.Errorf("challenge: %v", res)
	}
	res = s.run(post("slack", 2, `{"type":"url_verification"}`, "x-slack-request-timestamp", "1", "x-slack-signature", "v0=00")).GetResponse()
	if res.GetStatus() != 401 || string(res.GetBody()) != "bad signature" {
		t.Errorf("bad signature: %v", res)
	}
	fin := s.run(signed(3, `{"event_id": "Ev1", "event": {"type": "app_mention", "channel": "C024", "text": "hé <@U1>"}}`))
	if len(fin.GetMessages()) != 1 || fin.GetMessages()[0].GetSession() != "slack-C024" || fin.GetMessages()[0].GetId() != "Ev1" ||
		fin.GetMessages()[0].GetText() != whence(3, "slack")+"hé <@U1>" {
		t.Errorf("mention: %v", fin)
	}
}

func due(name string, number int64) *linkv1.InboxEvent {
	return &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: name, Number: number, Run: 1}, Commit: first, ReceivedAt: "2027-01-08T16:00:00.000Z",
		Input: &linkv1.InboxEvent_Tick{Tick: &linkv1.InboxTick{ScheduledAt: "2027-01-08T16:00:00.000Z"}}}
}

func TestTheSchedulesOfTheSpec(t *testing.T) {
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"id": "inc-1", "title": "%s is down"}, {"id": "inc-2", "title": "Slow builds"}]`, r.URL.Path)
	}))
	defer status.Close()
	s := newSandbox(t)
	files := map[string]string{
		"inbox/weekly.ts": sample(t, "// inbox/weekly.ts"),
		"inbox/status.ts": strings.Replace(sample(t, "// inbox/status.ts"), "https://status.example.com", status.URL, 1),
	}
	want := map[string]*linkv1.EntrySchedule{
		"weekly": {Cron: "0 17 * * 5", Timezone: "Europe/Berlin"},
		"status": {Cron: "*/10 * * * *", Timezone: "UTC"},
	}
	for _, e := range s.load(files).GetEntries() {
		if e.GetError() != "" || e.GetConnects() || !proto.Equal(e.GetSchedule(), want[e.GetName()]) {
			t.Errorf("loaded %v", e)
		}
	}
	s.use(first, files)
	if m := s.run(due("weekly", 1)).GetMessages(); len(m) != 1 || m[0].GetSession() != "weekly" ||
		m[0].GetText() != whence(1, "weekly")+"Summarize what was deployed this week." {
		t.Errorf("messages %v", m)
	}
	m := s.run(due("status", 7)).GetMessages()
	if len(m) != 2 || m[0].GetSession() != "ops" || m[0].GetId() != "inc-1" || m[1].GetId() != "inc-2" ||
		m[0].GetText() != whence(7, "status")+"Look into the incident: /incidents.json is down" {
		t.Errorf("messages %v", m)
	}
	status.Close()
	e := s.run(due("status", 8)).GetError()
	if e.GetFile() != "inbox/status.ts" || e.GetLine() != 7 || !strings.HasPrefix(e.GetMessage(), "TypeError: fetch failed (cause: ") ||
		strings.Contains(e.GetMessage(), "primitives") {
		t.Errorf("error %v", e)
	}
}

func TestTheRequestArrivesUnchanged(t *testing.T) {
	s := newSandbox(t)
	body := string([]byte{0xff, 0x00, 'a', 0xc3, 0x28, '\r', '\n'})
	ev := post("github", 1, body, "authorization", "Basic dXNlcjpw=", "x-name", "caf\u00e9", "cookie", "a=b", "x-many", "1", "x-many", "2",
		"content-type", "application/octet-stream", "host", "paddock.example", "user-agent", "curl/8")
	ev.GetRequest().Method = "PUT"
	res := s.one(`
export default async (req) => {
  const bytes = Buffer.from(await req.arrayBuffer()).toString("hex");
  return Response.json([req.method, req.url, bytes, [...req.headers]]);
};`, ev)
	want := `["PUT","https://paddock.example/v1/inbox/github/hook?a=1","ff0061c3280d0a",` +
		`[["authorization","Basic dXNlcjpw="],["content-type","application/octet-stream"],["cookie","a=b"],["host","paddock.example"],` +
		`["user-agent","curl/8"],["x-many","1, 2"],["x-name","café"]]]`
	if got := string(res.GetResponse().GetBody()); got != want {
		t.Errorf("request\n got %s\nwant %s (%v)", got, want, res.GetError())
	}
}

func TestQuestionsHaveNoBody(t *testing.T) {
	s := newSandbox(t)
	ev := post("github", 1, "")
	ev.GetRequest().Method, ev.Question = "GET", true
	ev.GetRequest().Url += "&hub.challenge=77"
	res := s.one(`export default (req) => new Response(new URL(req.url).searchParams.get("hub.challenge"), { headers: { "x-a": "b" } });`, ev)
	if r := res.GetResponse(); string(r.GetBody()) != "77" || r.GetStatus() != 200 || len(r.GetHeaders()) != 2 {
		t.Errorf("response %v, error %v", r, res.GetError())
	}
}

func TestWhatFailsARun(t *testing.T) {
	// Where a frame points into an expression depends on the version of Node.
	columns := regexp.MustCompile(`(inbox/github\.ts:\d+):\d+`)
	for _, tc := range []struct{ name, code, want, place string }{
		{"exception", "export default () => {\n  throw new Error('no');\n};", "Error: no\n    at inbox/github.ts:2:9", "2:9"},
		{"rejected promise", "export default async () => {\n  await Promise.reject(new RangeError('no'));\n};", "RangeError: no\n    at inbox/github.ts:2:24", "2:24"},
		{"in a named function", "async function f() { throw new Error('no'); }\nexport default async () => {\n  await f();\n};",
			"Error: no\n    at f (inbox/github.ts:1:28)\n    at inbox/github.ts:3:9", "1:28"},
		{"in a timer", "export default () => new Promise(() => {\n  setTimeout(() => { throw new Error('late'); }, 5);\n});",
			"Error: late\n    at Timeout._onTimeout (inbox/github.ts:2:28)", "2:28"},
		{"a promise nobody waits for", "export default async () => {\n  Promise.reject(new Error('lost'));\n  await new Promise((r) => setTimeout(r, 1000));\n};",
			"Error: lost\n    at inbox/github.ts:2:18", "2:18"},
		{"not JSON", "export default async (req) => {\n  const { a } = await req.json();\n};",
			`SyntaxError: Unexpected token 'h', "hello" is not valid JSON` + "\n    at JSON.parse (<anonymous>)\n    at async inbox/github.ts:2:17", "2"},
		{"the wrong answer", "export default async () => {\n  await new Response('<!DOCTYPE html>').json();\n};",
			`SyntaxError: Unexpected token '<', "<!DOCTYPE html>" is not valid JSON` + "\n    at JSON.parse (<anonymous>)\n    at async inbox/github.ts:2:3", "2"},
		{"a cause", "export default async () => {\n  await fetch('http://127.0.0.1:1/');\n};", "TypeError: fetch failed (cause: bad port)\n    at async inbox/github.ts:2:3", "2"},
		{"a body that is read twice", "export default async (req) => {\n  await req.text();\n  await req.text();\n};",
			"TypeError: Body is unusable: Body has already been read\n    at inbox/github.ts:3:13", "3:13"},
		{"a cause elsewhere", "const f = async () => {\n  throw new Error('deep');\n};\nexport default async () => {\n  try { await f(); } catch (cause) { throw new Error('top', { cause }); }\n};",
			"Error: top (cause: deep)\n    at inbox/github.ts:5:44\ncaused by deep\n    at f (inbox/github.ts:2:9)\n    at inbox/github.ts:5:15", "5:44"},
		{"a long message", "export default () => {\n  throw new Error('x'.repeat(100_000) + '\\nmore');\n};", "Error: " + strings.Repeat("x", maxFirstLine-len("Error: ")) + "…\n    at inbox/github.ts:2:9", "2:9"},
		{"a string", "export default () => { throw 'no'; };", "inbox/github.ts threw a string, not an Error: no", ""},
		{"an object", "export default () => { throw { status: 500 }; };", "inbox/github.ts threw an object, not an Error: { status: 500 }", ""},
		{"exit", "export default async () => {\n  process.exit(0);\n};", "process.exit(0) was called before it returned\n    at inbox/github.ts:2:11", "2:11"},
		{"nothing to wait for", "export default () => new Promise(() => {});", "inbox/github.ts never returned: it waits for a promise that nothing settles", ""},
		{"killed", "export default () => { process.kill(process.pid, 'SIGKILL'); };", "inbox/github.ts was killed before it returned. The sandbox is probably out of memory", ""},
		{"aborted", "export default () => { process.abort(); };", "inbox/github.ts ended with signal aborted before it returned", ""},
		{"an object is no response", "export default () => ({ ok: true });",
			"inbox/github.ts returned an object. Return a Response, such as Response.json({ ok: true }), or nothing", ""},
		{"null is no response", "export default () => null;", "inbox/github.ts returned null. Return a Response, such as Response.json({ ok: true }), or nothing", ""},
		{"an error response", "export default () => Response.error();", "inbox/github.ts returned a Response with the status 0. A status is from 200 to 599", ""},
		{"a used response", "export default async () => { const r = new Response('a'); await r.text(); return r; };",
			"inbox/github.ts returned a Response whose body it had already read. Return a new Response with that body", ""},
		{"a long response", "export default () => new Response('x'.repeat((1 << 20) + 1));",
			"inbox/github.ts returned a Response that is too long. A response has at most 1 MiB", ""},
		{"no default export", "export const a = 1;", "inbox/github.ts has no default export, so there is nothing to run. Write export default in front of the function.", ""},
		{"a syntax error", "export default async (req, agent) => {\n  const a = ;\n};", "Unexpected \";\"\n    at inbox/github.ts:2:13", "2:13"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.one(tc.code, post("github", 3, "hello"))
			e := res.GetError()
			got, place := e.GetMessage(), ""
			if e.GetFile() != "" {
				place = strings.TrimPrefix(fmt.Sprintf("%s:%d:%d", e.GetFile(), e.GetLine(), e.GetColumn()), "inbox/github.ts:")
			}
			want := tc.want
			if tc.place != "" && !strings.Contains(tc.place, ":") {
				place, _, _ = strings.Cut(place, ":")
				got, want = columns.ReplaceAllString(got, "$1"), columns.ReplaceAllString(want, "$1")
				got = strings.ReplaceAll(got, "    at async inbox", "    at inbox")
				want = strings.ReplaceAll(want, "    at async inbox", "    at inbox")
			}
			if got != want {
				t.Errorf("message\n got %q\nwant %q", got, want)
			}
			if place != tc.place {
				t.Errorf("place %q, want %q", place, tc.place)
			}
			if res.GetResponse() != nil || len(res.GetMessages()) != 0 {
				t.Errorf("a failed run answered %v and sent %v", res.GetResponse(), res.GetMessages())
			}
			rec := s.record("github", 3)
			if rec.Status != statusFailed || *rec.Runs[0].Error != e.GetMessage() {
				t.Errorf("record %s %q", rec.Status, *rec.Runs[0].Error)
			}
		})
	}
}

func TestWhatSendRefuses(t *testing.T) {
	for _, tc := range []struct{ call, want string }{
		{`agent.session("pr-" + undefined).send("a")`, `Error: the session name "pr-undefined" contains undefined: a value it is made from is missing`},
		{`agent.session(undefined + "/" + undefined).send("a")`, `Error: the session name "undefined/undefined" contains undefined: a value it is made from is missing`},
		{`agent.session("pr-null").send("a")`, `Error: the session name "pr-null" contains null: a value it is made from is missing`},
		{`agent.session("a " + NaN).send("a")`, `Error: the session name "a NaN" contains NaN: a value it is made from is missing`},
		{`agent.session("pr-" + {}).send("a")`, `Error: the session name "pr-[object Object]" contains [object Object]: a value it is made from is missing`},
		{`agent.session().send("a")`, `TypeError: agent.session() takes the name of a session, a string, not undefined`},
		{`agent.session(57).send("a")`, `TypeError: agent.session() takes the name of a session, a string, not a number`},
		{`agent.session("").send("a")`, `TypeError: agent.session() got an empty name`},
		{`agent.session("a\nb").send("a")`, `Error: the session name "a\nb" contains a control character`},
		{`agent.session("é".repeat(251)).send("a")`, `RangeError: the session name "` + strings.Repeat("é", 60) + `"… has more than 500 bytes`},
		{`agent.session("a").send("")`, `TypeError: the message to a is empty`},
		{`agent.session("a").send({ text: "a" })`, `TypeError: send() takes the text of a message, a string, not an object`},
		{`agent.session("a").send("a", "id")`, `TypeError: send() takes { id } after the text, not a string`},
		{`agent.session("a").send("a", { ID: 1 })`, `TypeError: send() takes { id } after the text, and knows no ID`},
		{`agent.session("a").send("a", { id: null })`, `TypeError: the id of a message is a string, not null`},
		{`agent.session("a").send("a", { id: "" })`, `TypeError: the id of the message to a is empty`},
		{`agent.session("a").send("x".repeat(256 * 1024))`, `RangeError: the message to a is too long: a message has at most 256 KiB. Write the rest to a file and name the file`},
		{`(() => { for (let i = 0; i < 21; i++) agent.session("a").send("a"); })()`, `RangeError: a run sends at most 20 messages`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.use(first, map[string]string{
				"inbox/github.ts": "export default async (req, agent) => {\n  await agent.session('fine').send('fine');\n  await " + tc.call + ";\n};",
				"inbox/caught.ts": "export default async (req, agent) => {\n  try {\n    await " + tc.call + ";\n  } catch {}\n};",
			})
			for name, line := range map[string]int64{"github": 3, "caught": 3} {
				res := s.run(post(name, 1, "hello"))
				got, _, _ := strings.Cut(res.GetError().GetMessage(), "\n")
				if got != tc.want || res.GetError().GetFile() != "inbox/"+name+".ts" || res.GetError().GetLine() != line || len(res.GetMessages()) != 0 {
					t.Errorf("%s: %v\nwant %s", name, res, tc.want)
				}
			}
		})
	}
}

func TestNamesThatOnlyLookWrong(t *testing.T) {
	s := newSandbox(t)
	res := s.one(`export default async (req, agent) => {
  for (const name of ["nullable", "undefinedness", "Nan", "ses_01K", "ünull", "a b/c#1"]) await agent.session(name).send("a", { id: 5 });
};`, post("github", 1, ""))
	if len(res.GetMessages()) != 6 || res.GetMessages()[3].GetSession() != "ses_01K" || res.GetMessages()[0].GetId() != "5" {
		t.Errorf("result %v", res)
	}
}

func TestAFunctionThatDoesNotEnd(t *testing.T) {
	for name, code := range map[string]string{
		"a loop":   "export default () => { console.log('before'); for (;;); };",
		"a server": "import { createServer } from 'node:http';\nexport default () => new Promise(() => { console.log('before'); createServer().listen(0); });",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.Limits(&linkv1.RunLimits{DurationMs: 4500})
			res := s.one(code, post("github", 1, ""))
			want := "inbox/github.ts ran for 4.5 seconds and was stopped. Work that takes longer belongs in a session"
			if res.GetError().GetMessage() != want || res.GetDurationMs() < 4500 {
				t.Errorf("result %v", res)
			}
			if out := s.record("github", 1).Runs[0].Output; out != "before\n" {
				t.Errorf("output %q", out)
			}
		})
	}
}

func TestNothingOutlivesARun(t *testing.T) {
	s := newSandbox(t)
	res := s.one(`
import { spawn } from "node:child_process";
export default () => {
  const inGroup = spawn("sleep", ["300"], { stdio: "inherit" });
  const detached = spawn("sh", ["-c", "sleep 300 & echo $!; wait"], { detached: true });
  return new Promise((resolve) => detached.stdout.on("data", (b) => resolve(Response.json([process.pid, inGroup.pid, detached.pid, Number(b)]))));
};`, post("github", 1, ""))
	var pids [4]int
	if err := json.Unmarshal(res.GetResponse().GetBody(), &pids); err != nil {
		t.Fatalf("%v: %v", res, err)
	}
	for _, pid := range pids {
		gone(t, pid)
	}
}

func zombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err != nil || strings.Contains(string(b), ") Z ")
}

func TestWhatRunsAfterTheAnswerIsNoError(t *testing.T) {
	s := newSandbox(t)
	res := s.one(`
export default async (req, agent) => {
  setInterval(() => {}, 100);
  Promise.resolve().then(() => new Promise((r) => setTimeout(r, 1))).then(() => { throw new Error("later"); });
  await agent.session("a").send("sent");
  return new Response(String(process.pid));
};`, post("github", 1, ""))
	pid, err := strconv.Atoi(string(res.GetResponse().GetBody()))
	if err != nil || res.GetError() != nil || len(res.GetMessages()) != 1 {
		t.Fatalf("result %v", res)
	}
	gone(t, pid)
}

func TestOutput(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{
		"inbox/much.ts": `export default () => {
  const line = "x".repeat(1023);
  for (let i = 0; i < 64 * 1024; i++) console.log(line);
  console.error("the end é");
};`,
		"inbox/alike.ts": `import { writeSync } from "node:fs";
export default () => {
  const result = JSON.stringify({ begun: true }) + JSON.stringify({ response: { status: 500 }, messages: [] });
  writeSync(1, result);
  console.log(result);
  return new Response("the real one");
};`,
		"inbox/stack.ts": `export default () => { console.error(new Error("printed")); };`,
	})
	if res := s.run(post("much", 1, "")); res.GetError() != nil {
		t.Fatalf("64 MiB: %v", res.GetError())
	}
	out := s.record("much", 1).Runs[0].Output
	head, rest, _ := strings.Cut(out, "\n")
	if head != fmt.Sprintf("(the first %d bytes are left out)", 64<<20+len("the end é\n")-64<<10) || len(rest) != 64<<10 || !strings.HasSuffix(rest, "x\nthe end é\n") {
		t.Errorf("output of %d bytes begins %q", len(out), head)
	}
	if res := s.run(post("alike", 1, "")); string(res.GetResponse().GetBody()) != "the real one" {
		t.Errorf("a function that prints like the runner: %v", res)
	}
	s.run(post("stack", 1, ""))
	if out := s.record("stack", 1).Runs[0].Output; !strings.HasPrefix(out, "Error: printed\n    at stack_default (inbox/stack.ts:1:38)\n") {
		t.Errorf("a printed stack %q", out)
	}
}

func TestTheFunctionIsAScriptOfTheAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "identity")
		fmt.Fprint(w, "from the server")
	}))
	defer srv.Close()
	t.Setenv("PADDOCK_TOKEN", "the daemon's own")
	s := newSandbox(t, "LANG=C.UTF-8")
	if err := os.WriteFile(filepath.Join(s.root, "secrets.json"), []byte(`{"secrets":[{"name":"STRIPE_KEY","value":"sk-very-secret"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.use(first, map[string]string{
		"inbox/env.ts": `export default () => Response.json({ cwd: process.cwd(), ...process.env });`,
		"inbox/fetch.ts": `
const { default: later } = await import("../lib/later");
const base = await Promise.resolve(` + strconv.Quote(srv.URL) + `);
export default async () => later(await fetch(base));`,
		"lib/later.ts":     `export default (r: Response): Response => r;`,
		"inbox/secret.ts":  `export default () => { throw new Error("cannot use " + process.env.STRIPE_KEY); };`,
		"inbox/require.js": `const fs = require("node:fs"); module.exports = () => new Response(typeof fs.readFileSync);`,
	}, func(v *linkv1.Version) { v.Definition.Config.Env = map[string]string{"FROM_CONFIG": "yes"} })
	home := filepath.Join(s.root, "home")
	got := string(s.run(post("env", 1, "")).GetResponse().GetBody())
	want := fmt.Sprintf(`{"cwd":%q,"PATH":%q,"HOME":%q,"LANG":"C.UTF-8","STRIPE_KEY":"sk-very-secret","FROM_CONFIG":"yes","PWD":%q}`, home, os.Getenv("PATH"), home, home)
	if got != want {
		t.Errorf("environment\n got %s\nwant %s", got, want)
	}
	if res := s.run(post("fetch", 1, "")); string(res.GetResponse().GetBody()) != "from the server" {
		t.Errorf("fetch, dynamic import, top-level await: %v", res)
	}
	if e := s.run(post("secret", 1, "")).GetError().GetMessage(); strings.Contains(e, "sk-very-secret") || !strings.HasPrefix(e, "Error: cannot use ") {
		t.Errorf("an error with a secret: %s", e)
	}
	if res := s.run(post("require", 1, "")); string(res.GetResponse().GetBody()) != "function" {
		t.Errorf("CommonJS: %v", res)
	}
}

func TestAWaitingProcessMakesItFast(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `export default () => new Response(String(process.pid));`})
	for number := range int64(5) {
		waiting := s.ahead().cmd.Process.Pid
		if pid := string(s.run(post("github", number+1, "")).GetResponse().GetBody()); pid != strconv.Itoa(waiting) {
			t.Errorf("event %d ran in process %s, while %d waited for one", number+1, pid, waiting)
		}
	}
}
