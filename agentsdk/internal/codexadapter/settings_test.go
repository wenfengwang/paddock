// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
)

func TestSettingsReadBack(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{"missing status", `{"thread":{"id":"thr-main","model":"gpt-test","reasoningEffort":null}}`},
		{"unloaded", strings.Replace(settings(mainThread, "gpt-test", `"high"`), "idle", "notLoaded", 1)},
		{"another thread", settings(childA, "gpt-test", `"high"`)},
		{"empty model", settings(mainThread, "", `"high"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newScript().send("thread/read").reply(tc.response).use(t)
			if _, err := open(t, testLaunch(t)).Settle(); err == nil {
				t.Fatal("Codex runs, and nobody knows with what")
			}
		})
	}
}

func TestAThreadWhoseLastTurnFailedTakesTheNext(t *testing.T) {
	s := newScript()
	s.answers["thread/read"] = json.RawMessage(strings.Replace(settings(mainThread, "gpt-test", `"high"`), "idle", "systemError", 1))
	s.use(t)
	a := open(t, testLaunch(t))
	if refused, model := a.runs(), a.Live().GetModel(); len(refused) != 0 || model != "gpt-test" {
		t.Fatalf("the model is %q, refused are %v", model, refused)
	}
}

func TestFalseSettingsAck(t *testing.T) {
	for name, set := range map[string]func(a *session) error{
		"model":  func(a *session) error { return a.SetModel("new") },
		"effort": func(a *session) error { return a.SetEffort(types.EffortXHigh) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newScript().send("thread/settings/update").reply(`{}`)
			s.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-test", `"high"`))
			s.use(t)
			a := open(t, testLaunch(t))
			a.runs()
			if err := set(a); err == nil {
				t.Fatalf("ack was not a readback of the %s", name)
			}
			if e := a.Live().GetEffort(); e != "high" {
				t.Fatalf("effort %q", e)
			}
		})
	}
}

// An effort and a speed are for the model that they came with.
func TestARefusedModelTakesItsEffortAndSpeedAlong(t *testing.T) {
	s := newScript().send("thread/settings/update").fail("unknown model")
	s.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-test", `"high"`))
	state := s.use(t)
	now := &corev1.Config{Model: proto.String("gpt-new"), Effort: proto.String("low"), Speed: proto.String("fast")}
	had, refused, _, err := open(t, testLaunch(t)).codex().Set(ctx(t), now)
	if err != nil {
		t.Fatal(err)
	}
	for path, was := range map[string]any{"model": "gpt-test", "effort": "high", "speed": "standard"} {
		if had[path] != was || refused[path] == nil {
			t.Errorf("%s: had %v, refused %v; want %v and a reason", path, had[path], refused[path], was)
		}
	}
	if got, want := updates(t, state, 1), []map[string]any{{"model": "gpt-new"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("thread/settings/update params = %v, want %v", got, want)
	}
}

// The files can hold only a part of what a Set that failed was to write.
func TestASetThatFailsWantsANewProcess(t *testing.T) {
	newScript().send("config/batchWrite").reply(`{}`).send("config/batchWrite").fail("cannot load").use(t)
	now := &corev1.Config{McpServers: []*corev1.MCPServerConfig{{Name: "docs", Kind: string(types.MCPStdio), Command: "docs-mcp", Enabled: true}}}
	if _, _, reopen, err := open(t, testLaunch(t)).codex().Set(ctx(t), now); err == nil || !reopen {
		t.Errorf("Set = %t, %v, want a failure and a new process", reopen, err)
	}
}

// resumed is a conversation that Codex had before.
func resumed(t *testing.T) *session {
	t.Helper()
	l := testLaunch(t)
	writeRollout(t, l.Home, mainThread)
	id := mainThread
	return openWith(t, l, adapter.Options{Conversation: &id}, &corev1.Config{})
}

// Rules that keep Codex from starting are changed before it starts, and it
// goes on with the conversation.
func TestAConversationGoesOnWithRulesThatCodexCanRead(t *testing.T) {
	state := newScript().send("thread/resume").reply(strings.Replace(threadReply(mainThread), "'cwd'", "'serviceTier':'priority','cwd'", 1)).use(t)
	a := resumed(t)
	rules := filepath.Join(a.launch.Home, "rules", "paddock.rules")
	if err := errors.Join(os.Mkdir(filepath.Dir(rules), 0o755), os.WriteFile(rules, []byte("# paddock: deny\nno_rule_of_codex()\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRules(nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rules); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the rules are still there: %v", err)
	}
	if r := requested(t, state, 1, "thread/resume"); r["threadId"] != mainThread {
		t.Errorf("thread/resume = %v", r)
	}
	if live := a.Live(); live.GetModel() != "gpt-test" || live.GetPermissionMode() != bypass || live.GetSpeed() != fast {
		t.Errorf("the conversation has the model %q, the mode %q and the speed %q", live.GetModel(), live.GetPermissionMode(), live.GetSpeed())
	}
}

func TestAConversationThatGoesAfterItWasOpenedIsLost(t *testing.T) {
	state := newScript().use(t)
	a := resumed(t)
	if err := os.RemoveAll(filepath.Join(a.launch.Home, "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Settle(); !errors.Is(err, types.ErrConversationLost) {
		t.Fatalf("Codex runs on a lost conversation: %v", err)
	}
	if n := state.Invocations(t); n != 0 {
		t.Errorf("Codex was started %d times", n)
	}
}

// Without an effort in the config the conversation has the one of
// config.toml, which nobody touches.
func TestNativeEffortWithBackgroundWork(t *testing.T) {
	s := newScript().turn("t1").turnCompleted(mainThread, "t1", "completed")
	s.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-test", `"high"`))
	s.answers["thread/backgroundTerminals/list"] = json.RawMessage(`{"data":[{"itemId":"work"}]}`)
	state := s.use(t)
	a := resumed(t)
	a.runs()
	if tasks := a.Works().Tasks; len(tasks) != 1 {
		t.Fatalf("background work: %v", tasks)
	}
	if err := a.SetEffort(""); err != nil {
		t.Fatal(err)
	}
	if e := a.Live().GetEffort(); e != "high" {
		t.Fatalf("effort %q", e)
	}
	a.give("m1")
	calls := methods(t, state, 1)
	if state.Invocations(t) != 1 || slices.Contains(calls, "thread/settings/update") || slices.Contains(calls, "thread/goal/get") || !slices.Contains(calls, "turn/start") {
		t.Fatalf("changed native work: %v", calls)
	}
}

// given is a resumed conversation that was given the effort max.
func given(t *testing.T) *session {
	t.Helper()
	a := resumed(t)
	if err := a.SetEffort(types.EffortMax); err != nil {
		t.Fatal(err)
	}
	if e := a.Live().GetEffort(); e != "max" {
		t.Fatalf("effort %q", e)
	}
	return a
}

// Codex takes no effort out of a thread. It loads the thread anew, in a new
// process, on the model that the thread has: then it has the effort of
// config.toml.
func TestAnEffortIsGoneWithANewProcess(t *testing.T) {
	for model, wanted := range map[string]string{"": "gpt-other", "project/new": "project/new"} {
		t.Run("model="+model, func(t *testing.T) {
			second := newScript()
			second.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-other", `"high"`))
			state := newScript().use(t, second)
			a := given(t)
			if err := a.SetModel(model); err != nil {
				t.Fatal(err)
			}
			if err := a.SetEffort(""); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if refused := a.runs(); len(refused) != 0 {
					t.Fatalf("after the release Codex refuses %v", refused)
				}
			}
			if e := a.Live().GetEffort(); e != "high" {
				t.Fatalf("effort %q", e)
			}
			if n := state.Invocations(t); n != 2 {
				t.Fatalf("Codex was started %d times, want 2", n)
			}
			p := requested(t, state, 2, "thread/resume")
			if p["threadId"] != mainThread || p["model"] != wanted || p["config"].(map[string]any)["model_reasoning_effort"] != nil {
				t.Fatalf("thread/resume = %v, want the model %s and no effort", p, wanted)
			}
			for _, u := range updates(t, state, 1) {
				if effort, is := u["effort"]; is && effort == nil {
					t.Fatal("attempted null update")
				}
			}
		})
	}
}

// Codex has to say that nothing runs before its process is replaced.
func TestReleaseKeepsProcessWhenNotProvenIdle(t *testing.T) {
	for method, reply := range map[string]string{
		"thread/read":                     strings.Replace(settings(mainThread, "gpt-test", `null`), "idle", "active", 1),
		"thread/loaded/list":              `{"data":["thr-main","child"]}`,
		"thread/backgroundTerminals/list": `{"data":[{"itemId":"busy"}]}`,
		"thread/queue/list":               `{"data":[{}]}`,
		"thread/goal/get":                 `{"goal":{"status":"active"}}`,
	} {
		t.Run(method, func(t *testing.T) {
			s := newScript()
			s.answers[method] = json.RawMessage(reply)
			s.answers["thread/read child"] = json.RawMessage(`{"thread":{"id":"child","status":{"type":"active"}}}`)
			state := s.use(t)
			a := given(t)
			old := a.codex()
			if err := a.SetEffort(""); err != nil {
				t.Fatal(err)
			}
			if refused := a.runs(); len(refused) != 0 {
				t.Fatalf("the turn does not run on with the effort: %v", refused)
			}
			if e := a.Live().GetEffort(); e != "max" {
				t.Fatalf("effort %q; want the one that runs", e)
			}
			if a.codex() != old || old.Process.Err() != nil || state.Invocations(t) != 1 {
				t.Fatal("interrupted existing process")
			}
			if !slices.Contains(methods(t, state, 1), method) {
				t.Fatalf("did not check %s", method)
			}
		})
	}
}

func TestAThreadWhoseLastTurnFailedIsAtRest(t *testing.T) {
	first := newScript()
	first.answers["thread/read"] = json.RawMessage(strings.Replace(settings(mainThread, "gpt-test", `null`), "idle", "systemError", 1))
	state := first.use(t, newScript())
	if err := given(t).SetEffort(""); err != nil {
		t.Fatal(err)
	}
	if state.Invocations(t) != 2 {
		t.Fatal("no restart")
	}
}

// Codex takes a rule and a variable out of its files only when it is opened.
func TestWhatIsGivenUpWhileSomethingRunsGoesWithTheNextProcess(t *testing.T) {
	const has = `{"config":{"shell_environment_policy":{"set":{"TOKEN":"old"}}}}`
	first, second := newScript().send("thread/backgroundTerminals/list").reply(`{'data':[{'itemId':'work'}]}`), newScript()
	first.answers["config/read"], second.answers["config/read"] = json.RawMessage(has), json.RawMessage(has)
	state := first.use(t, second)
	l := testLaunch(t)
	a := openWith(t, l, adapter.Options{}, &corev1.Config{Env: map[string]string{"TOKEN": "old"}, Rules: &corev1.Rules{Allow: []string{`prefix_rule(pattern=["ls"])`}}})
	a.runs()
	a.Set(func(now *corev1.Config) { now.Env, now.Rules = nil, nil })
	if n := state.Invocations(t); n != 1 {
		t.Fatalf("a command runs, and Codex was started %d times", n)
	}
	a.runs()
	if n := state.Invocations(t); n != 2 {
		t.Fatalf("nothing runs, and Codex was started %d times", n)
	}
	if rules, err := os.ReadFile(filepath.Join(l.Home, "rules", "paddock.rules")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the rules are still there: %s, %v", rules, err)
	}
	want := []any{map[string]any{"keyPath": "shell_environment_policy.set.TOKEN", "mergeStrategy": "replace", "value": nil}}
	if got := requested(t, state, 2, "config/batchWrite")["edits"]; !reflect.DeepEqual(got, want) {
		t.Errorf("config/batchWrite edits = %v, want %v", got, want)
	}
}

func TestAConversationWithoutATurnIsNotReported(t *testing.T) {
	newScript().use(t)
	a := open(t, models(testLaunch(t), nil))
	if refused, model := a.runs(), a.Live().GetModel(); len(refused) != 0 || model != "gpt-test" {
		t.Fatalf("the model is %q, refused are %v", model, refused)
	}
	if got := ofType[threadStarted](a.All()); len(got) != 0 {
		t.Fatalf("a conversation without a turn was reported: %v", got)
	}
}

func TestNoneIsNoEffort(t *testing.T) {
	s := newScript()
	s.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-test", `"none"`))
	s.use(t)
	a := open(t, testLaunch(t))
	if refused, e := a.runs(), a.Live().Effort; len(refused) != 0 || e == nil || *e != "" {
		t.Fatalf("the effort is %v, refused are %v", e, refused)
	}
}

func TestLoadedModelMustAgreeWithThreadRead(t *testing.T) {
	s := newScript()
	s.answers["thread/read"] = json.RawMessage(settings(mainThread, "different", `null`))
	s.use(t)
	a := open(t, models(testLaunch(t), nil))
	for range 2 {
		if a.runs()["model"] == nil {
			t.Fatal("trusted inconsistent default")
		}
	}
}

func TestReleaseKeepsLateWork(t *testing.T) {
	for _, what := range []string{"command", "spawn", "queue-race", "partial-page"} {
		t.Run(what, func(t *testing.T) {
			s := newScript().send("thread/queue/list")
			switch what {
			case "command":
				s.command(mainThread, "prev", "late", "1", "work")
			case "spawn":
				s.spawn(mainThread, "prev", childA, "child")
			case "queue-race":
				s.notify("thread/queue/changed", `{"threadId":"thr-main"}`)
			case "partial-page":
				s.answers["thread/backgroundTerminals/list"] = json.RawMessage(`{}`)
			}
			s.reply(`{"data":[]}`)
			state := s.use(t)
			a := given(t)
			old := a.codex()
			if err := a.SetEffort(""); err != nil || a.codex() != old || old.Process.Err() != nil || state.Invocations(t) != 1 {
				t.Fatalf("lost late work: %v", err)
			}
		})
	}
}

// An effort is checked against what the endpoint says of exactly this model.
// Of a model that it does not say anything about, only the model can know.
func TestExplicitEffortIsCheckedOnExactTarget(t *testing.T) {
	const model = "byo/new"
	efforts := adapter.ModelInfo{Efforts: []types.Effort{types.EffortHigh}}
	for name, tc := range map[string]struct {
		models map[string]adapter.ModelInfo
		effort types.Effort
		taken  bool
	}{
		"offered":       {map[string]adapter.ModelInfo{model: efforts}, types.EffortHigh, true},
		"not offered":   {map[string]adapter.ModelInfo{model: efforts}, types.EffortMax, false},
		"another model": {map[string]adapter.ModelInfo{"new": efforts}, types.EffortMax, true},
	} {
		t.Run(name, func(t *testing.T) {
			state := newScript().use(t)
			a := open(t, models(testLaunch(t), tc.models))
			if err := a.SetModel(model); err != nil {
				t.Fatal(err)
			}
			if err := a.SetEffort(tc.effort); (err == nil) != tc.taken || errors.Is(err, adapter.ErrEffortUnsupported) == tc.taken {
				t.Fatalf("SetEffort(%s) = %v", tc.effort, err)
			}
			want := []map[string]any{{"model": model}}
			if tc.taken {
				want = append(want, map[string]any{"effort": string(tc.effort)})
			}
			if got := updates(t, state, 1); !reflect.DeepEqual(got, want) {
				t.Fatalf("thread/settings/update = %v, want %v", got, want)
			}
		})
	}
}

func TestReleaseWithLostHistoryNeverStartsFresh(t *testing.T) {
	state := newScript().use(t, newScript())
	a := given(t)
	if err := os.RemoveAll(filepath.Join(a.launch.Home, "sessions")); err != nil {
		t.Fatal(err)
	}
	a.Now = &corev1.Config{}
	if _, err := a.Settle(); !errors.Is(err, types.ErrConversationLost) {
		t.Fatalf("lost history: %v", err)
	}
	if n := state.Invocations(t); n != 1 {
		t.Fatalf("Codex was started %d times, want once", n)
	}
}

func TestReleaseDoesNotInterruptPendingSteer(t *testing.T) {
	s := newScript().started().send("turn/steer").reply(`{"turnId":"t1"}`).
		send("thread/settings/update").reply(`{}`).send("thread/read").reply(settings(mainThread, "gpt-test", `"high"`)).
		steered("m2").turnCompleted(mainThread, "t1", "completed")
	state := s.use(t, newScript())
	a := open(t, testLaunch(t))
	a.give("m1")
	if err := a.codex().Deliver(text("m2", "follow up")); err != nil {
		t.Fatal(err)
	}
	waitMethod(t, state, "turn/steer")
	if err := a.SetRules([]string{`prefix_rule(pattern=["ls"])`}, nil); err != nil || state.Invocations(t) != 1 {
		t.Fatalf("a setting that waits, while steering: %v", err)
	}
	if a.Count(answerTo("m2")) > 0 {
		t.Fatal("accepted a steer without a matching item")
	}
	if err := a.SetEffort(types.EffortHigh); err != nil {
		t.Fatal(err)
	}
	if err := a.Wait("answer to m2", answerTo("m2")).Err; err != nil {
		t.Fatalf("lost the original steer: %v", err)
	}
	a.end()
}
