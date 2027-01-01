// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

var noon = time.Date(2027, 1, 8, 14, 0, 32, 0, time.UTC)

func (s *sandbox) status(path ...string) string {
	return filepath.Join(append([]string{s.root, "home", ".paddock", "status", "inbox"}, path...)...)
}

func (s *sandbox) read(path ...string) string {
	s.t.Helper()
	s.noted()
	b, err := os.ReadFile(s.status(path...))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return string(b)
}

func (s *sandbox) want(path, want string) {
	s.t.Helper()
	if got := s.read(path); got != want {
		s.t.Errorf("%s\n got %s\nwant %s", path, got, want)
	}
}

func TestTheRecordOfTheSpec(t *testing.T) {
	s := newSandbox(t)
	s.restart(clock.NewFake(noon))
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req, agent) => {
  const { check_run } = await req.json();
  console.log("<checking>");
  const pr = check_run.pull_requests[0].number;
  await agent.session("pr-" + pr).send("Fix the CI", { id: "x" });
  await agent.session("log").send("noted");
  return Response.json({ ok: true }, { status: 202 });
};`})
	body := `{ "check_run": { "conclusion": "failure", "pull_requests": [] } }`
	s.run(post("github", 3, body, "x-github-event", "check_run", "x-github-hook-id", "512345678"))
	request := `
  "receivedAt": "2027-01-08T14:00:31.000Z",
  "request": {
    "method": "POST",
    "url": "https://paddock.example/v1/inbox/github/hook?a=1",
    "headers": {
      "x-github-event": "check_run",
      "x-github-hook-id": "512345678"
    },
    "body": {
      "check_run": {
        "conclusion": "failure",
        "pull_requests": []
      }
    }
  },
  "runs": [
    {
      "commit": "63ee660",
      "startedAt": "2027-01-08T14:00:32.000Z",
      "durationMs": 0,
      "error": "TypeError: Cannot read properties of undefined (reading 'number')\n    at inbox/github.ts:4:41",
      "output": "<checking>\n",
      "response": null,
      "messages": []
    }`
	s.want("github/000003.json", `{
  "number": 3,
  "status": "failed",`+request+`
  ]
}
`)
	s.want("github/000003.body", body)

	fixed := post("github", 3, strings.Replace(body, "[]", `[{"number":57}]`, 1), "x-github-event", "check_run", "x-github-hook-id", "512345678")
	fixed.Ref.Run = 2
	s.gw.finish = func(*linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
		return &linkv1.FinishInboxRunResponse{Deliveries: []*linkv1.InboxDelivery{{SessionId: "ses_1", Duplicate: true}, {SessionId: "ses_2"}}}, nil
	}
	s.run(fixed)
	s.want("github/000003.json", `{
  "number": 3,
  "status": "done",`+strings.Replace(request, `"pull_requests": []`, `"pull_requests": [
          {
            "number": 57
          }
        ]`, 1)+`,
    {
      "commit": "63ee660",
      "startedAt": "2027-01-08T14:00:32.000Z",
      "durationMs": 0,
      "error": null,
      "output": "<checking>\n",
      "response": {
        "status": 202,
        "headers": {
          "content-type": "application/json"
        },
        "body": {
          "ok": true
        }
      },
      "messages": [
        {
          "session": "pr-57",
          "sessionId": "ses_1",
          "id": "x",
          "duplicate": true
        },
        {
          "session": "log",
          "sessionId": "ses_2"
        }
      ]
    }
  ]
}
`)
}

func TestBodiesInARecord(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req) => new Response(await req.bytes(), { headers: { "content-type": req.headers.get("content-type") ?? "" } });`})
	for i, tc := range []struct{ kind, body, want, answer string }{
		{"application/json", `{"b":1,"a":[1.50,12345678901234567890]}`, `{"b":1,"a":[1.50,12345678901234567890]}`, ""},
		{"text/plain", "[1]\n", "[1]", ""},
		{"application/json", "\"x\"", `"x"`, ""},
		{"text/plain", "57", `"57"`, ""},
		{"application/json", "{broken", `"{broken"`, ""},
		{"application/x-www-form-urlencoded", "a=1&b=<2>", `"a=1&b=<2>"`, ""},
		{"", "", `""`, ""},
		{"image/png", "\x89PNG\x00\xff", `"(6 bytes of image/png, in %06d.body)"`, `"(6 bytes of image/png)"`},
	} {
		n := int64(i + 1)
		s.run(post("github", n, tc.body, "content-type", tc.kind))
		want := tc.want
		if strings.Contains(want, "%") {
			want = fmt.Sprintf(want, n)
		}
		rec := s.record("github", n)
		compact := func(b []byte) string { return strings.Join(strings.Fields(string(b)), "") }
		if got := compact(rec.Request.Body); got != strings.Join(strings.Fields(want), "") {
			t.Errorf("%q as %s: %s, want %s", tc.body, tc.kind, got, want)
		}
		if tc.answer == "" {
			tc.answer = want
		}
		if got := compact(rec.Runs[0].Response.Body); got != strings.Join(strings.Fields(tc.answer), "") {
			t.Errorf("%q as %s: response %s, want %s", tc.body, tc.kind, got, tc.answer)
		}
		if got := s.read("github", fmt.Sprintf("%06d.body", n)); got != tc.body {
			t.Errorf("%q as %s: the body's file has %q", tc.body, tc.kind, got)
		}
	}
}

func TestATickAndItsRecord(t *testing.T) {
	s := newSandbox(t)
	s.restart(clock.NewFake(noon))
	s.use(first, map[string]string{"inbox/weekly.ts": `export default {
  schedule: { cron: "0 9 * * 1", timezone: "UTC" },
  async fetch(req, agent) {
    console.log(req.method, req.url, JSON.stringify(await req.json()));
  },
};`})
	tick := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: "weekly", Number: 1, Run: 1}, Commit: first, ReceivedAt: "2027-01-08T14:00:30.000Z",
		Input: &linkv1.InboxEvent_Tick{Tick: &linkv1.InboxTick{ScheduledAt: "2027-01-08T14:00:00.000Z"}}}
	s.run(tick)
	want := `{
  "number": 1,
  "status": "done",
  "receivedAt": "2027-01-08T14:00:30.000Z",
  "tick": {
    "scheduledAt": "2027-01-08T14:00:00.000Z",
    "startedAt": "2027-01-08T14:00:32.000Z"
  },
  "runs": [
    {
      "commit": "63ee660",
      "startedAt": "2027-01-08T14:00:32.000Z",
      "durationMs": 0,
      "error": null,
      "output": "POST schedule:weekly {\"scheduledAt\":\"2027-01-08T14:00:00.000Z\",\"startedAt\":\"2027-01-08T14:00:32.000Z\"}\n",
      "response": null,
      "messages": []
    }
  ]
}
`
	s.want("weekly/000001.json", want)

	again := proto.Clone(tick).(*linkv1.InboxEvent)
	again.Ref.Run, again.Input = 2, nil
	s.o.Clock.(*clock.Fake).Advance(time.Minute)
	s.run(again)
	if out := s.record("weekly", 1).Runs[1].Output; out != `POST schedule:weekly {"scheduledAt":"2027-01-08T14:00:00.000Z","startedAt":"2027-01-08T14:01:32.000Z"}`+"\n" {
		t.Errorf("a tick that ran again: %s", out)
	}
}

func TestAnEventThatIsDoneRunsAgainFromItsRecord(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req) => Response.json([req.method, req.url, [...req.headers], Buffer.from(await req.arrayBuffer()).toString("hex")]);`})
	for n, body := range map[int64]string{1: "\x00\xffraw", 2: ""} {
		ev := post("github", n, body, "authorization", "Bearer x", "x-name", "caf\u00e9")
		want := string(s.run(ev).GetResponse().GetBody())
		s.restart(nil)
		s.use(first, map[string]string{"inbox/github.ts": string(must(os.ReadFile(filepath.Join(s.root, "live", first, "inbox", "github.ts"))))})
		again := proto.Clone(ev).(*linkv1.InboxEvent)
		again.Ref.Run, again.Input = 2, nil
		if got := string(s.run(again).GetResponse().GetBody()); got != want || !strings.Contains(got, "café") {
			t.Errorf("event %d again\n got %s\nwant %s", n, got, want)
		}
		if rec := s.record("github", n); len(rec.Runs) != 2 || rec.Status != statusDone {
			t.Errorf("record %v", rec)
		}
	}
	gone := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: "github", Number: 9, Run: 2}, Commit: first, ReceivedAt: "2027-01-08T14:00:31.000Z"}
	if e := s.run(gone).GetError().GetMessage(); e != "the request of this event is gone: ~/.paddock/status/inbox/github/000009.json cannot be read" {
		t.Errorf("an event without a record: %s", e)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func entries(names ...string) *linkv1.InboxState {
	st := &linkv1.InboxState{}
	for _, n := range names {
		st.Entries = append(st.Entries, &linkv1.InboxEntryState{Name: n, File: "inbox/" + n + ".ts", Status: "open", Commit: first})
	}
	return st
}

func TestWhatTheGatewaySays(t *testing.T) {
	s := newSandbox(t)
	st := entries("github", "weekly")
	st.Entries[0].Url, st.Entries[0].QueuedEvents, st.Entries[0].FailedEvents = proto.String("https://paddock.example/v1/inbox/k3f9x2"), 2, 1
	st.Entries[0].Error = proto.String("inbox/github.ts:3:32 Expected \")\" but found \"{\"")
	st.Entries[1].NextRunAt = proto.String("2027-01-11T14:00:00.000Z")
	st.Events = []*linkv1.InboxEventState{
		{Name: "github", Number: 12, Status: "queued", ReceivedAt: "2027-01-08T14:00:31.000Z", Request: &linkv1.InboxRequest{Method: "POST", Url: "https://paddock.example/v1/inbox/k3f9x2",
			Headers: []*linkv1.HttpHeader{{Name: "z", Value: "1"}, {Name: "a", Value: "2"}}}},
		{Name: "github", Number: 11, Status: "dropped", ReceivedAt: "2027-01-08T14:00:30.000Z", Reason: "the entry was taken out"},
	}
	s.State(st)
	s.want("github.json", `{
  "name": "github",
  "file": "inbox/github.ts",
  "status": "open",
  "url": "https://paddock.example/v1/inbox/k3f9x2",
  "nextRunAt": null,
  "commit": "`+first+`",
  "queuedEvents": 2,
  "failedEvents": 1,
  "error": "inbox/github.ts:3:32 Expected \")\" but found \"{\""
}
`)
	s.want("weekly.json", `{
  "name": "weekly",
  "file": "inbox/weekly.ts",
  "status": "open",
  "url": null,
  "nextRunAt": "2027-01-11T14:00:00.000Z",
  "commit": "`+first+`",
  "queuedEvents": 0,
  "failedEvents": 0,
  "error": null
}
`)
	s.want("github/000012.json", `{
  "number": 12,
  "status": "queued",
  "receivedAt": "2027-01-08T14:00:31.000Z",
  "request": {
    "method": "POST",
    "url": "https://paddock.example/v1/inbox/k3f9x2",
    "headers": {
      "z": "1",
      "a": "2"
    }
  },
  "runs": []
}
`)
	s.want("github/000011.json", `{
  "number": 11,
  "status": "dropped",
  "reason": "the entry was taken out",
  "receivedAt": "2027-01-08T14:00:30.000Z",
  "runs": []
}
`)
	s.use(first, map[string]string{"inbox/github.ts": `export default () => { throw new Error("no"); };`})
	s.run(post("github", 12, "hello"))
	if rec := s.record("github", 12); rec.Status != statusFailed || string(rec.Request.Body) != `"hello"` || len(rec.Runs) != 1 {
		t.Errorf("the record of an event that waited and ran: %v", rec)
	}
	s.State(&linkv1.InboxState{Entries: entries("github").Entries, Events: []*linkv1.InboxEventState{{Name: "github", Number: 12, Status: "dropped", Reason: "30 days passed"}}})
	if rec := s.record("github", 12); rec.Status != statusDropped || rec.Reason != "30 days passed" || string(rec.Request.Body) != `"hello"` || len(rec.Runs) != 1 || rec.ReceivedAt == "" {
		t.Errorf("the record of a failed event that was dropped: %v", rec)
	}
	if s.read("weekly.json") != "" {
		t.Error("an entry that is gone still has its file")
	}
}

func TestWhatTheGatewaySaysIsWrittenInItsOrder(t *testing.T) {
	s := newSandbox(t)
	s.use(first, says("one"))
	for n := range int64(50) {
		st := entries("github")
		st.Entries[0].QueuedEvents = n
		st.Events = []*linkv1.InboxEventState{{Name: "github", Number: 1, Status: statusQueued, ReceivedAt: "2027-01-08T14:00:31.000Z"}}
		if n == 48 {
			st = entries("no/such/folder")
		}
		s.State(st)
	}
	s.run(post("github", 1, ""))
	if got := s.read("github.json"); !strings.Contains(got, `"queuedEvents": 49,`) {
		t.Errorf("the entry is not what the gateway said last, after a state that could not be written:\n%s", got)
	}
	if rec := s.record("github", 1); rec.Status != statusDone || len(rec.Runs) != 1 {
		t.Errorf("a run began before what the gateway had said was written: %+v", rec)
	}
}

func (s *sandbox) numbers(name string) []string {
	s.t.Helper()
	s.noted()
	all, err := os.ReadDir(s.status(name))
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, f := range all {
		out = append(out, f.Name())
	}
	return out
}

func TestOldRecordsGo(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req) => { if (await req.text() !== "") throw new Error("no"); };`})
	s.run(post("github", 1, "fails"))
	st := entries("github")
	for n := int64(2); n <= keepRecords+1; n++ {
		st.Events = append(st.Events, &linkv1.InboxEventState{Name: "github", Number: n, Status: statusDropped})
	}
	s.State(st)
	names := s.numbers("github")
	if len(names) != keepRecords+1 || names[0] != "000001.body" || names[1] != "000001.json" || names[2] != "000003.json" {
		t.Errorf("%d files, beginning with %v", len(names), names[:3])
	}
	s.restart(nil)
	s.use(first, map[string]string{"inbox/github.ts": `export default () => {};`})
	s.run(post("github", 5000, ""))
	names = s.numbers("github")
	if len(names) != keepRecords+1 || names[2] != "000004.json" || names[len(names)-1] != "005000.json" {
		t.Errorf("after a restart %d files, beginning with %v", len(names), names[:3])
	}
}

func TestBigRecordsGo(t *testing.T) {
	s := newSandbox(t)
	big := strings.Repeat("\x00", 20<<20)
	for n := int64(1); n <= 12; n++ {
		rec, run, _ := s.records.begin(post("github", n, big), first, "2027-01-08T14:00:31.000Z")
		var fail *failure
		if n == 1 {
			fail = &failure{text: "no"}
		}
		s.records.end(rec, run, &linkv1.FinishInboxRunRequest{}, "", fail)
		s.records.answered(rec, run, nil, fail)
	}
	names := s.numbers("github")
	var total int64
	for _, n := range names {
		fi, err := os.Stat(s.status("github", n))
		if err != nil {
			t.Fatal(err)
		}
		total += fi.Size()
	}
	if total > keepRecordBytes || total < 180<<20 || names[len(names)-1] != "000012.json" || names[0] != "000001.body" || names[2] != "000005.body" {
		t.Errorf("%d bytes are kept in %v", total, names)
	}
}

func TestTheRecordsOfARemovedEntryStayForAMonth(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Now())
	s.restart(c)
	files := map[string]string{"inbox/github.ts": `export default () => {};`, "inbox/other.ts": `export default () => {};`}
	s.use(first, files)
	s.State(entries("github", "other"))
	s.run(post("github", 1, ""))
	s.run(post("other", 1, ""))
	delete(files, "inbox/github.ts")
	s.use(second, files)
	s.State(entries("other"))
	if s.read("github.json") != "" || s.read("github", "000001.json") == "" || s.read("other.json") == "" {
		t.Error("after an entry was taken out")
	}
	c.Advance(keepRemoved - time.Hour)
	s.State(entries("other"))
	if s.read("github", "000001.json") == "" {
		t.Error("the records of an entry that was taken out went early")
	}
	c.Advance(2 * time.Hour)
	s.State(entries("other"))
	if s.read("github", "000001.json") != "" || s.read("other", "000001.json") == "" {
		t.Error("the records of an entry that was taken out did not go, or another's did")
	}
}

func TestRecordsThatTheAgentRemoves(t *testing.T) {
	s := newSandbox(t)
	s.one(`export default () => {};`, post("github", 1, ""))
	for i, dir := range []string{"status/inbox/github", "status", "."} {
		number := int64(i + 2)
		s.noted()
		if err := os.RemoveAll(filepath.Join(s.root, "home", ".paddock", dir)); err != nil {
			t.Fatal(err)
		}
		if res := s.run(post("github", number, "body")); res.GetError() != nil {
			t.Errorf("without %s: %v", dir, res)
		}
		if rec := s.record("github", number); rec.Status != statusDone {
			t.Errorf("without %s: record %v", dir, rec)
		}
	}
}

func TestALinkForTheRecordsLeadsNowhere(t *testing.T) {
	s := newSandbox(t)
	s.one(`export default () => {};`, post("github", 1, ""))
	for i, dir := range []string{s.status(), s.status("github")} {
		elsewhere, before := t.TempDir(), time.Now().Add(-2*keepRemoved)
		if err := errors.Join(os.WriteFile(filepath.Join(elsewhere, "mine.json"), nil, 0o644), os.Mkdir(filepath.Join(elsewhere, "old"), 0o755),
			os.Chtimes(filepath.Join(elsewhere, "old"), before, before)); err != nil {
			t.Fatal(err)
		}
		s.noted()
		if err := errors.Join(os.RemoveAll(dir), os.Symlink(elsewhere, dir)); err != nil {
			t.Fatal(err)
		}
		s.State(entries("github"))
		s.run(post("github", int64(i+2), ""))
		if rec := s.record("github", int64(i+2)); rec.Status != statusDone || s.read("github.json") == "" {
			t.Errorf("record %v, entry %q", rec, s.read("github.json"))
		}
		if left, err := os.ReadDir(elsewhere); err != nil || fmt.Sprint(left) != "[- mine.json d old/]" {
			t.Errorf("elsewhere there are %v, %v", left, err)
		}
	}
}

func TestARunThatThePlatformDidNotSeeEnd(t *testing.T) {
	s := newSandbox(t)
	s.restart(clock.NewFake(noon))
	files := map[string]string{"inbox/github.ts": `import { writeFileSync } from "node:fs";
export default async (req) => { if (await req.text() !== "again") { writeFileSync(process.env.HOME + "/begun", ""); await new Promise((r) => setTimeout(r, 60_000)); } };`}
	s.use(first, files)
	s.Run(post("github", 1, "x"))
	for {
		if _, err := os.Stat(filepath.Join(s.root, "home", "begun")); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec := s.record("github", 1); rec.Status != statusRunning || rec.Runs[0].DurationMs != nil {
		t.Errorf("while it runs: %v", rec)
	}
	s.restart(clock.NewFake(noon))
	if len(s.gw.finished) != 0 {
		t.Errorf("the gateway was told %v", s.gw.finished)
	}
	s.State(entries("github"))
	rec := s.record("github", 1)
	if rec.Status != statusQueued || *rec.Runs[0].Error != "paddockd stopped during this run" {
		t.Errorf("after a restart: %v", rec)
	}
	s.use(first, files)
	again := post("github", 1, "again")
	again.Ref.Run = 2
	s.run(again)
	rec = s.record("github", 1)
	if rec.Status != statusDone || len(rec.Runs) != 2 || rec.Runs[0].DurationMs != nil || rec.Runs[1].Error != nil {
		t.Errorf("after it ran again: %v", rec)
	}
}

func TestAFullDiskStopsNoRun(t *testing.T) {
	s := newSandbox(t)
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	dir := filepath.Join(s.root, "home", ".paddock")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	res := s.one(`export default async (req, agent) => { await agent.session("a").send(await req.text()); };`, post("github", 1, "hello"))
	if res.GetError() != nil || len(res.GetMessages()) != 1 {
		t.Errorf("result %v", res)
	}
}

func TestAnEventComesAgainWhileItsRecordCannotBeOpened(t *testing.T) {
	s := newSandbox(t)
	if os.Geteuid() == 0 {
		t.Skip("root opens everything")
	}
	s.gw.finish = func(in *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
		if in.GetRef().GetRun() == 1 {
			return nil, status.Error(codes.Unavailable, "the answer got lost")
		}
		return &linkv1.FinishInboxRunResponse{}, nil
	}
	s.use(first, map[string]string{"inbox/github.ts": sends})
	ev := post("github", 1, "hello")
	s.Run(ev)
	s.finished(ev.GetRef())
	if err := os.Chmod(s.status(), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(s.status(), 0o755)
	again := proto.Clone(ev).(*linkv1.InboxEvent)
	again.Ref.Run, again.Input = 2, nil
	if e := s.run(again).GetError().GetMessage(); e != "the request of this event is gone: ~/.paddock/status/inbox/github/000001.json cannot be read" {
		t.Errorf("the second run: %s", e)
	}
}

func TestARunThatComesLongAfterItWasAskedFor(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(noon)
	s.restart(c)
	s.use(first, map[string]string{"inbox/github.ts": `export default () => new Promise((r) => setTimeout(r, 60_000));`})
	ev := post("github", 1, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 2 {
		s.Outcomes(ctx, []*linkv1.InboxRunRef{ev.GetRef()})
		c.Advance(time.Minute)
	}
	c.Advance(keepEndings - 2*time.Minute)
	s.Run(ev)
	c.Advance(time.Minute)
	if runs := s.Runs(); len(runs) != 1 {
		t.Errorf("runs %v, want the one that goes on", runs)
	}
}

func TestRunsAreListed(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/a.ts": `export default () => new Promise((r) => setTimeout(r, 60_000));`, "inbox/b.ts": `export default () => {};`})
	for _, ev := range []*linkv1.InboxEvent{post("b", 7, ""), post("a", 10, ""), post("a", 9, "")} {
		s.Run(ev)
		s.Run(ev)
	}
	s.finished(&linkv1.InboxRunRef{Name: "b", Number: 7, Run: 1})
	var got []string
	for deadline := time.Now().Add(patience); len(got) != 2 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		got = nil
		for _, r := range s.Runs() {
			got = append(got, fmt.Sprintf("%s/%d/%d", r.GetName(), r.GetNumber(), r.GetRun()))
		}
	}
	if !slices.Equal(got, []string{"a/9/1", "a/10/1"}) {
		t.Errorf("runs %v", got)
	}
	s.Run(post("b", 7, ""))
	if len(s.gw.finished) != 1 || len(s.record("b", 7).Runs) != 1 {
		t.Errorf("a run that came twice ran twice: %v", s.gw.finished)
	}
}
