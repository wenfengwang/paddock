// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// The e2e tests drive the pinned Codex CLI against the real model with the
// credentials of .harness-local/codex.env. They run with AGENTSDK_E2E=1:
//
//	AGENTSDK_E2E=1 go test -run TestE2E ./internal/codexadapter/ -v
//
// Prompts are short and every turn runs at low reasoning effort on the
// second model (AGENTSDK_SECOND_MODEL, else Codex's default).

const e2eTurnTimeout = 3 * time.Minute

type e2e struct {
	t      *testing.T
	env    testenv.HarnessEnv
	a      *session
	launch adaptercore.Launch
	model  string
}

// openE2E skips unless AGENTSDK_E2E=1, prepares an isolated CODEX_HOME
// logged in with the real key, with config in its config.toml, and opens an
// adapter on it.
func openE2E(t *testing.T, config ...string) *e2e {
	t.Helper()
	if os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_E2E=1 to run against the pinned Codex CLI and the real model")
	}
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	env := testenv.CodexEnv(t)
	appendConfig(t, env.Home, strings.Join(append([]string{"model_reasoning_effort = \"low\"\n"}, config...), "\n"))
	e := &e2e{t: t, env: env, model: env.SecondModel, launch: adaptercore.Launch{Launch: adapter.Launch{WorkDir: t.TempDir(), Home: env.Home},
		Testing: adaptercore.Testing{Command: filepath.Join(testenv.ToolsBin(t), "codex")}}}
	e.open()
	t.Cleanup(func() { e.closeAndCheck() })
	return e
}

func (e *e2e) open() {
	if err := e.goOn(nil); err != nil {
		e.t.Fatal(err)
	}
}

// goOn opens Codex on a conversation, or without one on a new one.
func (e *e2e) goOn(conversation *string) error {
	a := openWith(e.t, e.launch, adapter.Options{Conversation: conversation}, &corev1.Config{Model: adaptercore.Optional(e.model)})
	a.Timeout = time.Minute
	if _, err := a.Settle(); err != nil {
		return err
	}
	e.a = a
	return nil
}

// closeAndCheck closes the adapter and fails when a process of this
// CODEX_HOME (the app-server, or a command it ran) is still alive.
func (e *e2e) closeAndCheck() {
	e.t.Helper()
	if err := e.a.Close(); err != nil {
		e.t.Errorf("Close = %v", err)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		left := codexProcesses(e.env.Home)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			e.t.Errorf("processes left after Close: %s", strings.Join(left, "; "))
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func appendConfig(t *testing.T, home, lines string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(home, "config.toml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("\n" + lines); err != nil {
		t.Fatal(err)
	}
}

// codexProcesses lists the live processes whose environment carries
// CODEX_HOME=home: the app-server and the commands it started.
func codexProcesses(home string) []string {
	entries, _ := os.ReadDir("/proc")
	var out []string
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if err != nil || !strings.Contains("\x00"+string(env)+"\x00", "\x00CODEX_HOME="+home+"\x00") {
			continue
		}
		if stat, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); strings.Contains(string(stat), ") Z ") {
			continue // a zombie has exited
		}
		cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		out = append(out, fmt.Sprintf("%d %s", pid, strings.ReplaceAll(string(cmd), "\x00", " ")))
	}
	return out
}

func (e *e2e) ctx(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	e.t.Cleanup(cancel)
	return ctx
}

// wait waits up to d for the first event match accepts.
func (e *e2e) wait(d time.Duration, what string, match func(adapter.Event) bool) adapter.Event {
	e.t.Helper()
	calls := e.a.Timeout
	e.a.Timeout = d
	defer func() { e.a.Timeout = calls }()
	return e.a.Next(what, match)
}

func (e *e2e) dump() string { return adaptertest.Describe(e.a.All()) }

func (e *e2e) startTurn(id, prompt string) {
	e.t.Helper()
	if err := e.a.StartTurn(text(id, prompt)); err != nil {
		e.t.Fatalf("StartTurn: %v", err)
	}
}

// turnEnded waits for the main thread's turn end.
func (e *e2e) turnEnded(d time.Duration) adapter.Event {
	e.t.Helper()
	return e.wait(d, "the main turn's end", on[turnEnded](types.MainThreadID))
}

func isToolCall(ev adapter.Event) bool {
	m, _ := ev.Data.(created)
	return ev.ThreadID == types.MainThreadID && m.GetMessage().GetToolCall() != nil
}

// results returns the text of the main thread's last assistant.text messages
// recorded so far.
func (e *e2e) results() []string {
	var out []string
	for _, ev := range e.a.All() {
		if m, _ := ev.Data.(created); ev.ThreadID == types.MainThreadID && m.GetMessage().GetAssistantText() != nil {
			out = append(out, m.Message.GetAssistantText().Text)
		}
	}
	return out
}

// conversation is what the main thread's first start says that it is.
func (e *e2e) conversation() *string {
	e.t.Helper()
	for _, ev := range e.a.All() {
		if d, is := ev.Data.(threadStarted); is && ev.ThreadID == types.MainThreadID {
			return d.HarnessSessionId
		}
	}
	return nil
}

func normalized(s string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(s)), ".!\"'`")
}

// TestE2ETurn: a turn with a real reply, its stream, the queries, and Close.
func TestE2ETurn(t *testing.T) {
	e := openE2E(t)
	if caps := Capabilities(); !caps.DeliverIntoRunningTurn || !caps.Tasks {
		t.Fatalf("Capabilities = %+v", caps)
	}
	e.startTurn("m1", "Reply with exactly: ok")
	started := e.wait(e2eTurnTimeout, "main TurnStarted", on[turnStarted](types.MainThreadID)).Data.(turnStarted)
	if started.GetOrigin() != string(types.OriginUser) || started.HarnessTurnId == nil {
		t.Errorf("TurnStarted = %+v, want origin user with a harness turn id", started)
	}
	ended := e.turnEnded(e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	sum := ended.Data.(turnEnded).Summary
	if sum.Usage.InputTokens == 0 || sum.Usage.OutputTokens == 0 {
		t.Errorf("TurnEnded usage = %+v, want tokens", sum.Usage)
	}
	if sum.Context == nil || sum.Context.WindowTokens == 0 {
		t.Errorf("TurnEnded context = %+v, want the window", sum.Context)
	}

	pieces := map[string]string{}
	for _, d := range ofType[partial](e.a.All()) {
		pieces[d.MessageId] += d.Text
	}
	var final *corev1.Message
	for _, d := range ofType[created](e.a.All()) {
		if d.Message.GetAssistantText() != nil {
			final = d.Message
		}
	}
	if id := e.conversation(); id == nil || *id == "" {
		t.Errorf("the main thread started with the harness session id %v", id)
	}
	if final == nil {
		t.Fatalf("no last assistant.text; events %s", e.dump())
	}
	reply := final.GetAssistantText().Text
	if normalized(reply) != "ok" {
		t.Errorf("reply = %q, want ok", reply)
	}
	if pieces[final.Id] != reply {
		t.Errorf("the pieces of %s = %q, want %q", final.Id, pieces[final.Id], reply)
	}

	live := e.a.Live()
	if c := live.Context; c.WindowTokens == 0 || c.GetUsedTokens() == 0 {
		t.Errorf("Context = %+v, want a window and used tokens", c)
	}
	if env := e.a.Env(); env["CODEX_HOME"] != e.env.Home || env["PATH"] == "" {
		t.Errorf("Env: CODEX_HOME=%q PATH set=%v; want this CODEX_HOME", env["CODEX_HOME"], env["PATH"] != "")
	}
	if model := live.GetModel(); model == "" || (e.env.SecondModel != "" && model != e.env.SecondModel) {
		t.Errorf("Model = %q; want %q", model, e.env.SecondModel)
	}
	if live.GetPermissionMode() != bypass || live.SmallModel == nil {
		t.Errorf("PermissionMode = %q, want bypass; SmallModel = %v, want a statement that there is none", live.GetPermissionMode(), live.SmallModel)
	}
	if err := e.a.SetSmallModel("x"); !errors.Is(err, types.ErrUnsupported) {
		t.Errorf("SetSmallModel = %v, want ErrUnsupported", err)
	}
	// The check of Close (closeAndCheck) finds the app-server by its
	// CODEX_HOME: make sure it does while the adapter runs.
	if procs := codexProcesses(e.env.Home); len(procs) == 0 {
		t.Errorf("no process with this CODEX_HOME while the adapter runs")
	}
}

// TestE2EQueries: MCP servers and skills as the real app-server reports
// them, once the config has one of each.
func TestE2EQueries(t *testing.T) {
	e := openE2E(t)
	cmd, args := testenv.EchoMCPServer(t)
	skill := "---\nname: e2e-greeting\ndescription: Says hello for the e2e test.\n---\n\nSay hello.\n"
	refused := e.a.Set(func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{{Name: "echo", Kind: string(types.MCPStdio), Command: cmd, Args: &corev1.StringList{Values: args}, Enabled: true}}
		now.Skills = []*corev1.SkillConfig{{Name: "e2e-greeting", Files: map[string][]byte{"SKILL.md": []byte(skill)}, Enabled: true}}
	})
	if len(refused) != 0 {
		t.Fatalf("Codex refuses %v", refused)
	}
	var echo *corev1.LiveMCPServer
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		for _, s := range e.a.Live().McpServers.GetValues() {
			if s.Name == "echo" {
				echo = s
			}
		}
		if echo.GetState() == string(types.MCPLoaded) || time.Now().After(deadline) {
			break
		}
	}
	if echo.GetState() != string(types.MCPLoaded) || len(echo.Tools.GetValues()) == 0 {
		t.Errorf("the server echo is %v, want it loaded with tools", echo)
	}
	skills := e.a.Live().Skills.GetValues()
	i := slices.IndexFunc(skills, func(s *corev1.LiveSkill) bool { return s.Name == "e2e-greeting" })
	if i < 0 || !skills[i].Enabled || skills[i].GetDescription() != "Says hello for the e2e test." {
		t.Errorf("the skills are %v, want e2e-greeting enabled with the description of its SKILL.md", skills)
	}
	if env := e.a.Env(); env["CODEX_HOME"] != e.env.Home {
		t.Errorf("Env before a turn: CODEX_HOME=%q", env["CODEX_HOME"])
	}
}

// TestE2EDeliver steers a message into a running turn.
func TestE2EDeliver(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Run the shell command `sleep 6` (wait for it to finish), then reply with exactly: first")
	e.wait(e2eTurnTimeout, "the sleep tool call", isToolCall)
	if err := e.a.Deliver(text("m2", "Change of plan: your final reply must be exactly: steered")); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	ended := e.turnEnded(e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	res := e.results()
	if len(res) == 0 || normalized(res[len(res)-1]) != "steered" {
		t.Errorf("results = %q, want the last to be steered", res)
	}
	if err := e.a.Deliver(text("m3", "late")); err == nil {
		t.Errorf("Deliver after the turn ended = nil, want an error")
	}
}

// TestE2EStopTurnTask stops a turn while a long command runs: the turn ends
// stopped, the command survives as a task, and StopTask ends it.
func TestE2EStopTurnTask(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Run the shell command `sleep 137` and wait for it to finish, then reply with exactly: done")
	e.wait(e2eTurnTimeout, "the sleep tool call", isToolCall)
	time.Sleep(2 * time.Second)
	e.a.StopTurn()
	if ended := e.turnEnded(time.Minute); endOf(ended) != types.OutcomeStopped {
		t.Fatalf("TurnEnded = %+v, want stopped; events %s", ended, e.dump())
	}
	task := e.wait(time.Minute, "TaskStarted", on[taskStarted]("")).Data.(taskStarted)
	if !strings.Contains(task.GetCommand(), "sleep 137") {
		t.Errorf("TaskStarted = %+v, want the sleep command", task)
	}
	time.Sleep(2 * time.Second)
	if runs := e.a.Runs(); !slices.Contains(runs, task.TaskId) {
		t.Fatalf("%v run after StopTurn, want also %s", runs, task.TaskId)
	}
	for _, d := range ofType[taskEnded](e.a.All()) {
		if d.TaskId == task.TaskId {
			t.Fatalf("task ended before StopTask: %+v", d)
		}
	}
	if err := e.a.StopTask(e.ctx(time.Minute), task.TaskId); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	end := e.wait(time.Minute, "TaskEnded", func(ev adapter.Event) bool {
		d, _ := ev.Data.(taskEnded)
		return d.GetTaskId() == task.TaskId
	}).Data.(taskEnded)
	if end.Outcome != string(types.OutcomeStopped) {
		t.Errorf("TaskEnded = %+v, want stopped", end)
	}
	if left := sleepProcesses("sleep 137"); len(left) > 0 {
		t.Errorf("the task's process is still alive after StopTask: %v", left)
	}
}

func sleepProcesses(marker string) []string {
	entries, _ := os.ReadDir("/proc")
	var out []string
	for _, ent := range entries {
		if _, err := strconv.Atoi(ent.Name()); err != nil {
			continue
		}
		cmd, _ := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
		stat, _ := os.ReadFile(filepath.Join("/proc", ent.Name(), "stat"))
		if strings.Contains(strings.ReplaceAll(string(cmd), "\x00", " "), marker) && !strings.Contains(string(stat), ") Z ") {
			out = append(out, ent.Name()+" "+strings.ReplaceAll(string(cmd), "\x00", " "))
		}
	}
	return out
}

// TestE2EReopen opens a new adapter (a new app-server) on an earlier
// conversation: the next turn sees the history.
func TestE2EReopen(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Remember the word kumquat. Reply with exactly: ok")
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v", ended)
	}
	session := e.conversation()
	if session == nil {
		t.Fatalf("no harness session id; events %s", e.dump())
	}
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}

	lost := "00000000-0000-0000-0000-000000000000"
	if err := e.goOn(&lost); !errors.Is(err, types.ErrConversationLost) {
		t.Errorf("Open with an unknown conversation = %v, want ErrConversationLost", err)
	}
	if err := e.goOn(session); err != nil {
		t.Fatalf("Open with the conversation: %v", err)
	}
	e.startTurn("m2", "Which word did I ask you to remember? Reply with that word only.")
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded after reopening = %+v; events %s", ended, e.dump())
	}
	if res := e.results(); len(res) == 0 || normalized(res[len(res)-1]) != "kumquat" {
		t.Errorf("results after reopening = %q, want kumquat", res)
	}
	if id := e.conversation(); id != nil && *id != *session {
		t.Errorf("the conversation after reopening is %s, want %s", *id, *session)
	}
}

// TestE2ESetModel switches the model before the first turn and runs the
// turn on it. The adapter starts on another model of Codex's catalog, so
// the switch to the second model is a real change.
func TestE2ESetModel(t *testing.T) {
	e := openE2E(t)
	ctx := e.ctx(e2eTurnTimeout)
	target := e.env.SecondModel
	if target == "" {
		t.Skip("AGENTSDK_SECOND_MODEL is not set in .harness-local/codex.env")
	}
	other := e.otherModel(ctx, target)
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	e.model = other
	e.open()

	if got := e.a.Live().GetModel(); got != other {
		t.Fatalf("Model = %q, want %q", got, other)
	}
	if err := e.a.SetModel("no-such-model-e2e"); err == nil {
		t.Logf("SetModel of an unknown model = nil: Codex accepts any model name until a turn uses it")
		if err := e.a.SetModel(other); err != nil {
			t.Fatalf("SetModel back: %v", err)
		}
	}
	if err := e.a.SetModel(target); err != nil {
		t.Fatalf("SetModel(%s): %v", target, err)
	}
	if got := e.a.Live().GetModel(); got != target {
		t.Fatalf("Model after SetModel = %q, want %q", got, target)
	}
	e.startTurn("m1", "Reply with exactly: ok")
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	if got := e.a.Live().GetModel(); got != target {
		t.Errorf("Model after the turn = %q, want %q", got, target)
	}
}

// otherModel returns a model of Codex's catalog other than not, preferring
// a small one.
func (e *e2e) otherModel(ctx context.Context, not string) string {
	e.t.Helper()
	models, err := pages[struct{ Model, ID string }](ctx, e.a.codex(), "model/list", map[string]any{})
	if err != nil {
		e.t.Fatal(err)
	}
	var pick string
	for _, m := range models {
		name := cmp.Or(m.Model, m.ID)
		if name == "" || name == not {
			continue
		}
		if pick == "" || (strings.Contains(name, "mini") && !strings.Contains(pick, "mini")) {
			pick = name
		}
	}
	if pick == "" {
		e.t.Skipf("model/list has no model other than %s: %+v", not, models)
	}
	return pick
}

// TestE2EIdleSubagent: a subagent whose run completed stays loaded for more
// input. After the parent's turn ends (and its subAgentActivity completion
// arrived), the child rests and has not ended, and StopThread on it returns
// nil (261 §2.1, §6.2).
func TestE2EIdleSubagent(t *testing.T) {
	e := openE2E(t)
	if err := os.WriteFile(filepath.Join(e.launch.WorkDir, "notes.txt"), []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.startTurn("m1", "Delegate this task to a subagent: count the lines of the file notes.txt in the current directory. Then report the number it found.")
	child := e.wait(e2eTurnTimeout, "a child ThreadStarted", isChildStarted).ThreadID
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	if slices.ContainsFunc(e.a.All(), on[threadEnded](child)) {
		t.Errorf("the child whose run completed ended; events %s", e.dump())
	}
	if got := e.a.Thread(child); got == nil || got.Running {
		t.Fatalf("the child is %+v, want one at rest", got)
	}
	if err := e.a.StopThread(e.ctx(time.Minute), child); err != nil {
		t.Errorf("StopThread on the idle child = %v, want nil", err)
	}
}

func isChildStarted(ev adapter.Event) bool {
	return on[threadStarted]("")(ev) && ev.ThreadID != types.MainThreadID
}

// stopMain stops the main turn, which Codex leaves blocked in its wait
// tool after the child it waits on is interrupted.
func (e *e2e) stopMain() {
	e.t.Helper()
	if slices.ContainsFunc(e.a.All(), on[turnEnded](types.MainThreadID)) {
		return
	}
	e.a.StopTurn()
	e.turnEnded(time.Minute)
}

// TestE2EStopRunningChild stops a child while it runs a command: the child
// ends stopped, and a second StopThread returns nil and reports nothing.
func TestE2EStopRunningChild(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Spawn exactly one sub-agent and give it this task: run the shell command `sleep 200; cat /proc/sys/kernel/random/uuid` in the foreground and then report the line that it printed. "+
		"Wait for it to finish, then report what it said.")
	child := e.wait(e2eTurnTimeout, "a child ThreadStarted", isChildStarted).ThreadID
	e.wait(2*time.Minute, "the child's tool call", func(ev adapter.Event) bool {
		m, _ := ev.Data.(created)
		return ev.ThreadID == child && m.GetMessage().GetToolCall() != nil
	})
	if err := e.a.StopThread(e.ctx(time.Minute), child); err != nil {
		t.Fatalf("StopThread on the running child = %v", err)
	}
	if end := e.wait(time.Minute, "the child's ThreadEnded", on[threadEnded](child)); end.Data.(threadEnded).Outcome != string(types.OutcomeStopped) {
		t.Errorf("child ThreadEnded = %+v, want stopped", end)
	}
	if err := e.a.StopThread(e.ctx(time.Minute), child); err != nil {
		t.Errorf("StopThread on the ended child = %v, want nil", err)
	}
	e.stopMain()
	ends := 0
	for _, ev := range e.a.All() {
		if on[threadEnded](child)(ev) {
			ends++
		}
	}
	if ends != 1 {
		t.Errorf("the child reported %d ThreadEnded, want one; events %s", ends, e.dump())
	}
}

// TestE2EStopChildBeforeFirstTurn stops a child as soon as it is spawned,
// before its first turn starts: the adapter holds the stop until that turn
// starts, and the child ends stopped.
func TestE2EStopChildBeforeFirstTurn(t *testing.T) {
	e := openE2E(t)
	e.startTurn("m1", "Spawn exactly one sub-agent and give it this task: run the shell command `sleep 200` in the foreground and then report done. "+
		"Wait for it to finish, then report what it said.")
	child := e.wait(e2eTurnTimeout, "a child ThreadStarted", isChildStarted).ThreadID
	if err := e.a.StopThread(e.ctx(time.Minute), child); err != nil {
		t.Fatalf("StopThread on the child just spawned = %v", err)
	}
	if end := e.wait(2*time.Minute, "the child's ThreadEnded", on[threadEnded](child)); end.Data.(threadEnded).Outcome != string(types.OutcomeStopped) {
		t.Errorf("child ThreadEnded = %+v, want stopped", end)
	}
	e.stopMain()
}

func TestE2ERestartBeforeFirstTurn(t *testing.T) {
	e := openE2E(t)
	model := e.model
	if model == "" {
		model = e.otherModel(e.ctx(2*time.Minute), "")
	}
	if err := e.a.SetModel(model); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	e.a.Works()
	before := e.a.codex()
	if err := e.a.SetRules([]string{`prefix_rule(pattern=["ls"], decision="allow")`}, nil); err != nil {
		t.Fatalf("SetRules: %v", err)
	}
	e.startTurn("m1", "Remember the word quince. Reply with exactly: ok")
	if ended := e.turnEnded(e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", ended, e.dump())
	}
	if e.a.codex() == before {
		t.Fatal("the rules change did not restart the app-server before the first turn")
	}
	if starts := ofType[threadStarted](e.a.All()); len(starts) != 1 || starts[0].HarnessSessionId == nil {
		t.Fatalf("main ThreadStarted = %+v, want one; events %s", starts, e.dump())
	}
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.goOn(e.conversation()); err != nil {
		t.Fatalf("Open with the conversation of the first turn: %v", err)
	}
}

func TestE2ECompactFirst(t *testing.T) {
	e := openE2E(t)
	if err := e.a.Compact(compactMessage("c1")); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	e.turnEnded(e2eTurnTimeout)
	session := e.conversation()
	if session == nil {
		t.Fatalf("no main ThreadStarted; events %s", e.dump())
	}
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.goOn(session); err != nil {
		t.Fatalf("Open with the conversation of the compaction: %v", err)
	}
}
