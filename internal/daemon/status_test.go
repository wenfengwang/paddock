// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/secretenv"
)

// statusEnv is an env whose daemon has a home, so it writes status/.
type statusEnv struct{ *env }

func newStatusEnv(t *testing.T) *statusEnv {
	e := &statusEnv{newEnvOnly(t, fakeadapter.AllCaps)}
	e.userHome = t.TempDir()
	if err := os.Mkdir(filepath.Join(e.userHome, ".paddock"), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *statusEnv) file(name string) string {
	return filepath.Join(e.userHome, ".paddock", "status", name)
}

func (e *statusEnv) sessionFile(sid string) string { return e.file("sessions/" + sid + ".json") }

// fields is a status file, each field as one line of JSON.
func fields(t *testing.T, file string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := errors.Join(err, json.Unmarshal(b, &raw)); err != nil {
		t.Fatalf("%s: %v\n%s", file, err, b)
	}
	out := map[string]string{}
	for k, v := range raw {
		var line bytes.Buffer
		if err := json.Compact(&line, v); err != nil {
			t.Fatal(err)
		}
		out[k] = line.String()
	}
	return out
}

// passes lets a second of the daemon's clock pass until ok, which reads the files.
func (e *statusEnv) passes(ok func() bool) bool {
	e.t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		e.sync()
		if ok() {
			return true
		}
		e.clk.Advance(time.Second)
	}
	return false
}

// shows waits until a session's file has these fields.
func (e *statusEnv) shows(file string, want map[string]string) {
	e.t.Helper()
	var got map[string]string
	if !e.passes(func() bool {
		got = fields(e.t, file)
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	}) {
		e.t.Fatalf("%s says %v, want %v", filepath.Base(file), got, want)
	}
}

func TestASessionsStatus(t *testing.T) {
	e := newStatusEnv(t)
	e.gw.SetConfig(&corev1.Config{Model: ptr("claude-opus-5-6")})
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.gw.OpenNamedSession("ses_1", "pr-57")
	file := e.sessionFile("ses_1")
	e.shows(file, map[string]string{"state": `"idle"`, "wokenBy": "null", "lastTurn": "null", "tasks": "[]"})

	m := e.gw.InboxText("ses_1", "github", 2, "a check failed")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	a.Emit(on("main", &corev1.SessionTaskStartedData{TaskId: "sh1", Kind: "shell", Command: ptr("npm test\n# and more"), Description: ptr("the tests")}),
		on("sub", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: ptr("main"), AgentType: ptr("reviewer"), Description: ptr("look at the change")}),
		on("sub", &corev1.SessionTurnStartedData{}))
	e.shows(file, map[string]string{"state": `"running"`, "tasks": `[{"name":"look at the change","state":"running"},{"name":"npm test","state":"running"}]`})

	asked := ask(e.env, a, "main", "req-1")
	e.shows(file, map[string]string{"state": `"waiting"`})
	if !e.gw.Answer("ses_1", asked.GetId(), map[string]*corev1.QuestionAnswer{"1": {OptionIds: []string{"a"}}}) {
		t.Fatal("the gateway refused the answer")
	}
	e.shows(file, map[string]string{"state": `"running"`})

	a.Emit(over("sub", types.OutcomeCompleted), turnEnded(types.OutcomeCompleted))
	e.shows(file, map[string]string{"state": `"idle"`, "lastTurn": `{"state":"completed","reason":null}`})
	b, err := os.ReadFile(file)
	if want := `{
  "id": "ses_1",
  "name": "pr-57",
  "harness": "claude-code",
  "model": "claude-opus-5-6",
  "state": "idle",
  "wokenBy": {
    "inbox": "github",
    "event": 2
  },
  "lastTurn": {
    "state": "completed",
    "reason": null
  },
  "tasks": [
    {
      "name": "npm test",
      "state": "running"
    }
  ]
}
`; err != nil || string(b) != want {
		t.Errorf("the file is\n%s\nwant\n%s", b, want)
	}
	a.Emit(on("main", &corev1.SessionTaskEndedData{TaskId: "sh1", Outcome: "completed"}))
	e.shows(file, map[string]string{"tasks": "[]"})
}

func TestWhatWokeASession(t *testing.T) {
	text := func(s string) *corev1.Message {
		return &corev1.Message{Id: "msg_" + s, Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: s}}}
	}
	for name, c := range map[string]struct {
		send func(e *statusEnv)
		want string
	}{
		"an inbox event": {func(e *statusEnv) { e.gw.InboxText("ses_1", "github", 2, "a check failed") }, `{"inbox":"github","event":2}`},
		"another session": {func(e *statusEnv) {
			e.gw.QueueMessage("ses_1", text("a"), &corev1.Actor{Kind: "agent", Id: ptr("ses_2")})
		}, `{"session":"ses_2"}`},
		"a user": {func(e *statusEnv) {
			e.gw.QueueMessage("ses_1", text("a"), &corev1.Actor{Kind: "user", Id: ptr("usr_1"), Name: ptr("Ann")})
		}, `{"user":"usr_1"}`},
		"the developer's key": {func(e *statusEnv) { e.gw.QueueMessage("ses_1", text("a"), &corev1.Actor{Kind: "service"}) }, `{"user":"service"}`},
		"a notice": {func(e *statusEnv) {
			e.gw.QueueMessage("ses_1", &corev1.Message{Id: "msg_a", Kind: "system", Content: &corev1.Message_System{System: &corev1.SystemContent{Reason: "template_available", Text: "new"}}}, &corev1.Actor{Kind: "system"})
		}, `{"notice":"template_available"}`},
		"the first of two": {func(e *statusEnv) {
			e.gw.QueueMessage("ses_1", text("a"), &corev1.Actor{Kind: "agent", Id: ptr("ses_2")})
			e.gw.QueueMessage("ses_1", text("b"), &corev1.Actor{Kind: "user", Id: ptr("usr_1")})
		}, `{"session":"ses_2"}`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newStatusEnv(t)
			e.gw.OpenSession("ses_1", "")
			c.send(e)
			e.boot(linkv1.Start_START_FIRST_BOOT)
			a := e.op.Next(t)
			a.NextCall(t).Return(nil)
			a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
			e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"running"`, "wokenBy": c.want})
			a.Emit(turnEnded(types.OutcomeCompleted))
			e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"idle"`, "wokenBy": c.want})
			e.settle()

			e.boot(linkv1.Start_START_RESTART)
			e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"idle"`, "wokenBy": c.want, "lastTurn": `{"state":"completed","reason":null}`})
		})
	}
}

func TestATurnOfTheHarnesssOwnWasWokenByNobody(t *testing.T) {
	e := newStatusEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	a, _ := e.running("ses_1")
	e.shows(e.sessionFile("ses_1"), map[string]string{"wokenBy": `{"user":"usr_1"}`})
	a.Emit(turnEnded(types.OutcomeFailed), turnStarted(types.OriginHarness))
	e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"running"`, "wokenBy": "null", "lastTurn": `{"state":"failed","reason":"harness_failed"}`})
}

func TestTheStatusAfterTheSandboxWasLost(t *testing.T) {
	e := newStatusEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.running("ses_1")
	e.gw.OpenSession("ses_2", "")
	e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"running"`})
	e.shows(e.sessionFile("ses_2"), map[string]string{"state": `"idle"`})
	e.settle()
	e.stop()
	if err := os.WriteFile(e.file("sessions/.ses_1.json"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.gw.DeleteSession("ses_2")
	e.gw.Reboot("sandbox_lost")
	e.boot(linkv1.Start_START_REBOOT)
	e.shows(e.sessionFile("ses_1"), map[string]string{"state": `"idle"`, "wokenBy": `{"user":"usr_1"}`, "lastTurn": `{"state":"interrupted","reason":"sandbox_lost"}`})
	left, err := os.ReadDir(e.file("sessions"))
	if err != nil || len(left) != 1 {
		t.Errorf("sessions/ holds %v, %v; want ses_1.json", left, err)
	}
	e.gw.DeleteSession("ses_1")
	if !e.passes(func() bool { return fields(t, e.sessionFile("ses_1")) == nil }) {
		t.Error("the file of a deleted session stays")
	}
}

func TestStatusIsWrittenOnceASecond(t *testing.T) {
	e := newStatusEnv(t)
	e.boot(linkv1.Start_START_FIRST_BOOT)
	file := e.sessionFile("ses_1")
	e.gw.OpenSession("ses_1", "")
	e.shows(file, map[string]string{"state": `"idle"`})
	e.gw.OpenSession("ses_2", "")
	if !e.passes(func() bool { return fields(t, e.sessionFile("ses_2")) != nil }) {
		t.Fatal("no file for the second session")
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}

	e.gw.DeleteSession("ses_1")
	e.gw.OpenSession("ses_3", "")
	e.gw.Wait(func() bool {
		knows := make(chan bool, 1)
		return e.d.post(func() { knows <- e.d.sessions["ses_1"] == nil && e.d.sessions["ses_3"] != nil }) && <-knows
	})
	e.clk.Advance(statusPeriod - time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	e.sync()
	if now, err := os.Stat(file); err != nil || !os.SameFile(before, now) || fields(t, e.sessionFile("ses_3")) != nil {
		t.Fatalf("written again within the second: %v, ses_3 %v", err, fields(t, e.sessionFile("ses_3")))
	}
	if !e.passes(func() bool { return fields(t, file) == nil && fields(t, e.sessionFile("ses_3")) != nil }) {
		t.Fatal("what changed within the second is lost")
	}
}

func TestAnIdleDaemonDoesNotPoll(t *testing.T) {
	// timers is how many wait in each of ten seconds in a row: what waits for a second ends in each of them, and only a
	// daemon that has something to do then waits for the next.
	timers := func(home bool) (n int) {
		e := newStatusEnv(t)
		if !home {
			e.userHome = ""
		}
		e.boot(linkv1.Start_START_FIRST_BOOT)
		seconds := 0
		e.gw.Wait(func() bool {
			if now := e.clk.Pending(); now != n {
				n, seconds = now, 0
			}
			seconds++
			e.clk.Advance(time.Second)
			return seconds > 10
		})
		return n
	}
	if with, without := timers(true), timers(false); with != without {
		t.Errorf("%d timers wait in an idle daemon, %d in one that writes no status", with, without)
	}
}

func TestTheStateOfAnMCPServerIsThatOfItsConfig(t *testing.T) {
	e := newStatusEnv(t)
	docs := func(url string) *corev1.Config {
		return &corev1.Config{McpServers: []*corev1.MCPServerConfig{
			{Name: "docs", Kind: "http", Url: url, Enabled: true},
			{Name: "extra", Kind: "http", Url: "https://extra.example.com", Enabled: false},
		}}
	}
	says := func(docs, extra string) {
		t.Helper()
		e.shows(e.file("agent.json"), map[string]string{"mcpServers": `[{"name":"docs",` + docs + `},{"name":"extra",` + extra + `}]`})
	}
	const unknown, loaded, disabled = `"state":"unknown","error":null`, `"state":"loaded","error":null`, `"state":"disabled","error":null`
	e.gw.SetConfig(docs("https://old.example.com"))
	e.boot(linkv1.Start_START_FIRST_BOOT)
	says(unknown, unknown)
	a, _ := e.running("ses_1")
	says(loaded, disabled)
	var reported []*corev1.LiveMCPServer
	for _, m := range a.State().GetMcpServers() {
		server := fakeadapter.LiveServer(m)
		if m.Name == "docs" {
			server.State, server.Error = string(types.MCPFailed), ptr("401 Unauthorized")
		}
		reported = append(reported, server)
	}
	a.Emit(on("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: &corev1.LiveMCPServerList{Values: reported}}}))
	says(`"state":"failed","error":"401 Unauthorized"`, disabled)

	e.gw.DeleteSession("ses_1")
	e.waitUse(e.gw.SetVersion(func(v *linkv1.Version) { v.Message = "Another change" }))
	says(`"state":"failed","error":"401 Unauthorized"`, disabled)
	e.waitUse(e.gw.SetConfig(docs("https://new.example.com")))
	says(unknown, disabled)
	e.gw.OpenSession("ses_2", "")
	e.gw.UserText("ses_2", "hello")
	e.op.Next(t)
	says(loaded, disabled)
}

func TestTheStatusOfTheSetupScript(t *testing.T) {
	e := newStatusEnv(t)
	e.secretEnv = filepath.Join(t.TempDir(), "secrets.json")
	t.Setenv("PLAIN_TOKEN", "")
	if err := os.WriteFile(e.secretEnv, []byte(`{"credentials":[],"secrets":[{"name":"PLAIN_TOKEN","value":"real-plain","hosts":[]},{"name":"EMPTY","value":"","hosts":[]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	held, ends := heldSetup()
	e.setup = held
	e.gw.SetVersion(func(v *linkv1.Version) { v.Definition.Setup = "setup.sh" })
	e.boot(linkv1.Start_START_FIRST_BOOT)
	e.shows(e.file("agent.json"), map[string]string{"setup": `{"state":"running","error":null}`, "secrets": `[{"name":"PLAIN_TOKEN","hosts":null}]`})
	ends <- errors.New("setup.sh failed: denied real-plain")
	e.shows(e.file("agent.json"), map[string]string{"setup": `{"state":"failed","error":"setup.sh failed: denied paddock-placeholder-PLAIN_TOKEN"}`})
}

func (e *runEnv) status(name string) string {
	return filepath.Join(e.paths.PaddockHome(), "status", name)
}

func (e *runEnv) waitStatus(name string, want map[string]string) {
	e.t.Helper()
	var got map[string]string
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		got = fields(e.t, e.status(name))
		if all := maps.Clone(got); all != nil {
			maps.Copy(all, want)
			if maps.Equal(all, got) {
				return
			}
		}
	}
	e.t.Fatalf("%s says %v, want %v", name, got, want)
}

func TestRunWritesStatus(t *testing.T) {
	e := newRunEnv(t)
	secrets := secretenv.Path(e.paths.Root)
	if err := errors.Join(os.MkdirAll(filepath.Dir(secrets), 0o755), os.WriteFile(secrets, []byte(`{"credentials":[],"secrets":[{"name":"SENTRY_DSN","value":"real-plain","hosts":[]},`+
		`{"name":"GITHUB_TOKEN","value":"paddock-placeholder-GITHUB_TOKEN","hosts":[{"host":"github.com"},{"host":"api.github.com"},{"host":"api.github.com","header":"X-Token"}]}]}`), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("SENTRY_DSN", "")
	first := e.gw.SetDirectory(map[string]string{"paddock.yaml": "environment:\n  setup: setup.sh\ninstructions: AGENTS.md\n", "setup.sh": "true\n", "AGENTS.md": "Be brief.\n"})
	e.gw.AddTemplate("code-maintainer", 3, map[string]string{"paddock.yaml": "{}\n"})
	e.gw.AddTemplate("code-maintainer", 4, map[string]string{"paddock.yaml": "{}\n", "AGENTS.md": "Be kind.\n"})
	e.gw.SetModelEndpoints(map[string]*linkv1.ModelEndpoint{
		"claude-code": {BaseUrl: "http://models.local/anthropic", ProviderModels: []string{"gpt-6.3-astra", "claude-opus-5-6"}},
		"pi":          {BaseUrl: "http://models.local/pi", ProviderModels: []string{"claude-opus-5-6", "gpt-6.3-astra"}},
	})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	e.waitStatus("agent.json", map[string]string{"live": `"` + first[:7] + `"`, "lastGood": "null", "setup": `{"state":"completed","error":null}`})
	if _, ok := fields(t, e.status("agent.json"))["usage"]; ok {
		t.Error("usage before the gateway said any")
	}
	e.gw.SetGood(first)
	e.gw.SetUsage(&linkv1.AgentUsage{Today: &corev1.Usage{InputTokens: 48210, OutputTokens: 9120, CacheReadTokens: 1904000, CacheWriteTokens: 61200}, Month: &corev1.Usage{InputTokens: 903400}})
	e.waitStatus("agent.json", map[string]string{"lastGood": `"` + first[:7] + `"`, "usage": `{"today":{"inputTokens":48210,"outputTokens":9120,"cacheReadTokens":1904000,"cacheWriteTokens":61200},"month":{"inputTokens":903400,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0}}`})
	b, err := os.ReadFile(e.status("agent.json"))
	var got bytes.Buffer
	if err := errors.Join(err, json.Compact(&got, b)); err != nil {
		t.Fatal(err)
	}
	if want := `{"live":"` + first[:7] + `","lastGood":"` + first[:7] + `","selfEdit":true,"template":{"name":"code-maintainer","version":3,"latest":4},` +
		`"models":["claude-opus-5-6","gpt-6.3-astra"],"mcpServers":[],"secrets":[{"name":"GITHUB_TOKEN","hosts":["api.github.com","github.com"]},{"name":"SENTRY_DSN","hosts":null}],"setup":{"state":"completed","error":null},"usage":{"today":`; !strings.HasPrefix(got.String(), want) {
		t.Errorf("agent.json is\n%s\nwant\n%s...", got.String(), want)
	}
}

func TestRunTellsWhatIsNotLive(t *testing.T) {
	e := newDirectoryEnv(t)
	e.gw.OpenSession("ses_1", "")
	m := e.gw.UserText("ses_1", "Look at today's issues")
	a := e.op.Next(t)
	a.NextCall(t).Return(nil)
	a.Emit(threadStarted("hs_1"), turnStarted(types.OriginUser))
	e.gw.WaitLog("ses_1", "message.accepted main "+m)
	for _, name := range []string{"AGENTS.md", "\xff.md"} {
		if err := os.WriteFile(filepath.Join(e.paths.PaddockHome(), name), []byte("Be kind.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	a.Emit(textMessage("main", "done"), turnEnded(types.OutcomeCompleted))
	c := a.NextCall(t)
	if text := c.Messages[0].GetSystem().GetText(); c.Method != "StartTurn" || !strings.Contains(text, "~/.paddock has changes that are not live, so they have no effect:\n  ## main\n   M AGENTS.md\n  ?? �.md\nTo put them into effect, commit them on main, then git push. It says what is in the way. If you are not done, ignore this.") {
		t.Fatalf("the session got %s %s", c.Method, text)
	}
	c.Return(nil)
	a.Emit(turnStarted(types.OriginSystem))
	e.waitStatus("sessions/ses_1.json", map[string]string{"state": `"running"`, "wokenBy": `{"notice":"change_not_live"}`, "lastTurn": `{"state":"completed","reason":null}`})
	e.git("commit", "-qam", "Be kind")
	a.Emit(textMessage("main", "it is live"), turnEnded(types.OutcomeCompleted))
	e.waitStatus("sessions/ses_1.json", map[string]string{"state": `"idle"`})
	e.waitStatus("agent.json", map[string]string{"live": `"` + e.git("rev-parse", "HEAD")[:7] + `"`})
	if n := e.gw.Queued("ses_1"); len(n) != 0 {
		t.Errorf("told again: %v", n)
	}
}
