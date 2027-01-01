// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"go.paddockai.dev/paddock"

	gwservice "github.com/wenfengwang/paddock/internal/gatewaysvc/service"
	"github.com/wenfengwang/paddock/internal/linkcut"
	"github.com/wenfengwang/paddock/internal/platform/pgtest"
	"github.com/wenfengwang/paddock/internal/platform/porttest"
	rtlifecycle "github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
)

type chain struct {
	*server
	start func()
	link  *linkcut.Link
	c     *paddock.Client
	db    *sql.DB
}

func startChain(t *testing.T, configure ...func(testFile)) *chain {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the local sandbox provider's sandbox service needs Linux")
	}
	daemon := buildFakePaddockd(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	httpAddr, grpcAddr := porttest.Addr(t), porttest.Addr(t)
	ch := &chain{}
	if ch.link, err = linkcut.New(grpcAddr); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(DefaultHost, "0"))
	if err != nil {
		t.Fatal(err)
	}
	go ch.link.Serve(ln)
	t.Cleanup(func() { ch.link.Close() })
	databaseURL := pgtest.URL(t)
	if ch.db, err = sql.Open("pgx", databaseURL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ch.db.Close() })
	tf := newTestFile(t, httpAddr, grpcAddr, databaseURL)
	tf.section("gateway")["public_addr"] = ln.Addr().String()
	for _, f := range configure {
		f(tf)
	}
	vars := map[string]string{"PATH": os.Getenv("PATH"), "PADDOCK_DAEMON_BIN": daemon}
	ch.start = func() {
		t.Helper()
		ch.server = runServer(t, tf, Options{Home: home, Getenv: env(vars), timings: timings{
			idleSleep: 3 * time.Second,
			gateway: gwservice.Timings{StorePoll: 100 * time.Millisecond, Sweep: 500 * time.Millisecond,
				LinkHeartbeat: time.Second, SilentAfter: 20 * time.Second, DisconnectedAfter: 20 * time.Second},
			runtime:     rtlifecycle.Timings{FilePoll: 20 * time.Millisecond, FileWait: 30 * time.Second},
			runtimeTick: 200 * time.Millisecond,
		}}, 60*time.Second, 60*time.Second)
	}
	ch.start()
	if ch.c, err = paddock.NewClient(paddock.Options{BaseURL: ch.base, Credential: ch.key}); err != nil {
		t.Fatal(err)
	}
	return ch
}

func bundle(files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg})
		tw.Write([]byte(files[name]))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func (ch *chain) publish(t *testing.T, name, message string, files map[string]string) {
	t.Helper()
	req := paddock.CreateVersionRequest{Bundle: bundle(files), Message: message}
	if _, err := ch.c.Project(ch.project).Templates.CreateVersion(context.Background(), name, req); err != nil {
		t.Fatalf("publish %s: %v", name, err)
	}
}

func (ch *chain) create(t *testing.T, template string) *flowAgent {
	t.Helper()
	ag, err := ch.c.Project(ch.project).Agents.Create(context.Background(), paddock.CreateAgentRequest{Template: &template})
	if err != nil {
		t.Fatalf("create an agent of %s: %v", template, err)
	}
	return followAgent(t, ch.c, ch.home, ag.ID)
}

// followAgent follows an agent, and shows what its daemon logged when the test fails.
func followAgent(t *testing.T, c *paddock.Client, home Home, id string) *flowAgent {
	a := &flowAgent{t: t, c: c, id: id, root: filepath.Join(home.Agents(), id)}
	t.Cleanup(func() {
		if t.Failed() {
			log, err := os.ReadFile(a.state("log/paddockd.log"))
			t.Logf("paddockd.log of %s: %v\n%s", a.id, err, log)
		}
	})
	return a
}

func (a *flowAgent) home(name string) string { return filepath.Join(a.root, "home/user", name) }

func (a *flowAgent) state(name string) string { return filepath.Join(a.root, "var/lib/paddock", name) }

func (a *flowAgent) until(what string, done func() bool) {
	a.t.Helper()
	for deadline := time.Now().Add(time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			a.t.Fatalf("not seen: %s", what)
		}
	}
}

func (a *flowAgent) exists(pattern string) func() bool {
	return func() bool {
		found, err := filepath.Glob(pattern)
		if err != nil {
			a.t.Fatal(err)
		}
		return len(found) > 0
	}
}

func (a *flowAgent) touch(name string) {
	a.t.Helper()
	if err := os.WriteFile(name, nil, 0o644); err != nil {
		a.t.Fatal(err)
	}
}

func (a *flowAgent) daemon() int {
	b, err := os.ReadFile(a.state("run/daemon.lock"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func (a *flowAgent) signal(pid int, s syscall.Signal) {
	a.t.Helper()
	if err := syscall.Kill(pid, s); err != nil {
		a.t.Fatalf("signal paddockd: %v", err)
	}
}

// sleeps waits until the sandbox sleeps, not only until it once did, and has seen the log to its end.
func (a *flowAgent) sleeps() {
	a.t.Helper()
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		ag, err := a.c.Agent(a.id).Get(context.Background())
		if err != nil {
			a.t.Fatal(err)
		}
		if ag.Sandbox.State == paddock.AgentSandboxStateSleeping {
			break
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("the sandbox does not sleep\n%s", a.log())
		}
	}
	a.catchUp()
}

// strike signals paddockd while a turn of the session runs.
func (a *flowAgent) strike(session *string, s syscall.Signal) {
	a.t.Helper()
	r := a.send(session, "wait")
	a.wait("the turn runs", is("message.accepted", r.MessageID))
	a.signal(a.daemon(), s)
}

// saw is wait for an event that may be long past.
func (a *flowAgent) saw(what string, match func(paddock.Event) bool) paddock.Event {
	a.t.Helper()
	for _, e := range a.seen {
		if match(e) {
			return e
		}
	}
	return a.wait(what, match)
}

// ask sends a message and answers what the agent replied to it, once the turn is over.
func (a *flowAgent) ask(session *string, text string) (string, *paddock.SendReceipt) {
	a.t.Helper()
	r := a.send(session, text)
	return a.reply(r), r
}

// reply answers what the agent said to a message, once the turn is over. A notice of paddock's can come into the same turn,
// and is repeated in it.
func (a *flowAgent) reply(r *paddock.SendReceipt) string {
	a.t.Helper()
	turn := a.wait("the message is accepted", is("message.accepted", r.MessageID)).TurnID
	in := func(e paddock.Event) bool { return e.TurnID != nil && turn != nil && *e.TurnID == *turn }
	a.wait("the end of the turn", func(e paddock.Event) bool { return in(e) && string(e.Type) == "session.turn.ended" })
	var reply strings.Builder
	others, repeated := map[string]string{}, []string{"echo: "}
	for _, e := range a.seen {
		if string(e.Type) == "message.queued" {
			if m := message(a.t, e); m.ID != r.MessageID {
				others[m.ID] = m.Text
			}
		}
		if !in(e) {
			continue
		}
		for id, text := range others {
			if is("message.accepted", id)(e) {
				repeated = append(repeated, "echo: "+text)
			}
		}
		if text := said(a.t, e); !slices.Contains(repeated, text) {
			reply.WriteString(text)
		}
	}
	return reply.String()
}

func message(t *testing.T, e paddock.Event) (m struct{ ID, Kind, Text string }) {
	t.Helper()
	if err := json.Unmarshal(e.Data, &struct{ Message any }{&m}); err != nil {
		t.Fatalf("%s %s: %v", e.Type, e.Data, err)
	}
	return m
}

func said(t *testing.T, e paddock.Event) string {
	t.Helper()
	if string(e.Type) == "message.created" {
		if m := message(t, e); m.Kind == "assistant.text" {
			return m.Text
		}
	}
	return ""
}

// notice waits for a notice of paddock's, which has to say this word for word.
func (a *flowAgent) notice(reason, text string) (session, id string) {
	a.t.Helper()
	e := a.saw("the notice "+reason, is("message.queued", `"reason":"`+reason+`"`))
	m := message(a.t, e)
	if m.Text != text {
		a.t.Fatalf("the notice %s says:\n%s\nwant:\n%s", reason, m.Text, text)
	}
	return *e.SessionID, m.ID
}

// commit edits files of the agent's directory and commits them, in a turn. An empty text deletes the file.
func (a *flowAgent) commit(session *string, message string, files map[string]string) (string, *paddock.SendReceipt) {
	a.t.Helper()
	return a.ask(session, "run: "+commitScript(message, files))
}

func commitScript(message string, files map[string]string) string {
	var sh strings.Builder
	sh.WriteString("cd ~/.paddock\n")
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if files[name] == "" {
			sh.WriteString("git rm -q " + name + "\n")
			continue
		}
		sh.WriteString("mkdir -p $(dirname " + name + ") && cat >" + name + " <<'END'\n" + strings.TrimSuffix(files[name], "\n") + "\nEND\n")
	}
	sh.WriteString("git add -A && git commit -q -m '" + message + "'")
	return sh.String()
}

// answered sends one request after the other, until the function's own answer makes the 2 seconds a sender waits.
func (a *flowAgent) answered(method, url string, body func() string) string {
	a.t.Helper()
	for range 20 {
		a.catchUp()
		if status, _, answer := request(a.t, method, url, "", body()); status != 200 || answer != "" {
			return answer
		}
		a.wait("the function is done", is("agent.inbox.handled"))
	}
	a.t.Fatal("the function never answers within 2 seconds")
	return ""
}

// printed checks what git commit printed about the version that this message made live, and answers its id.
func (a *flowAgent) printed(message, out string, lines ...string) string {
	a.t.Helper()
	var live struct{ Commit string }
	e := a.saw("the commit "+message, is("agent.commit.accepted", `"message":"`+message+`"`))
	if err := json.Unmarshal(e.Data, &live); err != nil {
		a.t.Fatal(err)
	}
	if want := strings.Join(append([]string{fmt.Sprintf("Live: %.7s", live.Commit)}, lines...), "\n"); out != want {
		a.t.Fatalf("git commit prints:\n%s\nwant:\n%s", out, want)
	}
	return live.Commit
}

func (a *flowAgent) entries() map[string]paddock.InboxEntry {
	a.t.Helper()
	page, err := a.c.Agent(a.id).Inbox.ListPage(context.Background(), paddock.ListOptions{})
	if err != nil {
		a.t.Fatalf("the entries: %v", err)
	}
	entries := map[string]paddock.InboxEntry{}
	for _, e := range page.Data {
		entries[e.Name] = e
	}
	return entries
}

// gone waits until no row names the agent, but for the marks that it was deleted and that a fork of it is over,
// the answer to the call that deleted it, and what it used.
func (ch *chain) gone(t *testing.T, agentID string) {
	t.Helper()
	rows, err := ch.db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'
AND table_name NOT IN ('gw_agents', 'gw_fork_ended', 'api_agent_registry', 'api_receipts') AND table_name NOT LIKE 'api\_usage%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		left := map[string][]string{}
		for _, name := range tables {
			found, err := ch.db.Query(`SELECT t::text FROM `+name+` t WHERE t::text LIKE '%' || $1 || '%'`, agentID)
			if err != nil {
				t.Fatal(err)
			}
			for found.Next() {
				var row string
				if err := found.Scan(&row); err != nil {
					t.Fatal(err)
				}
				left[name] = append(left[name], row)
			}
			found.Close()
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("rows of a deleted agent: %v", left)
		}
	}
}
