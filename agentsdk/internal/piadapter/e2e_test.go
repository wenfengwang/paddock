// SPDX-License-Identifier: Apache-2.0

package piadapter

import (
	"errors"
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

// The E2E tests drive the pinned Pi CLI against a real model. They run
// only with AGENTSDK_E2E=1 and .harness-local/pi.env, and use the second
// (small) model wherever the case allows.

func requireE2E(t *testing.T) testenv.HarnessEnv {
	t.Helper()
	if os.Getenv("AGENTSDK_E2E") != "1" {
		t.Skip("set AGENTSDK_E2E=1 to run against the pinned CLIs")
	}
	testenv.Isolate(t)
	if _, err := os.Stat(filepath.Join(testenv.LocalDir(t), "pi.env")); err != nil {
		t.Skip("no .harness-local/pi.env")
	}
	testenv.RequirePinnedCLIs(t)
	return testenv.PiEnv(t)
}

// openE2E returns a session of Pi on a fresh working directory, on the small
// model when the env names one. Close runs at cleanup and must leave no
// process behind.
func openE2E(t *testing.T, env testenv.HarnessEnv, model string) *session {
	t.Helper()
	return e2eSession(t, e2eLaunch(env, t.TempDir()), nil, model)
}

func e2eSession(t *testing.T, l adaptercore.Launch, conversation *string, model string) *session {
	s := openWith(t, l, adapter.Options{Conversation: conversation}, &corev1.Config{Model: adaptercore.Optional(model)})
	s.Timeout = 90 * time.Second
	return s
}

func e2eLaunch(env testenv.HarnessEnv, work string) adaptercore.Launch {
	return adaptercore.Launch{Launch: adapter.Launch{WorkDir: work, Home: env.Home}}
}

func smallModel(env testenv.HarnessEnv) string { return env.SecondModel }

// lastText is the text of the turn's last assistant text message.
func lastText(evs []adapter.Event) string {
	text := ""
	for _, m := range ofType[created](evs) {
		if a := m.Message.GetAssistantText(); a != nil {
			text = a.Text
		}
	}
	return text
}

func ended(t *testing.T, evs []adapter.Event) adapter.Event {
	t.Helper()
	var ends []adapter.Event
	for _, ev := range evs {
		if turnEnds(ev) {
			ends = append(ends, ev)
		}
	}
	if len(ends) != 1 {
		t.Fatalf("got %d turn ends; events %s", len(ends), adaptertest.Describe(evs))
	}
	return ends[0]
}

// procsWith lists the pids whose command line contains marker.
func procsWith(marker string) []int {
	var out []int
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if strings.Contains(strings.ReplaceAll(string(data), "\x00", " "), marker) {
			out = append(out, pid)
		}
	}
	return out
}

func alive(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// A zombie is gone for this purpose.
	if i := strings.LastIndexByte(string(data), ')'); i > 0 && i+2 < len(data) {
		return data[i+2] != 'Z'
	}
	return true
}

// requireGone fails unless every process whose command line contains one
// of markers, and pid, are gone.
func requireGone(t *testing.T, pid int, markers ...string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		var left []int
		if pid > 0 && alive(pid) {
			left = append(left, pid)
		}
		for _, m := range markers {
			for _, p := range procsWith(m) {
				if alive(p) {
					left = append(left, p)
				}
			}
		}
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes left behind: %v", left)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestE2ETurn: a plain turn begins and ends completed with the model's
// reply; the reply streams under the key of its final message; Close ends
// the process.
func TestE2ETurn(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	if err := a.StartTurn(userMsg("u1", "Reply with exactly: ok")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilTurnEnded(t, a)

	threads := ofType[threadStarted](evs)
	if len(threads) != 1 || threads[0].Kind != string(types.ThreadMain) || threads[0].GetHarnessSessionId() == "" {
		t.Errorf("ThreadStarted = %+v, want one main thread with the session id", threads)
	}
	starts := ofType[turnStarted](evs)
	if len(starts) != 1 || starts[0].GetOrigin() != string(types.OriginUser) {
		t.Errorf("TurnStarted = %+v, want one from the user", starts)
	}
	end := ended(t, evs)
	if adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", end, adaptertest.Describe(evs))
	}
	if sum := end.Data.(turnEnded).Summary; sum.Usage.InputTokens == 0 && sum.Usage.CacheReadTokens == 0 {
		t.Errorf("TurnEnded summary has no usage: %+v", sum)
	}
	reply := lastText(evs)
	if !strings.Contains(strings.ToLower(reply), "ok") {
		t.Errorf("reply %q, want ok; events %s", reply, adaptertest.Describe(evs))
	}

	// Every streamed text message: its pieces have its id and add up to
	// its text.
	pieces := map[string]string{}
	for _, d := range ofType[partial](evs) {
		pieces[d.MessageId] += d.Text
	}
	if len(pieces) == 0 {
		t.Fatalf("no piece of a text; events %s", adaptertest.Describe(evs))
	}
	matched := 0
	for _, m := range ofType[created](evs) {
		text := m.Message.GetAssistantText()
		if text == nil {
			continue
		}
		got, ok := pieces[m.Message.Id]
		if !ok {
			t.Errorf("message %s: no piece has its id (ids %v)", m.Message.Id, pieces)
			continue
		}
		if got != text.Text {
			t.Errorf("message %s: pieces %q, text %q", m.Message.Id, got, text.Text)
		}
		matched++
	}
	if matched == 0 {
		t.Errorf("no assistant text message matched a stream; events %s", adaptertest.Describe(evs))
	}

	session := threads[0].GetHarnessSessionId()
	if err := a.pi().Process.Err(); err != nil {
		t.Fatalf("no live process after the turn: %v", err)
	}
	pid := a.pi().Process.Pid()
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireGone(t, pid, session)
}

// TestE2EDeliver steers a message into a turn that is running a tool.
func TestE2EDeliver(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	prompt := "Use the bash tool to run exactly `sleep 4`. After it finishes, reply with one short sentence."
	if err := a.StartTurn(userMsg("u1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := a.Until("tool call", func(ev adapter.Event) bool {
		m, _ := ev.Data.(created)
		return m.GetMessage().GetToolCall() != nil || turnEnds(ev)
	})
	if ofType[turnEnded](evs) != nil {
		t.Fatalf("the turn ended before a tool call; events %s", adaptertest.Describe(evs))
	}
	if err := a.pi().Deliver(userMsg("u2", "Also: end your final reply with the word BANANA in capitals.")); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	evs = append(evs, untilTurnEnded(t, a)...)
	if err := a.Wait("answer to u2", answerTo("u2")).Err; err != nil {
		t.Fatalf("the message was refused: %v; events %s", err, adaptertest.Describe(evs))
	}
	end := ended(t, evs)
	if adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("TurnEnded = %+v; events %s", end, adaptertest.Describe(evs))
	}
	if reply := lastText(evs); !strings.Contains(reply, "BANANA") {
		t.Errorf("the reply %q does not follow the delivered message", reply)
	}
	// The delivered message is part of the same turn: one start, one end.
	if n := len(ofType[turnStarted](evs)); n != 1 {
		t.Errorf("%d TurnStarted, want 1", n)
	}
}

// TestE2EStopTurn stops a turn that runs a long shell command: it ends
// stopped, the command is gone, and Pi, which the adapter did not have to
// kill, takes the next turn.
func TestE2EStopTurn(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	const marker = "sleep 117"
	prompt := "Use the bash tool to run exactly `" + marker + "`. Then reply with done."
	if err := a.StartTurn(userMsg("u1", prompt)); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := a.Until("tool call", func(ev adapter.Event) bool {
		m, _ := ev.Data.(created)
		return m.GetMessage().GetToolCall() != nil || turnEnds(ev)
	})
	if ofType[turnEnded](evs) != nil {
		t.Fatalf("the turn ended before a tool call; events %s", adaptertest.Describe(evs))
	}
	for deadline := time.Now().Add(time.Minute); len(procsWith(marker)) == 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
	}
	a.StopTurn()
	evs = append(evs, untilTurnEnded(t, a)...)
	end := ended(t, evs)
	if adaptertest.EndOf(end) != types.OutcomeStopped {
		t.Fatalf("TurnEnded = %+v, want stopped; events %s", end, adaptertest.Describe(evs))
	}
	requireGone(t, 0, marker)

	if err := a.StartTurn(userMsg("u2", "Reply with exactly: ok")); err != nil {
		t.Fatalf("StartTurn after stop: %v", err)
	}
	next := untilTurnEnded(t, a)
	if end := ended(t, next); adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("the turn after the stop: %+v; events %s", end, adaptertest.Describe(next))
	}
}

// TestE2EReopen: a second adapter opens the first one's session with its
// harness session id, and the next turn remembers the first.
func TestE2EReopen(t *testing.T) {
	env := requireE2E(t)
	work := t.TempDir()
	model := smallModel(env)
	l := e2eLaunch(env, work)
	first := e2eSession(t, l, nil, model)
	if err := first.StartTurn(userMsg("u1", "Remember the code word marmalade. Reply with exactly: OK")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilTurnEnded(t, first)
	firstEnd := ended(t, evs)
	if adaptertest.EndOf(firstEnd) != types.OutcomeCompleted {
		t.Fatalf("first turn: %+v; events %s", firstEnd, adaptertest.Describe(evs))
	}
	threads := ofType[threadStarted](evs)
	if len(threads) != 1 || threads[0].HarnessSessionId == nil {
		t.Fatalf("ThreadStarted = %+v", threads)
	}
	session := threads[0].GetHarnessSessionId()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	lost := "0198f1d2-7c3a-4b8e-9f10-23456789abcd"
	if _, err := e2eSession(t, l, &lost, model).Settle(); !errors.Is(err, types.ErrConversationLost) {
		t.Errorf("Open with an unknown session = %v, want ErrConversationLost", err)
	}
	a := e2eSession(t, l, &session, model)
	if err := a.StartTurn(userMsg("u2", "What code word did I ask you to remember? Reply with the word only.")); err != nil {
		t.Fatalf("StartTurn after reopening: %v", err)
	}
	again := untilTurnEnded(t, a)
	if end := ended(t, again); adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("reopened turn: %+v; events %s", end, adaptertest.Describe(again))
	}
	if reply := lastText(again); !strings.Contains(strings.ToLower(reply), "marmalade") {
		t.Errorf("the reopened turn answered %q", reply)
	}
	for _, ts := range ofType[threadStarted](again) {
		t.Errorf("reopening the session reported %+v", ts)
	}
	if id := a.conversation(); id != session {
		t.Errorf("Pi is in conversation %q, want %s", id, session)
	}
}

// TestE2EModel reads the default model and switches to the second one;
// no model call is made.
func TestE2EModel(t *testing.T) {
	env := requireE2E(t)
	if env.SecondModel == "" {
		t.Skip("pi.env names no " + testenv.SecondModelVar)
	}
	a := openE2E(t, env, "")
	first := a.Live().GetModel()
	if first == "" {
		t.Fatal("Pi names no model")
	}
	if first == env.SecondModel {
		t.Fatalf("the default model is already %s", first)
	}
	if err := a.SetModel(env.SecondModel); err != nil {
		t.Fatalf("SetModel(%s): %v", env.SecondModel, err)
	}
	if got := a.Live().GetModel(); got != env.SecondModel {
		t.Fatalf("Pi runs %q, want %s", got, env.SecondModel)
	}
	a.Wait("change of the model", func(ev adapter.Event) bool {
		h, ok := ev.Data.(harnessChanged)
		return ok && h.Sections.GetModel() == env.SecondModel
	})
	if _, err := e2eSession(t, e2eLaunch(env, t.TempDir()), nil, "no-such-model-e2e").Settle(); err == nil || !strings.Contains(err.Error(), "no-such-model-e2e") {
		t.Errorf("Open with a model that Pi does not have = %v, want an error that names it", err)
	}
}

// TestE2EQueries reads the facts of a real process, and checks that an added
// skill and variable reach the next one.
func TestE2EQueries(t *testing.T) {
	env := requireE2E(t)
	work := t.TempDir()
	agents := filepath.Join(work, "AGENTS.md")
	if err := os.WriteFile(agents, []byte("Be brief.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := e2eSession(t, e2eLaunch(env, work), nil, smallModel(env))
	f := a.Live()
	c := f.Context
	if c.WindowTokens <= 0 {
		t.Errorf("Context window = %d", c.WindowTokens)
	}
	if c.AutoCompact.Enabled == nil || c.AutoCompact.Running == nil || *c.AutoCompact.Running {
		t.Errorf("Context auto-compact = %+v", c.AutoCompact)
	}
	if !slices.ContainsFunc(c.MemoryFiles.GetValues(), func(m *corev1.MemoryFile) bool {
		p, _ := filepath.EvalSymlinks(m.Path)
		return p == mustEval(t, agents)
	}) {
		t.Errorf("Context memory files %+v miss %s", c.MemoryFiles, agents)
	}
	if e := a.Env(); e["PI_CODING_AGENT_DIR"] != env.Home || e["PATH"] == "" {
		t.Errorf("Env misses PI_CODING_AGENT_DIR or PATH (has %d keys)", len(e))
	}
	if f.McpServers == nil || len(f.McpServers.Values) != 0 {
		t.Errorf("servers %+v, want an empty list", f.McpServers)
	}

	const name = "e2e-greeting"
	if refused := a.Set(func(now *corev1.Config) {
		now.Env = map[string]string{"AGENTSDK_E2E_FLAG": "on"}
		now.Skills = []*corev1.SkillConfig{{Name: name, Enabled: true, Files: map[string][]byte{
			"SKILL.md": []byte("---\nname: e2e-greeting\ndescription: Greets the user in the E2E test.\n---\n\nSay hello.\n"),
		}}}
	}); len(refused) > 0 {
		t.Fatalf("refused %v", refused)
	}
	if skills := a.Live().Skills.GetValues(); !slices.ContainsFunc(skills, func(s *corev1.LiveSkill) bool { return s.Name == name && s.Enabled }) {
		t.Fatalf("skills %+v, want %s", skills, name)
	}
	if v := a.Env()["AGENTSDK_E2E_FLAG"]; v != "on" {
		t.Errorf("the variable is %q", v)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestE2EFailedTurn(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	if err := a.SetEnv(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-agentsdk-e2e-invalid"}); err != nil {
		t.Fatalf("SetEnv: %v", err)
	}
	if err := a.StartTurn(userMsg("u1", "Reply with exactly: ok")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilTurnEnded(t, a)
	end := ended(t, evs)
	failed := adaptertest.Failures(evs)
	if len(failed) != 1 || failed[0].Type != types.ErrorHarnessFailed || failed[0].Message == "" {
		t.Fatalf("turn end = %+v; events %s", end, adaptertest.Describe(evs))
	}
	errs := ofType[errorRaised](evs)
	if len(errs) == 0 || errs[len(errs)-1].Type != string(types.ErrorHarnessFailed) || errs[len(errs)-1].Message == "" || errs[len(errs)-1].Retrying {
		t.Fatalf("ErrorRaised = %+v; events %s", errs, adaptertest.Describe(evs))
	}
}

func TestE2ENoConversationWithoutTurn(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	a.Live()
	if id := a.conversation(); id != "" {
		t.Errorf("Pi is in conversation %s before any turn", id)
	}
	for _, ts := range ofType[threadStarted](closed(t, a)) {
		t.Errorf("main ThreadStarted without a turn: %+v", ts)
	}
}

func TestE2EFirstTurnAfterAQueryProcess(t *testing.T) {
	env := requireE2E(t)
	l := e2eLaunch(env, t.TempDir())
	a := e2eSession(t, l, nil, smallModel(env))
	pi := a.pi().Process
	pi.Kill()
	<-pi.Done()
	if err := a.StartTurn(userMsg("u1", "Reply with exactly: OK")); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := untilTurnEnded(t, a)
	if end := ended(t, evs); adaptertest.EndOf(end) != types.OutcomeCompleted {
		t.Fatalf("turn: %+v; events %s", end, adaptertest.Describe(evs))
	}
	threads := ofType[threadStarted](evs)
	if len(threads) != 1 || threads[0].HarnessSessionId == nil {
		t.Fatalf("ThreadStarted = %+v", threads)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e2eSession(t, l, threads[0].HarnessSessionId, smallModel(env)).Settle(); err != nil {
		t.Fatalf("Open with the reported session: %v", err)
	}
}

func TestE2ECompactFirst(t *testing.T) {
	env := requireE2E(t)
	a := openE2E(t, env, smallModel(env))
	if err := a.Compact(compactMessage("c1")); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	evs := untilTurnEnded(t, a)
	if starts := ofType[threadStarted](evs); len(starts) != 0 {
		t.Errorf("the compaction of an empty session reported a conversation: %s", adaptertest.Describe(evs))
	}
	if id := a.conversation(); id != "" {
		t.Errorf("Pi is in conversation %s after the compaction", id)
	}
}
