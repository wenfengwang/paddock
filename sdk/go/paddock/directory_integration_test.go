// SPDX-License-Identifier: Apache-2.0

//go:build integration

package paddock

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

func refusal(t *testing.T, err error) string {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != ErrorCodeInvalidRequest {
		t.Fatalf("err %v, want a refused commit", err)
	}
	return apiErr.Message
}

func commit(t *testing.T, a *AgentHandle, message string, files map[string]*string) *AgentCommit {
	t.Helper()
	made, err := a.Commits.Create(context.Background(), CreateCommitRequest{Message: &message, Files: files})
	if err != nil {
		t.Fatalf("commit %q: %v", message, err)
	}
	return made
}

func liveCommit(t *testing.T, a *AgentHandle) string {
	t.Helper()
	got, err := a.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return got.Commit
}

func definition(t *testing.T, a *AgentHandle, path string) string {
	t.Helper()
	b, err := a.Definition.Read(context.Background(), path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestIntegrationCommits(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	bare := bareAgent(t, c)
	a := c.Agent(bare.ID)
	first := bare.Commit
	if !commitID.MatchString(first) || definition(t, a, "paddock.yaml") != "instructions: AGENTS.md\n" || definition(t, a, "AGENTS.md") != "" {
		t.Fatalf("a bare agent's first version %+v", bare)
	}

	files := map[string]*string{"AGENTS.md": Ptr("Answer in Spanish.\n"), "notes/empty.md": Ptr("")}
	made, err := a.Commits.Create(ctx, CreateCommitRequest{Message: Ptr("Answer in Spanish"), Files: files, Parent: &first})
	if err != nil {
		t.Fatal(err)
	}
	if !commitID.MatchString(made.ID) || made.Message != "Answer in Spanish" || made.Author != (CommitAuthor{Kind: CommitAuthorKindDeveloper}) ||
		!slices.Equal(made.Files, []string{"AGENTS.md", "notes/empty.md"}) || made.Status != AgentCommitStatusLive || liveCommit(t, a) != made.ID {
		t.Fatalf("commit %+v", made)
	}
	if definition(t, a, "AGENTS.md") != "Answer in Spanish.\n" || definition(t, a, "notes/empty.md") != "" {
		t.Fatal("the live version misses what was committed")
	}
	listed, err := Collect(a.Definition.List(ctx, ListOptions{Limit: 2}))
	if want := []DefinitionFile{{"AGENTS.md", 19}, {"notes/empty.md", 0}, {"paddock.yaml", 24}}; err != nil || !slices.Equal(listed, want) {
		t.Fatalf("the files are %v %v", listed, err)
	}
	_, err = a.Commits.Create(ctx, CreateCommitRequest{Message: Ptr("Answer in French"), Files: map[string]*string{"AGENTS.md": Ptr("Answer in French.\n")}, Parent: &first})
	wantConflict(t, err, "behind")

	emptied := commit(t, a, "Take the notes out", map[string]*string{"notes/empty.md": nil})
	_, err = a.Definition.Read(ctx, "notes/empty.md")
	wantCode(t, err, ErrorCodeNotFound)
	_, err = a.Definition.Read(ctx, "notes")
	wantCode(t, err, ErrorCodeNotFound)

	got, err := a.Commits.Get(ctx, made.ID[:7])
	if err != nil || got.ID != made.ID || got.Status != AgentCommitDetailStatusReplaced || got.DiffTruncated || !strings.Contains(got.Diff, "\n+Answer in Spanish.\n") {
		t.Fatalf("get %+v %v", got, err)
	}
	_, err = a.Commits.Get(ctx, "0000000")
	wantCode(t, err, ErrorCodeNotFound)

	reworded := commit(t, a, "Say it politely", map[string]*string{"AGENTS.md": Ptr("Please answer in Spanish.\n")})
	_, err = a.Commits.Revert(ctx, made.ID)
	wantConflict(t, err, "revert")
	reverted, err := a.Commits.Revert(ctx, reworded.ID[:7])
	if err != nil || reverted.Message != "Revert \"Say it politely\"\n\nThis reverts commit "+reworded.ID+"." || !slices.Equal(reverted.Files, []string{"AGENTS.md"}) {
		t.Fatalf("revert %+v %v", reverted, err)
	}
	if definition(t, a, "AGENTS.md") != "Answer in Spanish.\n" {
		t.Fatal("the revert did not bring the instructions back")
	}

	for name, files := range map[string]map[string]*string{
		"Rejected: paddock.yaml has no field \"config.modle\". Fields: model, ":     {"paddock.yaml": Ptr("instructions: AGENTS.md\nconfig:\n  modle: claude-opus-5-5\n")},
		"Rejected: inbox/gh.ts is new and not listed in paddock.yaml, so it would ": {"inbox/gh.ts": Ptr("export default () => {};\n")},
	} {
		_, err := a.Commits.Create(ctx, CreateCommitRequest{Message: Ptr("Break it"), Files: files})
		if text := refusal(t, err); !strings.HasPrefix(text, name) || !strings.HasSuffix(text, "\nNothing changed. What was running keeps running.") {
			t.Errorf("refused with %q, want %q", text, name)
		}
	}
	if live := liveCommit(t, a); live != reverted.ID {
		t.Fatalf("%s is live after refused commits, want %s", live, reverted.ID)
	}

	if _, err := a.Config.Update(ctx, ConfigPatch{Model: Set("claude-opus-5-5")}); err != nil {
		t.Fatal(err)
	}
	configured := liveCommit(t, a)
	if configured == reverted.ID || !strings.Contains(definition(t, a, "paddock.yaml"), "model: claude-opus-5-5") {
		t.Fatalf("a config change is a commit, and %s is live", configured)
	}
	if _, err := a.Config.Update(ctx, ConfigPatch{Model: Set("claude-opus-5-5")}); err != nil || liveCommit(t, a) != configured {
		t.Fatalf("the same config again made a commit: %v", err)
	}

	commits, err := Collect(a.Commits.List(ctx, ListOptions{Limit: 2}))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, c := range commits {
		ids = append(ids, c.ID)
		if want := map[bool]AgentCommitStatus{true: AgentCommitStatusLive, false: AgentCommitStatusReplaced}[i == 0]; c.Status != want {
			t.Errorf("commit %d is %s, want %s", i, c.Status, want)
		}
	}
	if want := []string{configured, reverted.ID, reworded.ID, emptied.ID, made.ID, first}; !slices.Equal(ids, want) {
		t.Fatalf("commits %v, want %v", ids, want)
	}
	if by := commits[len(commits)-1].Author.Kind; by != CommitAuthorKindPaddock {
		t.Errorf("the first commit is by %s", by)
	}
}

func TestIntegrationLatestTemplateVersion(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	name := "it-" + strings.ToLower(NewAgentID()[20:])
	if _, err := project(c).Templates.CreateVersion(ctx, name, CreateVersionRequest{Bundle: testBundle(t, name, "Answer briefly.\n")}); err != nil {
		t.Fatal(err)
	}
	made, err := project(c).Agents.Create(ctx, CreateAgentRequest{Template: &name})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Agent(made.ID).Delete(context.Background()) })
	a := c.Agent(made.ID)
	if yaml := definition(t, a, "paddock.yaml"); !strings.HasPrefix(yaml, "name: "+name+"\n") || definition(t, a, "AGENTS.md") != "Answer briefly.\n" {
		t.Fatalf("the agent has no copy of its template: %q", yaml)
	}
	if v, err := project(c).Templates.CreateVersion(ctx, name, CreateVersionRequest{Bundle: testBundle(t, name, "Answer at length.\n"), Message: "Longer answers"}); err != nil || v.Version.Version != 2 {
		t.Fatalf("version 2: %+v %v", v, err)
	}
	got, err := a.Get(ctx)
	if err != nil || got.Template == nil || *got.Template != (TemplateRef{Name: name, Version: 1, Latest: 2}) || got.Commit != made.Commit {
		t.Fatalf("agent %+v %v", got, err)
	}
	if definition(t, a, "AGENTS.md") != "Answer briefly.\n" {
		t.Fatal("a new version of the template changed the agent")
	}
}

const deploys = `export default async (req, agent) => {
  const { id, status } = await req.json();
  if (status === "unknown") throw new Error("no such app");
  if (status === "failed") await agent.session("deploy-" + id).send("The deploy " + id + " failed.", { id });
  return Response.json({ id }, { status: 202 });
};
`

func post(t *testing.T, url, body string) {
	t.Helper()
	res, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err != nil || (res.StatusCode != http.StatusOK || len(answer) > 0) && (res.StatusCode != http.StatusAccepted || !strings.HasPrefix(string(answer), `{"id":`)) {
		t.Fatalf("POST %s: %s %q %v", body, res.Status, answer, err)
	}
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within a minute: %s", what)
		}
	}
}

func TestIntegrationInbox(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx := context.Background()
	a := c.Agent(bareAgent(t, c).ID)
	if entries, err := Collect(a.Inbox.List(ctx, ListOptions{})); err != nil || len(entries) != 0 {
		t.Fatalf("the entries of a bare agent %+v %v", entries, err)
	}
	made := commit(t, a, "Take the news of deploys", map[string]*string{
		"paddock.yaml":     Ptr("harness: claude-code\ninstructions: AGENTS.md\ninbox:\n  deploys: inbox/deploys.ts\n  weekly: inbox/weekly.ts\n"),
		"inbox/deploys.ts": Ptr(deploys),
		"inbox/weekly.ts":  Ptr("import { schedule } from \"@paddockai/primitives/sources\";\n\nexport default schedule({ cron: \"0 17 * * 5\", timezone: \"Europe/Berlin\" }, () => {});\n"),
	})
	entries, err := Collect(a.Inbox.List(ctx, ListOptions{Limit: 1}))
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %+v %v", entries, err)
	}
	hook, weekly := entries[0], entries[1]
	if hook.Name != "deploys" || hook.File != "inbox/deploys.ts" || hook.Status != InboxEntryStatusOpen || hook.NextRunAt != nil || hook.Commit != made.ID || hook.Error != nil ||
		hook.URL == nil || !strings.HasPrefix(*hook.URL, c.t.baseURL+"/inbox/") {
		t.Fatalf("a webhook %+v", hook)
	}
	if weekly.Name != "weekly" || weekly.Status != InboxEntryStatusOpen || weekly.URL != nil || weekly.NextRunAt == nil || weekly.Error != nil {
		t.Fatalf("a schedule %+v", weekly)
	}

	post(t, *hook.URL, `{"id":"7","status":"failed"}`)
	post(t, *hook.URL, `{"id":"8","status":"unknown"}`)
	var events []InboxEvent
	ended := func(status InboxEventStatus, runs int64) func() bool {
		return func() bool {
			var err error
			if events, err = Collect(a.Inbox.Events(ctx, "deploys", InboxEventListOptions{ListOptions: ListOptions{Limit: 1}})); err != nil {
				t.Fatal(err)
			}
			return len(events) == 2 && events[0].Status == status && events[0].Runs == runs && events[1].Status == InboxEventStatusDone
		}
	}
	eventually(t, "one event done and one failed", ended(InboxEventStatusFailed, 1))
	failed, done := events[0], events[1]
	if done.Number != 1 || done.Runs != 1 || done.Commit == nil || *done.Commit != made.ID || done.DurationMs == nil || done.HTTPStatus == nil || *done.HTTPStatus != http.StatusAccepted ||
		done.Error != nil || len(done.SessionIDs) != 1 {
		t.Fatalf("a handled event %+v", done)
	}
	if failed.Number != 2 || failed.HTTPStatus != nil || failed.Error == nil || *failed.Error != "Error: no such app" || len(failed.SessionIDs) != 0 {
		t.Fatalf("a failed event %+v", failed)
	}
	told, err := c.Session(done.SessionIDs[0]).Get(ctx)
	if err != nil || told.ExternalID == nil || *told.ExternalID != "deploy-7" || told.Harness != "claude-code" {
		t.Fatalf("the session the function wrote to %+v %v", told, err)
	}
	if only, err := Collect(a.Inbox.Events(ctx, "deploys", InboxEventListOptions{Status: InboxEventStatusFailed})); err != nil || len(only) != 1 || only[0].Number != 2 {
		t.Fatalf("the failed events %+v %v", only, err)
	}
	if page, err := a.Inbox.ListPage(ctx, ListOptions{}); err != nil || page.Data[0].FailedEvents != 1 || page.Data[0].QueuedEvents != 0 {
		t.Fatalf("the entry of a failed event %+v %v", page, err)
	}

	queued, err := a.Inbox.Rerun(ctx, "deploys", RerunInboxRequest{})
	if err != nil || len(queued) != 1 || queued[0].Number != 2 {
		t.Fatalf("rerun %+v %v", queued, err)
	}
	eventually(t, "the failed event failed again", ended(InboxEventStatusFailed, 2))
	if queued, err := a.Inbox.Rerun(ctx, "deploys", RerunInboxRequest{Event: Ptr(int64(1))}); err != nil || len(queued) != 1 || queued[0].Number != 1 {
		t.Fatalf("rerun of one event %+v %v", queued, err)
	}
	eventually(t, "the handled event ran again", func() bool { return ended(InboxEventStatusFailed, 2)() && events[1].Runs == 2 })
	_, err = a.Inbox.Rerun(ctx, "deploys", RerunInboxRequest{Event: Ptr(int64(9))})
	wantCode(t, err, ErrorCodeNotFound)
	_, err = a.Inbox.Rerun(ctx, "nothing", RerunInboxRequest{})
	wantCode(t, err, ErrorCodeNotFound)
	_, err = Collect(a.Inbox.Events(ctx, "nothing", InboxEventListOptions{}))
	wantCode(t, err, ErrorCodeNotFound)

	fixed := commit(t, a, "Take an app nobody knows", map[string]*string{"inbox/deploys.ts": Ptr(strings.Replace(deploys, "throw new Error(\"no such app\")", "return", 1))})
	eventually(t, "the failed event ran on the fixed function", ended(InboxEventStatusDone, 3))
	if ran := events[0].Commit; ran == nil || *ran != fixed.ID {
		t.Fatalf("the failed event ran on %v, want %s", ran, fixed.ID)
	}

	commit(t, a, "No more news", map[string]*string{"paddock.yaml": Ptr("harness: claude-code\ninstructions: AGENTS.md\n"), "inbox/deploys.ts": nil, "inbox/weekly.ts": nil})
	if entries, err := Collect(a.Inbox.List(ctx, ListOptions{})); err != nil || len(entries) != 0 {
		t.Fatalf("entries after they were taken out %+v %v", entries, err)
	}
	if res, err := http.Post(*hook.URL, "application/json", strings.NewReader("{}")); err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("the address of an entry that was taken out %v %v", res, err)
	}
}

func TestIntegrationCommitMarkers(t *testing.T) {
	c := integrationClient(t, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	a := c.Agent(bareAgent(t, c).ID)
	created, err := a.Sessions.Create(ctx, CreateSessionRequest{Harness: Ptr("claude-code")})
	if err != nil {
		t.Fatal(err)
	}
	change := func(m *Marker, message string) bool {
		t.Helper()
		if m == nil || m.Type != EventTypeAgentCommitAccepted {
			return false
		}
		d, err := m.DecodeData()
		if err != nil {
			t.Fatal(err)
		}
		data, ok := d.(*AgentCommitAcceptedData)
		if !ok {
			t.Fatalf("the data of a commit marker is %T", d)
		}
		return data.Message == message && data.Commit != "" && data.Author.Kind == CommitAuthorKindDeveloper && slices.Equal(data.Files, []string{"AGENTS.md"})
	}

	ses, made := c.Session(created.Session.ID), map[string]bool{}
	once := func(message string) {
		t.Helper()
		if !made[message] {
			made[message] = true
			commit(t, a, message, map[string]*string{"AGENTS.md": Ptr(message + ".\n")})
		}
	}
	for u, err := range ses.Watch(ctx, WatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if u.Snapshot != nil {
			once("Seen in the conversation")
		}
		if u.Marker != nil && change(&u.Marker.Marker, "Seen in the conversation") {
			if u.Marker.Marker.Position == nil {
				t.Fatal("a marker of the conversation has no place in it")
			}
			break
		}
	}
	for u, err := range a.Watch(ctx, AgentWatchOptions{}) {
		if err != nil {
			t.Fatal(err)
		}
		if u.Snapshot != nil {
			once("Seen on the agent")
		}
		if u.Marker != nil && change(&u.Marker.Marker, "Seen on the agent") {
			break
		}
	}
	var shown []string
	eventually(t, "both commits in the view", func() bool {
		view, err := ses.View(ctx, ViewOptions{})
		if err != nil {
			t.Fatal(err)
		}
		shown = nil
		for _, m := range view.Markers {
			for message := range made {
				if change(&m, message) {
					shown = append(shown, message)
				}
			}
		}
		return slices.Contains(shown, "Seen on the agent")
	})
	if !slices.Equal(shown, []string{"Seen in the conversation", "Seen on the agent"}) {
		t.Fatalf("the commits in the view: %q", shown)
	}
}
