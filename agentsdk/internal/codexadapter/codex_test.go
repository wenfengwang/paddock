// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// A stop interrupts the turn and leaves its running command alive: the
// command becomes a task, and its later completion ends the task.
func TestStopKeepsBackgroundTerminals(t *testing.T) {
	s := newScript().started().
		command(mainThread, "t1", "c1", "p1", "sleep 100").
		notify("item/commandExecution/outputDelta", `{'threadId':'thr-main','turnId':'t1','itemId':'c1','delta':'tick'}`).
		send("turn/interrupt").reply(`{}`).
		turnCompleted(mainThread, "t1", "interrupted").
		commandDone(mainThread, "t1", "c1", "p1", "completed", 0)
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	if p := a.Next("command's output", on[progress](types.MainThreadID)).Data.(progress); p.CallId != "c1" || p.Text != "tick" {
		t.Errorf("the output is %v", p)
	}
	a.StopTurn()
	if ended := a.end(); endOf(ended) != types.OutcomeStopped {
		t.Errorf("the turn ended %s, want stopped", endOf(ended))
	}
	started := a.Next("start of a task", on[taskStarted](""))
	if task := started.Data.(taskStarted); started.ThreadID != types.MainThreadID || task.TaskId != "c1" || task.GetCommand() != "/bin/bash -lc 'sleep 100'" {
		t.Errorf("a task started on %s: %v", started.ThreadID, task)
	}
	if done := a.Next("end of a task", on[taskEnded]("")).Data.(taskEnded); done.Outcome != string(types.OutcomeCompleted) || done.ExitCode == nil || *done.ExitCode != 0 {
		t.Errorf("the task ended %v", done)
	}
	for _, m := range ofType[created](a.All()) {
		if m.Message.Id == "c1/result" {
			t.Errorf("the task's late completion was reported as a message of an ended turn")
		}
	}
	if runs := a.Runs(); len(runs) != 0 {
		t.Errorf("%v run, want nothing", runs)
	}
	if slices.Contains(methods(t, state, 1), "thread/backgroundTerminals/terminate") {
		t.Error("the stop terminated a background terminal")
	}
}

// Grandchildren are followed, with their terminals (A.3 bug 4); a child
// whose own turn failed has ended failed, and a child whose run completed
// stays idle after its subAgentActivity completion (A.3 bug 3).
func TestChildThreadTree(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnStarted(childA, "ta1").
		spawn(childA, "ta1", "thr-g", "call-g").
		turnStarted("thr-g", "tg1").
		command("thr-g", "tg1", "cg", "pg", "make watch").
		item("item/started", "thr-g", "tg1", `{'type':'agentMessage','id':'g-msg','text':'','phase':null}`).
		notify("item/agentMessage/delta", `{'threadId':'thr-g','turnId':'tg1','itemId':'g-msg','delta':'grand'}`).
		item("item/completed", "thr-g", "tg1", `{'type':'agentMessage','id':'g-msg','text':'grand','phase':null}`).
		notify("turn/completed", `{'threadId':'thr-g','turn':{'id':'tg1','items':[],'status':'failed','error':{'message':'boom','codexErrorInfo':'serverOverloaded'}}}`).
		item("item/started", childA, "ta1", `{'type':'agentMessage','id':'a-msg','text':'','phase':null}`).
		item("item/completed", childA, "ta1", `{'type':'agentMessage','id':'a-msg','text':'child done','phase':null}`).
		turnCompleted(childA, "ta1", "completed").
		notify("thread/status/changed", `{'threadId':'thr-a','status':{'type':'idle'}}`).
		item("item/completed", mainThread, "t1", `{'type':'subAgentActivity','id':'done-a','kind':'completed','agentThreadId':'thr-a','agentPath':'/root/thr-a','model':null}`).
		turnCompleted(mainThread, "t1", "completed")
	s.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-main","thr-a","thr-g"],"nextCursor":null}`)
	s.answers["thread/read thr-g"] = json.RawMessage(`{"thread":{"id":"thr-g","agentRole":"worker","model":"gpt-child","createdAt":1796301899,"status":{"type":"idle"}}}`)
	s.answers["thread/backgroundTerminals/list thr-g"] = json.RawMessage(`{"data":[{"itemId":"cg","processId":"pg","command":"make watch"}],"nextCursor":null}`)
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	var grand threadStarted
	var ends []string
	var result adapter.Event
	tasks, called := map[string]string{}, map[string]bool{}
	for _, ev := range a.All() {
		if why := failure(ev); why != nil {
			if ev.ThreadID != "thr-g" || *why != (types.TurnError{Type: types.ErrorModelUnavailable, Message: "boom"}) || ev.Data.(turnEnded).Summary != nil {
				t.Errorf("%s: %v, %v; want the grandchild's with its turn's error", ev.ThreadID, why, ev.Data)
			}
		}
		switch e := ev.Data.(type) {
		case threadStarted:
			if e.SpawnedBy != nil && !called[e.SpawnedBy.MessageId] {
				t.Errorf("thread %s started before its spawning call %s", ev.ThreadID, e.SpawnedBy.MessageId)
			}
			if ev.ThreadID == "thr-g" {
				grand = e
			}
		case threadEnded:
			ends = append(ends, ev.ThreadID+" "+e.Outcome)
		case taskStarted:
			tasks[e.TaskId] = ev.ThreadID
		case created:
			called[e.Message.Id] = true
			if e.Message.Id == "done-a" {
				result = ev
			}
		}
	}
	if grand.GetParentThreadId() != childA || grand.GetSpawnedBy().GetMessageId() != "call-g" {
		t.Fatalf("the grandchild started with %v", grand)
	}
	if !maps.Equal(tasks, map[string]string{"cg": "thr-g"}) {
		t.Errorf("the tasks are %v, want the grandchild's", tasks)
	}
	if want := []string{"thr-g failed"}; !slices.Equal(ends, want) {
		t.Errorf("threads ended: %v, want %v", ends, want)
	}
	if result.Data == nil {
		t.Fatal("no result of the child")
	}
	if m := result.Data.(created).Message; result.ThreadID != types.MainThreadID || m.GetReplyTo().GetMessageId() != "call-a" || field(m.GetToolResult().Output, "text") != "child done" {
		t.Errorf("the child's result on %s is %v", result.ThreadID, m)
	}
	if g := a.Thread("thr-g"); g.GetModel() != "gpt-child" || g.GetRunning() {
		t.Errorf("the grandchild is %+v, want one with its model that has ended", g)
	}
	if c := a.Thread(childA); c == nil || c.Running {
		t.Errorf("the child is %+v, want one at rest", c)
	}
	if runs := a.Runs(); !slices.Equal(runs, []string{"cg"}) {
		t.Errorf("%v run, want the grandchild's command", runs)
	}
}

// An idle child has not ended (A.3 bug 3) and is reported idle, not
// running; its run's completion arrives after the parent's turn, is reported
// without a message on the ended turn, and leaves the child idle.
func TestIdleChild(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnStarted(childA, "ta1").
		turnCompleted(childA, "ta1", "completed").
		notify("thread/status/changed", `{'threadId':'thr-a','status':{'type':'idle'}}`).
		turnCompleted(mainThread, "t1", "completed").
		send("thread/backgroundTerminals/list").reply(`{'data':[],'nextCursor':null}`).
		item("item/completed", mainThread, "t1", `{'type':'subAgentActivity','id':'done-a','kind':'completed','agentThreadId':'thr-a','agentPath':'/root/thr-a','model':null}`)
	s.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-main","thr-a"],"nextCursor":null}`)
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	// The script sends the completion once the terminals are listed.
	if child := a.Thread(childA); child == nil || child.Running {
		t.Fatalf("the child is %+v, want one at rest", child)
	}
	for _, ev := range a.after(300 * time.Millisecond) {
		if m, ok := ev.Data.(created); ok && m.Message.Id == "done-a" {
			t.Error("a subagent result was reported on the parent's ended turn")
		}
		if on[threadEnded](childA)(ev) {
			t.Errorf("the completion of an idle child's run ended it: %v", ev.Data)
		}
	}
	if child := a.Thread(childA); child == nil || child.Running {
		t.Errorf("the child after its completion is %+v, want one at rest", child)
	}
	if err := a.StopThread(ctx(t), childA); err != nil {
		t.Errorf("StopThread on an idle child = %v, want nil", err)
	}
}

// A child just spawned whose first turn has not started is running, not
// idle: StopThread holds the stop and interrupts the turn once it starts.
// After the child ends, and for an unknown thread or task, StopThread and
// StopTask return nil and send nothing.
func TestStopThreadBeforeChildTurn(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnCompleted(mainThread, "t1", "completed").
		send("thread/loaded/list").reply(`{'data':['thr-main','thr-a'],'nextCursor':null}`).
		turnStarted(childA, "ta1").
		send("turn/interrupt").reply(`{}`).
		turnCompleted(childA, "ta1", "interrupted").
		item("item/completed", mainThread, "t1", `{'type':'subAgentActivity','id':'done-a','kind':'completed','agentThreadId':'thr-a','agentPath':'/root/thr-a','model':null}`)
	s.answers["thread/read thr-a"] = json.RawMessage(`{"thread":{"id":"thr-a","status":{"type":"active","activeFlags":[]}}}`)
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	if err := a.StopThread(ctx(t), childA); err != nil {
		t.Fatalf("StopThread on a child whose first turn has not started = %v, want nil", err)
	}
	a.Works()
	a.Next("start of the child's turn", on[turnStarted](childA))
	if ended := a.Next("end of the child's turn", on[turnEnded](childA)); endOf(ended) != types.OutcomeStopped {
		t.Errorf("the child's turn ended %s, want stopped", endOf(ended))
	}
	if ended := a.Next("child's end", on[threadEnded](childA)).Data.(threadEnded); ended.Outcome != string(types.OutcomeStopped) {
		t.Errorf("the child ended %v, want stopped", ended)
	}
	if p := requested(t, state, 1, "turn/interrupt"); p["threadId"] != childA || p["turnId"] != "ta1" {
		t.Errorf("turn/interrupt params = %v", p)
	}
	if err := a.StopThread(ctx(t), childA); err != nil {
		t.Errorf("StopThread on an ended child = %v, want nil", err)
	}
	if err := a.StopThread(ctx(t), "thr-nosuch"); err != nil {
		t.Errorf("StopThread on an unknown thread = %v, want nil", err)
	}
	if err := a.StopTask(ctx(t), "nosuch"); err != nil {
		t.Errorf("StopTask on an unknown task = %v, want nil", err)
	}
	if n := a.Count(on[threadEnded](childA)); n != 1 {
		t.Errorf("the child has %d ends when Codex then says that it has completed, want one", n)
	}
	if n := len(requests(t, state, 1, "turn/interrupt")); n != 1 {
		t.Errorf("sent %d turn/interrupt requests, want 1", n)
	}
}

// thread/start, thread/settings/update, turn/start and turn/steer carry the
// system prompt, the permission mode and the message ids.
func TestRequestParams(t *testing.T) {
	s := newScript().started().
		send("turn/steer").reply(`{'turnId':'t1'}`).
		steered("m2").
		turnCompleted(mainThread, "t1", "completed").
		turn("t2").
		turnCompleted(mainThread, "t2", "completed")
	state := s.use(t)
	l := testLaunch(t)
	l.WritableDirs = []string{"/data"}
	a := openWith(t, l, adapter.Options{SystemPrompt: "You are terse."}, &corev1.Config{Model: proto.String("gpt-test")})
	if err := a.SetPermissionMode(types.PermissionAuto); err != nil {
		t.Fatal(err)
	}
	a.give("m1")
	if err := a.Deliver(text("m2", "two")); err != nil {
		t.Fatal(err)
	}
	a.end()
	if err := a.StartTurn(text("m3", "three"), text("m4", "four")); err != nil {
		t.Fatal(err)
	}
	a.end()
	start := requested(t, state, 1, "thread/start")
	for k, v := range map[string]any{"baseInstructions": "You are terse.", "sandbox": "workspace-write", "approvalPolicy": "on-request",
		"approvalsReviewer": "auto_review", "model": "gpt-test", "cwd": l.WorkDir} {
		if start[k] != v {
			t.Errorf("thread/start %s = %v, want %v", k, start[k], v)
		}
	}
	if start["config"].(map[string]any)["features.multi_agent_v2"] != true {
		t.Errorf("thread/start config = %v", start["config"])
	}
	mode := map[string]any{"approvalPolicy": "on-request", "approvalsReviewer": "auto_review",
		"sandboxPolicy": map[string]any{"type": "workspaceWrite", "writableRoots": []any{"/data"}, "networkAccess": true}}
	if got := updates(t, state, 1); !reflect.DeepEqual(got, []map[string]any{mode}) {
		t.Errorf("thread/settings/update params = %v, want only the mode, %v", got, mode)
	}
	turns := requests(t, state, 1, "turn/start")
	if len(turns) != 2 {
		t.Fatalf("%d turn/start requests", len(turns))
	}
	first, second := turns[0], turns[1]
	if first["clientUserMessageId"] != "m1" {
		t.Errorf("first turn/start = %v", first)
	}
	if _, ok := second["clientUserMessageId"]; ok {
		t.Errorf("turn/start of two messages carries one message id: %v", second)
	}
	if input := second["input"].([]any); len(input) != 2 {
		t.Errorf("turn/start of two messages has input %v, want two text inputs", input)
	}
	steer := requested(t, state, 1, "turn/steer")
	if steer["expectedTurnId"] != "t1" || steer["clientUserMessageId"] != "m2" || steer["threadId"] != mainThread {
		t.Errorf("turn/steer = %v", steer)
	}
}

func TestCompactionTriggers(t *testing.T) {
	compaction := func(turn, id string) (string, string, string, string) {
		return "item/started", mainThread, turn, `{'type':'contextCompaction','id':'` + id + `'}`
	}
	done := func(turn, id string) (string, string, string, string) {
		_, thread, turn, item := compaction(turn, id)
		return "item/completed", thread, turn, item
	}
	s := newScript().started().
		item(compaction("t1", "cc1")).item(done("t1", "cc1")).
		turnCompleted(mainThread, "t1", "completed").
		send("thread/compact/start").reply(`{}`).
		turnStarted(mainThread, "t2").
		item(compaction("t2", "cc2")).item(done("t2", "cc2")).
		turnCompleted(mainThread, "t2", "completed").
		turn("t3").
		item(compaction("t3", "cc3")).item(done("t3", "cc3")).
		turnCompleted(mainThread, "t3", "completed")
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	if err := a.Compact(compactMessage("c1")); err != nil {
		t.Fatal(err)
	}
	if started := a.Next("start of the compaction's turn", on[turnStarted](types.MainThreadID)).Data.(turnStarted); started.GetOrigin() != string(types.OriginUser) {
		t.Errorf("compaction turn = %v", started)
	}
	a.end()
	a.give("m2")
	a.end()
	var triggers []string
	for _, c := range ofType[compacted](a.All()) {
		triggers = append(triggers, c.Trigger)
	}
	if want := []string{string(types.CompactAuto), string(types.CompactManual), string(types.CompactAuto)}; !slices.Equal(triggers, want) {
		t.Errorf("triggers = %v, want %v", triggers, want)
	}
	if p := requested(t, state, 1, "thread/compact/start"); p["threadId"] != mainThread {
		t.Errorf("thread/compact/start = %v", p)
	}
}

// Codex completes the item of a compaction only when that has gone well. One
// that began and came to nothing is in no log, and is over with its turn.
func TestACompactionThatDidNotCompleteIsNone(t *testing.T) {
	began := `{'type':'contextCompaction','id':'cc1'}`
	for name, tc := range map[string]struct {
		script *script
		manual bool
		stop   bool
		want   types.Outcome
	}{
		"asked for": {newScript().compactStarted().item("item/started", mainThread, "t1", began).turnCompleted(mainThread, "t1", "failed"), true, false, types.OutcomeFailed},
		"by itself": {newScript().started().item("item/started", mainThread, "t1", began).turnCompleted(mainThread, "t1", "failed"), false, false, types.OutcomeFailed},
		"stopped": {newScript().compactStarted().item("item/started", mainThread, "t1", began).send("turn/interrupt").reply(`{}`).
			turnCompleted(mainThread, "t1", "interrupted"), true, true, types.OutcomeStopped},
	} {
		t.Run(name, func(t *testing.T) {
			tc.script.use(t)
			a := open(t, testLaunch(t))
			var err error
			if tc.manual {
				err = a.Compact(compactMessage("c1"))
			} else {
				err = a.StartTurn(text("m1", "go"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.stop {
				for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
					c := a.Live().Context.AutoCompact
					if c.GetRunning() {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("Codex does not say that it compacts: %+v", c)
					}
				}
				a.StopTurn()
			}
			if ended := a.end(); endOf(ended) != tc.want {
				t.Errorf("the turn ended %s, want %s", endOf(ended), tc.want)
			}
			if got := ofType[compacted](a.All()); len(got) != 0 {
				t.Errorf("the log has the compaction %v", got)
			}
			if c := a.Live().Context.AutoCompact; c.Running == nil || *c.Running {
				t.Errorf("after the turn AutoCompact is %+v, want it over", c)
			}
		})
	}
}

// Codex compacts in the middle of a turn, too, which goes on afterwards.
func TestACompactionIsOverBeforeItsTurn(t *testing.T) {
	const it = `{'type':'contextCompaction','id':'cc1'}`
	newScript().started().
		item("item/started", mainThread, "t1", it).item("item/completed", mainThread, "t1", it).
		send("turn/interrupt").reply(`{}`).
		turnCompleted(mainThread, "t1", "interrupted").use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.Next("the compaction", on[compacted](types.MainThreadID))
	if c := a.Live().Context.AutoCompact; c.Running == nil || *c.Running {
		t.Errorf("after the compaction AutoCompact is %+v, want it over", c)
	}
	a.StopTurn()
	a.end()
}

func TestReopenSendsSystemPrompt(t *testing.T) {
	state := newScript().send("thread/resume").reply(strings.Replace(threadReply("thr-old"), ",'instructionSources':['/w/AGENTS.md']", "", 1)).use(t)
	old := "thr-old"
	l := testLaunch(t)
	writeRollout(t, l.Home, old)
	a := openWith(t, l, adapter.Options{SystemPrompt: "Be brief.", Conversation: &old}, &corev1.Config{})
	a.runs()
	p := requested(t, state, 1, "thread/resume")
	if p["threadId"] != "thr-old" || p["baseInstructions"] != "Be brief." {
		t.Errorf("thread/resume = %v", p)
	}
	if got := ofType[threadStarted](a.after(100 * time.Millisecond)); len(got) != 0 {
		t.Errorf("reopening the conversation reported %v", got)
	}
	if files := a.Live().Context.MemoryFiles; files == nil || len(files.Values) != 0 {
		t.Errorf("Context.MemoryFiles without instruction sources = %#v", files)
	}
}

func TestHarnessTurnAndErrors(t *testing.T) {
	s := newScript().started().
		notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':true,'error':{'message':'stream disconnected','codexErrorInfo':{'responseStreamDisconnected':{'httpStatusCode':529}}}}`).
		notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':false,'error':{'message':'unexpected status 429 Too Many Requests','codexErrorInfo':null}}`).
		notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':true,'error':{'message':'slow down','codexErrorInfo':{'responseTooManyFailedAttempts':{'httpStatusCode':429}}}}`).
		notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':false,'error':{'message':'denied','codexErrorInfo':{'responseStreamConnectionFailed':{'httpStatusCode':403}}}}`).
		notify("error", `{'threadId':'thr-main','turnId':'t1','willRetry':false,'error':{'message':'login','codexErrorInfo':'unauthorized'}}`).
		notify("turn/completed", `{'threadId':'thr-main','turn':{'id':'t1','items':[],'status':'failed','error':{'message':'context full','codexErrorInfo':'contextWindowExceeded'}}}`).
		turnStarted(mainThread, "t2").
		agentReply("goal").
		turnCompleted(mainThread, "t2", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	if why := failure(a.end()); why == nil || *why != (types.TurnError{Type: types.ErrorContextTooLong, Message: "context full"}) {
		t.Errorf("the turn failed with %+v", why)
	}
	if own := a.Next("start of Codex's own turn", on[turnStarted](types.MainThreadID)).Data.(turnStarted); own.GetOrigin() != string(types.OriginHarness) || own.GetHarnessTurnId() != "t2" {
		t.Errorf("goal turn = %v", own)
	}
	a.end()
	errs := ofType[errorRaised](a.All())
	if len(errs) != 5 {
		t.Fatalf("the errors are %v", errs)
	}
	if e := errs[0]; e.Type != string(types.ErrorModelUnavailable) || !e.Retrying || e.GetHttpStatus() != 529 {
		t.Errorf("retrying error = %v", e)
	}
	if e := errs[1]; e.Type != string(types.ErrorHarnessFailed) || e.Retrying || e.HttpStatus != nil || e.Message != "unexpected status 429 Too Many Requests" {
		t.Errorf("429 in the text only = %v", e)
	}
	if e := errs[2]; e.Type != string(types.ErrorRateLimited) || e.GetHttpStatus() != 429 {
		t.Errorf("typed 429 = %v", e)
	}
	if e := errs[3]; e.Type != string(types.ErrorAuthFailed) || e.GetHttpStatus() != 403 {
		t.Errorf("typed 403 = %v", e)
	}
	if e := errs[4]; e.Type != string(types.ErrorAuthFailed) || e.HttpStatus != nil {
		t.Errorf("unauthorized = %v", e)
	}
}

func TestErrorClassNames(t *testing.T) {
	cases := map[string]types.ErrorType{
		`"usageLimitExceeded"`:                                  types.ErrorRateLimited,
		`"apiKeySpendLimitExceeded"`:                            types.ErrorRateLimited,
		`"projectSpendLimitExceeded"`:                           types.ErrorRateLimited,
		`"organizationSpendLimitExceeded"`:                      types.ErrorRateLimited,
		`"gatewaySpendLimitExceeded"`:                           types.ErrorRateLimited,
		`"serverOverloaded"`:                                    types.ErrorModelUnavailable,
		`"policyCapacityUnavailable"`:                           types.ErrorModelUnavailable,
		`"modelNotFound"`:                                       types.ErrorHarnessFailed,
		`"inferenceHookDenied"`:                                 types.ErrorHarnessFailed,
		`{"responseStreamDisconnected":{"httpStatusCode":401}}`: types.ErrorAuthFailed,
	}
	for info, want := range cases {
		if got, _ := (&turnError{CodexErrorInfo: json.RawMessage(info)}).class(); got != want {
			t.Errorf("codexErrorInfo %s = %s, want %s", info, got, want)
		}
	}
}

// field is what an object has at key.
func field(v interface{ AsInterface() any }, key string) any {
	object, _ := v.AsInterface().(map[string]any)
	return object[key]
}

// Messages, tool calls and results, usage and context.
func TestTranslation(t *testing.T) {
	s := newScript().started().
		item("item/started", mainThread, "t1", `{'type':'commandExecution','id':'c1','command':'/bin/bash -lc ls','cwd':'/w','processId':'p1','status':'inProgress'}`).
		item("item/completed", mainThread, "t1", `{'type':'commandExecution','id':'c1','command':'/bin/bash -lc ls','cwd':'/w','processId':'p1','status':'completed','aggregatedOutput':'a.txt','exitCode':0}`).
		item("item/completed", mainThread, "t1", `{'type':'mcpToolCall','id':'x1','server':'docs','tool':'search','arguments':{'q':1},'status':'failed','error':{'message':'nope'}}`).
		item("item/completed", mainThread, "t1", `{'type':'plan','id':'pl1','text':'1. do'}`).
		item("item/started", mainThread, "t1", `{'type':'contextCompaction','id':'cc1'}`).
		item("item/completed", mainThread, "t1", `{'type':'contextCompaction','id':'cc1'}`).
		notify("thread/tokenUsage/updated", `{'threadId':'thr-main','turnId':'t1','tokenUsage':{'total':{'totalTokens':30,'inputTokens':20,'cachedInputTokens':5,'cacheWriteInputTokens':1,'outputTokens':10,'reasoningOutputTokens':0},'last':{'totalTokens':30,'inputTokens':20,'cachedInputTokens':5,'cacheWriteInputTokens':1,'outputTokens':10,'reasoningOutputTokens':0},'modelContextWindow':1000}}`).
		turnCompleted(mainThread, "t1", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	want := &corev1.TurnStats{Usage: &corev1.Usage{InputTokens: 15, OutputTokens: 10, CacheReadTokens: 5, CacheWriteTokens: 1}, DurationMs: proto.Int64(120),
		Context: &corev1.ContextUsage{UsedTokens: proto.Int64(30), WindowTokens: 1000}}
	if got := a.end().Data.(turnEnded).Summary; !proto.Equal(got, want) {
		t.Errorf("summary = %v, want %v", got, want)
	}
	var msgs []*corev1.Message
	for _, m := range ofType[created](a.All()) {
		msgs = append(msgs, m.Message)
	}
	if len(msgs) != 4 {
		t.Fatalf("messages = %v", msgs)
	}
	if c := msgs[0].GetToolCall(); msgs[0].Kind != string(types.KindAssistantToolCall) || c.GetTool() != "shell" || c.GetRawName() != "commandExecution" || field(c.Input, "command") != "/bin/bash -lc ls" {
		t.Errorf("shell call = %v", msgs[0])
	}
	if r := msgs[1].GetToolResult(); msgs[1].GetReplyTo().GetMessageId() != "c1" || r.GetIsError() || field(r.Output, "output") != "a.txt" {
		t.Errorf("shell result = %v", msgs[1])
	}
	if r := msgs[3].GetToolResult(); r.GetTool() != "mcp" || !r.GetIsError() {
		t.Errorf("mcp result = %v", msgs[3])
	}
	emitted, compactions := ofType[harnessEmitted](a.All()), ofType[compacted](a.All())
	if !slices.ContainsFunc(emitted, func(e harnessEmitted) bool { return e.RawType == "item/completed" }) || len(compactions) != 1 || compactions[0].Trigger != string(types.CompactAuto) {
		t.Errorf("plan item passed through: %v; compaction reported: %v", emitted, compactions)
	}
	c := a.Live().Context
	if c.UsedTokens == nil || *c.UsedTokens != 30 || c.WindowTokens != 1000 || len(c.MemoryFiles.GetValues()) != 1 || c.MemoryFiles.Values[0].Path != "/w/AGENTS.md" ||
		c.AutoCompact.Running == nil || *c.AutoCompact.Running || c.AutoCompact.ThresholdTokens != nil {
		t.Errorf("Context = %+v", c)
	}
}

// A fileChange item's changes stay on the call as Codex reports them, the
// rename target included; the result carries only the item's status.
func TestEditItemFacts(t *testing.T) {
	patch := `'changes':[{'path':'/w/new.go','kind':{'type':'add'},'diff':'package w'},` +
		`{'path':'/w/a.go','kind':{'type':'update','move_path':null},'diff':'@@'},` +
		`{'path':'b.go','kind':{'type':'update','move_path':'b2.go'},'diff':''}]`
	s := newScript().started().
		item("item/started", mainThread, "t1", `{'type':'fileChange','id':'fc1',`+patch+`,'status':'inProgress'}`).
		item("item/completed", mainThread, "t1", `{'type':'fileChange','id':'fc1',`+patch+`,'status':'completed'}`).
		turnCompleted(mainThread, "t1", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	var call *corev1.ToolCallContent
	var result *corev1.ToolResultContent
	for _, m := range ofType[created](a.All()) {
		if c := m.Message.GetToolCall(); c != nil {
			call = c
		}
		if r := m.Message.GetToolResult(); r != nil {
			result = r
		}
	}
	wantInput := map[string]any{"changes": []any{
		map[string]any{"path": "/w/a.go", "kind": "update", "diff": "@@"},
		map[string]any{"path": "/w/new.go", "kind": "add", "diff": "package w"},
		map[string]any{"path": "b.go", "kind": "update", "movePath": "b2.go", "diff": ""}}}
	if call.GetTool() != "file_patch" || call.GetRawName() != "fileChange" || !reflect.DeepEqual(call.GetInput().AsInterface(), wantInput) {
		t.Errorf("call = %v\nwant the input %v", call, wantInput)
	}
	if want := map[string]any{"status": "completed"}; result.GetTool() != "file_patch" || result.GetIsError() || !reflect.DeepEqual(result.GetOutput().AsInterface(), want) {
		t.Errorf("result = %v, want the output %v", result, want)
	}
}

// Setters on a loaded thread: the mode and the model go through
// thread/settings/update; a refused model is not kept (A.3 bug 7).
func TestModelAndMode(t *testing.T) {
	s := newScript().started().turnCompleted(mainThread, "t1", "completed").
		send("thread/settings/update").reply(`{}`).
		send("thread/settings/update").fail("unknown model").
		notify("thread/settings/updated", `{'threadId':'thr-main','threadSettings':{'model':'gpt-next','approvalPolicy':'never','approvalsReviewer':'user','sandboxPolicy':{'type':'workspaceWrite','networkAccess':true},'cwd':'/w','modelProvider':'openai','collaborationMode':{}}}`)
	state := s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	if m := a.Live().GetPermissionMode(); m != "bypass" {
		t.Errorf("PermissionMode from the thread/start response = %s", m)
	}
	if err := a.SetPermissionMode("read_only"); !errors.Is(err, types.ErrPermissionModeUnsupported) {
		t.Errorf("SetPermissionMode(read_only) = %v", err)
	}
	if err := a.SetPermissionMode(types.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	p := requested(t, state, 1, "thread/settings/update")
	if p["approvalPolicy"] != "never" || p["approvalsReviewer"] != "user" || p["sandboxPolicy"].(map[string]any)["type"] != "workspaceWrite" {
		t.Errorf("thread/settings/update = %v", p)
	}
	if err := a.SetModel("nope"); err == nil {
		t.Error("SetModel of a refused model returned nil")
	}
	if m := a.Live().GetModel(); m == "nope" {
		t.Errorf("Model after a refused SetModel = %q", m)
	}
	if changed := a.Next("change of the harness", on[harnessChanged](types.MainThreadID)).Data.(harnessChanged); changed.Sections.GetModel() != "gpt-next" {
		t.Errorf("the harness changed %v", changed)
	}
	if m := a.Live().GetPermissionMode(); m != "workspace" {
		t.Errorf("PermissionMode = %s", m)
	}
	if err := a.SetSmallModel("small"); !errors.Is(err, types.ErrUnsupported) {
		t.Errorf("SetSmallModel = %v", err)
	}
}

func TestTheNextProcessTakesTheModeThatWasAskedFor(t *testing.T) {
	state := newScript().started().turnCompleted(mainThread, "t1", "completed").
		send("thread/settings/update").fail("approval_policy: on-request is not allowed").
		use(t, newScript())
	l := testLaunch(t)
	writeRollout(t, l.Home, mainThread)
	a := open(t, l)
	a.give("m1")
	a.end()
	codex := a.codex()
	refused := a.Set(func(now *corev1.Config) { now.PermissionMode = proto.String(auto) })
	if err := refused["permissionMode"]; err == nil || !strings.Contains(err.Error(), "on-request is not allowed") {
		t.Errorf("the mode auto: %v", err)
	}
	codex.Process.Kill()
	<-codex.Process.Done()
	a.runs()
	if p := requested(t, state, 2, "thread/resume"); p["sandbox"] != "workspace-write" || p["approvalPolicy"] != "on-request" {
		t.Errorf("thread/resume = %v", p)
	}
}

func TestPermissionModeIsTheOneThatRuns(t *testing.T) {
	s := newScript().send("thread/start").reply(strings.Replace(threadReply(mainThread), `'approvalPolicy':'never'`, `'approvalPolicy':'untrusted'`, 1))
	for range 2 {
		s.send("thread/settings/update").fail("approval_policy: only untrusted is allowed")
	}
	s.use(t)
	a := open(t, testLaunch(t))
	a.runs()
	runs := func(want string) {
		t.Helper()
		if m := a.Live().GetPermissionMode(); m != want {
			t.Errorf("the mode is %q, want %q", m, want)
		}
	}
	runs("")
	if err := a.SetPermissionMode(types.PermissionAuto); err == nil {
		t.Error("auto was refused, and nobody is told")
	}
	runs("")
	if err := a.SetPermissionMode(types.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}
	runs(workspace)
}

// Rules are loaded once per process: SetRules has the next one read them, in
// the same conversation.
func TestRulesRestart(t *testing.T) {
	first := newScript().started().turnCompleted(mainThread, "t1", "completed")
	second := newScript().turn("t2").turnCompleted(mainThread, "t2", "completed")
	state := first.use(t, second)
	l := testLaunch(t)
	writeRollout(t, l.Home, mainThread)
	a := open(t, l)
	a.give("m1")
	a.end()
	rules := &corev1.Rules{Allow: []string{`prefix_rule(pattern=["ls"], decision="allow")`}, Deny: []string{`prefix_rule(pattern=["rm"], decision="forbidden")`}}
	if err := a.SetRules(rules.Allow, rules.Deny); err != nil {
		t.Fatal(err)
	}
	a.give("m2")
	if got := a.Live().Rules; !proto.Equal(got, rules) {
		t.Errorf("the rules after the restart are %v, want %v", got, rules)
	}
	if n := state.Invocations(t); n != 2 {
		t.Errorf("%d app-server processes, want 2", n)
	}
	if p := requested(t, state, 2, "thread/resume"); p["threadId"] != mainThread {
		t.Errorf("thread/resume = %v", p)
	}
	data, _ := os.ReadFile(filepath.Join(l.Home, "rules", "paddock.rules"))
	if want := "# paddock: allow\n" + rules.Allow[0] + "\n# paddock: deny\n" + rules.Deny[0] + "\n"; string(data) != want {
		t.Errorf("rules file =\n%s", data)
	}
	a.end()
	if n := len(ofType[threadStarted](a.All())); n != 1 {
		t.Errorf("%d starts of a thread, want 1: the restart resumes the same conversation", n)
	}
}

// Env is the harness process's env plus shell_environment_policy.set, whose
// entries SetEnv changes for the next process.
func TestEnv(t *testing.T) {
	first, second := newScript(), newScript()
	first.answers["config/read"] = json.RawMessage(`{"config":{"shell_environment_policy":{"set":{"POLICY_VAR":"p","KEEP":"k"}}}}`)
	second.answers["config/read"] = first.answers["config/read"]
	state := first.use(t, second)
	t.Setenv("FROM_DAEMON", "d")
	l := testLaunch(t)
	a := open(t, l)
	env := a.Env()
	if env["FROM_DAEMON"] != "d" || env["POLICY_VAR"] != "p" || env["CODEX_HOME"] != l.Home || env["PATH"] == "" {
		t.Errorf("Env: FROM_DAEMON %q, POLICY_VAR %q, CODEX_HOME %q", env["FROM_DAEMON"], env["POLICY_VAR"], env["CODEX_HOME"])
	}
	if err := a.SetEnv(map[string]string{"POLICY_VAR": "", "ADDED": "new"}); err != nil {
		t.Fatal(err)
	}
	a.runs()
	set := func(key string, value any) any {
		return map[string]any{"keyPath": "shell_environment_policy.set." + key, "mergeStrategy": "replace", "value": value}
	}
	if got, want := requested(t, state, 2, "config/batchWrite")["edits"], []any{set("ADDED", "new"), set("POLICY_VAR", nil)}; !reflect.DeepEqual(got, want) {
		t.Errorf("config/batchWrite edits = %v, want %v", got, want)
	}
}

func TestCreatesCodexHome(t *testing.T) {
	newScript().use(t)
	l := testLaunch(t)
	l.Home = filepath.Join(t.TempDir(), "sessions", "ses_1")
	a := open(t, l)
	a.runs()
	if fi, err := os.Stat(l.Home); err != nil || !fi.IsDir() {
		t.Fatalf("CODEX_HOME %s: %v", l.Home, err)
	}
}

// Unsetting a key that comes from the app-server's own environment
// (the daemon's) drops it from the next start: with no turn, the next call
// replaces the process at once.
func TestEnvUnsetInherited(t *testing.T) {
	newScript().use(t, newScript())
	t.Setenv("FROM_DAEMON", "d")
	t.Setenv("STAYS", "s")
	l := testLaunch(t)
	a := open(t, l)
	if env := a.Env(); env["FROM_DAEMON"] != "d" {
		t.Fatalf("Env: FROM_DAEMON %q", env["FROM_DAEMON"])
	}
	if err := a.SetEnv(map[string]string{"FROM_DAEMON": ""}); err != nil {
		t.Fatal(err)
	}
	env := a.Env()
	if _, ok := env["FROM_DAEMON"]; ok || env["STAYS"] != "s" || env["CODEX_HOME"] != l.Home {
		t.Errorf("Env after unsetting an inherited key: FROM_DAEMON there %t, STAYS %q, CODEX_HOME %q", ok, env["STAYS"], env["CODEX_HOME"])
	}
}

// SetModel before the first turn loads the thread so that Codex checks the
// model: a refused model is not kept, and the next turn does not start on it
// (A.3 bug 7).
func TestSetModelBeforeFirstTurn(t *testing.T) {
	state := newScript().send("thread/settings/update").fail("unknown model").
		turn("t1").turnCompleted(mainThread, "t1", "completed").use(t)
	a := open(t, testLaunch(t))
	if err := a.SetModel("nope"); err == nil {
		t.Error("SetModel of a refused model before the first turn returned nil")
	}
	if m := a.Live().GetModel(); m == "nope" {
		t.Errorf("Model after a refused SetModel = %q", m)
	}
	if err := a.SetModel("gpt-ok"); err != nil {
		t.Fatal(err)
	}
	if m := a.Live().GetModel(); m != "gpt-ok" {
		t.Errorf("Model after SetModel = %q", m)
	}
	a.give("m1")
	a.end()
	if got := methods(t, state, 1); slices.Contains(got, "thread/resume") || len(requests(t, state, 1, "thread/start")) != 1 {
		t.Errorf("requests = %v", got)
	}
}

func TestItemPhasesDoNotImplyModelMessages(t *testing.T) {
	s := newScript().started().
		item("item/started", mainThread, "t1", `{'type':'reasoning','id':'r1','summary':[]}`).
		notify("item/reasoning/summaryTextDelta", `{'threadId':'thr-main','turnId':'t1','itemId':'r1','summaryIndex':0,'delta':'thinking'}`).
		item("item/completed", mainThread, "t1", `{'type':'reasoning','id':'r1','summary':['thinking']}`).
		item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'msg_00','text':'','phase':'commentary'}`).
		notify("item/agentMessage/delta", `{'threadId':'thr-main','turnId':'t1','itemId':'msg_00','delta':'same'}`).
		item("item/completed", mainThread, "t1", `{'type':'agentMessage','id':'msg_00','text':'same','phase':'commentary'}`).
		command(mainThread, "t1", "c1", "p1", "pwd").
		commandDone(mainThread, "t1", "c1", "p1", "completed", 0).
		agentReply("unmarked").
		item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'msg_01','text':'','phase':'final_answer'}`).
		notify("item/agentMessage/delta", `{'threadId':'thr-main','turnId':'t1','itemId':'msg_01','delta':'same'}`).
		item("item/completed", mainThread, "t1", `{'type':'agentMessage','id':'msg_01','text':'same','phase':'final_answer'}`).
		turnCompleted(mainThread, "t1", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	var phases []string
	var pieces int
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case partial:
			pieces++
			if e.ModelMessageId != nil || e.BlockIndex != nil {
				t.Errorf("grouped Codex delta: %v", e)
			}
		case created:
			if e.ModelMessageId != nil || e.BlockIndex != nil {
				t.Errorf("grouped Codex item: %v", e)
			}
			if c := e.Message.GetAssistantText(); c != nil {
				phases = append(phases, c.GetPhase())
			}
		case *corev1.SessionModelMessageStoppedData, *corev1.SessionRunEndedData:
			t.Errorf("unexpected Codex event: %v", e)
		}
	}
	if pieces != 3 || !slices.Equal(phases, []string{"commentary", "", "final_answer"}) {
		t.Errorf("got %d deltas and phases %v", pieces, phases)
	}
}

// A streamed item whose final text differs from its pieces still completes
// its stream: the final text replaces the partial one.
func TestStreamKeyWhenTextDiffers(t *testing.T) {
	s := newScript().started().
		item("item/started", mainThread, "t1", `{'type':'agentMessage','id':'msg-1','text':'','phase':null}`).
		notify("item/agentMessage/delta", `{'threadId':'thr-main','turnId':'t1','itemId':'msg-1','delta':'Hel'}`).
		item("item/completed", mainThread, "t1", `{'type':'agentMessage','id':'msg-1','text':'Hello there','phase':'final_answer'}`).
		turnCompleted(mainThread, "t1", "completed")
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	msg := a.Next("message", on[created](types.MainThreadID)).Data.(created).Message
	if pieces := ofType[partial](a.All()); len(pieces) != 1 || pieces[0].MessageId != msg.Id {
		t.Errorf("the message %s completes %v", msg.Id, pieces)
	}
	if c := msg.GetAssistantText(); c.GetPhase() != "final_answer" || c.GetText() != "Hello there" {
		t.Errorf("final answer %v, want assistant.text with phase final_answer", msg)
	}
}

// Work still has the main thread's tasks when Codex can no longer list a
// child's terminals. An idle child has nothing to stop (StopThread returns nil
// and sends nothing) and does not hold back a restart.
func TestWorkSkipsUnlistableChild(t *testing.T) {
	s := newScript().started().
		spawn(mainThread, "t1", childA, "call-a").
		turnStarted(childA, "ta1").
		turnCompleted(childA, "ta1", "completed").
		turnCompleted(mainThread, "t1", "completed").
		send("thread/backgroundTerminals/list").reply(`{'data':[{'itemId':'bg1','processId':'p9','command':'sleep 9'}],'nextCursor':null}`).
		send("thread/backgroundTerminals/list").fail("thread not loaded: thr-a")
	s.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-main","thr-a"],"nextCursor":null}`)
	s.use(t)
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	if runs := a.Runs(); !slices.Equal(runs, []string{"bg1"}) {
		t.Errorf("%v run, want bg1", runs)
	}
	if err := a.StopThread(ctx(t), childA); err != nil {
		t.Errorf("StopThread of an idle child = %v, want nil", err)
	}
	if !a.codex().Idle() {
		t.Error("an idle child with no open turn counts as busy")
	}
}

// Codex does not tell of every end, but it says what it has when it is asked.
func TestWhatCodexDropsRunsNoMore(t *testing.T) {
	const active = `{"thread":{"id":"","status":{"type":"active"}}}`
	for _, tc := range []struct {
		name, loaded, child, terminals string
		want                           []string
	}{
		{"it has all", `"thr-main","thr-a","thr-b"`, active, `{"itemId":"cm"}`, []string{childA, "cm", "cb"}},
		{"it has none of the threads", `"thr-main"`, active, `{"itemId":"cm"}`, []string{"cm"}},
		{"it has no turn of the child and no command", `"thr-main","thr-a"`, settings(childA, "m", "null"), "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScript().started().
				spawn(mainThread, "t1", childA, "call-a").turnStarted(childA, "ta1").
				spawn(mainThread, "t1", childB, "call-b").turnStarted(childB, "tb1").
				command(childB, "tb1", "cb", "pb", "make watch").turnCompleted(childB, "tb1", "completed").
				command(mainThread, "t1", "cm", "pm", "make all").turnCompleted(mainThread, "t1", "completed")
			s.answers["thread/loaded/list"] = json.RawMessage(`{"data":[` + tc.loaded + `]}`)
			s.answers["thread/read thr-a"] = json.RawMessage(tc.child)
			s.answers["thread/backgroundTerminals/list"] = json.RawMessage(`{"data":[` + tc.terminals + `]}`)
			s.answers["thread/backgroundTerminals/list thr-b"] = json.RawMessage(`{"data":[{"itemId":"cb"}]}`)
			s.use(t)
			a := open(t, testLaunch(t))
			a.give("m1")
			a.end()
			a.Next("task of main", on[taskStarted](types.MainThreadID))
			running := a.Runs()
			slices.Sort(running)
			slices.Sort(tc.want)
			if !slices.Equal(running, tc.want) {
				t.Errorf("%q run, want %q", running, tc.want)
			}
		})
	}
}

// MCP servers, plugins, marketplaces and skills.
func TestTheListsOfTheConfig(t *testing.T) {
	s := newScript()
	s.answers["mcpServerStatus/list"] = json.RawMessage(`{"data":[
		{"name":"docs","runtimeStatus":"connected","tools":{"search":{},"fetch":{}},"authStatus":"unsupported","resources":[],"resourceTemplates":[]},
		{"name":"off","runtimeStatus":"disabled","tools":{},"authStatus":"unsupported","resources":[],"resourceTemplates":[]},
		{"name":"bad","runtimeStatus":"failed","toolsError":"spawn failed","tools":{},"authStatus":"unsupported","resources":[],"resourceTemplates":[]},
		{"name":"probed","runtimeStatus":null,"serverInfo":{"name":"probed","version":"1"},"tools":{"echo":{}},"toolsError":null,"authStatus":"unsupported","resources":[],"resourceTemplates":[]},
		{"name":"unknown","runtimeStatus":null,"serverInfo":null,"tools":{},"toolsError":null,"authStatus":"unsupported","resources":[],"resourceTemplates":[]}],"nextCursor":null}`)
	s.answers["config/read"] = json.RawMessage(`{"config":{"mcp_servers":{"docs":{"command":"docs-mcp","args":["--x"]},"web":{"url":"https://x"}},"marketplaces":{"market":{"source_type":"local","source":"/m"}}}}`)
	s.answers["plugin/list"] = json.RawMessage(`{"marketplaces":[{"name":"market","path":"/m/marketplace.json","plugins":[{"id":"lint@market","name":"lint","installed":false,"enabled":false},{"id":"fmt@market","name":"fmt","installed":true,"enabled":true,"localVersion":"1.2.0"}]}]}`)
	s.answers["plugin/install"] = json.RawMessage(`{"authPolicy":"ON_INSTALL","appsNeedingAuth":[]}`)
	s.answers["marketplace/add"] = json.RawMessage(`{"marketplaceName":"other","installedRoot":"/m2","alreadyAdded":false}`)
	s.answers["marketplace/remove"] = json.RawMessage(`{}`)
	s.answers["skills/config/write"] = json.RawMessage(`{"effectiveEnabled":false}`)
	l := testLaunch(t)
	s.answers["skills/list"] = json.RawMessage(`{"data":[{"cwd":"/w","errors":[],"skills":[{"name":"review","description":"Reviews","path":"/w/.codex/skills/review/SKILL.md","scope":"repo","enabled":true}]}]}`)
	state := s.use(t)
	a := open(t, l)
	live := a.Live()

	servers := live.McpServers.GetValues()
	if len(servers) != 6 {
		t.Fatalf("the servers are %v", servers)
	}
	const loaded, disabled, failed = string(types.MCPLoaded), string(types.MCPDisabled), string(types.MCPFailed)
	if d := servers[0]; d.State != loaded || !slices.Equal(d.Tools.GetValues(), []string{"fetch", "search"}) || d.GetCommand() != "docs-mcp" || d.GetKind() != string(types.MCPStdio) {
		t.Errorf("docs = %v", d)
	}
	if servers[1].State != disabled || servers[2].State != failed || servers[2].GetError() != "spawn failed" {
		t.Errorf("off, bad = %v, %v", servers[1], servers[2])
	}
	// runtimeStatus is null while no thread runs the servers: a server
	// the listing initialized (serverInfo) is loaded.
	if p, u := servers[3], servers[4]; p.State != loaded || p.Error != nil || u.State != failed {
		t.Errorf("probed, unknown = %v, %v", p, u)
	}
	if w := servers[5]; w.Name != "web" || w.State != failed || w.Url == nil || w.GetKind() != string(types.MCPHTTP) {
		t.Errorf("web = %v", w)
	}
	if p := live.Plugins.GetValues(); len(p) != 1 || p[0].Name != "fmt" || p[0].GetVersion() != "1.2.0" || p[0].GetSource() != "market" {
		t.Errorf("the plugins are %v", p)
	}
	if m := live.Marketplaces.GetValues(); len(m) != 1 || m[0].Name != "market" || m[0].GetSource() != "/m" {
		t.Errorf("the marketplaces are %v", m)
	}
	const review = "---\nname: review\n---\n"
	if s := live.Skills.GetValues(); len(s) != 1 || s[0].GetScope() != string(types.ScopeProject) || s[0].GetDescription() != "Reviews" {
		t.Errorf("the skills are %v", s)
	}

	refused := a.Set(func(now *corev1.Config) {
		now.McpServers = []*corev1.MCPServerConfig{
			{Name: "my server", Kind: string(types.MCPStdio), Command: "srv", Args: &corev1.StringList{Values: []string{"-v"}}, Enabled: true},
			{Name: "s", Kind: "sse", Url: "https://x", Enabled: true},
			{Name: "docs", Kind: string(types.MCPStdio), Command: "docs-mcp", Args: &corev1.StringList{Values: []string{"--x"}}},
		}
		now.Marketplaces = []*corev1.MarketplaceConfig{{Name: "wanted", Source: "/m2"}}
		now.Plugins = []*corev1.PluginConfig{{Name: "lint", Enabled: true}, {Name: "fmt"}}
		now.Skills = []*corev1.SkillConfig{
			{Name: "review", Files: map[string][]byte{"SKILL.md": []byte(review)}},
			{Name: "mine", Files: map[string][]byte{"SKILL.md": []byte("x"), "ref/a.md": []byte("y")}, Enabled: true},
			{Name: "evil", Files: map[string][]byte{"SKILL.md": nil, "../x": nil}, Enabled: true},
		}
	})
	if got, want := slices.Sorted(maps.Keys(refused)), []string{"marketplaces.wanted", "mcpServers.s", "skills.evil"}; !slices.Equal(got, want) {
		t.Errorf("Codex refuses %v, want %v", refused, want)
	}
	if got, want := slices.Sorted(maps.Keys(a.Had)), []string{"marketplaces.wanted", "mcpServers.docs", "mcpServers.my server", "mcpServers.s",
		"plugins.fmt", "plugins.lint", "skills.evil", "skills.mine", "skills.review"}; !slices.Equal(got, want) {
		t.Errorf("the settings change %q, want %q", got, want)
	}
	params := func(method string) (out []any) {
		for _, p := range requests(t, state, 1, method) {
			out = append(out, p)
		}
		return out
	}
	var writes []any
	for _, p := range requests(t, state, 1, "config/batchWrite") {
		edits := p["edits"].([]any)
		if writes = append(writes, edits...); (p["reloadUserConfig"] == true) != (len(edits) == 0) {
			t.Errorf("config/batchWrite = %v, want one without an edit to have the thread read them", p)
		}
	}
	edit := func(key string, value any) any {
		return map[string]any{"keyPath": key, "mergeStrategy": "replace", "value": value}
	}
	want := []any{
		edit(`plugins."fmt@market".enabled`, false),
		edit(`mcp_servers."my server"`, map[string]any{"command": "srv", "args": []any{"-v"}}),
		edit("mcp_servers.docs", map[string]any{"command": "docs-mcp", "args": []any{"--x"}, "enabled": false}),
	}
	if !reflect.DeepEqual(writes, want) {
		t.Errorf("config/batchWrite edits =\n%v\nwant\n%v", writes, want)
	}
	if got, want := params("plugin/install"), []any{map[string]any{"pluginName": "lint", "marketplacePath": "/m/marketplace.json"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("plugin/install = %v, want %v", got, want)
	}
	if got, want := params("marketplace/remove"), []any{map[string]any{"marketplaceName": "other"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("marketplace/remove = %v, want %v: the source declares another name", got, want)
	}
	if got, want := params("skills/config/write"), []any{map[string]any{"name": "review", "enabled": false}}; !reflect.DeepEqual(got, want) {
		t.Errorf("skills/config/write = %v, want %v", got, want)
	}

	mine := filepath.Join(l.Home, "skills", "mine")
	if data, _ := os.ReadFile(filepath.Join(mine, "ref", "a.md")); string(data) != "y" {
		t.Errorf("the skill's file has %q", data)
	}
	a.Set(func(now *corev1.Config) { now.Skills = now.Skills[:1] })
	if _, err := os.Stat(mine); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a skill that the config gives up is still there: %v", err)
	}
}

// The recorded real subagent run (testdata/subagent): the
// child's run completes and the parent then reports subAgentActivity
// completed. The child stays idle (A.3 bug 3), and StopThread on it is nil.
func TestRecordedSubagentIdle(t *testing.T) {
	traffic, err := filepath.Abs(filepath.Join("testdata", "subagent", "traffic-1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	fakeharness.Use(t, fakeBin, fakeharness.Script{Invocations: []fakeharness.Invocation{{
		Traffic: traffic,
		Answers: maps.Clone(defaultAnswers),
	}}})
	a := open(t, testLaunch(t))
	a.give("m1")
	a.end()
	threads := a.Works().Threads
	if len(threads) != 2 || threads[1].Running {
		t.Fatalf("Threads after the recorded subagent run = %+v, want a child at rest", threads)
	}
	if ended := ofType[threadEnded](a.All()); len(ended) != 0 {
		t.Errorf("the recorded run ended a thread: %v", ended)
	}
	if err := a.StopThread(ctx(t), threads[1].Id); err != nil {
		t.Errorf("StopThread on the idle child = %v, want nil", err)
	}
}

func TestToolServerArgs(t *testing.T) {
	var l adaptercore.Launch
	fixed := []string{"app-server", "-c", "features.default_mode_request_user_input=true", "-c", "features.memories=false",
		"-c", "features.shell_snapshot=false", "-c", "features.login_shell_package_path=true"}
	if got := args(l); !slices.Equal(got, fixed) {
		t.Fatalf("args without a tool server %q, want %q", got, fixed)
	}
	l.ToolServer = &adapter.ToolServer{Name: "paddock", URL: "http://127.0.0.1:7781/mcp/ses_1", Token: "tok"}
	want := append(fixed,
		"-c", `mcp_servers.paddock.url="http://127.0.0.1:7781/mcp/ses_1"`,
		"-c", `mcp_servers.paddock.bearer_token_env_var="PADDOCK_TOOL_TOKEN"`,
		"-c", `mcp_servers.paddock.default_tools_approval_mode="approve"`)
	got := args(l)
	if !slices.Equal(got, want) {
		t.Fatalf("args %q, want %q", got, want)
	}
	if slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "tok\"") }) {
		t.Errorf("args %q hold the tool server token", got)
	}
	if environment(l, &corev1.Config{})["PADDOCK_TOOL_TOKEN"] != "tok" {
		t.Errorf("env lacks PADDOCK_TOOL_TOKEN=tok")
	}
}

func TestModelEndpointEnv(t *testing.T) {
	newScript().use(t)
	l := testLaunch(t)
	l.Model = &adapter.ModelEndpoint{BaseURL: "http://models.local/v1", Token: "sandbox-credential"}
	a := open(t, l)
	env := a.Env()
	if _, ok := env[endpointTokenEnv]; ok || env["CODEX_HOME"] != l.Home {
		t.Errorf("Env holds the model token (%v) or lacks CODEX_HOME", ok)
	}
	for _, v := range []string{"other", ""} {
		if err := a.SetEnv(map[string]string{endpointTokenEnv: v}); err == nil {
			t.Errorf("SetEnv %s to %q was accepted", endpointTokenEnv, v)
		}
	}
}

func TestAConversationIsResumedOnTheModelEndpoint(t *testing.T) {
	state := newScript().use(t)
	l := testLaunch(t)
	l.Model = &adapter.ModelEndpoint{BaseURL: "http://models.local"}
	writeRollout(t, l.Home, mainThread)
	id := mainThread
	a := openWith(t, l, adapter.Options{Conversation: &id}, &corev1.Config{})
	a.runs()
	if p := requested(t, state, 1, "thread/resume"); p["modelProvider"] != "paddock" || p["model"] != nil {
		t.Errorf("thread/resume = %v", p)
	}
}

// models is an endpoint with a model for each kind of effort and speed.
func models(l adaptercore.Launch, models map[string]adapter.ModelInfo) adaptercore.Launch {
	l.Model = &adapter.ModelEndpoint{BaseURL: "http://models.local/v1", Token: "t", Models: models}
	return l
}

func TestEffortAndSpeed(t *testing.T) {
	state := newScript().use(t)
	a := open(t, models(testLaunch(t), map[string]adapter.ModelInfo{
		"gpt-test":  {Efforts: []types.Effort{types.EffortLow, types.EffortXHigh}, Fast: true},
		"gpt-small": {Efforts: []types.Effort{types.EffortLow, types.EffortMedium}},
	}))
	if err := a.SetEffort(types.EffortXHigh); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSpeed(types.SpeedFast); err != nil {
		t.Fatal(err)
	}
	runs := func(want string) {
		t.Helper()
		if v := a.Live().GetSpeed(); v != want {
			t.Errorf("Speed = %q, want %q", v, want)
		}
	}
	runs("fast")
	if err := a.SetModel("gpt-small"); err != nil {
		t.Fatal(err)
	}
	if e := a.Live().GetEffort(); e != "xhigh" {
		t.Errorf("Effort after a model without xhigh = %q; want the actual xhigh", e)
	}
	runs("standard")
	if err := a.SetSpeed(types.SpeedFast); err == nil {
		t.Error("SetSpeed(fast) on a model without the priority tier = nil")
	}
	if err := a.SetSpeed(types.SpeedStandard); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{{"effort": "xhigh"}, {"serviceTier": "priority"}, {"model": "gpt-small"}, {"serviceTier": nil}}
	if got := updates(t, state, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("thread/settings/update params = %v, want %v", got, want)
	}
	codex := a.codex()
	codex.Lock()
	codex.handle([]byte(`{"method":"thread/settings/updated","params":{"threadId":"thr-main","threadSettings":{"model":"gpt-small","serviceTier":"priority"}}}`))
	codex.Unlock()
	if f, err := codex.Facts(ctx(t)); err != nil || f.GetSpeed() != string(types.SpeedFast) {
		t.Errorf("the speed did not follow thread/settings/updated: %q, %v", f.GetSpeed(), err)
	}
}

// A model Codex does not list, such as one the model endpoint translates,
// takes the efforts paddock's metadata lists for it.
func TestEffortOfAModelCodexDoesNotList(t *testing.T) {
	state := newScript().use(t)
	a := open(t, models(testLaunch(t), map[string]adapter.ModelInfo{
		"claude-opus-5-5": {Protocol: "anthropic", Efforts: []types.Effort{types.EffortLow, types.EffortHigh}}}))
	if err := a.SetModel("claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEffort(types.EffortHigh); err != nil {
		t.Fatal(err)
	}
	if err := a.SetEffort(types.EffortXHigh); err == nil {
		t.Error("SetEffort(xhigh) on a model whose metadata lacks it = nil")
	}
	if err := a.SetSpeed(types.SpeedFast); err == nil {
		t.Error("SetSpeed(fast) on a translated model = nil")
	}
	if e := a.Live().GetEffort(); e != "high" {
		t.Errorf("Effort = %q; want high", e)
	}
	if got, want := updates(t, state, 1), []map[string]any{{"model": "claude-opus-5-5"}, {"effort": "high"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("thread/settings/update params = %v, want %v", got, want)
	}
}

func TestSetModelDoesNotSendNullEffort(t *testing.T) {
	s := newScript().send("thread/settings/update").fail("unknown model")
	s.answers["thread/read"] = json.RawMessage(settings(mainThread, "gpt-test", `"xhigh"`))
	state := s.use(t)
	a := open(t, testLaunch(t))
	if err := a.SetModel("gpt-unlisted"); err == nil {
		t.Fatal("SetModel of a refused model = nil")
	}
	if e := a.Live().GetEffort(); e != "xhigh" {
		t.Errorf("Effort after a refused model = %q; want xhigh", e)
	}
	if got, want := updates(t, state, 1), []map[string]any{{"model": "gpt-unlisted"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("thread/settings/update params = %v, want %v", got, want)
	}
}

func TestFastNeedsTheRoute(t *testing.T) {
	newScript().use(t)
	a := open(t, models(testLaunch(t), map[string]adapter.ModelInfo{
		"gpt-test":   {Protocol: "openai", Efforts: []types.Effort{types.EffortLow}, Fast: true},
		"translated": {Protocol: "anthropic", Efforts: []types.Effort{types.EffortLow}},
	}))
	if err := a.SetEffort(types.EffortLow); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSpeed(types.SpeedFast); err != nil {
		t.Fatal(err)
	}
	if err := a.SetModel("translated"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSpeed(types.SpeedFast); err == nil {
		t.Fatal("fast accepted on translated route")
	}
	if e := a.Live().GetEffort(); e != "low" {
		t.Fatalf("an offered effort was lost: %q", e)
	}
	if got := a.Live().GetSpeed(); got != "standard" {
		t.Fatalf("speed = %q", got)
	}
}

func TestSpeedFollowsModelAndResume(t *testing.T) {
	first := newScript().started().turnCompleted(mainThread, "t1", "completed").
		send("thread/settings/update").reply(`{}`).
		send("thread/settings/update").fail("model refused")
	second := newScript().turn("t2").turnCompleted(mainThread, "t2", "completed")
	state := first.use(t, second)
	l := models(testLaunch(t), map[string]adapter.ModelInfo{"gpt-test": {Fast: true}, "both": {Fast: true}, "standard-only": {}})
	writeRollout(t, l.Home, mainThread)
	a := open(t, l)
	a.give("m1")
	a.end()
	if err := a.SetSpeed(types.SpeedFast); err != nil {
		t.Fatal(err)
	}
	if err := a.SetModel("standard-only"); err == nil {
		t.Fatal("refused model change succeeded")
	}
	if got := a.Live().GetSpeed(); got != "fast" {
		t.Fatalf("speed after refusal = %q", got)
	}
	if err := a.SetModel("both"); err != nil {
		t.Fatal(err)
	}
	if err := a.SetModel("standard-only"); err != nil {
		t.Fatal(err)
	}
	if got := a.Live().GetSpeed(); got != "standard" {
		t.Fatalf("speed after switch = %q", got)
	}
	if err := a.SetSpeed(types.SpeedFast); err == nil {
		t.Fatal("fast accepted on standard-only model")
	}
	if err := a.SetRules([]string{`prefix_rule(pattern=["ls"], decision="allow")`}, nil); err != nil {
		t.Fatal(err)
	}
	a.give("m2")
	a.end()
	if p := requested(t, state, 2, "thread/resume"); p["serviceTier"] != nil || p["model"] != "standard-only" {
		t.Fatalf("thread/resume = %v", p)
	}
	want := []map[string]any{{"serviceTier": "priority"}, {"model": "standard-only"}, {"model": "both"}, {"model": "standard-only"}, {"serviceTier": nil}}
	if got := updates(t, state, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("thread/settings/update = %v, want %v", got, want)
	}
}

func TestRestartBeforeFirstTurnStartsANewThread(t *testing.T) {
	first := newScript().send("thread/start").reply(threadReply("thr-unused"))
	first.answers["thread/loaded/list"] = json.RawMessage(`{"data":["thr-unused"]}`)
	second := newScript().started().turnCompleted(mainThread, "t1", "completed")
	state := first.use(t, second)
	a := open(t, testLaunch(t))
	if err := a.SetModel("gpt-test"); err != nil {
		t.Fatal(err)
	}
	a.Works()
	if err := a.SetRules([]string{`prefix_rule(pattern=["ls"], decision="allow")`}, nil); err != nil {
		t.Fatal(err)
	}
	a.give("m1")
	a.end()
	if n := state.Invocations(t); n != 2 {
		t.Fatalf("%d app-server processes, want 2", n)
	}
	requested(t, state, 2, "thread/start")
	var starts []threadStarted
	for _, ev := range a.All() {
		switch e := ev.Data.(type) {
		case threadStarted:
			starts = append(starts, e)
		case turnStarted:
			if len(starts) == 0 {
				t.Error("a turn started before the main thread")
			}
		}
	}
	if len(starts) != 1 || starts[0].GetHarnessSessionId() != mainThread {
		t.Errorf("starts of threads %v, want one with %s", starts, mainThread)
	}
}
