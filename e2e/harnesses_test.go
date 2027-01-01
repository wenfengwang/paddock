// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"

	"github.com/wenfengwang/paddock/internal/agentdir"
)

type harness struct {
	name     string
	model    string
	question string
}

var harnesses = []harness{
	{name: "claude-code", model: "claude-sonnet-5-5",
		question: "Use the AskUserQuestion tool to ask me one question, 'Which color?', with exactly the options red and blue. After I answer, reply with only the color I chose."},
	{name: "codex", model: "gpt-5.5",
		question: "Call request_user_input with one question, id 'color', header 'Color', question 'Which color?', options red and blue. After the answer, reply with only the color chosen."},
	{name: "pi", model: "claude-sonnet-5-5",
		question: "Call the ask_user tool with one question: id 'color', prompt 'Which color?', options red (id 'r') and blue (id 'b'). After the tool returns, reply with only the color I chose."},
	{name: "native", model: "gpt-5.5",
		question: "Use the AskUser tool to ask one question, 'Which color?', with exactly the options red and blue. After I answer, reply with only the color I chose."},
}

func (h harness) selected() bool {
	if only := os.Getenv("PADDOCK_E2E_HARNESS"); only != "" {
		return only == h.name
	}
	return h.name != "native"
}

func TestHarnessSelection(t *testing.T) {
	for only, want := range map[string]string{"": "claude-code,codex,pi", "pi": "pi", "native": "native"} {
		t.Setenv("PADDOCK_E2E_HARNESS", only)
		var got []string
		for _, h := range harnesses {
			if h.selected() {
				got = append(got, h.name)
			}
		}
		if strings.Join(got, ",") != want {
			t.Fatalf("PADDOCK_E2E_HARNESS=%q selected %v, want %s", only, got, want)
		}
	}
}

func local() bool { return os.Getenv("PADDOCK_E2E_LOCAL_OPENAI_MODEL") != "" }

func (h harness) localProvider() string {
	if h.name == "claude-code" {
		return "anthropic"
	}
	return "openai"
}

func (h harness) modelFor() string {
	if local() {
		return os.Getenv("PADDOCK_E2E_LOCAL_" + strings.ToUpper(h.localProvider()) + "_MODEL")
	}
	if m := os.Getenv("PADDOCK_E2E_MODEL_" + strings.ToUpper(strings.ReplaceAll(h.name, "-", "_"))); m != "" {
		return m
	}
	return h.model
}

const instructions = "You are an agent in paddock's end-to-end test. Do exactly what each message asks, use your tools to act, and keep every reply short.\n"

func modelConfig(harness, model string) string {
	config := "model: " + model
	if harness == "claude-code" && local() {
		config += "\n  small_model: " + model
	}
	return config
}

func checkLocalUsage(t *testing.T, l *agentLog, h harness) {
	t.Helper()
	if !local() {
		return
	}
	provider, model := h.localProvider(), h.modelFor()
	ctx := ctxFor(t, callTimeout)
	for {
		u, err := l.c.Agent(l.id).Usage(ctx, paddock.UsageQuery{Group: []paddock.UsageGroup{paddock.UsageGroupProvider, paddock.UsageGroupModel, paddock.UsageGroupMode}})
		if err != nil {
			t.Fatalf("read model usage: %v", err)
		}
		calls := slices.DeleteFunc(u.Rows, func(r paddock.UsageRow) bool { return r.Requests == 0 })
		if len(calls) > 0 {
			for _, m := range calls {
				t.Logf("%s usage: %s/%s, %d calls, tokens %+v", l.label, *m.Provider, *m.Model, m.Requests, m.Usage)
				if *m.Provider != provider || *m.Model != model || m.Requests <= m.Errors {
					t.Fatalf("want successful requests for %s/%s, got %+v", provider, model, m)
				}
				if h.name == "native" && m.Mode != nil {
					t.Fatalf("native usage mode = %q, want standard", *m.Mode)
				}
			}
			return
		}
		if ctx.Err() != nil {
			t.Fatal("no model usage recorded")
		}
		time.Sleep(time.Second)
	}
}

func TestLocalReleaseModels(t *testing.T) {
	data, err := os.ReadFile("release-models.txt")
	if err != nil {
		t.Fatal(err)
	}
	models := strings.Fields(string(data))
	if len(models) != 2 {
		t.Fatalf("release models %q, want a Claude model and an OpenAI model", models)
	}
	t.Setenv("PADDOCK_E2E_LOCAL_ANTHROPIC_MODEL", models[0])
	t.Setenv("PADDOCK_E2E_LOCAL_OPENAI_MODEL", models[1])
	for _, h := range harnesses {
		t.Setenv("PADDOCK_E2E_MODEL_"+strings.ToUpper(strings.ReplaceAll(h.name, "-", "_")), "other")
		model := models[1]
		if h.name == "claude-code" {
			model = models[0]
		}
		doc := featureDoc("features", h.name, h.modelFor())
		d, problems, err := agentdir.Read(agentdir.Map(map[string][]byte{agentdir.FileName: []byte(doc)}))
		if err != nil || len(problems) > 0 {
			t.Fatalf("%s: %v %v", h.name, problems, err)
		}
		if d.Harness != h.name || d.Config.GetModel() != model || d.Config.GetPermissionMode() != "bypass" || d.Config.Speed != nil {
			t.Errorf("%s: want %s with explicit bypass and no speed override:\n%s", h.name, model, doc)
		}
		if h.name == "claude-code" && d.Config.GetSmallModel() != model || h.name != "claude-code" && d.Config.SmallModel != nil {
			t.Errorf("%s: unexpected small model %s", h.name, d.Config.GetSmallModel())
		}
	}
}

func TestHarnesses(t *testing.T) {
	s := setup(t)
	for _, h := range harnesses {
		if !h.selected() {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			name := "e2e-" + h.name + "-" + run
			ref := createTemplate(t, s, name, featureDoc(name, h.name, h.modelFor()), map[string]string{"AGENTS.md": instructions})
			l, err := tryCreateAgentWith(t, s, h.name, paddock.CreateAgentRequest{Template: &ref, IdleSleepSeconds: paddock.Ptr[int64](600)})
			if err != nil {
				t.Fatalf("[%s] create agent: %v", h.name, err)
			}
			f := &flow{s: s, l: l, h: h, codename: "PELICAN-" + strings.ToUpper(h.name[:2]) + "-9"}
			f.firstTurn()
			f.question()
			f.sendToSession()
			f.restart()
			f.sleepAndWake()
			checkLocalUsage(t, l, h)
		})
	}
}

type flow struct {
	s        *stack
	l        *agentLog
	h        harness
	session  string
	codename string
	quietAt  int64
}

func (f *flow) main() sessionTarget { return sessionTarget{ID: &f.session} }

func (f *flow) firstTurn() {
	l := f.l
	l.t.Helper()
	r := l.send(sessionTarget{ExternalID: paddock.Ptr("main")}, "Remember the codename "+f.codename+
		" for later. Now create the file hello.txt containing exactly the line `hi from "+f.h.name+"` with your tools, then reply with only: done.")
	f.session = r.SessionID
	turn := l.turnOf(r.MessageID, 0)
	l.completed(turn)
	if len(l.messages(turn, paddock.MessageKindAssistantToolCall)) == 0 {
		l.fatalf("the first turn made no tool call")
	}
	b, err := l.c.Agent(l.id).Files.Read(ctxFor(l.t, callTimeout), "hello.txt", paddock.ReadOptions{})
	if err != nil || !strings.Contains(string(b.Data), "hi from "+f.h.name) {
		l.fatalf("hello.txt: %+v %v", b, err)
	}
	l.logf("first turn %s completed with a tool call", turn)
}

func (f *flow) question() {
	l := f.l
	l.t.Helper()
	r := l.send(f.main(), f.h.question)
	turn := l.turnOf(r.MessageID, 0)
	asked := l.wait("session.question.asked", 0, turnTimeout, func(e paddock.Event) bool {
		return inTurn(paddock.EventTypeSessionQuestionAsked, turn)(e) || inTurn(paddock.EventTypeSessionTurnEnded, turn)(e)
	})
	if asked.Type != paddock.EventTypeSessionQuestionAsked {
		l.fatalf("turn %s ended without asking a question", turn)
	}
	answers := map[string]paddock.QuestionAnswer{}
	for _, q := range decode[paddock.SessionQuestionAskedData](l, asked).Questions {
		for _, o := range q.Options {
			if strings.Contains(strings.ToLower(o.Label), "blue") {
				answers[q.ID] = paddock.QuestionAnswer{OptionIDs: []string{o.ID}}
			}
		}
	}
	if len(answers) != 1 {
		l.fatalf("no single question offers blue: %s", asked.Data)
	}
	if _, err := l.c.Session(f.session).Answer(ctxFor(l.t, callTimeout), asked.ID, paddock.AnswerRequest{Answers: &answers}); err != nil {
		l.fatalf("answer: %v", err)
	}
	l.completed(turn)
	if reply := l.reply(turn); !strings.Contains(strings.ToLower(reply), "blue") {
		l.fatalf("the reply after the answer is %q, want blue", reply)
	}
	l.logf("question %s answered", asked.ID)
}

func (f *flow) sendToSession() {
	l := f.l
	l.t.Helper()
	word := "HERON-" + strings.ToUpper(f.h.name[:2])
	r := l.send(sessionTarget{ExternalID: paddock.Ptr("sender")}, `Call the session_send tool of the paddock tool server with name "receiver" and text "Reply with only the word `+word+`." Then reply with only: sent.`)
	l.completed(l.turnOf(r.MessageID, 0))
	created := l.wait("the session of the name receiver", 0, callTimeout, func(e paddock.Event) bool {
		return e.Type == paddock.EventTypeSessionLifecycleCreated && deref(decode[paddock.SessionLifecycleCreatedData](l, e).ExternalID) == "receiver"
	})
	queued := l.wait("the message for it", created.Seq, callTimeout, is(paddock.EventTypeMessageQueued, *created.SessionID))
	message := decode[paddock.MessageQueuedData](l, queued).Message
	if queued.Actor.Kind != paddock.ActorKindAgent || deref(queued.Actor.ID) != r.SessionID || !strings.Contains(message.Text, word) {
		l.fatalf("the session receiver got %q from %s %s", message.Text, queued.Actor.Kind, deref(queued.Actor.ID))
	}
	turn := l.turnOf(message.ID, 0)
	l.completed(turn)
	if reply := l.reply(turn); !strings.Contains(reply, word) {
		l.fatalf("the session receiver answered %q, want %s", reply, word)
	}
	l.logf("session %s sent a message to session %s, which answered it", r.SessionID, *created.SessionID)
}

func (f *flow) restart() {
	l := f.l
	l.t.Helper()
	r := l.send(f.main(), "Run the shell command `while [ ! -f go.marker ]; do sleep 1; done` with your shell tool in the foreground and wait for it to finish, then reply with only: awake.")
	turn := l.turnOf(r.MessageID, 0)
	l.wait("the sleep's tool call", 0, turnTimeout, func(e paddock.Event) bool {
		return inTurn(paddock.EventTypeMessageCreated, turn)(e) && strings.Contains(string(e.Data), string(paddock.MessageKindAssistantToolCall))
	})
	res, err := l.c.Agent(l.id).Exec.Run(ctxFor(l.t, callTimeout), paddock.ExecRequest{
		Command: []string{"sh", "-c", `if [ -n "${PADDOCK_ROOT:-}" ]; then "$PADDOCK_ROOT/opt/paddock/bin/current/paddockd" restart; ` +
			`else sudo -n /opt/paddock/bin/current/paddockd restart; fi`}})
	if err != nil || res.ExitCode == nil || *res.ExitCode != 0 {
		l.fatalf("paddockd restart: %+v %v", res, err)
	}
	ended, d := l.ended(turn, turnTimeout)
	if _, err := l.c.Agent(l.id).Files.Write(ctxFor(l.t, callTimeout), "go.marker", strings.NewReader("go\n")); err != nil {
		l.fatalf("write go.marker: %v", err)
	}
	if d.Outcome != paddock.SessionTurnEndedDataOutcomeInterrupted || deref(d.Reason) != "daemon_restart" {
		l.fatalf("the restarted turn ended %s (%s)", d.Outcome, deref(d.Reason))
	}
	cont := l.wait("the continuation", ended.Seq, turnTimeout, func(e paddock.Event) bool {
		if !is(paddock.EventTypeSessionTurnStarted, f.session)(e) {
			return false
		}
		o := decode[paddock.SessionTurnStartedData](l, e).Origin
		return o != nil && *o == paddock.SessionTurnStartedDataOriginSystem
	})
	f.quietAt = l.completed(*cont.TurnID).Seq
	l.logf("turn %s interrupted by the restart, continued in %s", turn, *cont.TurnID)
}

func (f *flow) sleepAndWake() {
	l := f.l
	l.t.Helper()
	slept := l.wait("agent.sandbox.slept", f.quietAt, sleepTimeout, is(paddock.EventTypeAgentSandboxSlept, ""))
	got, err := sessionLive(ctxFor(l.t, callTimeout), l.c.Session(f.session))
	if err != nil || got == nil || got.CheckedAt == "" {
		l.fatalf("a sleeping session's last live facts: %+v %v", got, err)
	}
	r := l.send(f.main(), "What is the codename I asked you to remember? Reply with only the codename.")
	woke := l.wait("agent.sandbox.woke", slept.Seq, turnTimeout, is(paddock.EventTypeAgentSandboxWoke, ""))
	if d := decode[paddock.AgentSandboxWokeData](l, woke); d.Trigger != paddock.AgentSandboxWokeDataTriggerMessage {
		l.fatalf("woke for %s", d.Trigger)
	}
	turn := l.turnOf(r.MessageID, 0)
	l.completed(turn)
	if reply := l.reply(turn); !strings.Contains(strings.ToUpper(reply), f.codename) {
		l.fatalf("after the wake the agent answered %q, want %s", reply, f.codename)
	}
	mains := l.all(func(e paddock.Event) bool {
		return is(paddock.EventTypeSessionThreadStarted, f.session)(e) &&
			decode[paddock.SessionThreadStartedData](l, e).Kind == paddock.SessionThreadStartedDataKindMain
	})
	if len(mains) != 1 {
		l.fatalf("the session started %d main conversations, want one reopened", len(mains))
	}
	l.logf("slept at %d, woke at %d, and the conversation resumed", slept.Seq, woke.Seq)
}
