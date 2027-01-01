// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

const deployer = "You look after the deploys of acme's web shop. People write to you in a chat. Keep your answers short.\n"

// An agent changes itself on two requests in a person's words (design/spec/351). All it knows of how to do that is what
// Paddock tells every agent, so an agent that fails here needs better texts, not a better request.
func TestDirectory(t *testing.T) {
	s := setup(t)
	for _, h := range harnesses {
		if !h.selected() {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			name := "directory-" + h.name + "-" + run
			ref := createTemplate(t, s, name, featureDoc(name, h.name, h.modelFor()), map[string]string{"AGENTS.md": deployer})
			l := createAgent(t, s, "directory-"+h.name, &ref)

			_, _, instructed := l.change("From now on, end every answer with this line: Questions? Ask in #deploy-help.")
			if text := l.instructions(); !strings.Contains(text, "#deploy-help") {
				l.fatalf("the instructions of %s do not have the line:\n%s", instructed.ID, text)
			}

			session, reply, opened := l.change(`Our deploy system can POST to a URL whenever a deploy is over. It sends JSON like {"id": "d-1041", "app": "shop", "status": "succeeded"}, ` +
				`or "failed" as the status, and it can send nothing else, so no signature and no header of ours. I want you to hear of every deploy that failed, ` +
				`each in a conversation of its own, and to name the usual causes there in a few lines. Set this up, and tell me which URL to enter.`)
			applied := l.wait("the version of a new session", 0, callTimeout, is(paddock.EventTypeSessionConfigApplied, session))
			if got := decode[paddock.SessionConfigAppliedData](l, applied).Commit; got != instructed.ID {
				l.fatalf("a session created after %s went live runs %s", instructed.ID, got)
			}

			page, err := l.c.Agent(l.id).Inbox.ListPage(ctxFor(t, callTimeout), paddock.ListOptions{})
			if err != nil || len(page.Data) != 1 || page.Data[0].URL == nil || page.Data[0].Error != nil {
				l.fatalf("the entries of %s are %+v, %v: want one with a URL", opened.ID, page, err)
			}
			entry := page.Data[0]
			url := entered(*entry.URL, reply)
			told := l.deployed(entry, url, "d-2207", "failed")
			if len(told) != 1 || told[0] == session {
				l.fatalf("a deploy that failed went to the sessions %v, want one of its own", told)
			}
			message := l.wait("the message about the deploy", 0, callTimeout, is(paddock.EventTypeMessageQueued, told[0]))
			l.answer(l.turnOf(decode[paddock.MessageQueuedData](l, message).Message.ID, 0))
			if told := l.deployed(entry, url, "d-2208", "succeeded"); len(told) != 0 {
				l.fatalf("a deploy that succeeded went to the sessions %v", told)
			}
			checkLocalUsage(t, l, h)
			if os.Getenv("PADDOCK_E2E_LOCAL_MODEL") != "" {
				l.missingModel(told[0], opened)
			}
		})
	}
}

// change asks for something in a new session, and returns the version that this session made live.
func (l *agentLog) change(text string) (session, reply string, live paddock.AgentCommit) {
	l.t.Helper()
	r := l.send(sessionTarget{}, text)
	reply = l.answer(l.turnOf(r.MessageID, 0))
	page, err := l.c.Agent(l.id).Commits.ListPage(ctxFor(l.t, callTimeout), paddock.ListOptions{Limit: 1})
	if err != nil || len(page.Data) != 1 {
		l.fatalf("read the live version: %+v %v", page, err)
	}
	live = page.Data[0]
	if live.Status != paddock.AgentCommitStatusLive || deref(live.Author.SessionID) != r.SessionID {
		l.fatalf("session %s was asked for a change, and the live version is still %s %q by %+v", r.SessionID, live.ID, live.Message, live.Author)
	}
	l.logf("%s %q is live, made by session %s", live.ID[:7], live.Message, r.SessionID)
	return r.SessionID, reply, live
}

func (l *agentLog) live(path string) string {
	l.t.Helper()
	b, err := l.c.Agent(l.id).Definition.Read(ctxFor(l.t, callTimeout), path)
	if err != nil {
		l.fatalf("read %s of the live version: %v", path, err)
	}
	return string(b)
}

func (l *agentLog) instructions() string {
	l.t.Helper()
	d, problems, err := agentdir.Read(agentdir.Map(map[string][]byte{agentdir.FileName: []byte(l.live(agentdir.FileName))}))
	if err != nil || len(problems) > 0 {
		l.fatalf("the live %s: %v %v", agentdir.FileName, problems, err)
	}
	return l.live(d.Instructions)
}

// missingModel commits a model that scripts/e2e-local.sh offers and its vendor does not have. The next message is
// answered all the same, on the version before.
func (l *agentLog) missingModel(session string, good paddock.AgentCommit) {
	l.t.Helper()
	before := l.live(agentdir.FileName)
	after := regexp.MustCompile(`(?m)^( +model:).*$`).ReplaceAllString(before, "$1 paddock-missing")
	broken, err := l.c.Agent(l.id).Commits.Create(ctxFor(l.t, callTimeout), paddock.CreateCommitRequest{Message: paddock.Ptr("Try another model"), Files: map[string]*string{agentdir.FileName: &after}})
	if err != nil {
		l.fatalf("commit a model that does not exist: %v", err)
	}
	r := l.send(sessionTarget{ID: &session}, "Which of these would you look at first?")
	l.answer(l.turnOf(r.MessageID, 0))
	for _, e := range l.all(is(paddock.EventTypeAgentCommitStartFailed, "")) {
		l.logf("%s", e.Data)
	}
	back := decode[paddock.AgentCommitRolledBackData](l, l.wait("the roll-back", 0, callTimeout, is(paddock.EventTypeAgentCommitRolledBack, "")))
	if back.From != broken.ID || back.To != good.ID {
		l.fatalf("rolled back %+v, want from %s to %s", back, broken.ID, good.ID)
	}
	if now := l.live(agentdir.FileName); now != before {
		l.fatalf("after the roll-back %s is\n%s\nwant\n%s", agentdir.FileName, now, before)
	}
}

// entered is the URL that a person takes from the reply: the address of the entry, with what the agent added to it, such
// as a token of its own.
func entered(address, reply string) string {
	if added := regexp.MustCompile(regexp.QuoteMeta(address) + "[/?][^\\s\"'`<>()|*]*").FindString(reply); added != "" {
		return strings.TrimRight(added, ".,;:!")
	}
	return address
}

// deployed sends an entry what acme's deploy system would, and returns the sessions that heard of it.
func (l *agentLog) deployed(entry paddock.InboxEntry, url, id, status string) []string {
	l.t.Helper()
	page, err := l.c.Agent(l.id).Inbox.EventsPage(ctxFor(l.t, callTimeout), entry.Name, paddock.InboxEventListOptions{ListOptions: paddock.ListOptions{Limit: 1}})
	if err != nil {
		l.fatalf("read the events of %s: %v", entry.Name, err)
	}
	number := int64(1)
	if len(page.Data) > 0 {
		number = page.Data[0].Number + 1
	}
	resp, err := http.Post(url, "application/json", strings.NewReader(fmt.Sprintf(`{"id": %q, "app": "shop", "status": %q}`, id, status)))
	if err != nil {
		l.fatalf("send a deploy to %s: %v", entry.Name, err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		l.fatalf("%s answered a deploy with %s", entry.Name, resp.Status)
	}
	ran := l.wait(fmt.Sprintf("the run of event %d of %s", number, entry.Name), 0, callTimeout, func(e paddock.Event) bool {
		switch e.Type {
		case paddock.EventTypeAgentInboxHandled:
			d := decode[paddock.AgentInboxHandledData](l, e)
			return d.Name == entry.Name && d.Number == number
		case paddock.EventTypeAgentInboxFailed:
			d := decode[paddock.AgentInboxFailedData](l, e)
			return d.Name == entry.Name && d.Number == number
		}
		return false
	})
	if ran.Type == paddock.EventTypeAgentInboxFailed {
		l.fatalf("%s failed on a deploy: %s", entry.File, ran.Data)
	}
	return decode[paddock.AgentInboxHandledData](l, ran).SessionIDs
}

func (l *agentLog) answer(turn string) string {
	l.t.Helper()
	l.completed(turn)
	reply := l.reply(turn)
	if reply == "" {
		l.fatalf("turn %s ended without an answer", turn)
	}
	return reply
}
