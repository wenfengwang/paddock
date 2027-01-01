// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/functions"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

type fakeFunctions struct {
	Functions
	mu    sync.Mutex
	calls []string
	ended int
	idle  func()
	runs  []*linkv1.InboxRunRef
}

func (f *fakeFunctions) called(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeFunctions) Limits(l *linkv1.RunLimits) { f.called("limits %d", l.GetDurationMs()) }

func (f *fakeFunctions) State(st *linkv1.InboxState) {
	f.called("state of %s", st.GetEntries()[0].GetName())
}

func (f *fakeFunctions) Run(ev *linkv1.InboxEvent) {
	f.called("run %d", ev.GetRef().GetNumber())
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, ev.GetRef())
}

func (f *fakeFunctions) Busy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs) > f.ended
}

func (f *fakeFunctions) Idle(idle func()) { f.idle = idle }

func (f *fakeFunctions) Runs() []*linkv1.InboxRunRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.runs)
}

func (f *fakeFunctions) end() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ended++; f.ended == len(f.runs) {
		go f.idle()
	}
}

func (f *fakeFunctions) had(want ...string) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Equal(f.calls, want)
	}
}

func inboxEvent(number int64) *linkv1.InboxEvent {
	return &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: "github", Number: number, Run: 1}}
}

func newInboxEnv(t *testing.T) (*env, *fakeFunctions) {
	e, f := newEnvOnly(t, fakeadapter.AllCaps), &fakeFunctions{}
	e.functions = f
	e.gw.SetRunLimits(&linkv1.RunLimits{DurationMs: 60_000})
	return e, f
}

func (e *env) until(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("no %s", what)
		}
	}
}

func TestInboxFramesReachTheFunctions(t *testing.T) {
	e, f := newInboxEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	if len(e.gw.Hellos()[0].GetInboxRuns()) != 0 {
		t.Errorf("the first Hello names %v", e.gw.Hellos()[0].GetInboxRuns())
	}
	e.gw.SendInboxState(&linkv1.InboxState{Entries: []*linkv1.InboxEntryState{{Name: "github"}}})
	e.gw.SendInboxEvent(inboxEvent(3))
	e.until("event", f.had("limits 60000", "state of github", "run 3"))
	e.reconnect()
	if runs := e.gw.Hellos()[1].GetInboxRuns(); len(runs) != 1 || runs[0].GetName() != "github" || runs[0].GetNumber() != 3 || runs[0].GetRun() != 1 {
		t.Errorf("the next Hello names %v", runs)
	}
}

func TestAPlannedRestartWaitsForFunctions(t *testing.T) {
	e, f := newInboxEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.gw.SendInboxEvent(inboxEvent(3))
	e.gw.SendInboxEvent(inboxEvent(4))
	e.until("events", f.had("limits 60000", "run 3", "run 4"))
	e.d.Restart()
	e.d.Restart()
	e.gw.SendInboxEvent(inboxEvent(5))
	f.end()
	e.sync()
	a.Emit(turnEnded(types.OutcomeCompleted))
	e.gw.WaitLog("ses_1", "session.turn.ended main completed")
	if !e.runningStill() {
		t.Fatal("the daemon left while a function runs")
	}
	f.end()
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	if !f.had("limits 60000", "run 3", "run 4")() {
		t.Errorf("a daemon that is leaving took a new event: %v", f.calls)
	}
}

func TestAPlannedRestartWaitsNoLongerThanARunMayTake(t *testing.T) {
	e, f := newInboxEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.SendInboxEvent(inboxEvent(3))
	e.until("event", f.had("limits 60000", "run 3"))
	e.d.Restart()
	e.sync()
	e.clk.Advance(59 * time.Second)
	if !e.runningStill() {
		t.Fatal("the daemon left while a function runs")
	}
	e.clk.Advance(time.Second)
	if err := e.exited(0); !errors.Is(err, ErrRestart) {
		t.Fatalf("Run returned %v", err)
	}
	f.end()
}

func TestAnUpdateWaitsForFunctions(t *testing.T) {
	e, f := newInboxEnv(t)
	r := newReleases(e)
	close(r.gate)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.SendInboxEvent(inboxEvent(3))
	e.until("event", f.had("limits 60000", "run 3"))
	r.fetch(e, "v0.2.0")
	r.stays(e, "while a function runs")
	f.end()
	r.moves(e, "v0.2.0")
}

func (e *runEnv) commitFile(name, text, message string) (commit, printed string) {
	e.t.Helper()
	file := filepath.Join(e.paths.PaddockHome(), name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.git("add", "-A")
	printed = e.git("commit", "-qm", message)
	return strings.TrimSpace(e.git("rev-parse", "HEAD")), printed
}

func TestAnAgentWritesAndFixesAFunction(t *testing.T) {
	e := newRunEnv(t)
	host := functions.New(functions.Options{
		Gateway: e.gw.Client(), User: e.user, Home: e.paths.UserHome(), Dir: e.paths.Functions(), State: e.paths.InboxState(),
		Env: os.Environ(), Secrets: secretenv.Path(e.paths.Root), Log: slog.New(slog.NewTextHandler(testOut(), nil)),
	})
	t.Cleanup(host.Close)
	e.functions = host
	e.gw.SetRunLimits(&linkv1.RunLimits{DurationMs: 60_000})
	e.gw.SetDirectory(map[string]string{"paddock.yaml": "instructions: AGENTS.md\ninbox:\n  issues: inbox/issues.ts\n", "AGENTS.md": "Be brief.\n",
		"inbox/issues.ts": "export default () => {};\n"})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.waitFile(agentdir.ReadmeName, agentdir.Readme)
	e.gw.Wait(func() bool { return len(e.gw.EntryReports()) == 1 })
	if l := e.gw.EntryReports()[0].GetLoaded().GetEntries(); len(l) != 1 || l[0].GetName() != "issues" || l[0].GetDigest() == "" || l[0].GetError() != "" {
		t.Errorf("a new sandbox reported %v", l)
	}

	_, printed := e.commitFile("inbox/issues.ts", "export default async (req, agent) => {", "Broken")
	if want := "Rejected: inbox issues: inbox/issues.ts:1:39 "; !strings.HasPrefix(printed, want) {
		t.Errorf("git commit printed %q, want %q", printed, want)
	}
	e.git("reset", "-q", "--soft", "HEAD~1")
	commit, printed := e.commitFile("inbox/issues.ts", `export default async (req, agent) => {
  const { issue } = await req.json();
  await agent.session("issue-" + issue.number).send(issue.title);
};
`, "Receive issues")
	if printed != "Live: "+commit[:7]+"\n" {
		t.Fatalf("git commit printed %q", printed)
	}
	event := func(number, run int64, body string) *linkv1.InboxEvent {
		ev := &linkv1.InboxEvent{Ref: &linkv1.InboxRunRef{Name: "issues", Number: number, Run: run}, Commit: commit, ReceivedAt: "2027-01-08T14:00:31.000Z"}
		if body != "" {
			ev.Input = &linkv1.InboxEvent_Request{Request: &linkv1.InboxRequest{Method: "POST", Url: "https://paddock.test/v1/inbox/issues", Body: []byte(body)}}
		}
		return ev
	}
	finished := func(n int) *linkv1.FinishInboxRunRequest {
		t.Helper()
		e.gw.Wait(func() bool { return len(e.gw.FinishedRuns()) >= n })
		return e.gw.FinishedRuns()[n-1]
	}
	e.gw.SendInboxEvent(event(1, 1, `{"issue":{"number":7,"title":"It is slow"}}`))
	if r := finished(1); r.GetError() != nil || len(r.GetMessages()) != 1 || r.GetMessages()[0].GetSession() != "issue-7" ||
		r.GetMessages()[0].GetText() != "[inbox issues, event 000001: ~/.paddock/status/inbox/issues/000001.json]\nIt is slow" {
		t.Errorf("the first event: %v", r)
	}
	e.gw.SendInboxEvent(event(2, 1, `{"zen":"Design for failure."}`))
	if r := finished(2); r.GetError().GetFile() != "inbox/issues.ts" || r.GetError().GetLine() != 3 {
		t.Errorf("the second event: %v", r)
	}

	e.gw.RerunNext(event(2, 2, ""))
	commit, printed = e.commitFile("inbox/issues.ts", `export default async (req, agent) => {
  const { issue } = await req.json();
  if (issue) await agent.session("issue-" + issue.number).send(issue.title);
};
`, "Ignore everything else")
	if want := "Live: " + commit[:7] + "\n  inbox issues: re-ran 1 failed event. 000002 ok, no message sent\n"; printed != want {
		t.Errorf("git commit printed %q, want %q", printed, want)
	}
	record, err := os.ReadFile(filepath.Join(e.paths.PaddockHome(), "status", "inbox", "issues", "000002.json"))
	if err != nil || !strings.Contains(string(record), `"zen"`) || strings.Count(string(record), `"commit"`) != 2 {
		t.Errorf("the record of the second event: %s, %v", record, err)
	}
	if out := e.git("status", "--short"); out != "" {
		t.Errorf("the records are changes of the working copy: %s", out)
	}

	e.gw.OpenSession("ses_1", "")
	e.gw.UserText("ses_1", "hello")
	e.gw.Wait(func() bool { return len(e.launches()) == 1 })
	e.gw.RerunNext(event(1, 2, ""), event(2, 3, ""))
	if got := useTool(t, e.launches()[0].ToolServer, "inbox_rerun", map[string]any{"name": "issues"}); got.String() != "000001 ok, 1 message sent\n000002 ok, no message sent" {
		t.Errorf("inbox_rerun: %v", got)
	}
}
