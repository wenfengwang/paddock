// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const third = "3b77ab4f00d2c4b6a8901e2f3d4c5b6a79881726"

const hub = `import { appendFileSync } from "node:fs";
const log = (...call) => appendFileSync(process.env.HOME + "/calls", JSON.stringify(call) + "\n");
export default {
  async open({ url, state }) {
    log("open", url, state);
    return { hook: (state?.hook ?? 0) + 1, secret: "s3" };
  },
  async close({ state }) {
    log("close", state);
  },
  fetch: (req, agent, { state }) => Response.json({ state }),
};
`

func (s *sandbox) calls() string {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.root, "home", "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.t.Fatal(err)
	}
	os.Remove(filepath.Join(s.root, "home", "calls"))
	return string(b)
}

func unknown(v *linkv1.Version) {
	for _, e := range v.Inbox {
		e.Digest, e.Connected = "", false
	}
}

func unconnected(v *linkv1.Version) {
	for _, e := range v.Inbox {
		e.Connected = e.Name != "hub"
	}
}

func (s *sandbox) settle(commit string) []string {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	return s.Settle(ctx, commit, nil)
}

func (s *sandbox) connections(commit string) []*linkv1.EntryConnection {
	s.t.Helper()
	var out []*linkv1.EntryConnection
	s.gw.wait(s.t, "report of the connections of "+commit, func() bool {
		for _, r := range s.gw.reported {
			if r.GetCommit() == commit {
				out = append(out, r.GetConnections()...)
			}
		}
		return len(out) > 0
	})
	return out
}

func on(commit string, ev *linkv1.InboxEvent) *linkv1.InboxEvent {
	ev.Commit = commit
	return ev
}

func TestASource(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/hub.ts": hub}, unknown)
	if lines := s.settle(first); len(lines) != 0 {
		t.Errorf("the lines of a source that is connected: %q", lines)
	}
	if c := s.connections(first); len(c) != 1 || c[0].GetName() != "hub" || c[0].GetClose() || c[0].GetError() != "" {
		t.Errorf("connections %v", c)
	}
	if l := s.gw.reported[0].GetLoaded().GetEntries(); len(s.gw.reported) != 2 || len(l) != 1 || !l[0].GetConnects() || l[0].GetDigest() == "" {
		t.Errorf("reported %v", s.gw.reported)
	}
	if got, want := s.calls(), `["open","https://paddock.example/v1/inbox/hub",null]`+"\n"; got != want {
		t.Errorf("calls %s, want %s", got, want)
	}
	if got, want := string(s.run(post("hub", 1, "")).GetResponse().GetBody()), `{"state":{"hook":1,"secret":"s3"}}`; got != want {
		t.Errorf("fetch got %s, want %s", got, want)
	}
	if fi, err := os.Stat(filepath.Join(s.root, "inbox", "hub.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the state's file: %v, %v", fi, err)
	}

	s.use(second, map[string]string{"inbox/hub.ts": hub, "inbox/other.ts": "export default () => {};"})
	s.settle(second)
	if got := s.calls(); got != "" {
		t.Errorf("a commit without a change of the source called %s", got)
	}

	s.restart(nil)
	s.use(third, map[string]string{"inbox/hub.ts": hub + "console.log(1);\n"}, unconnected)
	s.settle(third)
	if got, want := s.calls(), `["open","https://paddock.example/v1/inbox/hub",{"hook":1,"secret":"s3"}]`+"\n"; got != want {
		t.Errorf("a changed source called %s, want %s", got, want)
	}
	if got, want := string(s.run(on(third, post("hub", 2, ""))).GetResponse().GetBody()), `{"state":{"hook":2,"secret":"s3"}}`; got != want {
		t.Errorf("fetch got %s, want %s", got, want)
	}

	s.use("gone", nil)
	if lines := s.settle("gone"); len(lines) != 0 {
		t.Errorf("the lines of a source that closed: %q", lines)
	}
	if got, want := s.calls(), `["close",{"hook":2,"secret":"s3"}]`+"\n"; got != want {
		t.Errorf("a source that was taken out called %s, want %s", got, want)
	}
	if c := s.connections("gone"); len(c) != 1 || c[0].GetName() != "hub" || !c[0].GetClose() || c[0].GetError() != "" {
		t.Errorf("connections %v", c)
	}
	if left, _ := os.ReadDir(filepath.Join(s.root, "inbox")); len(left) != 0 {
		t.Errorf("a closed source left %v", left)
	}
}

func TestACommitThatWasReplacedBeforeItWasUsedSettlesWithTheNext(t *testing.T) {
	s := newSandbox(t)
	s.restart(clock.NewFake(time.Now()))
	s.since(replaced)
	s.use(second, map[string]string{"inbox/hub.ts": `export default { open() { throw new Error("401"); }, fetch() {} };`}, unconnected)
	if lines, want := s.settle(replaced), []string{"inbox hub: not connected: inbox/hub.ts:1:33 401"}; !slices.Equal(lines, want) {
		t.Errorf("lines %q, want %q", lines, want)
	}
}

func TestASourceThatDoesNotConnect(t *testing.T) {
	s := newSandbox(t)
	failing := map[string]string{"inbox/hub.ts": `import { existsSync } from "node:fs";
export default {
  async open() {
    if (!existsSync(process.env.HOME + "/up")) throw new Error("401 Unauthorized");
  },
  close() {
    throw new Error("500");
  },
  fetch() {},
};`}
	s.use(first, failing, unconnected)
	want := "inbox/hub.ts:4:54 401 Unauthorized"
	if lines := s.settle(first); !slices.Equal(lines, []string{"inbox hub: not connected: " + want}) {
		t.Errorf("lines %q", lines)
	}
	if c := s.connections(first); len(c) != 1 || c[0].GetError() != want || c[0].GetClose() {
		t.Errorf("connections %v", c)
	}

	if err := os.WriteFile(filepath.Join(s.root, "home", "up"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	failing["paddock.yaml"] = "# another commit\n"
	s.use(second, failing, unconnected)
	if lines := s.settle(second); len(lines) != 0 {
		t.Errorf("lines %q", lines)
	}
	if c := s.connections(second); len(c) != 1 || c[0].GetError() != "" {
		t.Errorf("connections %v", c)
	}

	s.use(third, nil)
	want = "inbox/hub.ts:7:11 500"
	if lines := s.settle(third); !slices.Equal(lines, []string{"inbox hub: closed, but it may still be registered with its platform: " + want}) {
		t.Errorf("lines %q", lines)
	}
	if c := s.connections(third); len(c) != 1 || c[0].GetError() != want || !c[0].GetClose() {
		t.Errorf("connections %v", c)
	}
	s.use("later", nil)
	if lines := s.settle("later"); len(lines) != 0 {
		t.Errorf("close ran again: %q", lines)
	}
}

func TestWhatASourceMayKeep(t *testing.T) {
	for state, want := range map[string]string{
		`undefined`:                 "",
		`{ a: [1, "b", null, {}] }`: "",
		`"abc"`:                     "",
		`{ a: { b: new Date(0) } }`: "inbox/hub.ts returned a state from open that is not JSON: state.a.b is a Date",
		`new Map()`:                 "inbox/hub.ts returned a state from open that is not JSON: state is a Map",
		`{ close() {} }`:            "inbox/hub.ts returned a state from open that is not JSON: state.close is a function",
		`{ n: 5n }`:                 "inbox/hub.ts returned a state from open that is not JSON: state.n is a bigint",
		`[undefined]`:               "inbox/hub.ts returned a state from open that is not JSON: state.0 is undefined",
		`(() => { const a = {}; a.b = a; return a; })()`: "inbox/hub.ts returned a state from open that is not JSON: state.b contains itself",
	} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.use(first, map[string]string{"inbox/hub.ts": "export default { open: () => (" + state + "), fetch: (req, agent, { state }) => Response.json({ state }) };"}, unconnected)
			if c := s.connections(first); len(c) != 1 || c[0].GetError() != want {
				t.Errorf("connections %v, want %q", c, want)
			}
		})
	}
}

func TestReportsAreRepeatedUntilTheyArrive(t *testing.T) {
	s := newSandbox(t)
	tries := 0
	s.gw.report = func(*linkv1.ReportInboxEntriesRequest) error {
		if tries++; tries < 3 {
			return status.Error(codes.Unavailable, "no connection")
		}
		return nil
	}
	files := map[string]string{"inbox/weekly.ts": `export default { schedule: { cron: "0 9 * * 1", timezone: "UTC" }, fetch() {} };`}
	v := s.use(first, files, unknown)
	s.gw.wait(t, "third report", func() bool { return len(s.gw.reported) == 3 })
	for _, r := range s.gw.reported {
		if l := r.GetLoaded().GetEntries(); r.GetCommit() != first || len(l) != 1 || l[0].GetSchedule().GetCron() != "0 9 * * 1" || len(r.GetConnections()) != 0 {
			t.Errorf("reported %v", r)
		}
	}
	s.settle(first)
	s.Use(v, s.export(first, files), s.since(first))
	s.gw.wait(t, "report for a gateway that asks again", func() bool { return len(s.gw.reported) == 4 })
	v.Inbox[0].Digest = "known"
	s.Use(v, s.export(first, files), s.since(first))
	s.settle(first)
	time.Sleep(50 * time.Millisecond)
	s.gw.mu.Lock()
	defer s.gw.mu.Unlock()
	if len(s.gw.reported) != 4 {
		t.Errorf("reported again: %v", s.gw.reported[4:])
	}
}

func TestACloseThatADaemonCutsRunsAgain(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/hub.ts": strings.Replace(hub, `log("close", state);`, `log("close", state);
    if (!existsSync(process.env.HOME + "/go")) await new Promise((r) => setTimeout(r, 60_000));`, 1) + `import { existsSync } from "node:fs";`}, unknown)
	s.settle(first)
	s.calls()
	files := map[string]string{"inbox/other.ts": "export default () => {};"}
	begun := func() bool {
		b, _ := os.ReadFile(filepath.Join(s.root, "home", "calls"))
		return len(b) > 0
	}
	within(t, "end of open", func() bool { return !s.Busy() })
	s.use(second, files)
	within(t, "close", begun)
	if !s.Busy() {
		t.Error("a daemon that is to end does not wait for a close")
	}
	s.restart(nil)
	closes := `["close",{"hook":1,"secret":"s3"}]` + "\n"
	if got := s.calls(); got != closes {
		t.Errorf("calls %s", got)
	}

	if err := os.WriteFile(filepath.Join(s.root, "home", "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{}, 1)
	s.Idle(func() { idle <- struct{}{} })
	s.use(second, files)
	if c := s.connections(second); len(c) != 1 || c[0].GetName() != "hub" || !c[0].GetClose() || c[0].GetError() != "" {
		t.Errorf("connections %v", c)
	}
	if got := s.calls(); got != closes {
		t.Errorf("the next daemon called %s", got)
	}
	select {
	case <-idle:
	case <-time.After(patience):
		t.Error("the end of the close is not told")
	}
}

func TestWhatIsStillGoing(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Date(2027, 1, 8, 14, 0, 0, 0, time.UTC))
	s.restart(c)
	s.use(first, map[string]string{
		"inbox/hub.ts":    `export default { open: () => new Promise((r) => setTimeout(r, 60_000)), fetch() {} };`,
		"inbox/github.ts": `export default () => new Promise((r) => setTimeout(r, 60_000));`,
	}, unconnected)
	ref := &linkv1.InboxRunRef{Name: "github", Number: 3, Run: 2}
	ev := post("github", 3, "")
	ev.Ref = ref
	s.Run(ev)
	s.gw.wait(t, "connecting", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		time.AfterFunc(10*time.Millisecond, s.gw.cond.Broadcast)
		_, begun := s.live.connections["hub"]
		return begun
	})
	for _, tc := range []struct {
		ask  func(context.Context) []string
		want string
	}{
		{func(ctx context.Context) []string { return s.Settle(ctx, first, []*linkv1.InboxRunRef{ref}) },
			"inbox hub: still connecting. How it went will be in ~/.paddock/status/inbox/hub.json\n" +
				"inbox github: re-ran 1 failed event. 000003 has not finished yet"},
		{func(ctx context.Context) []string { return s.Outcomes(ctx, []*linkv1.InboxRunRef{ref}) },
			"000003 has not finished yet\nWhat has not finished goes on. How it went will be in ~/.paddock/status/inbox/github/"},
	} {
		lines := make(chan []string, 1)
		go func() { lines <- tc.ask(context.Background()) }()
		var got []string
		within(t, "answer", func() (ok bool) {
			c.Advance(settleLimit)
			select {
			case got = <-lines:
				ok = true
			default:
			}
			return ok
		})
		if strings.Join(got, "\n") != tc.want {
			t.Errorf("lines\n got %s\nwant %s", strings.Join(got, "\n"), tc.want)
		}
	}
}

func TestHowTheRerunsWent(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req, agent) => {
  const n = Number(await req.text());
  if (n < 0) throw new RangeError("negative");
  for (let i = 0; i < n; i++) await agent.session("a").send("b");
};`})
	refs := func(name string, bodies ...string) (out []*linkv1.InboxRunRef) {
		for i, b := range bodies {
			ev := post("github", int64(i+3), b)
			ev.Ref.Run = 2
			out = append(out, ev.Ref)
			s.Run(ev)
		}
		return out
	}
	want := func(refs []*linkv1.InboxRunRef, again string, lines ...string) {
		t.Helper()
		if got, want := strings.Join(s.Settle(context.Background(), first, refs), "\n"), "inbox github: re-ran "+again+". "+strings.Join(lines, "; "); got != want {
			t.Errorf("a commit prints\n got %s\nwant %s", got, want)
		}
		if got := s.Outcomes(context.Background(), refs); !slices.Equal(got, lines) {
			t.Errorf("lines\n got %s\nwant %s", strings.Join(got, "\n"), strings.Join(lines, "\n"))
		}
	}
	want(refs("github", "0", "1", "2", "-1"), "4 failed events",
		"000003 ok, no message sent", "000004 ok, 1 message sent", "000005 ok, 2 messages sent", "000006 failed: inbox/github.ts:3:20 RangeError: negative")
	s.restart(nil)
	s.use(first, map[string]string{"inbox/github.ts": `export default async (req, agent) => { if (await req.text()) throw "no"; await agent.session("a").send("b"); };`})
	want(refs("github", "", "", "x", "", "", "", "", "x", "", "", "", ""), "12 failed events",
		"10 ok, 10 messages sent", "2 failed, the first: 000005 failed: inbox/github.ts threw a string, not an Error: no")
}
