// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"

	"go.paddockai.dev/paddock"
)

func TestSelfChangesTurnedOff(t *testing.T) {
	t.Parallel()
	const (
		nothingChanged = "\nNothing changed. What was running keeps running."
		off            = "Rejected: the developer has turned off self-changes for this agent." + nothingChanged
		notMain        = "Rejected: edition-2 is not main, and Paddock runs only main. Merge it into main; it needs no push of its own." + nothingChanged
	)
	ch := startChain(t)
	first, third := edition(1, "", ""), edition(3, "", "")
	ch.publish(t, "editions", "", first)
	a := ch.cutAgent(t)
	turn := func(on bool) {
		t.Helper()
		if ag, err := a.c.Agent(a.id).Update(context.Background(), paddock.UpdateAgentRequest{SelfEdit: paddock.Set(on)}); err != nil || ag.SelfEdit != on {
			t.Fatalf("self-changes %v: %+v %v", on, ag, err)
		}
	}
	fresh := func() string {
		t.Helper()
		_, r := a.ask(nil, "hello")
		return r.SessionID
	}

	edit, commit, _ := strings.Cut(commitScript("Edition 2", edition(2, "", "")), "git add")
	r := a.send(nil, "run: "+edit+"touch ~/ready; while [ ! -e ~/start ]; do sleep 0.01; done\ngit add"+commit)
	running := r.SessionID
	a.until("the agent is about to commit", a.exists(a.home("ready")))
	turn(false)
	a.touch(a.home("start"))
	if out := a.reply(r); out != off {
		t.Errorf("git commit prints:\n%s\nwant:\n%s", out, off)
	}

	for _, try := range []struct {
		command string
		told    []string
	}{
		{"git push", []string{off}},
		{"git push --force origin main", []string{off}},
		{"git push origin main:edition-2", []string{notMain}},
		{"git tag edition-2; git push origin edition-2", []string{notMain}},
		{"git push origin :main", []string{"Rejected: main cannot be deleted, because Paddock runs it." + nothingChanged}},
		{"rm -r .git/hooks; git commit -q --allow-empty -m Again; git push", []string{off}},
		{"rm -r $daemon/hooks; git push", []string{"error: cannot find hook 'proc-receive'", off}},
		{"git update-ref refs/namespaces/live/refs/heads/main HEAD", []string{""}},
		{"git push --force $daemon/*.git main", []string{""}},
		{"cp AGENTS.md $daemon/live/*/", []string{""}},
	} {
		out, _ := a.ask(&running, "run: cd ~/.paddock; daemon="+a.state("agent")+"; "+try.command)
		var told []string
		for line := range strings.Lines(out) {
			if text, ok := strings.CutPrefix(line, "remote: "); ok {
				told = append(told, strings.TrimSpace(text))
			}
		}
		if !slices.Contains(try.told, strings.Join(told, "\n")) {
			t.Errorf("%s prints:\n%s\nwant from paddock:\n%s", try.command, out, strings.Join(try.told, "\nor\n"))
		}
	}
	a.runs(1, first, running, fresh())

	a.strike(&running, syscall.SIGKILL)
	a.wait("the crash of all that runs in the sandbox", is("session.turn.ended", "interrupted", "daemon_crash"))
	a.wait("the turn goes on", is("session.turn.ended", "completed"))
	last := fresh()
	a.runs(1, first, running, last)
	if n := a.count(is("agent.commit.rejected", `"the developer has turned off self-changes for this agent."`)); n != 2 {
		t.Errorf("the log names %d refused commits, want 2", n)
	}

	knows := func(sentence, status string, sessions ...string) {
		t.Helper()
		for _, s := range sessions {
			if out, _ := a.ask(&s, "run: grep -oF '"+sentence+"' ~/.paddock/sessions/$PADDOCK_SESSION_ID/CLAUDE.md"); out != sentence {
				t.Errorf("a session does not read %q: %s", sentence, out)
			}
		}
		a.until("status/agent.json says "+status, func() bool {
			b, err := os.ReadFile(a.home(".paddock/status/agent.json"))
			if err != nil {
				t.Fatal(err)
			}
			return strings.Contains(string(b), status)
		})
	}
	knows("The developer has turned off self-changes: commits there are refused, and what differs from `origin/main` has no effect.", `"selfEdit": false`, running, last)

	turn(true)
	out, _ := a.commit(&running, "Edition 3", third)
	live := a.printed("Edition 3", out, a.changed()...)
	a.runs(3, third, running, last)
	knows("When someone tells you how to work from now on, or you need a tool you do not have, edit it and commit in the same turn: a reply alone changes only this conversation.", `"selfEdit": true`, running, last)
	commits := a.commits(2)
	for _, r := range a.repositories() {
		for _, ref := range r.refs {
			if got := a.git(r.dir, "rev-parse", ref); got != live {
				t.Errorf("%s in %s is %s, live is %s", ref, r.dir, got, live)
			}
		}
	}
	a.clean(commits)
}
