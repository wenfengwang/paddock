// SPDX-License-Identifier: AGPL-3.0-only

package localserver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func maintainer(inbox ...string) string {
	return `name: maintainer
harness: claude-code
instructions: AGENTS.md
config:
  model: claude-sonnet-5-5
  skills:
    - name: release
      path: skills/release
inbox:
  deploys: inbox/deploys.ts
` + strings.Join(inbox, "")
}

func deploys(body string) string {
	return `export default async (req, agent) => {
  const { id, app, status } = ` + body + `;
  if (status === "failed") await agent.session(` + "`deploy-${id}`" + `).send(` + "`Deploy ${id} of ${app} failed.`" + `, { id });
  return Response.json({ id });
};
`
}

const stock = `import { readFile } from "node:fs/promises";
import { homedir } from "node:os";

export default async (req, agent) => {
  const left = JSON.parse(await readFile(homedir() + "/stock.json", "utf8"));
  const { item } = await req.json();
  await agent.session("stock").send(` + "`${left[item]} of ${item} are left.`" + `, { id: item });
};
`

const closing = `import { schedule } from "@paddockai/primitives/sources";

export default schedule({ at: "MOMENT" }, async (tick, agent) => {
  await agent.session("closing").send("Count the till.");
});
`

const onlyHere = " (only this machine can reach it)"

func TestOneLife(t *testing.T) {
	t.Parallel()
	ch := startChain(t)
	bg := context.Background()
	release := func(how string) string {
		return "---\nname: release\ndescription: How to release the shop\n---\nRun make release" + how + ".\n"
	}
	files := map[string]string{
		"paddock.yaml":            maintainer(),
		"AGENTS.md":               "Look after the shop.\n",
		"skills/release/SKILL.md": release(""),
		"inbox/deploys.ts":        deploys(`await req.json()`),
	}
	ch.publish(t, "maintainer", "", files)

	t.Log("an agent of the template is awake at once, with its entry and its skill")
	a := ch.create(t, "maintainer@1")
	a.wait("awake for its entry", is("agent.sandbox.woke", `"trigger":"inbox"`))
	a.saw("the entry is open", is("agent.inbox.opened", `"name":"deploys"`))
	entry := a.entries()["deploys"]
	if entry.URL == nil || entry.File != "inbox/deploys.ts" || entry.Error != nil {
		t.Fatalf("the entry is %+v", entry)
	}
	address := *entry.URL

	t.Log("a request is answered by the function, which tells a session, and the session finds the request")
	number := 0
	deploy := func() string {
		number++
		return fmt.Sprintf(`{"id":%d,"app":"shop","status":"failed"}`, number)
	}
	if answer, want := a.answered("POST", address, deploy), fmt.Sprintf(`{"id":%d}`, number); answer != want {
		t.Fatalf("the sender is answered %q, want %q", answer, want)
	}
	record := fmt.Sprintf("~/.paddock/status/inbox/deploys/%06d.json", number)
	told := a.saw("the session answers", func(e paddock.Event) bool {
		return said(t, e) == fmt.Sprintf("echo: [inbox deploys, event %06d: %s]\nDeploy %d of shop failed.", number, record, number)
	})
	var kept struct {
		Status  string
		Request struct {
			Method string
			Body   struct{ ID int }
		}
		Runs []struct {
			Response struct{ Status int }
			Messages []struct{ Session string }
		}
	}
	reply, _ := a.ask(told.SessionID, "run: cat "+record)
	if err := json.Unmarshal([]byte(reply), &kept); err != nil || kept.Status != "done" || kept.Request.Method != "POST" || kept.Request.Body.ID != number ||
		len(kept.Runs) != 1 || kept.Runs[0].Response.Status != 200 || len(kept.Runs[0].Messages) != 1 || kept.Runs[0].Messages[0].Session != fmt.Sprintf("deploy-%d", number) {
		t.Fatalf("the record is %+v %v:\n%s", kept, err, reply)
	}
	a.saw("the session has the skill", func(e paddock.Event) bool {
		return is("session.config.applied", `"had":{`, `"skills.release":null`)(e) && *e.SessionID == *told.SessionID
	})

	t.Log("a reminder is set")
	reminder, moment := "  closing: inbox/closing.ts\n", time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	if moment.Second() == 0 {
		moment = moment.Add(time.Second)
	}
	out, r := a.commit(nil, "Remind me to close", map[string]string{"paddock.yaml": maintainer(reminder),
		"inbox/closing.ts": strings.Replace(closing, "MOMENT", moment.Format(time.RFC3339), 1)})
	a.printed("Remind me to close", out, "  inbox closing: next run "+moment.Format("2006-01-02 15:04:05 -07:00"))
	commit := func(message string, files map[string]string, lines ...string) string {
		t.Helper()
		out, _ := a.commit(&r.SessionID, message, files)
		return a.printed(message, out, lines...)
	}

	t.Log("a change breaks the function; the sender does not notice, the agent is told, and its fix runs the failed event again")
	commit("Read the deploy", map[string]string{"inbox/deploys.ts": deploys(`(await req.json()).deploy`)}, "  inbox deploys: "+address+onlyHere)
	if status, _, answer := request(t, "POST", address, "", deploy()); status != 200 || answer != "" {
		t.Fatalf("a failing function answers the sender %d %q", status, answer)
	}
	worried, _ := a.notice("inbox_failed", fmt.Sprintf(`The inbox entry deploys failed on event %06d. No message was sent.
  TypeError: Cannot destructure property 'id' of '(intermediate value).deploy' as it is undefined.
  code    ~/.paddock/inbox/deploys.ts:2
  record  ~/.paddock/status/inbox/deploys/%06[1]d.json
Fix it and commit. The event then runs again by itself.`, number))
	out, _ = a.commit(&worried, "Read the deploy where it is", map[string]string{"inbox/deploys.ts": deploys(`await req.json()`)})
	a.printed("Read the deploy where it is", out, "  inbox deploys: "+address+onlyHere, fmt.Sprintf("  inbox deploys: re-ran 1 failed event. %06d ok, 1 message sent", number))
	a.saw("the session of the repaired event answers", func(e paddock.Event) bool {
		return strings.HasSuffix(said(t, e), fmt.Sprintf("\nDeploy %d of shop failed.", number))
	})

	t.Log("an entry is added and answers a question, is taken out and closed, and comes back at its address")
	reviews := "  reviews: inbox/reviews.ts\n"
	out, _ = a.commit(&r.SessionID, "Listen to reviews", map[string]string{"paddock.yaml": maintainer(reminder, reviews),
		"inbox/reviews.ts": "export default (req) => new Response(new URL(req.url).searchParams.get(\"challenge\"));\n"})
	listens := *a.entries()["reviews"].URL
	a.printed("Listen to reviews", out, "  inbox reviews: "+listens+onlyHere)
	question, none := listens+"?challenge=forty-two", func() string { return "" }
	if answer := a.answered("GET", question, none); answer != "forty-two" {
		t.Fatalf("the question is answered %q", answer)
	}
	commit("Stop listening to reviews", map[string]string{"paddock.yaml": maintainer(reminder)},
		"  inbox reviews: closed. Listing it again within 30 days brings back its address")
	if status, _, _ := request(t, "GET", question, "", ""); status != 404 {
		t.Fatalf("a closed entry answers %d", status)
	}
	commit("Listen to reviews again", map[string]string{"paddock.yaml": maintainer(reminder, reviews)}, "  inbox reviews: "+listens+onlyHere)
	if answer := a.answered("GET", question, none); answer != "forty-two" {
		t.Fatalf("the question is answered %q", answer)
	}

	t.Log("what one session writes down, the next one knows")
	a.ask(&r.SessionID, "run: echo '- The shop closes at six' >>~/.paddock/memory/MEMORY.md")
	codex := "codex"
	created, err := ch.c.Agent(a.id).Sessions.Create(bg, paddock.CreateSessionRequest{Harness: &codex})
	if err != nil {
		t.Fatal(err)
	}
	reply, _ = a.ask(&created.Session.ID, "run: cat ~/.paddock/sessions/$PADDOCK_SESSION_ID/AGENTS.md")
	if !strings.HasPrefix(reply, "# About you\n\nYou are a Paddock agent.") || !strings.Contains(reply, "\nLook after the shop.\n") || !strings.Contains(reply, "\n- The shop closes at six") {
		t.Fatalf("a new session is told:\n%s", reply)
	}

	t.Log("a session gives another one work, by a new name and by a name it has")
	night, _ := a.ask(&r.SessionID, `tool: session_send {"name":"night","text":"run: echo I am $PADDOCK_SESSION_ID"}`)
	first := a.saw("the new session does it", func(e paddock.Event) bool { return said(t, e) == "I am "+night })
	if first.SessionID == nil || *first.SessionID != night {
		t.Fatalf("session_send returns %s, and session %v does the work", night, first.SessionID)
	}
	again, _ := a.ask(&r.SessionID, `tool: session_send {"name":"night","text":"And lock up."}`)
	if again != night {
		t.Fatalf("session_send to the same name returns %s and then %s", night, again)
	}
	a.saw("the session gets the second message too", func(e paddock.Event) bool {
		return e.SessionID != nil && *e.SessionID == night && said(t, e) == "echo: And lock up."
	})

	t.Log("the other side was down: its events run again when the agent asks for it")
	listed := maintainer(reminder, reviews, "  stock: inbox/stock.ts\n")
	out, _ = a.commit(&r.SessionID, "Watch the stock", map[string]string{"paddock.yaml": listed, "inbox/stock.ts": stock})
	watches := *a.entries()["stock"].URL
	a.printed("Watch the stock", out, "  inbox stock: "+watches+onlyHere)
	for i, item := range []string{"tea", "salt"} {
		request(t, "POST", watches, "", `{"item":"`+item+`"}`)
		a.wait("the event failed", is("agent.inbox.failed", `"name":"stock"`, fmt.Sprintf(`"number":%d`, i+1), "ENOENT"))
	}
	a.ask(&r.SessionID, `run: echo '{"tea":3,"salt":0}' >~/stock.json`)
	for _, c := range []struct{ args, want string }{
		{`{"name":"stock"}`, "000001 ok, 1 message sent\n000002 ok, 1 message sent"},
		{`{"name":"stock"}`, "Error:\ninbox stock has no failed events"},
		{`{"name":"stock","event":1}`, "000001 ok, 1 message sent"},
	} {
		if reply, _ := a.ask(&r.SessionID, "tool: inbox_rerun "+c.args); reply != c.want {
			t.Fatalf("inbox_rerun %s: %q, want %q", c.args, reply, c.want)
		}
	}

	t.Log("an edit that is not committed has no effect, and the session that made it is reminded")
	a.ask(&r.SessionID, "run: echo 'Close at six.' >>~/.paddock/AGENTS.md")
	if session, _ := a.notice("change_not_live", `~/.paddock has changes that are not live, so they have no effect:
  ## main
   M AGENTS.md
To put them into effect, commit them on main, then git push. It says what is in the way. If you are not done, ignore this.`); session != r.SessionID {
		t.Fatalf("session %s made the edit, and %s is reminded of it", r.SessionID, session)
	}
	commit("Close at six", nil, "  AGENTS.md: every conversation reads it from its next turn. One that runs something in the background reads it once that has ended")

	t.Log("the template has a new version; the agent hears of it when it is awake again, and merges it")
	files["skills/release/SKILL.md"] = release(", then tell the customers")
	ch.publish(t, "maintainer", "Tell the customers about a release", files)
	a.sleeps()
	var left []string
	for _, e := range a.seen {
		if text := said(t, e); strings.HasSuffix(text, " are left.") {
			_, text, _ = strings.Cut(text, "\n")
			left = append(left, text)
		}
	}
	if want := []string{"3 of tea are left.", "0 of salt are left."}; !reflect.DeepEqual(left, want) {
		t.Fatalf("the session stock heard %q, want %q", left, want)
	}
	a.ask(&r.SessionID, "Good morning.")
	reader, _ := a.notice("template_available", `[Template maintainer has version 2. You have version 1]
Tell the customers about a release
  skills/release/SKILL.md | 2 +-
Details: git -C ~/.paddock diff template-1 template-2
Whether and how to follow is up to you. You have version 2 once template-2 is in your history, as after git -C ~/.paddock merge template-2.`)
	out, _ = a.ask(&reader, "run: cd ~/.paddock && git merge -q --no-edit template-2")
	good := a.printed("Merge tag 'template-2'", out, "  skill release: every conversation has it from its next turn")

	t.Log("the reminder comes in time, and its entry is closed")
	came := a.saw("the reminder", func(e paddock.Event) bool {
		return said(t, e) == "echo: [inbox closing, event 000001: ~/.paddock/status/inbox/closing/000001.json]\nCount the till."
	})
	if at, err := time.Parse(time.RFC3339, came.OccurredAt); err != nil || at.Before(moment) {
		t.Fatalf("the reminder of %s came at %s", moment, came.OccurredAt)
	}
	a.saw("the entry is closed", is("agent.inbox.closed", `"name":"closing"`))

	t.Log("a version that does not start is rolled back, and the session that committed it is told")
	cheaper := strings.Replace(listed, "claude-sonnet-5-5", "claude-does-not-start", 1)
	bad := commit("Use a cheaper model", map[string]string{"paddock.yaml": cheaper},
		"  model: every conversation uses claude-does-not-start from its next turn")
	if reply, _ := a.ask(&night, "Is the shop open?"); reply != "echo: Is the shop open?" {
		t.Fatalf("the last version that starts answers %q", reply)
	}
	session, notice := a.notice("version_start_failed", fmt.Sprintf(`[Your change %.7s "Use a cheaper model" did not start, so paddock went back to %.7s, the last version that did]
Error: There's an issue with the selected model (claude-does-not-start). It may not exist or you may not have access to it.
All of %.7[2]s..%.7[1]s is rolled back: fix it and commit again.
See what it changed: git -C ~/.paddock log -p %.7[2]s..%.7[1]s`, bad, good))
	if session != r.SessionID {
		t.Fatalf("session %s made the change, and %s is told", r.SessionID, session)
	}
	a.saw("the notice is accepted", is("message.accepted", notice))
	var back paddock.AgentCommitRolledBackData
	if err := json.Unmarshal(a.saw("the version is rolled back", is("agent.commit.rolled_back", `"from":"`+bad+`"`, `"to":"`+good+`"`)).Data, &back); err != nil {
		t.Fatal(err)
	}

	t.Log("so is one of the developer's, and the agent hears nothing of it")
	theirs, err := ch.c.Agent(a.id).Commits.Create(bg, paddock.CreateCommitRequest{Message: paddock.Ptr("Use a cheaper model all the same"), Files: map[string]*string{"paddock.yaml": &cheaper}})
	if err != nil {
		t.Fatal(err)
	}
	if reply, _ := a.ask(&r.SessionID, "And tomorrow?"); reply != "echo: And tomorrow?" {
		t.Fatalf("the last version that starts answers %q", reply)
	}
	a.saw("the developer's version is rolled back", is("agent.commit.rolled_back", `"from":"`+theirs.ID+`"`, `"to":"`+back.Commit+`"`))
	for _, e := range a.seen {
		if is("message.queued", `"reason":"version_start_failed"`)(e) && !strings.Contains(string(e.Data), notice) {
			t.Errorf("the agent is told %s", e.Data)
		}
	}

	t.Log("a fork has the history and the memory, and no entry until it lists one, which gets an address of its own")
	forked, err := ch.c.Agent(a.id).Fork(bg, paddock.ForkRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b := followAgent(t, ch.c, ch.home, forked.ID)
	if entries := b.entries(); len(entries) != 0 {
		t.Fatalf("a new fork has the entries %v", entries)
	}
	b.wait("the copy is made", is("agent.sandbox.woke", "fork"))
	out, own := b.ask(nil, "run: cd ~/.paddock && ls inbox && tail -n 1 memory/MEMORY.md && git log -6 --format='%an: %s'")
	if want := fmt.Sprintf(`closing.ts
deploys.ts
reviews.ts
stock.ts
- The shop closes at six
paddock: Leave the inbox to %s
paddock: Roll back to %.7s: Merge tag 'template-2'
developer: Use a cheaper model all the same
paddock: Roll back to %.7s: Merge tag 'template-2'
agent: Use a cheaper model
agent: Merge tag 'template-2'`, a.id, back.Commit, good); out != want {
		t.Fatalf("the fork has:\n%s\nwant:\n%s", out, want)
	}
	out, _ = b.commit(&own.SessionID, "Listen to deploys", map[string]string{"paddock.yaml": maintainer()})
	its := *b.entries()["deploys"].URL
	b.printed("Listen to deploys", out, "  inbox deploys: "+its+onlyHere)
	seen := number
	if answer, want := b.answered("POST", its, deploy), fmt.Sprintf(`{"id":%d}`, number); its == address || answer != want {
		t.Fatalf("the fork's address %s, the first agent's %s, answers %q, want %q", its, address, answer, want)
	}
	b.saw("a session of the fork answers", func(e paddock.Event) bool {
		return strings.HasSuffix(said(t, e), fmt.Sprintf("\nDeploy %d of shop failed.", number))
	})
	page, err := ch.c.Agent(a.id).Inbox.EventsPage(bg, "deploys", paddock.InboxEventListOptions{})
	if err != nil || len(page.Data) != seen {
		t.Fatalf("the first agent has %d events and %v, want %d", len(page.Data), err, seen)
	}

	t.Log("both are deleted, and nothing of them is left in the database")
	for _, x := range []struct{ agent, address string }{{a.id, address}, {b.id, its}} {
		if err := ch.c.Agent(x.agent).Delete(bg); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := request(t, "POST", x.address, "", deploy()); status != 404 {
			t.Fatalf("the address of a deleted agent answers %d", status)
		}
	}
	ch.gone(t, a.id)
	ch.gone(t, b.id)
}
