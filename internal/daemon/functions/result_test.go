// SPDX-License-Identifier: AGPL-3.0-only

package functions

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/proctree"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

const sends = `export default async (req, agent) => { await agent.session("a").send("b", { id: "1" }); return new Response("c"); };`

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s after %s", what, patience)
		}
	}
}

func TestAResultIsRepeatedUntilItIsAnswered(t *testing.T) {
	s := newSandbox(t)
	away := true
	s.gw.finish = func(in *linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
		if away {
			return nil, status.Error(codes.Unavailable, "no connection")
		}
		return &linkv1.FinishInboxRunResponse{Deliveries: []*linkv1.InboxDelivery{{SessionId: "ses_1"}}}, nil
	}
	s.use(first, map[string]string{"inbox/github.ts": sends})
	s.Run(post("github", 1, ""))
	within(t, "end of a run whose result nobody takes", func() bool { return !s.Busy() })
	if len(s.Runs()) != 1 {
		t.Error("a run whose result was not answered is not listed")
	}
	if rec := s.record("github", 1); rec.Status != statusDone || rec.Runs[0].Messages[0].SessionID != "" {
		t.Errorf("record %v", rec)
	}
	s.gw.wait(t, "second try", func() bool { return len(s.gw.finished) >= 2 })
	s.gw.mu.Lock()
	away = false
	s.gw.mu.Unlock()
	within(t, "answer", func() bool { return len(s.Runs()) == 0 })
	for _, f := range s.gw.finished[1:] {
		if !proto.Equal(f, s.gw.finished[0]) {
			t.Errorf("the result changed from %v to %v", s.gw.finished[0], f)
		}
	}
	if rec := s.record("github", 1); rec.Status != statusDone || rec.Runs[0].Messages[0].SessionID != "ses_1" {
		t.Errorf("record %v", rec)
	}
}

func TestWhatTheGatewayDoesWithAResult(t *testing.T) {
	for name, tc := range map[string]struct {
		res  *linkv1.FinishInboxRunResponse
		err  error
		want string
	}{
		"a session that does not exist": {res: &linkv1.FinishInboxRunResponse{Error: "there is no session ses_1"}, want: "there is no session ses_1"},
		"a later run":                   {res: &linkv1.FinishInboxRunResponse{Stale: true}, want: "nothing of this run was used, because a later run took the event over"},
		"a refusal": {err: status.Error(codes.InvalidArgument, "messages: too many"),
			want: "Paddock did not take the result of this run: rpc error: code = InvalidArgument desc = messages: too many"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.gw.finish = func(*linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) { return tc.res, tc.err }
			s.one(sends, post("github", 1, ""))
			within(t, "end", func() bool { return len(s.Runs()) == 0 })
			if rec := s.record("github", 1); rec.Status != statusFailed || *rec.Runs[0].Error != tc.want || len(rec.Runs[0].Messages) != 0 {
				t.Errorf("record %s, %q, %v", rec.Status, *rec.Runs[0].Error, rec.Runs[0].Messages)
			}
			if len(s.gw.finished) != 1 {
				t.Errorf("reported %d times", len(s.gw.finished))
			}
		})
	}
}

func TestTheDaemonStopsBeforeTheAnswer(t *testing.T) {
	s := newSandbox(t)
	s.gw.finish = func(*linkv1.FinishInboxRunRequest) (*linkv1.FinishInboxRunResponse, error) {
		return nil, status.Error(codes.Unavailable, "no connection")
	}
	s.one(sends, post("github", 1, ""))
	s.restart(nil)
	s.gw.finish = nil
	if len(s.Runs()) != 0 {
		t.Errorf("runs %v", s.Runs())
	}
	s.use(first, map[string]string{"inbox/github.ts": sends})
	again := post("github", 1, "")
	again.Ref.Run = 2
	if res := s.run(again); len(res.GetMessages()) != 1 || res.GetMessages()[0].GetId() != "1" {
		t.Errorf("the run after it %v", res)
	}
	if rec := s.record("github", 1); len(rec.Runs) != 2 || rec.Status != statusDone {
		t.Errorf("record %v", rec)
	}
}

type watched struct {
	agentdir.Tree
	reading func(file string)
}

func (w watched) Read(file string) ([]byte, error) {
	w.reading(file)
	return w.Tree.Read(file)
}

// The supervisor ends the daemon with a TERM to its process group, and results are handed in until the harnesses are
// closed. Here this process is the daemon: the TERM comes while the first file is read, Close while the second is.
func TestTheDaemonIsStoppedWhileItBundlesAFunction(t *testing.T) {
	s := newSandbox(t)
	files := map[string]string{
		"inbox/github.ts": `import { text } from "../lib/text"; export default () => new Response(text);`,
		"lib/text.ts":     `export const text = "one";`,
	}
	tree, err := agentdir.Dir(s.export(first, files))
	if err != nil {
		t.Fatal(err)
	}
	daemon := s.Host
	reading := func(file string) {
		if file == "lib/text.ts" {
			go daemon.Close()
			<-daemon.ctx.Done()
			return
		}
		for _, pid := range proctree.Descendants(os.Getpid()) {
			if group, err := syscall.Getpgid(pid); err != nil || group != syscall.Getpgrp() {
				continue
			}
			for syscall.Kill(pid, syscall.SIGTERM); syscall.Kill(pid, 0) == nil && !zombie(pid); {
				time.Sleep(time.Millisecond)
			}
		}
	}
	daemon.mu.Lock()
	daemon.live = &version{commit: first, has: s.since(first), tree: func() (agentdir.Tree, error) { return watched{tree, reading}, nil },
		def: &linkv1.Definition{Inbox: map[string]string{"github": "inbox/github.ts"}}, entries: map[string]*entry{"github": {VersionEntry: &linkv1.VersionEntry{Name: "github"}}}}
	daemon.mu.Unlock()
	daemon.Run(post("github", 1, ""))
	within(t, "end of the run with the daemon", func() bool { return !daemon.Busy() })
	if len(s.gw.finished) != 0 || daemon.ctx.Err() == nil {
		t.Fatalf("results %v", s.gw.finished)
	}

	s.restart(nil)
	s.use(first, files)
	again := post("github", 1, "")
	again.Ref.Run = 2
	if res := s.run(again); string(res.GetResponse().GetBody()) != "one" || res.GetError() != nil || len(s.gw.finished) != 1 {
		t.Errorf("the next daemon: %v", s.gw.finished)
	}
}

func says(text string) map[string]string {
	return map[string]string{"inbox/github.ts": `export default () => new Response(` + strconv.Quote(text) + `);`}
}

func TestWhichVersionAnEventRunsOn(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Now())
	s.restart(c)

	s.Run(post("github", 1, ""))
	time.Sleep(50 * time.Millisecond)
	s.use(first, says("one"))
	if res := s.finished(post("github", 1, "").GetRef()); string(res.GetResponse().GetBody()) != "one" || res.GetCommit() != first {
		t.Errorf("an event that came before its version: %v", res)
	}

	s.Run(on(second, post("github", 2, "")))
	time.Sleep(50 * time.Millisecond)
	s.use(second, says("two"))
	if res := s.finished(post("github", 2, "").GetRef()); string(res.GetResponse().GetBody()) != "two" || res.GetCommit() != second {
		t.Errorf("an event that came before the next version: %v", res)
	}

	if res := s.run(on(first, post("github", 3, ""))); string(res.GetResponse().GetBody()) != "two" || res.GetCommit() != second {
		t.Errorf("an event of a version that was replaced: %v", res)
	}
	if rec := s.record("github", 3); rec.Runs[0].Commit != second[:7] {
		t.Errorf("record %v", rec.Runs[0])
	}

	if res := s.run(on(second, post("gone", 1, ""))); res.GetError().GetMessage() != "the version d133041 has no inbox entry gone" {
		t.Errorf("an entry that the version does not have: %v", res)
	}

	timers := c.Pending()
	s.Run(on(third, post("github", 4, "")))
	within(t, "event that waits", func() bool { return c.Pending() > timers })
	c.Advance(useLimit)
	if res := s.finished(post("github", 4, "").GetRef()); string(res.GetResponse().GetBody()) != "two" || res.GetCommit() != second {
		t.Errorf("an event of a version that never came: %v", res)
	}
}

func TestAnEventOfAVersionThatWasReplacedBeforeItWasUsed(t *testing.T) {
	s := newSandbox(t)
	s.restart(clock.NewFake(time.Now()))
	s.use(first, says("one"))
	s.since(replaced)

	s.Run(on(replaced, post("github", 1, "")))
	time.Sleep(50 * time.Millisecond)
	s.use(second, says("two"))
	if res := s.finished(post("github", 1, "").GetRef()); string(res.GetResponse().GetBody()) != "two" || res.GetCommit() != second {
		t.Errorf("an event that came before the version after its own: %v", res)
	}
	if res := s.run(on(replaced, post("github", 2, ""))); string(res.GetResponse().GetBody()) != "two" || res.GetCommit() != second {
		t.Errorf("an event that came after it: %v", res)
	}
}

func TestAnEventWithoutAnyVersion(t *testing.T) {
	s := newSandbox(t)
	c := clock.NewFake(time.Now())
	s.restart(c)
	s.Run(post("github", 1, ""))
	within(t, "event that waits", func() bool { return c.Pending() > 0 })
	c.Advance(useLimit)
	want := "the version 63ee660 was not in place in this sandbox after 30 seconds, so github did not run"
	if e := s.finished(post("github", 1, "").GetRef()).GetError().GetMessage(); e != want {
		t.Errorf("error %q, want %q", e, want)
	}
}

func TestARunFinishesOnTheVersionItStartedWith(t *testing.T) {
	s := newSandbox(t)
	s.use(first, map[string]string{"inbox/github.ts": `import { existsSync, writeFileSync } from "node:fs";
export default async () => {
  writeFileSync(process.env.HOME + "/begun", "");
  while (!existsSync(process.env.HOME + "/go")) await new Promise((r) => setTimeout(r, 5));
  throw new Error("one");
};`})
	s.Run(post("github", 1, ""))
	home := filepath.Join(s.root, "home")
	within(t, "run", func() bool { _, err := os.Stat(filepath.Join(home, "begun")); return err == nil })
	s.use(second, says("two"))
	if res := s.run(on(second, post("github", 2, ""))); string(res.GetResponse().GetBody()) != "two" {
		t.Errorf("the new version while the old one runs: %v", res)
	}
	if err := os.WriteFile(filepath.Join(home, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := s.finished(post("github", 1, "").GetRef()); res.GetCommit() != first || res.GetError().GetMessage() != "Error: one\n    at inbox/github.ts:5:9" {
		t.Errorf("the run that had begun: %v", res)
	}
}

func (s *sandbox) ahead() *process {
	s.t.Helper()
	var n *next
	within(s.t, "waiting process", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		n = s.next
		return n != nil
	})
	p, err := n.started()
	if err != nil {
		s.t.Fatal(err)
	}
	return p
}

func gone(t *testing.T, pid int) {
	t.Helper()
	within(t, "end of process "+strconv.Itoa(pid), func() bool { return syscall.Kill(pid, 0) != nil || zombie(pid) })
}

func TestTheWaitingProcess(t *testing.T) {
	s := newSandbox(t)
	files := map[string]string{"inbox/env.ts": `export default () => new Response([process.pid, process.env.FROM_CONFIG, process.env.STRIPE_KEY].join());`}
	config := func(value string) func(*linkv1.Version) {
		return func(v *linkv1.Version) { v.Definition.Config.Env = map[string]string{"FROM_CONFIG": value} }
	}
	run := func(commit string, number int64) (pid int, env string) {
		text := string(s.run(on(commit, post("env", number, ""))).GetResponse().GetBody())
		first, rest, _ := strings.Cut(text, ",")
		pid, _ = strconv.Atoi(first)
		return pid, rest
	}
	s.use(first, files, config("one"))
	waiting := s.ahead().cmd.Process.Pid
	if pid, env := run(first, 1); pid != waiting || env != "one," {
		t.Errorf("process %d with %q ran, want %d", pid, env, waiting)
	}
	gone(t, waiting)

	waiting = s.ahead().cmd.Process.Pid
	s.use(second, files, config("two"))
	if pid, env := run(second, 2); pid == waiting || env != "two," {
		t.Errorf("after the config changed, process %d with %q ran", pid, env)
	}
	gone(t, waiting)

	waiting = s.ahead().cmd.Process.Pid
	if err := os.WriteFile(filepath.Join(s.root, "secrets.json"), []byte(`{"secrets":[{"name":"STRIPE_KEY","value":"sk"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if pid, env := run(second, 3); pid == waiting || env != "two,sk" {
		t.Errorf("after a secret was set, process %d with %q ran", pid, env)
	}

	waiting = s.ahead().cmd.Process.Pid
	syscall.Kill(waiting, syscall.SIGKILL)
	if pid, env := run(second, 4); pid == waiting || env != "two,sk" {
		t.Errorf("after the waiting process was killed, process %d with %q ran", pid, env)
	}

	waiting = s.ahead().cmd.Process.Pid
	s.Close()
	if syscall.Kill(waiting, 0) == nil {
		t.Errorf("Close leaves process %d, which waits for a task", waiting)
	}
}

func TestNoFunctionsNoProcess(t *testing.T) {
	s := newSandbox(t)
	s.use(first, says("one"))
	waiting := s.ahead().cmd.Process.Pid
	s.use(second, nil)
	s.settle(second)
	within(t, "end of the waiting process", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.next == nil
	})
	gone(t, waiting)
}

func TestASandboxWithoutTheRightNode(t *testing.T) {
	s := newSandbox(t, "PATH=/nowhere")
	if e := s.one(sends, post("github", 1, "")).GetError().GetMessage(); e != "inbox functions need Node 22.14 or newer, and there is no node on the PATH of this sandbox. Install it, or put it on the PATH" {
		t.Errorf("without node: %s", e)
	}

	s = newSandbox(t)
	old := filepath.Join(s.root, "old.mjs")
	if err := os.WriteFile(old, []byte(`import m from "node:module"; delete m.setSourceMapsSupport; m.syncBuiltinESMExports();`), 0o644); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s.start("NODE_OPTIONS=--import=" + old)
	if e := s.one(sends, post("github", 1, "")).GetError().GetMessage(); !strings.HasPrefix(e, "inbox functions need Node 22.14 or newer, and node is v") {
		t.Errorf("with an old node: %s", e)
	}

	s = newSandbox(t, "NODE_OPTIONS=--nonsense")
	if e := s.one(sends, post("github", 1, "")).GetError().GetMessage(); !strings.HasPrefix(e, "node ended before it took the function (exit code 9): ") || !strings.Contains(e, "--nonsense is not allowed in NODE_OPTIONS") {
		t.Errorf("with a node that does not start: %s", e)
	}
}
