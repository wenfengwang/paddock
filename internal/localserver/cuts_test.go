// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/linkcut"
)

const outage = 500 * time.Millisecond // the first two tries to connect again fail

type cutAgent struct {
	*flowAgent
	ch    *chain
	posts sync.WaitGroup
}

// A cut happens while the agent is held at a place; resume lets it go on from there.
type cut struct {
	name string
	make func(a *cutAgent, resume func())
	// harness says whether the harness lives through it, and with it the command it runs.
	harness bool
	// asleep says that the sandbox sleeps after it, and with it what nothing outside waits for: an open turn, and a
	// commit that the gateway has not seen.
	asleep bool
	// before is what the agent waits for before it goes to the place.
	before func()
}

var (
	kill = cut{name: "paddockd is killed", make: func(a *cutAgent, resume func()) {
		pid := a.daemon()
		a.signal(pid, syscall.SIGKILL)
		a.until("the killed paddockd is gone", func() bool { return a.daemon() != pid })
		resume()
	}}
	unlink = cut{name: "the link is gone", harness: true, make: func(a *cutAgent, resume func()) {
		a.ch.link.Cut(a.id, outage)
		resume()
	}}
	redial = cut{name: "paddockd dials anew", harness: true, make: func(a *cutAgent, resume func()) {
		a.signal(a.daemon(), syscall.SIGCONT)
		resume()
	}}
	sleep = cut{name: "the sandbox is put to sleep", asleep: true, make: func(a *cutAgent, resume func()) {
		a.until("the runtime is asked to put the sandbox to sleep", func() bool {
			// This is what the runtime's Sleep writes, which only the services of the process can call.
			asked, err := a.ch.db.Exec(`UPDATE runtime_sandboxes SET due_at = now(),
				record = record - '{wake,failures}'::text[] || jsonb_build_object('stopping', true, 'at', now())
				WHERE agent_id = $1 AND record ? 'awake' AND NOT record ?| '{stopping,op}'`, a.id)
			if err != nil {
				a.t.Fatal(err)
			}
			n, _ := asked.RowsAffected()
			if n == 0 { // it is not awake yet
				resume()
			}
			return n > 0
		})
		a.wait("the sandbox sleeps", is("agent.sandbox.slept"))
		resume()
	}}
	nothing = cut{name: "nothing is cut", harness: true, make: func(_ *cutAgent, resume func()) { resume() }}
)

// edition is a definition that says its number everywhere. Its function runs module when it is loaded and
// handler for an event, after it wrote the event's number to ~/done.
func edition(n int, module, handler string) map[string]string {
	return map[string]string{
		"paddock.yaml": fmt.Sprintf(`name: editions
harness: claude-code
instructions: AGENTS.md
config:
  model: claude-sonnet-5-5
  env:
    EDITION: "%d"
inbox:
  work: inbox/work.ts
`, n),
		"AGENTS.md": fmt.Sprintf("Edition %d.\n", n),
		"inbox/work.ts": `import { appendFileSync } from "node:fs";
import { homedir } from "node:os";
` + module + `
export default async (req, agent) => {
  const { n } = await req.json();
  appendFileSync(homedir() + "/done", n + "\n");
  ` + handler + `
  await agent.session("work").send("Do " + n + ".");
  return Response.json({ n, edition: ` + strconv.Itoa(n) + ` });
};
`,
	}
}

// cutAgent is an agent whose sandbox does not sleep by itself, so that what a test waits for can happen on a slow
// machine too.
func (ch *chain) cutAgent(t *testing.T) *cutAgent {
	t.Helper()
	a := &cutAgent{flowAgent: ch.create(t, "editions@1"), ch: ch}
	a.idleSleep(paddock.Set[int64](0))
	return a
}

func (a *cutAgent) idleSleep(seconds paddock.Field[int64]) {
	a.t.Helper()
	if _, err := a.c.Agent(a.id).Update(context.Background(), paddock.UpdateAgentRequest{IdleSleepSeconds: seconds}); err != nil {
		a.t.Fatal(err)
	}
}

func (a *cutAgent) sleeps() {
	a.t.Helper()
	a.idleSleep(paddock.Null[int64]())
	a.flowAgent.sleeps()
	a.idleSleep(paddock.Set[int64](0))
}

// at brings the agent to a place, and answers what lets it go on from there.
func (a *cutAgent) at(p linkcut.Place, c cut, begin func()) (resume func()) {
	a.t.Helper()
	if c.before != nil {
		c.before()
	}
	switch {
	case p.File != "":
		pid := a.daemon()
		a.signal(pid, syscall.SIGSTOP)
		begin()
		a.until(p.Name, a.exists(filepath.Join(a.root, p.File)))
		return func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	case p.Waits != "":
		begin()
		a.until(p.Name, a.exists(a.home("here")))
		return func() { a.touch(a.home("on")) }
	}
	held := a.ch.link.Hold(a.id, p.Held)
	begin()
	select {
	case <-held.Fired():
	case <-time.After(time.Minute):
		a.t.Fatalf("not seen: %s", p.Name)
	}
	return held.Release
}

func (a *cutAgent) waits(p linkcut.Place, part linkcut.Part) string {
	if p.Waits != part {
		return ""
	}
	return linkcut.Wait(a.home("here"), a.home("on"))
}

func TestACutAtEveryStep(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	ch.publish(t, "editions", "", edition(1, "", ""))
	cuts := []cut{kill, unlink, redial, sleep}
	for _, c := range cuts {
		for _, s := range steps() {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				s.cut(ch.cutAgent(t), s.at, c)
			})
		}
	}
	for _, c := range cuts { // these take longest, and what comes last here runs first
		for part := range slices.Chunk(trialSteps(), 3) {
			t.Run("a trial/"+c.name, func(t *testing.T) {
				t.Parallel()
				ch.cutAgent(t).cutTrials(c, part...)
			})
		}
	}
}

func TestTheServerStopsAndStartsAtEveryStep(t *testing.T) { // not parallel: it wakes an agent for every step at once
	ch := startChain(t)
	ch.publish(t, "editions", "", edition(1, "", ""))
	order := []linkcut.Part{"", linkcut.Handler, linkcut.Module} // a function may not wait for long, least of all when it loads
	there := make([]sync.WaitGroup, len(order))
	var agents sync.WaitGroup
	back := make(chan struct{})
	all := steps()
	for _, s := range trialSteps() {
		all = append(all, step{"a trial/" + s.at.Name, s.at, func(a *cutAgent, _ linkcut.Place, c cut) { a.cutTrials(c, s) }})
	}
	for _, s := range all {
		turn := slices.Index(order, s.at.Waits)
		there[turn].Add(1)
		arrived := sync.OnceFunc(there[turn].Done)
		c := cut{asleep: true, before: func() {
			for i := range turn {
				there[i].Wait()
			}
		}, make: func(a *cutAgent, resume func()) {
			if s.at.Asleep { // the server's stop waits for a sandbox that wakes
				resume()
			}
			a.posts.Wait()
			arrived()
			<-back
			resume()
		}}
		agents.Go(func() {
			defer arrived()
			t.Run(s.name, func(t *testing.T) { s.cut(ch.cutAgent(t), s.at, c) })
		})
	}
	defer agents.Wait()
	defer close(back)
	for i := range there {
		there[i].Wait()
	}
	ch.stop()
	ch.start()
}

type step struct {
	name string
	at   linkcut.Place
	cut  func(*cutAgent, linkcut.Place, cut)
}

func steps() []step {
	var all []step
	for _, p := range linkcut.Commit {
		all = append(all, step{"a commit/" + p.Name, p, (*cutAgent).cutCommit})
	}
	for _, p := range linkcut.Event {
		all = append(all, step{"an event/" + p.Name, p, (*cutAgent).cutEvent})
	}
	return all
}

func (a *cutAgent) cutCommit(p linkcut.Place, c cut) {
	_, first := a.ask(nil, "hello")
	files := edition(2, a.waits(p, linkcut.Module), "")
	script, commit, _ := strings.Cut(commitScript("Edition 2", files), "git add")
	second := a.send(nil, "run: "+script+"touch ~/ready; while [ ! -e ~/start ]; do sleep 0.01; done\ngit add"+commit+" >~/printed 2>&1")
	a.wait("the message is accepted", is("message.accepted", second.MessageID))
	a.until("the agent is about to commit", a.exists(a.home("ready")))

	c.make(a, a.at(p, c, func() { a.touch(a.home("start")) }))
	if c.asleep {
		a.ask(&first.SessionID, "hello again")
	}
	a.saw("the commit goes live by itself", is("agent.commit.accepted", `"message":"Edition 2"`))
	a.runs(2, files, first.SessionID, second.SessionID)
	a.printedAtTheCut(c)

	files = edition(3, "", "")
	out, _ := a.commit(&first.SessionID, "Edition 3", files)
	a.printed("Edition 3", out, a.changed()...)
	a.runs(3, files, first.SessionID, second.SessionID)
	got, _ := a.ask(&first.SessionID, "run: cd ~/.paddock; for i in $(seq 100); do [ $(git rev-parse origin/main) = "+a.live()+" ] && break; sleep 0.1; done; git status --porcelain --branch")
	if got != "## main...origin/main" {
		a.t.Errorf("the working copy is not at the live version:\n%s", got)
	}
	a.whole(3)
}

// changed are the lines of a commit that makes one edition another.
func (a *cutAgent) changed() []string {
	return []string{"  inbox work: " + *a.entries()["work"].URL + " (only this machine can reach it)",
		"  AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended", "  env EDITION: every conversation has it from its next turn"}
}

func (a *cutAgent) cutEvent(p linkcut.Place, c cut) {
	entry := a.entries()["work"]
	post := func(n int) {
		a.posts.Go(func() {
			switch status, _, answer := request(a.t, "POST", *entry.URL, "", fmt.Sprintf(`{"n":%d}`, n)); {
			case status != 200:
				a.t.Errorf("the sender of %d is answered %d %s", n, status, answer)
			case answer != "" && !strings.HasPrefix(answer, fmt.Sprintf(`{"n":%d,`, n)):
				a.t.Errorf("the sender of %d is answered %s", n, answer)
			}
		})
	}
	post(1)
	a.saw("the first event is done", new(told).ends(doing(1)))
	commits := 1
	if p.Waits != "" {
		commits++
		a.commit(nil, "Edition 2", edition(2, "", a.waits(p, linkcut.Handler)))
	}
	if p.Asleep {
		a.sleeps()
	}

	resume := a.at(p, c, func() { post(2) })
	post(3)
	c.make(a, resume)
	a.saw("the message of the event is taken", new(told).taken(doing(2)))
	a.saw("the message of the event behind it is taken", new(told).taken(doing(3)))
	if !c.asleep {
		a.saw("the event is done", new(told).ends(doing(2)))
		a.saw("the event behind it is done", new(told).ends(doing(3)))
	}
	post(4)
	for _, n := range []int{2, 3, 4} {
		a.saw(fmt.Sprintf("event %d is done", n), new(told).ends(doing(n)))
	}
	a.posts.Wait()
	a.whole(commits)

	page, err := a.c.Agent(a.id).Inbox.EventsPage(context.Background(), "work", paddock.InboxEventListOptions{})
	if err != nil {
		a.t.Fatal(err)
	}
	done, err := os.ReadFile(a.home("done"))
	if err != nil {
		a.t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		number := fmt.Sprintf(`"number":%d`, n)
		received, handled, failed := a.count(is("agent.inbox.received", number)), a.count(is("agent.inbox.handled", number)), a.count(is("agent.inbox.failed", number))
		if received != 1 || handled != 1 || failed != 0 {
			a.t.Errorf("event %d was received %d times, handled %d times, and failed %d times", n, received, handled, failed)
		}
		a.once(doing(n), fmt.Sprintf("[inbox work, event %06d: ~/.paddock/status/inbox/work/%06[1]d.json]\n%s", n, doing(n)))
		if !slices.Contains(strings.Fields(string(done)), strconv.Itoa(n)) {
			a.t.Errorf("event %d: the function wrote no line, only %q", n, done)
		}
		if i := len(page.Data) - n; i < 0 || page.Data[i].Number != int64(n) || page.Data[i].Status != "done" {
			a.t.Errorf("event %d of the list is not done: %+v", n, page.Data)
		}
		var record struct{ Status string }
		if b, err := os.ReadFile(a.home(fmt.Sprintf(".paddock/status/inbox/work/%06d.json", n))); err != nil || json.Unmarshal(b, &record) != nil || record.Status != "done" {
			a.t.Errorf("the record of event %d: %v %s", n, err, b)
		}
	}
}

func doing(n int) string { return fmt.Sprintf("Do %d.", n) }

// once checks that the message with this text was queued once, taken once, and answered once, unless a cut
// interrupted the turn that took it.
func (a *cutAgent) once(text, whole string) {
	a.t.Helper()
	var m told
	a.count(m.ends(text))
	answers := a.count(func(e paddock.Event) bool { return said(a.t, e) == "echo: "+whole })
	if m.queued != 1 || m.accepted != 1 || answers != 1 && (answers != 0 || !m.interrupted) {
		a.t.Errorf("the message %q was answered %d times: %+v", text, answers, m)
	}
}

// told follows the message with a text through the log, and not the notice of an interrupted turn, which quotes it.
type told struct {
	queued, accepted int
	message, turn    string
	interrupted      bool
}

// taken matches when the harness has the message.
func (m *told) taken(text string) func(paddock.Event) bool {
	ends := m.ends(text)
	return func(e paddock.Event) bool {
		ends(e)
		return m.accepted > 0
	}
}

// ends matches the end of the turn that took the message, or, when a cut interrupted that turn, of the one that
// continues it.
func (m *told) ends(text string) func(paddock.Event) bool {
	return func(e paddock.Event) bool {
		switch {
		case is("message.queued", `"reason":"interrupted"`)(e):
		case is("message.queued", text+`"`)(e):
			m.queued++
			_, id, _ := strings.Cut(string(e.Data), `"id":"`)
			m.message, _, _ = strings.Cut(id, `"`)
		case m.message != "" && is("message.accepted", m.message)(e):
			m.accepted++
			m.turn = *e.TurnID
		case m.turn != "" && is("session.turn.started", `"continues":"`+m.turn+`"`)(e):
			m.turn = *e.TurnID
		case m.turn != "" && is("session.turn.ended")(e) && *e.TurnID == m.turn:
			interrupted := is("session.turn.ended", `"outcome":"interrupted"`)(e)
			m.interrupted = m.interrupted || interrupted
			return !interrupted
		}
		return false
	}
}

func (a *cutAgent) count(match func(paddock.Event) bool) int {
	n := 0
	for _, e := range a.seen {
		if match(e) {
			n++
		}
	}
	return n
}

func (a *cutAgent) live() string {
	a.t.Helper()
	ag, err := a.c.Agent(a.id).Get(context.Background())
	if err != nil {
		a.t.Fatal(err)
	}
	return ag.Commit
}

// printedAtTheCut checks that what git commit said is what happened.
func (a *cutAgent) printedAtTheCut(c cut) {
	a.t.Helper()
	b, err := os.ReadFile(a.home("printed"))
	if err != nil {
		a.t.Fatal(err)
	}
	switch out := string(b); {
	case strings.HasPrefix(out, "Live: "+a.live()[:7]+"\n"):
	case out == "Not live yet: cannot reach Paddock. It will be pushed again when the connection is back.\n":
	case out == "" && !c.harness:
	default:
		a.t.Errorf("git commit printed:\n%s", out)
	}
}

// runs checks that the live version is one edition as a whole: for the API, for sessions and for the entry. It reads
// the function's answer from the event's record, because a busy machine does not make the 2 seconds a sender waits.
func (a *cutAgent) runs(n int, files map[string]string, sessions ...string) {
	a.t.Helper()
	a.reads(n, files, sessions...)
	entry, live := a.entries()["work"], a.live()
	a.catchUp()
	request(a.t, "POST", *entry.URL, "", fmt.Sprintf(`{"n":%d}`, n))
	var event struct{ Number int }
	if err := json.Unmarshal(a.wait("the function is done", is("agent.inbox.handled")).Data, &event); err != nil {
		a.t.Fatal(err)
	}
	var record struct {
		Status string
		Runs   []struct {
			Response struct{ Body json.RawMessage }
		}
	}
	a.until("the event's record is done", func() bool {
		b, err := os.ReadFile(a.home(fmt.Sprintf(".paddock/status/inbox/work/%06d.json", event.Number)))
		return err == nil && json.Unmarshal(b, &record) == nil && record.Status == "done"
	})
	var got bytes.Buffer
	if err := json.Compact(&got, record.Runs[len(record.Runs)-1].Response.Body); err != nil {
		a.t.Fatal(err)
	}
	if want := fmt.Sprintf(`{"n":%d,"edition":%d}`, n, n); got.String() != want || entry.Commit != live {
		a.t.Errorf("the entry of %s answers %s, want %s of %s", entry.Commit, got.String(), want, live)
	}
}

func (a *cutAgent) reads(n int, files map[string]string, sessions ...string) {
	a.t.Helper()
	agent := a.c.Agent(a.id)
	for name, want := range files {
		if got, err := agent.Definition.Read(context.Background(), name); err != nil || string(got) != want {
			a.t.Errorf("the live %s is %q %v", name, got, err)
		}
	}
	want := fmt.Sprintf("%d\nEdition %d.", n, n)
	for _, s := range sessions {
		a.until("the turn of before is over", func() bool {
			session, err := a.c.Session(s).Get(context.Background())
			if err != nil {
				a.t.Fatal(err)
			}
			return !session.Summary.Running && session.Summary.Queued == 0
		})
		got, _ := a.ask(&s, "run: echo $EDITION; grep ^Edition ~/.paddock/sessions/$PADDOCK_SESSION_ID/CLAUDE.md")
		if got != want {
			a.t.Errorf("a session runs on:\n%s\nwant:\n%s", got, want)
		}
	}
}

func (a *cutAgent) git(repository string, args ...string) string {
	a.t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir=" + repository}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		a.t.Errorf("git %s: %v\n%s%s", strings.Join(args, " "), err, out, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// whole checks that n commits were accepted, each on top of the one before it, that every repository has them and
// nothing else, and that nothing is left behind.
func (a *cutAgent) whole(n int) {
	a.t.Helper()
	commits := a.commits(n)
	for _, r := range a.repositories() {
		for _, ref := range r.refs {
			if got := strings.Fields(a.git(r.dir, "log", "--format=%H", ref)); !reflect.DeepEqual(got, commits) {
				a.t.Errorf("git log %s in %s: %v, the commits are %v", ref, r.dir, got, commits)
			}
		}
	}
	a.clean(commits)
}

// commits waits until the sandbox sleeps, and answers the n commits that were accepted, newest first.
func (a *cutAgent) commits(n int) []string {
	a.t.Helper()
	a.noFunctionLeft()
	a.sleeps()
	var commits []string
	for c, err := range a.c.Agent(a.id).Commits.List(context.Background(), paddock.ListOptions{}) {
		if err != nil {
			a.t.Fatal(err)
		}
		if live := string(c.Status) == "live"; live != (len(commits) == 0) {
			a.t.Errorf("the commit %d of the list, %q, is %s", len(commits), c.Message, c.Status)
		}
		commits = append(commits, c.ID)
	}
	var accepted []string
	for _, e := range a.seen {
		if is("agent.commit.accepted")(e) {
			_, id, _ := strings.Cut(string(e.Data), `"commit":"`)
			accepted = slices.Insert(accepted, 0, id[:40])
		}
	}
	if told := a.count(is("message.queued", `"reason":"change_not_live"`)); told != 0 {
		a.t.Errorf("the agent was told %d times that a commit is not live", told)
	}
	if len(commits) != n || !reflect.DeepEqual(accepted, commits) {
		a.t.Errorf("the log accepted %v, the commits are %v, want %d", accepted, commits, n)
	}
	return commits
}

type repository struct {
	dir  string
	refs []string
}

func (a *cutAgent) repositories() []repository {
	return []repository{{a.home(".paddock/.git"), []string{"HEAD", "main", "origin/main", "refs/namespaces/live/refs/heads/main"}}, {a.state("agent/" + a.id + ".git"), nil}}
}

// clean checks that the repositories are sound, and that no lock, no export that no version uses, and no process is
// left.
func (a *cutAgent) clean(commits []string) {
	a.t.Helper()
	var left []string
	for _, r := range a.repositories() {
		a.git(r.dir, "fsck", "--strict", "--no-dangling", "--no-progress")
		if err := filepath.WalkDir(r.dir, func(name string, _ fs.DirEntry, err error) error {
			if strings.HasSuffix(name, ".lock") {
				left = append(left, name)
			}
			return err
		}); err != nil {
			a.t.Error(err)
		}
	}
	kept := map[string]bool{"hooks": true, "live": true, "setup.json": true, a.id + ".git": true}
	for _, c := range commits[:min(2, len(commits))] {
		kept[c] = true
	}
	for _, dir := range []string{a.state("agent"), a.state("agent/live")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			a.t.Error(err)
		}
		for _, e := range entries {
			if !kept[e.Name()] {
				left = append(left, filepath.Join(dir, e.Name()))
			}
		}
	}
	for pid, command := range a.processes() {
		left = append(left, fmt.Sprintf("%d %s", pid, command))
	}
	if len(left) > 0 {
		a.t.Errorf("left behind:\n%s", strings.Join(left, "\n"))
	}
}

func (a *cutAgent) processes() map[int]string {
	a.t.Helper()
	names, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		a.t.Fatal(err)
	}
	found := map[int]string{}
	for _, name := range names {
		if b, _ := os.ReadFile(name); bytes.Contains(b, []byte(a.root)) {
			pid, _ := strconv.Atoi(strings.Split(name, "/")[2])
			found[pid] = string(bytes.ReplaceAll(b, []byte{0}, []byte(" ")))
		}
	}
	return found
}

// noFunctionLeft waits until no function runs but the one paddockd keeps ready, which has to be before the
// sandbox sleeps: sleep would hide what is left. A run may take 60 seconds.
func (a *cutAgent) noFunctionLeft() {
	a.t.Helper()
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var functions []string
		for _, command := range a.processes() {
			if strings.Contains(command, "/functions/runner.mjs") {
				functions = append(functions, command)
			}
		}
		if len(functions) <= 1 {
			return
		}
		if time.Now().After(deadline) {
			a.t.Errorf("functions are left behind:\n%s", strings.Join(functions, "\n"))
			return
		}
	}
}
