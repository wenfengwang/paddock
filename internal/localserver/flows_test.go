// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox/local"
)

var fakePaddockd = sync.OnceValues(func() (string, error) { return buildWithFakes("paddockd", "") })

func buildWithFakes(name, ldflags string) (string, error) {
	bin := filepath.Join(builds, name)
	cmd := exec.Command("go", "build", "-tags", "fakeharness", "-ldflags", ldflags, "-o", bin, "./cmd/paddockd")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build paddockd: %w\n%s", err, out)
	}
	return bin, nil
}

func buildFakePaddockd(t *testing.T) string {
	t.Helper()
	bin, err := fakePaddockd()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func flowBundle(name string) []byte { return flowBundleWith(name, "") }

func flowBundleWith(name, extra string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{
		{"AGENTS.md", "Answer briefly.\n"},
		{"paddock.yaml", "name: " + name + "\nharness: claude-code\ninstructions: AGENTS.md\nconfig:\n  model: claude-sonnet-5-5\n" + extra},
	} {
		tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(f.body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

type flowAgent struct {
	t     *testing.T
	c     *paddock.Client
	id    string
	root  string
	after int64
	seen  []paddock.Event
}

func (a *flowAgent) wait(what string, match func(paddock.Event) bool) paddock.Event {
	a.t.Helper()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if e, ok := a.read(match); ok {
			return e
		}
	}
	a.t.Fatalf("%s: not seen\n%s", what, a.log())
	return paddock.Event{}
}

// read reads the log up to the event that matches, or to its end.
func (a *flowAgent) read(match func(paddock.Event) bool) (paddock.Event, bool) {
	a.t.Helper()
	for {
		page, err := a.c.Agent(a.id).Events.ListPage(context.Background(), paddock.EventListOptions{After: a.after, Limit: 1000})
		if err != nil {
			a.t.Fatalf("list events: %v", err)
		}
		for _, e := range page.Data {
			a.after = e.Seq
			a.seen = append(a.seen, e)
			if match(e) {
				return e, true
			}
		}
		if len(page.Data) == 0 {
			return paddock.Event{}, false
		}
	}
}

func (a *flowAgent) catchUp() {
	a.t.Helper()
	a.read(func(paddock.Event) bool { return false })
}

func (a *flowAgent) log() string {
	var log strings.Builder
	for _, e := range a.seen {
		fmt.Fprintf(&log, "%s %d %s %s\n", e.OccurredAt, e.Seq, e.Type, e.Data)
	}
	return log.String()
}

func is(typ string, data ...string) func(paddock.Event) bool {
	return func(e paddock.Event) bool {
		if string(e.Type) != typ {
			return false
		}
		for _, d := range data {
			if !strings.Contains(string(e.Data), d) {
				return false
			}
		}
		return true
	}
}

func (a *flowAgent) send(session *string, text string) *paddock.SendReceipt {
	a.t.Helper()
	if session != nil {
		r, err := a.c.Session(*session).Send(context.Background(), paddock.SessionMessage{Text: text})
		if err != nil {
			a.t.Fatalf("send %q: %v", text, err)
		}
		return r
	}
	res, err := a.c.Agent(a.id).Sessions.Create(context.Background(), paddock.CreateSessionRequest{Message: &paddock.SessionMessage{Text: text}})
	if err != nil {
		a.t.Fatalf("send %q: %v", text, err)
	}
	return &paddock.SendReceipt{MessageID: *res.MessageID, SessionID: res.Session.ID}
}

func TestFlowsThroughTheLocalServer(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the local sandbox provider's sandbox service needs Linux")
	}
	daemon := buildFakePaddockd(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := Home{Dir: dir}
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home.Dir, link); err != nil {
		t.Fatal(err)
	}
	ls := porttest.Listeners{}
	httpAddr, grpcAddr := ls.Bind(t, DefaultHost), ls.Bind(t, DefaultHost)
	databaseURL := pgtest.URL(t)
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tf := newTestFile(t, httpAddr, grpcAddr, databaseURL)
	tf.section("gateway")["public_addr"] = grpcAddr
	vars := map[string]string{"PATH": os.Getenv("PATH"), "PADDOCK_DAEMON_BIN": daemon}
	srv := runServer(t, tf, Options{Home: link, Listen: ls.Listen, Getenv: env(vars), timings: timings{
		idleSleep: 3 * time.Second,
		gateway: gwservice.Timings{StorePoll: 100 * time.Millisecond, Sweep: 500 * time.Millisecond,
			LinkHeartbeat: time.Second, SilentAfter: 20 * time.Second, DisconnectedAfter: 20 * time.Second},
		runtime:     rtlifecycle.Timings{FilePoll: 20 * time.Millisecond, FileWait: 30 * time.Second},
		runtimeTick: 200 * time.Millisecond,
	}}, 60*time.Second, 60*time.Second)
	project := srv.project
	c, err := paddock.NewClient(paddock.Options{BaseURL: srv.base, Credential: srv.key})
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := c.Project(project).Templates.CreateVersion(bg, "flows", paddock.CreateVersionRequest{Bundle: flowBundle("flows")}); err != nil {
		t.Fatal(err)
	}
	newAgent := func(t *testing.T) *flowAgent {
		ref := "flows@1"
		ag, err := c.Project(project).Agents.Create(bg, paddock.CreateAgentRequest{Template: &ref})
		if err != nil {
			t.Fatal(err)
		}
		return followAgent(t, c, home, ag.ID)
	}

	var flows sync.WaitGroup
	defer flows.Wait()
	flow := func(name string, run func(*testing.T)) { flows.Go(func() { t.Run(name, run) }) }
	flow("5.7.1 and 5.7.7 first message on a sleeping agent, then the sleep decision", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, "hello")
		a.wait("main thread started", is("session.thread.started"))
		a.wait("echo", is("message.created", "echo: hello"))
		a.wait("turn ended", is("session.turn.ended", "completed"))
		a.sleeps()
		snap, err := c.Session(r.SessionID).View(bg, paddock.ViewOptions{Turns: 1})
		if err != nil || snap.Live == nil || snap.Live.CheckedAt == "" {
			t.Fatalf("a sleeping session's last live facts: %+v %v", snap, err)
		}
		a.send(&r.SessionID, "again")
		a.wait("woke for the message", is("agent.sandbox.woke", "message"))
		a.wait("echo", is("message.created", "echo: again"))
		a.wait("turn ended", is("session.turn.ended", "completed"))
		n := 0
		for _, e := range a.seen {
			if string(e.Type) == "session.thread.started" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("the woken session started %d conversations, want the old one reopened", n)
		}
	})

	flow("5.7.2 a message during a running turn, 5.7.9 live facts and 5.7.3 stop", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, "wait")
		started := a.wait("turn started", is("session.turn.started"))
		a.send(&r.SessionID, "more")
		accepted := a.wait("accepted into the running turn", func(e paddock.Event) bool {
			return string(e.Type) == "message.accepted" && e.TurnID != nil && started.TurnID != nil && *e.TurnID == *started.TurnID && e.Seq > started.Seq+1
		})
		_ = accepted
		snap, err := c.Session(r.SessionID).View(bg, paddock.ViewOptions{Turns: 1})
		if err != nil || snap.Live == nil {
			t.Fatalf("an awake session's live facts: %+v %v", snap, err)
		}
		if _, err := c.Session(r.SessionID).Stop(bg, paddock.StopRequest{}); err != nil {
			t.Fatal(err)
		}
		a.wait("stopped", is("session.turn.ended", "stopped"))
	})

	flow("5.7.3 a stop of a child thread and of a task", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, "child")
		a.wait("child started", func(e paddock.Event) bool {
			return string(e.Type) == "session.turn.started" && e.ThreadID != nil && *e.ThreadID == "sub-1"
		})
		a.wait("main turn ended", is("session.turn.ended", "completed"))
		stop, err := c.Session(r.SessionID).Stop(bg, paddock.StopRequest{Target: &paddock.StopTarget{ThreadID: paddock.Ptr("sub-1")}})
		if err != nil {
			t.Fatal(err)
		}
		accepted := a.wait("the stop accepted", is("message.accepted", stop.MessageID))
		if accepted.ThreadID == nil || *accepted.ThreadID != "sub-1" || accepted.TurnID == nil {
			t.Fatalf("the stop is accepted on %v %v, want the child's open turn", accepted.ThreadID, accepted.TurnID)
		}
		ended := a.wait("the child ended", is("session.thread.ended", "stopped"))
		if ended.Cause == nil || *ended.Cause != accepted.ID || ended.Actor.Kind != accepted.Actor.Kind {
			t.Fatalf("the child's end has cause %v actor %+v, want the stop's", ended.Cause, ended.Actor)
		}
		noop, err := c.Session(r.SessionID).Stop(bg, paddock.StopRequest{Target: &paddock.StopTarget{TaskID: paddock.Ptr("no-such-task")}})
		if err != nil {
			t.Fatal(err)
		}
		if e := a.wait("the no-op stop accepted", is("message.accepted", noop.MessageID)); e.TurnID != nil {
			t.Fatalf("a stop of an unknown task is accepted on turn %s", *e.TurnID)
		}
		if _, err := c.Session(r.SessionID).Stop(bg, paddock.StopRequest{Target: &paddock.StopTarget{ThreadID: paddock.Ptr("main")}}); err == nil {
			t.Fatal("a stop of the main thread by thread id was taken")
		}
	})

	flow("5.7.10 a question", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, "ask")
		asked := a.wait("asked", is("session.question.asked", "Which database?"))
		if _, err := c.Session(r.SessionID).Answer(bg, asked.ID, paddock.AnswerRequest{
			Answers: &map[string]paddock.QuestionAnswer{"q1": {OptionIDs: []string{"my"}}}}); err != nil {
			t.Fatal(err)
		}
		a.wait("answered", is("session.question.answered"))
		a.wait("the answer reached the harness", is("message.created", "answered", "my"))
		a.wait("turn ended", is("session.turn.ended", "completed"))
	})

	flow("5.7.8 config apply", func(t *testing.T) {
		a := newAgent(t)
		a.send(nil, "wait")
		a.wait("turn started", is("session.turn.started"))
		if _, err := c.Agent(a.id).Config.Update(bg, paddock.ConfigPatch{Model: paddock.Set("claude-opus-5-5")}); err != nil {
			t.Fatal(err)
		}
		a.wait("the change is a commit", is("agent.commit.accepted", "Change model"))
		a.wait("config applied", is("session.config.applied", "claude-opus-5-5"))
	})

	flow("5.8 a tool's result that no message on the link can hold", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, `run: head -c 9437184 /dev/zero | tr '\0' x`)
		result := a.wait("the result", is("message.created", `"assistant.tool_result"`))
		if text := string(result.Data); len(text) > 8<<20 || !strings.Contains(text, "xxx… (9437184 bytes in all)") {
			t.Fatalf("the result has %d bytes and does not say how large it was", len(text))
		}
		a.wait("turn ended", is("session.turn.ended", "completed"))
		if out, _ := a.ask(&r.SessionID, "again"); out != "echo: again" {
			t.Fatalf("after it the agent says %.60q", out)
		}
	})

	flow("host paths under the agent's directory", func(t *testing.T) {
		a := newAgent(t)
		res, err := c.Agent(a.id).Exec.Run(bg, paddock.ExecRequest{Command: []string{"sh", "-c", "mkdir -p repo && cd repo && pwd -P"}})
		if err != nil || res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("pwd: %+v %v", res, err)
		}
		repo := strings.TrimSpace(res.Stdout)
		if !strings.HasPrefix(repo, home.Agents()+"/") || !strings.HasSuffix(repo, "/home/user/workspace/repo") {
			t.Fatalf("the workspace is at %q", repo)
		}
		entry, err := c.Agent(a.id).Files.Write(bg, repo+"/a.txt", strings.NewReader("hi"))
		if err != nil || entry.Path != "/home/user/workspace/repo/a.txt" {
			t.Fatalf("write by host path: %+v %v", entry, err)
		}
		got, err := c.Agent(a.id).Files.Read(bg, repo+"/a.txt", paddock.ReadOptions{})
		if err != nil || string(got.Data) != "hi" {
			t.Fatalf("read by host path: %+v %v", got, err)
		}
		res, err = c.Agent(a.id).Exec.Run(bg, paddock.ExecRequest{Command: []string{"cat", "a.txt"}, Cwd: &repo})
		if err != nil || res.Stdout != "hi" {
			t.Fatalf("exec at a host path: %+v %v", res, err)
		}
		linked := link + strings.TrimPrefix(repo, home.Dir)
		res, err = c.Agent(a.id).Exec.Run(bg, paddock.ExecRequest{Command: []string{"cat", "a.txt"}, Cwd: &linked})
		if err != nil || res.Stdout != "hi" {
			t.Fatalf("exec at the home's symlinked spelling: %+v %v", res, err)
		}
	})

	told := is("message.queued", `"interrupted"`, `missing above:\n\nwait"`)
	flow("5.7.4 a planned restart", func(t *testing.T) {
		a := newAgent(t)
		a.send(nil, "wait")
		a.wait("turn started", is("session.turn.started"))
		res, err := c.Agent(a.id).Exec.Run(bg, paddock.ExecRequest{Command: []string{"sh", "-c", `"$PADDOCK_ROOT/opt/paddock/bin/current/paddockd" restart`}})
		if err != nil || res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("paddockd restart: %+v %v", res, err)
		}
		a.wait("interrupted by the restart", is("session.turn.ended", "interrupted", "daemon_restart"))
		a.wait("told what it was given", told)
		a.wait("continued", is("session.turn.started", "system"))
		a.wait("continuation ended", is("session.turn.ended", "completed"))
	})

	flow("5.7.5 a crash", func(t *testing.T) {
		a := newAgent(t)
		a.strike(nil, syscall.SIGKILL)
		a.wait("interrupted by the crash", is("session.turn.ended", "interrupted", "daemon_crash"))
		a.wait("told what it was given", told)
		a.wait("continued", is("session.turn.started", "system"))
		a.wait("continuation ended", is("session.turn.ended", "completed"))
	})

	flow("5.7.6 a reboot of a hung daemon", func(t *testing.T) {
		a := newAgent(t)
		a.strike(nil, syscall.SIGSTOP)
		a.wait("rebooted", is("agent.sandbox.rebooted", "daemon_hung"))
		a.wait("interrupted by the hang", is("session.turn.ended", "interrupted", "daemon_hung"))
		a.wait("told what it was given", told)
		a.wait("continued", is("session.turn.started", "system"))
		a.wait("continuation ended", is("session.turn.ended", "completed"))
	})

	for _, tc := range []struct {
		name, text string
		away       func(*flowAgent)
		back       func(*flowAgent)
	}{
		{"it crashes", "wait", func(a *flowAgent) { a.signal(a.daemon(), syscall.SIGSTOP) }, func(a *flowAgent) { a.signal(a.daemon(), syscall.SIGKILL) }},
		{"it hangs until the sandbox reboots", "wait", func(a *flowAgent) { a.signal(a.daemon(), syscall.SIGSTOP) },
			func(a *flowAgent) { a.wait("rebooted", is("agent.sandbox.rebooted", "daemon_hung")) }},
		{"the sandbox sleeps on a question", "ask", func(a *flowAgent) { a.wait("asked", is("session.question.asked")); a.sleeps() },
			func(a *flowAgent) { a.wait("woke for the stop", is("agent.sandbox.woke", "message")) }},
	} {
		flow("5.7.3 a stop while paddockd is away: "+tc.name, func(t *testing.T) {
			a := newAgent(t)
			r := a.send(nil, tc.text)
			accepted := a.wait("the turn runs", is("message.accepted", r.MessageID))
			tc.away(a)
			stop, err := c.Session(r.SessionID).Stop(bg, paddock.StopRequest{})
			if err != nil {
				t.Fatal(err)
			}
			tc.back(a)
			taken := a.saw("the stop accepted", is("message.accepted", stop.MessageID))
			end := a.saw("the turn's end", is("session.turn.ended"))
			if !strings.Contains(string(end.Data), `"stopped"`) || *end.TurnID != *accepted.TurnID || end.Cause == nil || *end.Cause != taken.ID || end.Actor.Kind != taken.Actor.Kind {
				t.Fatalf("the turn ended with %s of %+v, want it stopped by %s", end.Data, end.Actor, taken.ID)
			}
			if out, _ := a.ask(&r.SessionID, "again"); out != "echo: again" {
				t.Fatalf("after the stop the agent says %q", out)
			}
			for _, e := range a.seen {
				if is("message.queued", `"interrupted"`)(e) || is("session.turn.started", `"system"`)(e) {
					t.Errorf("the stopped turn went on: %s %s", e.Type, e.Data)
				}
			}
		})
	}

	flow("6.4 a rollback, told to each session in its next turn", func(t *testing.T) {
		a := newAgent(t)
		turn := func(session *string, text string) string {
			t.Helper()
			r := a.send(session, text)
			accepted := a.wait("accepted", is("message.accepted", r.MessageID))
			a.wait("the end of its turn", func(e paddock.Event) bool {
				return string(e.Type) == "session.turn.ended" && *e.TurnID == *accepted.TurnID
			})
			return r.SessionID
		}
		one, two, three := turn(nil, "hello"), turn(nil, "hello"), turn(nil, "hello")
		a.sleeps()
		turn(&one, "again")
		a.sleeps()
		if err := os.WriteFile(a.state("run/wake"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mark := len(a.seen)
		if _, err := c.Agent(a.id).Exec.Run(bg, paddock.ExecRequest{Command: []string{"true"}}); err != nil {
			t.Fatal(err)
		}
		a.wait("the daemon knows of the rollback", is("agent.sandbox.rolled_back"))
		a.strike(&one, syscall.SIGKILL)
		a.wait("interrupted by the crash", is("session.turn.ended", "interrupted", "daemon_crash"))
		a.wait("continued after the crash", is("session.turn.started", "system"))
		a.wait("the end of the continuation", is("session.turn.ended", "completed"))
		for _, session := range []string{one, two, two, three} {
			turn(&session, "go on")
		}
		notices, turns, began := map[string]string{}, map[string]int{}, map[string][]string{}
		for _, e := range a.seen[mark:] {
			var data struct {
				MessageID string `json:"messageId"`
				Message   struct{ ID string }
			}
			if err := json.Unmarshal(e.Data, &data); err != nil {
				t.Fatal(err)
			}
			switch {
			case is("message.queued", `"rolled_back"`)(e):
				if notices[*e.SessionID] != "" {
					t.Errorf("%s is told a second time", *e.SessionID)
				}
				notices[*e.SessionID] = data.Message.ID
			case string(e.Type) == "session.turn.started":
				turns[*e.SessionID]++
			case string(e.Type) == "message.accepted" && turns[*e.SessionID] == 1:
				began[*e.SessionID] = append(began[*e.SessionID], data.MessageID)
			}
		}
		if turns[one] != 3 || turns[two] != 2 || turns[three] != 1 {
			t.Errorf("turns after the rollback: %v, want three with the continuation, two and one", turns)
		}
		for _, session := range []string{one, two, three} {
			if m := began[session]; len(m) != 2 || notices[session] == "" || m[0] != notices[session] {
				t.Errorf("the next turn of %s took %v, want the notice %q and the message", session, m, notices[session])
			}
		}
	})

	flow("fork: a copy of /home/user, the same conversation, and a quiet start", func(t *testing.T) {
		a := newAgent(t)
		r := a.send(nil, "hello")
		started := a.wait("main thread started", is("session.thread.started"))
		var thread struct {
			HarnessSessionID string `json:"harnessSessionId"`
		}
		if err := json.Unmarshal(started.Data, &thread); err != nil || thread.HarnessSessionID == "" {
			t.Fatalf("the harness session id: %s %v", started.Data, err)
		}
		a.wait("turn ended", is("session.turn.ended", "completed"))
		if _, err := c.Agent(a.id).Files.Write(bg, "/home/user/workspace/notes/fork.txt", strings.NewReader("carried over")); err != nil {
			t.Fatal(err)
		}
		a.send(&r.SessionID, "wait")
		a.wait("a turn open at the fork", is("session.turn.started"))

		forked, err := c.Agent(a.id).Fork(bg, paddock.ForkRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if forked.ID == a.id || forked.Sandbox.State != "sleeping" {
			t.Fatalf("the new agent: %s %s", forked.ID, forked.Sandbox.State)
		}
		source, err := c.Agent(a.id).Get(bg)
		if err != nil || !reflect.DeepEqual(forked.Metadata, source.Metadata) || !reflect.DeepEqual(forked.Template, source.Template) {
			t.Fatalf("the new agent's records: %+v from %+v %v", forked, source, err)
		}
		a.wait("the source stopped", is("agent.sandbox.rebooted", "cold_boot"))
		b := followAgent(t, c, home, forked.ID)
		b.wait("the copied turn stopped", is("session.turn.ended", "stopped"))
		woke := b.wait("woke by the fork", is("agent.sandbox.woke", "fork"))
		threads := 0
		for _, e := range b.seen {
			if string(e.Type) == "session.thread.started" {
				threads++
				if !strings.Contains(string(e.Data), thread.HarnessSessionID) {
					t.Fatalf("the copied conversation is %s, want %s", e.Data, thread.HarnessSessionID)
				}
			}
		}
		if threads != 1 {
			t.Fatalf("the new agent's log has %d conversations, want the copied one", threads)
		}
		page, err := c.Agent(b.id).Sessions.ListPage(bg, paddock.AgentSessionListOptions{})
		if err != nil || len(page.Data) != 1 || page.Data[0].ID == r.SessionID {
			t.Fatalf("the new agent's sessions: %+v %v", page, err)
		}
		session := page.Data[0].ID
		got, err := c.Agent(b.id).Files.Read(bg, "/home/user/workspace/notes/fork.txt", paddock.ReadOptions{})
		if err != nil || string(got.Data) != "carried over" {
			t.Fatalf("the copied file: %+v %v", got, err)
		}
		if _, err := c.Agent(b.id).Files.Read(bg, "/home/user/.paddock/sessions/"+session+"/fake-conversation", paddock.ReadOptions{}); err != nil {
			t.Fatalf("the session home is not under the new session id: %v", err)
		}
		again := b.send(&session, "again")
		b.wait("echo in the copied conversation", is("message.created", "echo: again"))
		b.wait("turn ended", is("session.turn.ended", "completed"))
		turns := 0
		for _, e := range b.seen {
			if e.Seq <= woke.Seq {
				continue
			}
			switch string(e.Type) {
			case "session.thread.started":
				t.Fatalf("the new agent opened a new conversation: %s", e.Data)
			case "message.queued":
				if !strings.Contains(string(e.Data), again.MessageID) {
					t.Fatalf("the new agent delivered a message from before the fork: %s", e.Data)
				}
			case "session.turn.started":
				turns++
				if turns > 1 || !strings.Contains(string(e.Data), `"user"`) {
					t.Fatalf("the new agent did not start quiet: %d %s %s", e.Seq, e.Type, e.Data)
				}
			}
		}
		a.send(&r.SessionID, "after")
		a.wait("the source's open turn ended by its stop", is("session.turn.ended", "interrupted", "cold_boot"))
		a.wait("the source answers again", is("message.created", "echo: after"))
	})
	flows.Wait()

	running := func() int {
		ids, err := local.Running(home.Dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	if running() == 0 {
		t.Fatal("no sandbox is awake before the stop")
	}
	last := newAgent(t)
	last.send(nil, "hello")
	deadline := time.Now().Add(time.Minute)
	for {
		var waking bool
		err := db.QueryRowContext(bg, `SELECT record ?| '{op,awake}' FROM runtime_sandboxes WHERE agent_id = $1`, last.id).Scan(&waking)
		if waking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent never started waking: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.stop()
	if n := running(); n != 0 {
		t.Fatalf("%d sandboxes still run after the server stopped", n)
	}
}
