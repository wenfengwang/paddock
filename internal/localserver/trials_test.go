// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wenfengwang/paddock/internal/linkcut"
)

// trials is an agent that commits versions that start and versions that do not in one session, while a person asks it
// something in another.
type trials struct {
	*cutAgent
	session   string
	committer string
	edition   int // the last one that started
	asked     int
	commits   int
}

type trialStep struct {
	at  linkcut.Place
	cut func(*trials, linkcut.Place, cut)
}

func trialSteps() []trialStep {
	var all []trialStep
	for _, p := range linkcut.Trial {
		all = append(all, trialStep{p, (*trials).fails})
	}
	for _, p := range linkcut.Proof {
		all = append(all, trialStep{p, (*trials).starts})
	}
	return all
}

func (a *cutAgent) cutTrials(c cut, steps ...trialStep) {
	_, first := a.ask(nil, "hello")
	_, second := a.ask(nil, "hello, I will change you")
	tr := &trials{cutAgent: a, session: first.SessionID, committer: second.SessionID, edition: 1, commits: 1}
	for _, s := range steps {
		a.t.Log(s.at.Name)
		s.cut(tr, s.at, c)
	}
	tr.good()
	tr.runs(tr.edition, edition(tr.edition, "", ""), tr.session)
	tr.whole(tr.commits)
	if _, err := os.Stat(tr.home(".paddock/sessions/.trial")); !errors.Is(err, os.ErrNotExist) {
		a.t.Errorf("the home of a trial is left: %v", err)
	}
}

// fails commits a version that does not start, and makes the cut at a place of its trial.
func (tr *trials) fails(p linkcut.Place, c cut) {
	tr.t.Helper()
	good := tr.good()
	files := edition(tr.edition+1, "", "")
	files["paddock.yaml"] = strings.Replace(files["paddock.yaml"], "claude-sonnet-5-5", "claude-does-not-start", 1)
	kept, logged := len(tr.kept()), len(tr.logged())
	bad := tr.asks(p, c, "Use another model", files)

	tr.saw("the version is rolled back", is("agent.commit.rolled_back", `"from":"`+bad+`"`, `"to":"`+good+`"`))
	tr.commits++
	if n := tr.count(is("agent.commit.rolled_back", `"from":"`+bad+`"`)); n != 1 {
		tr.t.Errorf("%.7s was rolled back %d times", bad, n)
	}
	if live := tr.good(); live == good || live == bad {
		tr.t.Errorf("%.7s is live after %.7s was rolled back to %.7s", live, bad, good)
	}
	tr.reads(tr.edition, edition(tr.edition, "", ""), tr.session)

	var attempts []int64
	for _, e := range tr.seen {
		var failed struct {
			Commit  string
			Attempt int64
		}
		if is("agent.commit.start_failed")(e) && json.Unmarshal(e.Data, &failed) == nil && failed.Commit == bad {
			attempts = append(attempts, failed.Attempt)
		}
	}
	if n := len(attempts); n == 0 || attempts[n-1] != 4 || c.harness && !slices.Equal(attempts, []int64{1, 2, 3, 4}) {
		tr.t.Errorf("the attempts are %v", attempts)
	}

	notice := is("message.queued", `"version_start_failed"`, "[Your change "+bad[:7]+" ")
	if e := tr.saw("the agent is told", notice); *e.SessionID != tr.committer || tr.count(notice) != 1 {
		tr.t.Errorf("%d notices, the first one to %s", tr.count(notice), *e.SessionID)
	} else {
		var data struct{ Message json.RawMessage }
		if err := json.Unmarshal(e.Data, &data); err != nil {
			tr.t.Fatal(err)
		}
		tr.saw("the notice is read", is("message.accepted", tr.decode(data.Message).ID))
	}
	conversation, accepted := slices.Compact(tr.kept()[kept:]), tr.logged()[logged:]
	if !slices.Equal(conversation, accepted) {
		tr.t.Errorf("the conversation has\n%q\nand the log accepted\n%q", conversation, accepted)
	}
}

// starts commits a version that starts, and makes the cut at a place of its proof. The next version, which does not
// start, goes back to this one.
func (tr *trials) starts(p linkcut.Place, c cut) {
	tr.t.Helper()
	tr.good()
	tr.edition++
	files := edition(tr.edition, "", "")
	live := tr.asks(p, c, fmt.Sprintf("Edition %d", tr.edition), files)
	if good := tr.good(); good != live {
		tr.t.Errorf("%.7s is live, %.7s started", good, live)
	}
	tr.reads(tr.edition, files, tr.session)
	tr.fails(linkcut.Trial[0], nothing)
}

// asks commits a version, sends a message once its trial is at the place, makes the cut, and sends the next message when
// the first is taken.
func (tr *trials) asks(p linkcut.Place, c cut, message string, files map[string]string) (commit string) {
	tr.t.Helper()
	tr.asked++
	text, next := fmt.Sprintf("Is anybody there, %d?", tr.asked), fmt.Sprintf("And now, %d?", tr.asked)
	message = fmt.Sprintf("%s, %d", message, tr.asked)
	resume := tr.at(p, c, func() { tr.send(&tr.committer, "run: "+commitScript(message, files)) })
	tr.commits++
	tr.send(&tr.session, text)
	c.make(tr.cutAgent, resume)
	tr.saw("the message is taken", new(told).taken(text))
	if !c.asleep {
		tr.saw("the message is answered", new(told).ends(text))
	}
	tr.send(&tr.session, next)
	tr.saw("the next message is answered", new(told).ends(next))
	tr.once(text, text)
	tr.once(next, next)
	var data struct{ Commit string }
	if err := json.Unmarshal(tr.saw("the version is live", is("agent.commit.accepted", `"message":"`+message+`"`)).Data, &data); err != nil {
		tr.t.Fatal(err)
	}
	return data.Commit
}

// good waits until the live version is proven, and the working copy is at it.
func (tr *trials) good() string {
	tr.t.Helper()
	live := tr.live()
	tr.until("the live version is proven", func() bool {
		var status struct{ LastGood string }
		b, err := os.ReadFile(tr.home(".paddock/status/agent.json"))
		return err == nil && json.Unmarshal(b, &status) == nil && status.LastGood == live[:7] && tr.git(tr.home(".paddock/.git"), "rev-parse", "main") == live
	})
	return live
}

func (tr *trials) conversation() string {
	tr.t.Helper()
	files, err := filepath.Glob(tr.home(".paddock/sessions/" + tr.session + "/projects/*/*.jsonl"))
	if err != nil || len(files) != 1 {
		tr.t.Fatalf("the conversations of the session: %v %v", files, err)
	}
	return files[0]
}

// kept are the messages that the harness has in the conversation.
func (tr *trials) kept() []string {
	tr.t.Helper()
	b, err := os.ReadFile(tr.conversation())
	if err != nil {
		tr.t.Fatal(err)
	}
	var out []string
	for line := range strings.Lines(string(b)) {
		out = append(out, tr.decode([]byte(line)).Text)
	}
	return out
}

// logged are the messages that the session accepted, by the log.
func (tr *trials) logged() []string {
	tr.t.Helper()
	texts := map[string]string{}
	var out []string
	for _, e := range tr.seen {
		var data struct {
			Message   struct{ ID, Text string }
			MessageID string
		}
		switch {
		case e.SessionID == nil || *e.SessionID != tr.session:
		case is("message.queued")(e) && json.Unmarshal(e.Data, &data) == nil:
			texts[data.Message.ID] = data.Message.Text
		case is("message.accepted")(e) && json.Unmarshal(e.Data, &data) == nil:
			out = append(out, texts[data.MessageID])
		}
	}
	return out
}

type inputMessage struct{ ID, Text string }

func (tr *trials) decode(data []byte) (m inputMessage) {
	tr.t.Helper()
	if err := json.Unmarshal(data, &m); err != nil {
		tr.t.Fatalf("message %s: %v", data, err)
	}
	return m
}
