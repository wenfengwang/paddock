// SPDX-License-Identifier: Apache-2.0

package claudeadapter

// End-to-end tests against the pinned Claude Code CLI and a real model. They
// run only with AGENTSDK_E2E=1 and the credentials in .harness-local, and
// use the second (small) model with one-line prompts to keep spend small.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const e2eTurnTimeout = 3 * time.Minute

const okPrompt = "Reply with exactly the word ok and nothing else. Do not use any tools."

// e2e is one test's real Claude Code session.
type e2e struct {
	t      *testing.T
	home   string
	work   string
	second string
	a      *session
}

func requireE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_E2E=1 to run against the pinned CLIs")
	}
}

// newE2E prepares an isolated Claude Code home and working directory and
// opens an adapter on them. Every adapter it opens is closed at the end of
// the test, and no claude process may outlive its Close.
func newE2E(t *testing.T) *e2e {
	t.Helper()
	requireE2E(t)
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	env := testenv.ClaudeEnv(t)
	if env.SecondModel == "" {
		t.Fatalf("testenv: .harness-local/claude.env does not set %s", testenv.SecondModelVar)
	}
	e := &e2e{t: t, home: env.Home, work: t.TempDir(), second: env.SecondModel}
	e.open()
	return e
}

func (e *e2e) open() {
	e.t.Helper()
	if err := e.openWith(adapter.Options{}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *e2e) openWith(o adapter.Options) error {
	e.t.Helper()
	w := watchClaude(e.t)
	a := sessionOf(e.t, nil, realClaude(e.t, e.home, e.work), o, &corev1.Config{})
	a.Timeout = e2eTurnTimeout
	if _, err := a.Settle(); err != nil {
		w.requireGone(e.t)
		return err
	}
	e.a = a
	e.t.Cleanup(func() {
		if err := a.Close(); err != nil {
			e.t.Errorf("Close: %v", err)
		}
		w.requireGone(e.t)
	})
	return nil
}

func realClaude(t *testing.T, home, work string) adaptercore.Launch {
	return adaptercore.Launch{Launch: adapter.Launch{WorkDir: work, Home: home},
		Testing: adaptercore.Testing{Command: filepath.Join(testenv.ToolsBin(t), "claude")}}
}

// useSecond switches the session to the small model before any turn.
func (e *e2e) useSecond(ctx context.Context) {
	e.t.Helper()
	if err := e.a.SetModel(e.second); err != nil {
		e.t.Fatalf("SetModel(%s): %v", e.second, err)
	}
}

func e2eCtx(t *testing.T, d time.Duration) context.Context {
	c, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return c
}

// waitFor returns the first event after index from that matches, waiting up
// to d.
func (e *e2e) waitFor(what string, from int, d time.Duration, match func(adapter.Event) bool) (adapter.Event, int) {
	e.t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		evs := e.a.All()
		for i := from; i < len(evs); i++ {
			if match(evs[i]) {
				return evs[i], i
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.dump()
	e.t.Fatalf("no %s within %v", what, d)
	return adapter.Event{}, 0
}

func (e *e2e) dump() {
	e.t.Log(adaptertest.Describe(e.a.All()))
}

func (e *e2e) mainEnd(from int, d time.Duration) (adapter.Event, int) {
	e.t.Helper()
	return e.waitFor("the main turn's end", from, d, mainTurnEnded)
}

func msgText(m *corev1.Message) string { return m.GetAssistantText().GetText() }

func toolCall(m *corev1.Message) (string, map[string]any) {
	return m.GetToolCall().GetRawName(), m.GetToolCall().GetInput().GetStructValue().AsMap()
}

// mainMessages returns the main thread's messages among evs.
func mainMessages(evs []adapter.Event) []*corev1.Message {
	var out []*corev1.Message
	for _, ev := range evs {
		if m, ok := ev.Data.(created); ok && ev.ThreadID == types.MainThreadID {
			out = append(out, m.Message)
		}
	}
	return out
}

func lastResult(evs []adapter.Event) *corev1.Message {
	var out *corev1.Message
	for _, m := range mainMessages(evs) {
		if m.Kind == string(types.KindAssistantText) {
			out = m
		}
	}
	return out
}

// TestE2ETurnCompleted runs one real turn: TurnStarted, a streamed reply
// whose TextDelta keys match the final message, and TurnEnded completed with
// usage and cost.
func TestE2ETurnCompleted(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	if err := e.a.StartTurn(text("m1", okPrompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	ended, _ := e.mainEnd(0, e2eTurnTimeout)
	evs := e.a.All()

	var sessionID string
	var started bool
	for _, ev := range evs {
		switch data := ev.Data.(type) {
		case threadStarted:
			if ev.ThreadID == types.MainThreadID && data.HarnessSessionId != nil {
				sessionID = *data.HarnessSessionId
			}
		case turnStarted:
			if ev.ThreadID == types.MainThreadID {
				if data.GetOrigin() != string(types.OriginUser) {
					t.Errorf("TurnStarted.Origin = %q, want user", data.GetOrigin())
				}
				started = true
			}
		}
	}
	if sessionID == "" {
		t.Error("no main ThreadStarted with a harness session id")
	}
	if !started {
		t.Error("no main TurnStarted")
	}
	if endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	s := ended.Data.(turnEnded).Summary
	if s.Usage.OutputTokens <= 0 || s.Usage.InputTokens+s.Usage.CacheReadTokens+s.Usage.CacheWriteTokens <= 0 {
		t.Errorf("Summary.Usage = %+v, want input and output tokens", s.Usage)
	}
	if s.CostUsd == nil || *s.CostUsd <= 0 {
		t.Errorf("Summary.CostUsd = %v, want > 0", s.CostUsd)
	}
	if s.Context == nil || s.Context.WindowTokens <= 0 {
		t.Errorf("Summary.Context = %+v, want a context window", s.Context)
	}

	res := lastResult(evs)
	if res == nil {
		e.dump()
		t.Fatal("no last assistant.text on the main thread")
	}
	got := strings.ToLower(strings.TrimSpace(msgText(res)))
	if !strings.Contains(got, "ok") {
		t.Errorf("last assistant.text = %q, want ok", got)
	}
	var pieces strings.Builder
	for _, ev := range evs {
		if d, ok := ev.Data.(partial); ok && d.MessageId == res.Id {
			if ev.ThreadID != types.MainThreadID || d.Kind != string(types.KindAssistantText) {
				t.Errorf("TextDelta = %+v, want main assistant.text", ev)
			}
			pieces.WriteString(d.Text)
		}
	}
	if pieces.String() != msgText(res) {
		t.Errorf("TextDelta of %s = %q, want the final text %q", res.Id, pieces.String(), msgText(res))
	}
}

// TestE2EModel reads the model, switches to the second model and reads it
// back.
func TestE2EModel(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, time.Minute)
	before := e.a.Live().GetModel()
	t.Logf("default model %q", before)
	if before == "" {
		t.Error("the model is \"\", want Claude Code's default model")
	}
	e.useSecond(ctx)
	if after := e.a.Live().GetModel(); after != e.second {
		t.Errorf("the model after SetModel = %q, want %q", after, e.second)
	}
	var changed bool
	for _, ev := range e.a.All() {
		if h, ok := ev.Data.(harnessChanged); ok && h.Sections.GetModel() == e.second {
			changed = true
		}
	}
	if !changed {
		t.Error("no HarnessChanged with the new model")
	}
}

// TestE2EQueries reads the facts and the work of an idle harness.
func TestE2EQueries(t *testing.T) {
	e := newE2E(t)

	facts := e.a.Live()
	if c := facts.Context; c.GetWindowTokens() <= 0 || c.GetUsedTokens() <= 0 || c.GetUsedTokens() > c.GetWindowTokens() {
		t.Errorf("the context has %d of %d used, want 0 < used <= window", c.GetUsedTokens(), c.GetWindowTokens())
	}
	if len(facts.Context.GetBreakdown().GetValues()) == 0 {
		t.Error("the context's breakdown is empty")
	}
	if env := e.a.Env(); env["PATH"] == "" || env["CLAUDE_CONFIG_DIR"] != e.home {
		t.Errorf("Env: PATH set %v, CLAUDE_CONFIG_DIR %q, want PATH and %q", env["PATH"] != "", env["CLAUDE_CONFIG_DIR"], e.home)
	}
	if servers := facts.McpServers.GetValues(); len(servers) != 0 {
		t.Errorf("MCP servers = %+v, want none in a fresh home", servers)
	}
	if mode := facts.GetPermissionMode(); mode != string(types.PermissionBypass) {
		t.Errorf("the permission mode is %q, want bypass", mode)
	}
	if rules := facts.Rules; rules == nil || len(rules.Allow) != 0 || len(rules.Deny) != 0 {
		t.Errorf("rules = %+v; want none in a fresh session", rules)
	}
	if refused := e.a.Set(func(now *corev1.Config) {
		now.Env = map[string]string{"PADDOCK_E2E_VAR": "e2e-value"}
		now.Skills = []*corev1.SkillConfig{{Name: "e2e-skill", Enabled: true, Files: map[string][]byte{
			"SKILL.md": []byte("---\nname: e2e-skill\ndescription: An end-to-end test skill.\n---\nSay hello.\n"),
		}}}
	}); len(refused) != 0 {
		t.Fatalf("refused %v", refused)
	}
	if v := e.a.Env()["PADDOCK_E2E_VAR"]; v != "e2e-value" {
		t.Errorf("Env[PADDOCK_E2E_VAR] = %q once it is set, want e2e-value", v)
	}
	skills := e.a.Live().Skills.GetValues()
	if i := slices.IndexFunc(skills, func(s *corev1.LiveSkill) bool { return s.Name == "e2e-skill" }); i < 0 || !skills[i].Enabled {
		t.Errorf("skills = %+v, want e2e-skill enabled", skills)
	}

	if w := e.a.Works(); len(w.Threads) != 1 || w.Threads[0].Id != types.MainThreadID || w.Threads[0].Running || len(w.Tasks) != 0 {
		t.Errorf("Work = %+v, want only the main thread, at rest", w)
	}
}

// TestE2ERules starts no turn, so it needs no login and no model.
func TestE2ERules(t *testing.T) {
	requireE2E(t)
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9")
	t.Setenv("ANTHROPIC_API_KEY", "none")
	e := &e2e{t: t, home: t.TempDir(), work: t.TempDir()}
	e.open()
	want := &corev1.Rules{Allow: []string{"Bash(npm run test:*)", "mcp__github"}, Deny: []string{"Bash(git push:*)", "WebFetch", "Read(./secrets/**)"}}
	if err := e.a.SetRules(want.Allow, want.Deny); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"Bash(git push:*", "Bash(git push:*) ", "Bash()", "bash(git push:*)", "git push"} {
		for list, rules := range map[string]*corev1.Rules{"allow": {Allow: []string{"Bash(ls)", rule}}, "deny": {Allow: []string{"Bash(ls)"}, Deny: []string{rule}}} {
			if err := e.a.SetRules(rules.Allow, rules.Deny); err == nil || !strings.Contains(err.Error(), "the "+list+" rule `"+rule+"`.") {
				t.Errorf("SetRules(%q) = %v, want an error that quotes the %s rule %q", rules, err, list, rule)
			}
			if got := e.a.Live().Rules; !proto.Equal(got, want) {
				t.Errorf("the rules after a refusal = %q; want %q", got, want)
			}
		}
	}
}

// TestE2EGrep has the model search with Grep, which Claude Code leaves out of
// its default tools and the adapter adds: the call is a grep call, and its
// result carries Claude Code's report of the file that matches.
func TestE2EGrep(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	if err := os.WriteFile(filepath.Join(e.work, "notes.txt"), []byte("alpha\nzebra-needle-7\nomega\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := "Use the Grep tool, not Bash, to find the file that contains zebra-needle-7. Then reply with the file name only."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	ended, _ := e.mainEnd(0, e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	var call *corev1.Message
	for _, m := range mainMessages(e.a.All()) {
		if name, _ := toolCall(m); m.Kind == string(types.KindAssistantToolCall) && name == "Grep" {
			call = m
			break
		}
	}
	if call == nil {
		e.dump()
		t.Fatal("no Grep tool call on the main thread")
	}
	if tool := call.GetToolCall().Tool; tool != "grep" {
		t.Errorf("Grep call = %s, want tool grep", call)
	}
	if report := resultReports(e.a, types.MainThreadID)[call.Id]; !strings.Contains(report, "notes.txt") {
		e.dump()
		t.Errorf("Grep report = %s, want notes.txt", report)
	}
}

// TestE2EDeliver writes a message into a running turn, which folds it in.
func TestE2EDeliver(t *testing.T) {
	e := newE2E(t)
	if !Capabilities().DeliverIntoRunningTurn {
		t.Skip("Claude Code does not deliver into a running turn")
	}
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Use the Bash tool to run the command `sleep 6`. When it finishes, reply with a one-line answer."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	e.waitFor("Bash tool call", 0, e2eTurnTimeout, func(ev adapter.Event) bool {
		m, ok := ev.Data.(created)
		if !ok || m.Message.Kind != string(types.KindAssistantToolCall) {
			return false
		}
		name, _ := toolCall(m.Message)
		return name == "Bash"
	})
	start := time.Now()
	if err := e.a.Deliver(text("m2", "Your final reply must contain the word banana.")); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	t.Logf("Deliver taken after %v", time.Since(start))
	ended, _ := e.mainEnd(0, e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	var turns int
	for _, ev := range e.a.All() {
		if on[turnStarted](types.MainThreadID)(ev) {
			turns++
		}
	}
	if turns != 1 {
		t.Errorf("%d main TurnStarted, want the delivered message folded into one turn", turns)
	}
	res := lastResult(e.a.All())
	if res == nil || !strings.Contains(strings.ToLower(msgText(res)), "banana") {
		e.dump()
		t.Errorf("final result does not follow the delivered message: %+v", res)
	}
}

// TestE2EStopTurn stops a turn blocked in a long foreground command; it ends
// stopped quickly.
func TestE2EStopTurn(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Use the Bash tool to run the command `sleep 120` in the foreground (not in the background). Then reply with exactly ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	e.waitFor("Bash tool call", 0, e2eTurnTimeout, func(ev adapter.Event) bool {
		m, ok := ev.Data.(created)
		if !ok || m.Message.Kind != string(types.KindAssistantToolCall) {
			return false
		}
		name, _ := toolCall(m.Message)
		return name == "Bash"
	})
	time.Sleep(time.Second)
	e.a.StopTurn()
	if ended, _ := e.mainEnd(0, time.Minute); endOf(ended) != types.OutcomeStopped {
		t.Errorf("TurnEnded.Outcome = %q, want stopped", endOf(ended))
	}
	// The process survives the interrupt and takes the next turn.
	if err := e.a.StartTurn(text("m2", okPrompt)); err != nil {
		t.Fatalf("StartTurn after stop: %v", err)
	}
	e.waitFor("second main TurnStarted", 0, e2eTurnTimeout, func(ev adapter.Event) bool {
		s, ok := ev.Data.(turnStarted)
		return ok && ev.ThreadID == types.MainThreadID && len(s.Triggers) == 0 && s.GetOrigin() == string(types.OriginUser)
	})
	var n int
	deadline := time.Now().Add(e2eTurnTimeout)
	for time.Now().Before(deadline) {
		n = 0
		for _, ev := range e.a.All() {
			if mainTurnEnded(ev) {
				n++
			}
		}
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n < 2 {
		e.dump()
		t.Fatal("the turn after the stop did not end")
	}
	var last adapter.Event
	for _, ev := range e.a.All() {
		if mainTurnEnded(ev) {
			last = ev
		}
	}
	if endOf(last) != types.OutcomeCompleted {
		e.dump()
		t.Errorf("turn after stop ended %q, want completed", endOf(last))
	}
}

// TestE2EBackgroundTask starts a background shell, stops the turn while a
// foreground command runs, checks that the task survives, then stops it
// with StopTask.
func TestE2EBackgroundTask(t *testing.T) {
	e := newE2E(t)
	if !Capabilities().Tasks {
		t.Skip("Claude Code reports no tasks")
	}
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Do exactly these two steps with the Bash tool. Step 1: run the command `echo started && sleep 300` with run_in_background set to true. " +
		"Step 2: after step 1 has started, run the command `sleep 120` in the foreground (not in the background). Then reply with exactly ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	ev, _ := e.waitFor("TaskStarted", 0, e2eTurnTimeout, on[taskStarted](""))
	task := ev.Data.(taskStarted)
	t.Logf("task %+v", task)
	if task.Kind != string(types.TaskShell) || ev.ThreadID != types.MainThreadID || task.Command == nil || *task.Command != "echo started && sleep 300" {
		t.Errorf("TaskStarted = %+v, want a shell task of main running echo started && sleep 300", task)
	}
	e.waitFor("foreground Bash call", 0, e2eTurnTimeout, func(ev adapter.Event) bool {
		m, ok := ev.Data.(created)
		if !ok || m.Message.Kind != string(types.KindAssistantToolCall) {
			return false
		}
		name, in := toolCall(m.Message)
		bg, _ := in["run_in_background"].(bool)
		return name == "Bash" && !bg && strings.Contains(in["command"].(string), "sleep 120")
	})
	time.Sleep(time.Second)
	e.a.StopTurn()
	ended, i := e.mainEnd(0, time.Minute)
	if endOf(ended) != types.OutcomeStopped {
		t.Errorf("TurnEnded.Outcome = %q, want stopped", endOf(ended))
	}
	time.Sleep(3 * time.Second)
	for _, ev := range e.a.All() {
		if te, ok := ev.Data.(taskEnded); ok && te.TaskId == task.TaskId {
			e.dump()
			t.Fatalf("task ended with the turn: %+v", te)
		}
	}
	tasks := e.a.Works().Tasks
	if i := slices.IndexFunc(tasks, func(tk *corev1.LiveTask) bool { return tk.Id == task.TaskId }); i < 0 {
		t.Errorf("Tasks = %+v, want %s running after StopTurn", tasks, task.TaskId)
	} else if o := tasks[i].Output; o.GetText() != "started\n" || o.GetTotalBytes() != 8 {
		t.Errorf("the running task has the output %+v, want started", o)
	}

	if err := e.a.StopTask(ctx, task.TaskId); err != nil {
		t.Fatalf("StopTask: %v", err)
	}
	ev, _ = e.waitFor("TaskEnded", i, time.Minute, func(ev adapter.Event) bool {
		te, ok := ev.Data.(taskEnded)
		return ok && te.TaskId == task.TaskId
	})
	if te := ev.Data.(taskEnded); te.Outcome != string(types.OutcomeStopped) || te.ExitCode != nil || te.Output == nil || !strings.HasPrefix(te.Output.Text, "started\n") {
		t.Errorf("TaskEnded = %+v, output %+v, want stopped with the output", te, te.Output)
	} else {
		t.Logf("stopped task output %q", te.Output.Text)
	}
	// Claude Code may start a harness turn for the task's notification; let
	// it finish before Close so the test sees a quiet harness.
	time.Sleep(3 * time.Second)
	var open bool
	for _, ev := range e.a.All()[i+1:] {
		if on[turnStarted](types.MainThreadID)(ev) {
			open = true
			t.Logf("harness turn after StopTask: %+v", ev.Data)
		}
		if mainTurnEnded(ev) {
			open = false
		}
	}
	if open {
		e.mainEnd(i+1, e2eTurnTimeout)
	}
}

// TestE2EReopen runs a turn, closes the adapter, and opens a new adapter on
// the same conversation with its harness session id.
func TestE2EReopen(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	if err := e.a.StartTurn(text("m1", "Remember the code word zebra. "+okPrompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if ended, _ := e.mainEnd(0, e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	var sessionID string
	for _, ev := range e.a.All() {
		if s, ok := ev.Data.(threadStarted); ok && ev.ThreadID == types.MainThreadID && s.HarnessSessionId != nil {
			sessionID = *s.HarnessSessionId
		}
	}
	if sessionID == "" {
		t.Fatal("no harness session id")
	}
	if err := e.a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	lost := "00000000-0000-4000-8000-000000000000"
	if err := e.openWith(adapter.Options{Conversation: &lost}); !errors.Is(err, types.ErrConversationLost) {
		t.Errorf("Open with an unknown session = %v, want ErrConversationLost", err)
	}
	if err := e.openWith(adapter.Options{Conversation: &sessionID}); err != nil {
		t.Fatalf("Open with the session: %v", err)
	}
	model := e.a.Live().GetModel()
	t.Logf("resumed model %q", model)
	if model != e.second {
		// A resumed conversation runs Claude Code's default model unless the
		// daemon sets it again: the adapter's model is per adapter.
		e.useSecond(ctx)
	}
	if err := e.a.StartTurn(text("m2", "What was the code word? Reply with just the word. Do not use any tools.")); err != nil {
		t.Fatalf("StartTurn after reopening: %v", err)
	}
	if ended, _ := e.mainEnd(0, e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("resumed TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	for _, ev := range e.a.All() {
		if on[threadStarted](types.MainThreadID)(ev) {
			t.Errorf("resumed session reported main ThreadStarted again: %+v", ev)
		}
	}
	res := lastResult(e.a.All())
	if res == nil || !strings.Contains(strings.ToLower(msgText(res)), "zebra") {
		t.Errorf("resumed reply = %+v, want the code word from the first turn", res)
	}
}

// claudeWatch records every process below the test that runs claude, so
// that Close can be checked to leave none behind.
type claudeWatch struct {
	mu   sync.Mutex
	seen map[int]string
	stop chan struct{}
	done chan struct{}
}

func watchClaude(t *testing.T) *claudeWatch {
	w := &claudeWatch{seen: map[int]string{}, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			w.sample()
			select {
			case <-w.stop:
				return
			case <-tick.C:
			}
		}
	}()
	t.Cleanup(w.halt)
	return w
}

func (w *claudeWatch) sample() {
	for _, pid := range descendants(os.Getpid()) {
		w.mu.Lock()
		if _, ok := w.seen[pid]; !ok {
			w.seen[pid] = processCommand(pid)
		}
		w.mu.Unlock()
	}
}

func (w *claudeWatch) halt() {
	select {
	case <-w.stop:
	default:
		close(w.stop)
	}
	<-w.done
}

func (w *claudeWatch) requireGone(t *testing.T) {
	t.Helper()
	w.halt()
	w.mu.Lock()
	defer w.mu.Unlock()
	var harness int
	for pid, cmd := range w.seen {
		if strings.Contains(cmd, "claude") {
			harness++
		}
		if own := strings.HasPrefix(cmd, "pgrep "); !own && alive(pid) && processCommand(pid) == cmd {
			t.Errorf("process %d (%s) is alive after Close", pid, cmd)
		}
	}
	if harness == 0 {
		t.Log("no claude process was seen")
	}
}

func descendants(pid int) []int {
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		child, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		pids = append(pids, child)
		pids = append(pids, descendants(child)...)
	}
	return pids
}

func alive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows the parenthesised command name.
	s := string(data)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}

func processCommand(pid int) string {
	data, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	return strings.TrimSpace(strings.ReplaceAll(string(data), "\x00", " "))
}

// TestE2ECloseKillsBackgroundTask closes the adapter while a background
// shell runs: neither claude nor the shell may outlive Close.
func TestE2ECloseKillsBackgroundTask(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Use the Bash tool to run the command `sleep 300` with run_in_background set to true. Then reply with exactly ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	e.waitFor("TaskStarted", 0, e2eTurnTimeout, on[taskStarted](""))
	e.mainEnd(0, e2eTurnTimeout)
	if !sleepRunning() {
		t.Fatal("no `sleep 300` process runs after TaskStarted")
	}
	start := time.Now()
	if err := e.a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	t.Logf("Close took %v", time.Since(start))
	// The cleanup of newE2E checks every process seen under the test.
}

func sleepRunning() bool {
	for _, pid := range descendants(os.Getpid()) {
		if processCommand(pid) == "sleep 300" {
			return true
		}
	}
	return false
}

// TestE2EIdleSubagent runs a foreground subagent to completion: its turn
// ends, the thread does not, Threads reports it idle, and StopThread on it
// returns nil.
func TestE2EIdleSubagent(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	prompt := "Use the Agent tool exactly once, with subagent_type general-purpose, in the foreground (not in the background), " +
		"and give it this prompt: " + strconv.Quote(okPrompt) + " Then reply with exactly the word ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	ended, _ := e.mainEnd(0, e2eTurnTimeout)
	if endOf(ended) != types.OutcomeCompleted {
		e.dump()
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	ev, _ := e.waitFor("a child ThreadStarted", 0, time.Minute, func(ev adapter.Event) bool {
		_, ok := ev.Data.(threadStarted)
		return ok && ev.ThreadID != types.MainThreadID
	})
	child := ev.ThreadID
	if ev.Data.(threadStarted).Kind != string(types.ThreadSubagent) {
		t.Errorf("child ThreadStarted = %+v, want a subagent", ev)
	}
	e.waitFor("the child's TurnEnded", 0, time.Minute, func(ev adapter.Event) bool {
		return completed(ev) && ev.ThreadID == child
	})
	if got := e.a.Thread(child); got == nil || got.Running {
		e.dump()
		t.Fatalf("the finished subagent is %+v, want one at rest", got)
	}
	if err := e.a.StopThread(ctx, child); err != nil {
		t.Errorf("StopThread on the idle subagent = %v, want nil", err)
	}
	time.Sleep(time.Second)
	for _, ev := range e.a.All() {
		if on[threadEnded](child)(ev) {
			t.Errorf("ThreadEnded for an idle subagent: %+v", ev)
		}
	}
}

// TestE2EStopBackgroundSubagent stops a running background subagent: its
// turn and thread end stopped, and a second StopThread returns nil and
// reports nothing.
func TestE2EStopBackgroundSubagent(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, 6*time.Minute)
	e.useSecond(ctx)
	prompt := "Use the Agent tool exactly once, with subagent_type general-purpose and run_in_background set to true, " +
		"and give it this prompt: \"Run the Bash command `sleep 240` in the foreground, then reply done.\" " +
		"Do not wait for it. Then reply with exactly the word ok."
	if err := e.a.StartTurn(text("m1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	ev, _ := e.waitFor("a child ThreadStarted", 0, e2eTurnTimeout, func(ev adapter.Event) bool {
		_, ok := ev.Data.(threadStarted)
		return ok && ev.ThreadID != types.MainThreadID
	})
	child := ev.ThreadID
	_, from := e.mainEnd(0, e2eTurnTimeout)
	e.waitFor("the child's Bash call", 0, 2*time.Minute, func(ev adapter.Event) bool {
		m, ok := ev.Data.(created)
		return ok && ev.ThreadID == child && m.Message.Kind == string(types.KindAssistantToolCall)
	})
	if err := e.a.StopThread(ctx, child); err != nil {
		t.Fatalf("StopThread on the running subagent = %v", err)
	}
	ev, _ = e.waitFor("the child's turn end", from, time.Minute, func(ev adapter.Event) bool {
		return endOf(ev) != "" && ev.ThreadID == child
	})
	if !stopped(ev) {
		t.Errorf("child turn end = %+v, want stopped", ev)
	}
	ev, _ = e.waitFor("the child's ThreadEnded", from, time.Minute, on[threadEnded](child))
	if te := ev.Data.(threadEnded); te.Outcome != string(types.OutcomeStopped) {
		t.Errorf("child ThreadEnded = %+v, want stopped", te)
	}
	if err := e.a.StopThread(ctx, child); err != nil {
		t.Errorf("StopThread on the ended subagent = %v, want nil", err)
	}
	time.Sleep(3 * time.Second)
	ends := 0
	for _, ev := range e.a.All() {
		if on[turnEnded](child)(ev) || on[threadEnded](child)(ev) {
			ends++
		}
	}
	if ends != 2 {
		e.dump()
		t.Errorf("the child reported %d ends, want one TurnEnded and one ThreadEnded", ends)
	}
}

func TestE2ENoConversationWithoutTurn(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, time.Minute)
	e.useSecond(ctx)
	e.a.Works()
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ev := range e.a.All() {
		if on[threadStarted](types.MainThreadID)(ev) {
			t.Errorf("main ThreadStarted without a turn: %+v", ev)
		}
	}
}

func TestE2EATranscriptWithoutAConversation(t *testing.T) {
	s, _ := realSession(t)
	s.e.findsNoConversation(s.launch)
}

func TestE2EFirstTurnAfterAQueryProcess(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	e.a.kill()
	e.useSecond(ctx)
	if err := e.a.StartTurn(text("m1", okPrompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if ended, _ := e.mainEnd(0, e2eTurnTimeout); endOf(ended) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded.Outcome = %q, want completed", endOf(ended))
	}
	e.reopenReported()
}

func TestE2ECompactFirst(t *testing.T) {
	e := newE2E(t)
	ctx := e2eCtx(t, e2eTurnTimeout)
	e.useSecond(ctx)
	if err := e.a.Compact(adaptertest.CompactMessage("c1")); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	e.mainEnd(0, e2eTurnTimeout)
	e.reopenReported()
}

func (e *e2e) reopenReported() {
	e.t.Helper()
	var session *string
	for _, ev := range e.a.All() {
		if s, ok := ev.Data.(threadStarted); ok && ev.ThreadID == types.MainThreadID {
			if session != nil {
				e.t.Errorf("a second main ThreadStarted: %+v", s)
			}
			session = s.HarnessSessionId
		}
	}
	if session == nil {
		e.t.Fatal("no main ThreadStarted")
	}
	if err := e.a.Close(); err != nil {
		e.t.Fatalf("Close: %v", err)
	}
	if err := e.openWith(adapter.Options{Conversation: session}); err != nil {
		e.t.Fatalf("Open with the reported conversation: %v", err)
	}
}
