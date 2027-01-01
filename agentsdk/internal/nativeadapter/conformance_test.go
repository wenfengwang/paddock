// SPDX-License-Identifier: Apache-2.0

package nativeadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
)

const (
	scenarioEnv        = "PADDOCK_TEST_NATIVE_SCENARIO"
	backgroundScenario = "background"
	finishFile         = "finish" // in the work directory: the background work of the scenario ends
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "native" {
		var err error
		if scenario := os.Getenv(scenarioEnv); scenario != "" {
			err = play(adaptertest.Scenario(scenario))
		} else {
			err = Run()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

var questions = []*corev1.Question{{Id: "q", Prompt: "Which option?", FreeText: true}}

func keepConversation(home string) error {
	path := harness.ConversationFile(home, adaptertest.SessionID)
	return errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte("{}"), 0o600))
}

func readCommands(commands chan<- harness.Command) {
	defer close(commands)
	in := json.NewDecoder(os.Stdin)
	for {
		var c harness.Command
		if in.Decode(&c) != nil {
			return
		}
		commands <- c
	}
}

func awaitFinish(dir string, finish chan<- struct{}) {
	for {
		if _, err := os.Stat(filepath.Join(dir, finishFile)); err == nil {
			finish <- struct{}{}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func play(s adaptertest.Scenario) error {
	const main = core.MainThreadID
	out := json.NewEncoder(os.Stdout)
	commands, finish := make(chan harness.Command), make(chan struct{})
	go readCommands(commands)
	var home, turn, model, effort string
	turns := 0
	emit := func(thread, id string, data core.EventData) {
		out.Encode(harness.Frame{Event: &core.Event{ThreadID: thread, TurnID: id, Data: data}})
	}
	begin := func(id string, start core.TurnStarted) {
		turns++
		turn = fmt.Sprint("turn-", turns)
		out.Encode(harness.Frame{ID: id, Event: &core.Event{ThreadID: main, TurnID: turn, Data: start}})
	}
	done := func() { emit(main, turn, core.TurnEnded{Outcome: "completed"}) }
	fail := func(message string) {
		emit(main, turn, core.TurnEnded{Outcome: "failed", Err: errors.New(message)})
	}
	exit := func() {
		fmt.Fprintln(os.Stderr, adaptertest.ExitStderr)
		os.Exit(adaptertest.ExitStatus)
	}
	child := core.Thread{ID: "child", SpawnedBy: "spawn", Background: true}
	childStart := func(via string) {
		child.State, child.TurnID = "running", "child-"+turn
		emit(child.ID, child.TurnID, core.TurnStarted{Child: &child, Via: via})
	}
	childEnd := func(outcome string) {
		id := child.TurnID
		child.State, child.TurnID = "idle", ""
		if outcome == "stopped" {
			child.State = "stopped"
		}
		emit(child.ID, id, core.TurnEnded{Child: &child, Outcome: outcome})
	}
	task := core.Task{ID: "shell"}
	taskChange := func(state string) {
		task.State = state
		emit(main, "", core.TaskChanged{Task: task, Pending: state == "completed" && model != ""})
	}
	for {
		var c harness.Command
		var ok bool
		select {
		case <-finish:
			emit(child.ID, child.TurnID, core.ModelOutput{Step: 1, Output: []core.Item{{Text: "reply"}}})
			childEnd("completed")
			task.Output = &core.TaskOutput{Text: "done", TotalBytes: 4}
			taskChange("completed")
			if model != "" {
				begin("", core.TurnStarted{ConversationID: adaptertest.SessionID, Triggers: []core.Trigger{
					{Kind: "thread", ID: child.ID, Outcome: "completed"}, {Kind: "task", ID: task.ID, Outcome: "completed"}}})
			}
			continue
		case c, ok = <-commands:
			if !ok {
				return nil
			}
		}
		reply := harness.Frame{ID: c.ID}
		switch c.Op {
		case "open":
			if c.Config.PermissionMode != "bypass" || c.Config.Model == "" || os.Getenv(modelToken) == "" {
				return errors.New("missing launch grant")
			}
			if s == adaptertest.ScenarioOpenFails {
				taskChange("running")
				exit()
			}
			if c.Config.ResumeID != "" {
				s = adaptertest.ScenarioReopen
			}
			if s == backgroundScenario {
				go awaitFinish(c.Config.Dir, finish)
			}
			home, model, effort = c.Config.Home, c.Config.Model, c.Config.Effort
			reply.Snapshot = &core.Snapshot{ConversationID: c.Config.ResumeID, Model: model, Effort: effort}
			reply.Files = []string{"/home/session/AGENTS.md"}
		case "set":
			model, effort = c.Model, c.Effort
		case "start", "compact":
			if model == "" {
				reply.Error = "a model is required"
				break
			}
			if c.TurnID != turn || (c.Op == "start") != (len(c.Messages) > 0) {
				return fmt.Errorf("%s with %d messages after turn %q, want %q", c.Op, len(c.Messages), c.TurnID, turn)
			}
			first := turns == 0
			if s == backgroundScenario && !first && (model != "second" || effort != "high") {
				return fmt.Errorf("%s used stale model settings", c.Op)
			}
			if s == adaptertest.ScenarioTurnRejected {
				reply.Error = "not started"
				break
			}
			start := core.TurnStarted{}
			if s != adaptertest.ScenarioCompactEmpty {
				start.ConversationID = adaptertest.SessionID
				if err := keepConversation(home); err != nil {
					return err
				}
			}
			begin(c.ID, start)
			switch s {
			case adaptertest.ScenarioExitAfterAccept:
				exit()
			case adaptertest.ScenarioFailedQuietly:
				fail(adaptertest.QuietError)
			case adaptertest.ScenarioExitMidTurn:
				emit(main, turn, core.ModelDelta{Step: 1, Delta: core.Delta{Text: "writing"}})
				exit()
			case adaptertest.ScenarioTurn:
				if len(c.Messages) != 2 || c.Messages[0].Text != "first" || c.Messages[1].Text != "second" {
					return errors.New("start lost input")
				}
				emit(main, turn, core.ModelDelta{Step: 1, Delta: core.Delta{Text: "ok"}})
				emit(main, turn, core.ModelOutput{Step: 1, Output: []core.Item{{Text: "ok"}}})
				done()
			case adaptertest.ScenarioQuestion, adaptertest.ScenarioQuestionStop:
				emit(main, turn, core.QuestionAsked{CallID: "request", Questions: []core.Question{{ID: "q", Prompt: "Which option?", FreeText: true}}})
			case adaptertest.ScenarioCompact:
				emit(main, turn, core.Compacted{Manual: true})
				done()
			case adaptertest.ScenarioUntypedError, adaptertest.ScenarioCompactEmpty:
				fail(adaptertest.UntypedError)
			case adaptertest.ScenarioIdleChild, adaptertest.ScenarioStop, backgroundScenario:
				if first {
					childStart("")
					if s != adaptertest.ScenarioStop {
						childEnd("completed")
					}
					if s != adaptertest.ScenarioIdleChild {
						taskChange("running")
					}
				} else if c.Op == "start" {
					childStart("resume")
				}
				if s != adaptertest.ScenarioStop {
					done()
				}
			case adaptertest.ScenarioStopIgnored, adaptertest.ScenarioCompactStop, adaptertest.ScenarioDeliver, adaptertest.ScenarioDeliverRefused:
			default:
				done()
			}
			continue
		case "snapshot":
			reply.Snapshot = &core.Snapshot{Model: model, Effort: effort}
			if model == "second" {
				threshold := int64(5120)
				reply.Snapshot.Context = core.Context{WindowTokens: 6144, ThresholdTokens: &threshold}
			}
			if child.State != "" {
				reply.Snapshot.Threads = []core.Thread{child}
			}
			if task.State == "running" {
				task.Output = &core.TaskOutput{Text: "live", TotalBytes: 4}
			}
			if task.State != "" {
				reply.Snapshot.Tasks = []core.Task{task}
			}
		case "stop_thread":
			if c.ThreadID != child.ID || child.State != "running" {
				return fmt.Errorf("unexpected thread stop: %s", c.ThreadID)
			}
			childEnd("stopped")
		case "stop_task":
			if c.TaskID != task.ID || task.State != "running" {
				return fmt.Errorf("unexpected task stop: %s", c.TaskID)
			}
			taskChange("stopped")
		case "stop", "deliver", "answer":
			if c.TurnID != turn {
				return fmt.Errorf("wrong turn for %s", c.Op)
			}
			if c.Op == "answer" && (c.RequestID != "request" || len(c.Answers) != 1) {
				return errors.New("missing answer")
			}
			if c.Op == "deliver" && (len(c.Messages) != 1 || c.Messages[0].Role != "user") {
				return errors.New("missing steer")
			}
			if s == adaptertest.ScenarioStopIgnored {
				continue
			}
			if s == adaptertest.ScenarioDeliverRefused {
				reply.Refused, reply.Error = true, "turn over"
			}
			out.Encode(reply)
			done()
			continue
		default:
			return fmt.Errorf("unexpected operation %q", c.Op)
		}
		if err := out.Encode(reply); err != nil {
			return err
		}
	}
}

func TestBackgroundAcrossTurns(t *testing.T) {
	for _, revoke := range []string{"none", "permission", "model"} {
		t.Run("revoke="+revoke, func(t *testing.T) {
			t.Setenv(scenarioEnv, backgroundScenario)
			l := launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test",
				Models: map[string]adapter.ModelInfo{"second": {ContextWindow: 8192, Efforts: []types.Effort{types.EffortHigh}}}})
			s := open(t, l, adapter.Options{}, runs("first"))
			msg := adaptertest.Text("delegate", "delegate")
			check(t, s.StartTurn(msg))
			is[threadStarted](t, s.next(), "main")
			if is[turnStarted](t, s.next(), "main").GetOrigin() != "user" {
				t.Fatal("missing main turn")
			}
			if is[threadStarted](t, s.next(), "child").GetSpawnedBy().GetMessageId() != "spawn" {
				t.Fatal("child lost its spawning call")
			}
			is[turnStarted](t, s.next(), "child")
			is[turnEnded](t, s.next(), "child")
			if is[taskStarted](t, s.next(), "main").TaskId != "shell" {
				t.Fatal("missing background task")
			}
			is[turnEnded](t, s.next(), "main")
			p := s.worker()
			if refused := s.Set(func(now *corev1.Config) {
				now.Model, now.Effort = proto.String("second"), proto.String(string(types.EffortHigh))
				now.Env = map[string]string{"PENDING_ENV": "changed"}
			}); len(refused) > 0 {
				t.Fatal(refused)
			}
			facts, err := s.Facts(t.Context())
			check(t, err)
			live := facts.Context
			if s.worker() != p || live.UsedTokens != nil || live.GetWindowTokens() != 6144 || live.AutoCompact.GetThresholdTokens() != 5120 ||
				!proto.Equal(live.MemoryFiles, &corev1.MemoryFileList{Values: []*corev1.MemoryFile{{Path: "/home/session/AGENTS.md"}}}) {
				t.Fatalf("restarted during task or did not read the new model context from the worker: %+v", live)
			}
			if tasks := s.Works().Tasks; len(tasks) != 1 || tasks[0].Output.GetText() != "live" {
				t.Fatalf("missing task output: %+v", tasks)
			}
			check(t, s.Compact(compaction("compact")))
			if is[turnStarted](t, s.next(), "main").GetOrigin() != "user" {
				t.Fatal("missing compact")
			}
			is[turnEnded](t, s.next(), "main")
			check(t, s.StartTurn(msg))
			start := is[turnStarted](t, s.next(), "main")
			if is[turnStarted](t, s.next(), "child").GetVia().GetMessageId() != "resume" {
				t.Fatal("child continuation did not keep its own turn and Via")
			}
			is[turnEnded](t, s.next(), "main")
			switch revoke {
			case "permission":
				s.barred(s.Set(func(now *corev1.Config) { now.PermissionMode = nil }), "permissionMode", types.ErrorHarnessFailed)
			case "model":
				s.barred(s.Set(func(now *corev1.Config) { now.Model, now.Effort = nil, nil }), "model", types.ErrorModelUnavailable)
			}
			if revoke != "none" {
				if err := s.Compact(compaction("compact")); err == nil || s.worker() != p {
					t.Fatal("compacted after revocation, or ended the worker while background work runs")
				}
			}
			check(t, os.WriteFile(filepath.Join(l.WorkDir, finishFile), nil, 0o600))
			is[created](t, s.next(), "child")
			is[turnEnded](t, s.next(), "child")
			if is[taskEnded](t, s.next(), "main").Output.GetText() != "done" {
				t.Fatal("lost background reports while main was idle")
			}
			if revoke != "none" {
				reports := len(s.All())
				_, err := s.Settle()
				check(t, err)
				if s.worker() != nil || p.Err() == nil || len(s.All()) != reports {
					t.Fatalf("revoked idle process was not retired, or reported more: %v", s.All()[reports:])
				}
				return
			}
			own := is[turnStarted](t, s.next(), "main")
			if own.GetOrigin() != "harness" || own.GetHarnessTurnId() == "" || own.GetHarnessTurnId() == start.GetHarnessTurnId() || len(own.Triggers) != 2 || own.Triggers[0].Id != "child" || own.Triggers[1].Id != "shell" {
				t.Fatalf("invalid turn for the results: %+v", own)
			}
			if err := s.StartTurn(msg); !errors.Is(err, adapter.ErrTurnRunning) {
				t.Fatalf("a second turn during the harness's own: %v", err)
			}
			check(t, s.Deliver(msg))
			if is[turnEnded](t, s.next(), "main").Outcome != "completed" {
				t.Fatal("steer failed during the harness's own turn")
			}
			s.settle()
			if s.worker() == p || s.Env()["PENDING_ENV"] != "changed" {
				t.Fatal("worker was not reconfigured once quiet")
			}
		})
	}
}

func TestIdleWorkerExitEndsBackgroundWork(t *testing.T) {
	t.Setenv(scenarioEnv, string(adaptertest.ScenarioStop))
	s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"}), adapter.Options{}, runs("first"))
	check(t, s.StartTurn(adaptertest.Text("start", "start")))
	for ended := false; !ended; {
		ev := s.next()
		switch d := ev.Data.(type) {
		case taskStarted:
			s.StopTurn()
		case threadEnded, taskEnded:
			t.Fatalf("a stop of the turn ended background work: %+v", ev)
		case turnEnded:
			if ev.ThreadID != "main" || d.Outcome != "stopped" {
				t.Fatalf("unexpected end before exit: %+v", ev)
			}
			ended = true
		}
	}
	worker, err := os.FindProcess(s.worker().Pid())
	check(t, err)
	defer worker.Release()
	check(t, worker.Kill())
	if turn, thread, task := is[turnEnded](t, s.next(), "child"), is[threadEnded](t, s.next(), "child"), is[taskEnded](t, s.next(), "main"); turn.Outcome != "stopped" || thread.Outcome != "stopped" || task.TaskId != "shell" || task.Outcome != "stopped" {
		t.Fatalf("wrong ends of the work that the worker took with it: %v, %v, %v", turn, thread, task)
	}
	reports := len(s.All())
	check(t, s.Close())
	if len(s.All()) != reports {
		t.Fatalf("invented a report after exit: %+v", s.All()[reports:])
	}
}

func TestNativeProbeListsSubagentsWithoutStartingAWorker(t *testing.T) {
	s := open(t, launch(t, nil), adapter.Options{Probe: true}, &corev1.Config{})
	if f := s.Live(); s.worker() != nil || f.Commands == nil || len(f.Commands.Values) != 0 ||
		!proto.Equal(f.Subagents, &corev1.SubagentList{Values: []*corev1.Subagent{{Name: "general-purpose"}}}) {
		t.Fatalf("probe should list the built-in subagent and no command without a process: %+v", f)
	}
}

func TestRevocationWhileWaitingForAnAnswer(t *testing.T) {
	t.Setenv(scenarioEnv, string(adaptertest.ScenarioQuestion))
	s := open(t, launch(t, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"}), adapter.Options{}, runs("example"))
	m := adaptertest.Text("ask", "ask me")
	check(t, s.StartTurn(m))
	answered := false
	for {
		switch ev := s.next(); d := ev.Data.(type) {
		case questionAsked:
			s.Set(func(now *corev1.Config) { now.PermissionMode = nil })
			var refused *types.RefusedError
			if !errors.As(s.Deliver(m), &refused) {
				t.Fatal("accepted new input after revocation")
			}
			check(t, s.AnswerQuestion(t.Context(), ev.Request, map[string]*corev1.QuestionAnswer{d.Questions[0].Id: {Text: &d.Questions[0].Prompt}}))
			answered = true
		case turnEnded:
			if !answered || d.Outcome != "completed" {
				t.Fatalf("turn ended without completing the answer: %+v", ev)
			}
			refused, err := s.Settle()
			check(t, err)
			s.barred(refused, "permissionMode", types.ErrorHarnessFailed)
			if s.worker() != nil {
				t.Fatal("the revoked worker goes on after its turn")
			}
			return
		}
	}
}

func TestConformance(t *testing.T) {
	var last *Adapter
	use := func(t *testing.T, s adaptertest.Scenario, endpoint *adapter.ModelEndpoint) (adaptertest.Config, *corev1.Config) {
		t.Setenv(scenarioEnv, string(s))
		endpoint.Models = map[string]adapter.ModelInfo{"example": {Efforts: []types.Effort{types.EffortMedium}}}
		l := launch(t, endpoint)
		l.Testing.StopGrace = 100 * time.Millisecond
		if s == adaptertest.ScenarioReopen || s == adaptertest.ScenarioOpenFails {
			check(t, keepConversation(l.Home))
		}
		return adaptertest.Of(l, func(ctx context.Context, l adaptercore.Launch, o adapter.Options, now, before *corev1.Config) (*Adapter, adapter.Refused, error) {
			a, refused, err := Open(ctx, l, o, now, before)
			last = a
			return a, refused, err
		}, Refuse, ConversationFile), &corev1.Config{Model: proto.String("example"), PermissionMode: proto.String(string(types.PermissionBypass))}
	}
	adaptertest.Run(t, adaptertest.Harness{
		Capabilities: Capabilities(),
		Use: func(t *testing.T, s adaptertest.Scenario) (adaptertest.Config, *corev1.Config) {
			return use(t, s, &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "test"})
		},
		UseEndpoint: func(t *testing.T, e *adapter.ModelEndpoint) (adaptertest.Config, *corev1.Config) {
			return use(t, adaptertest.ScenarioConfig, e)
		},
		Process: func(t *testing.T) func() bool {
			p := last.Process
			return func() bool { return p.Err() != nil }
		},
		Questions: questions, Effort: types.EffortMedium, NoEffort: types.EffortHigh, Credential: "PADDOCK_MODEL_TOKEN",
		Unsupported:      []string{"smallModel", "rules", "speed", "marketplaces.conformance", "plugins.conformance"},
		UnsupportedModes: []types.PermissionMode{types.PermissionAuto, types.PermissionWorkspace},
	})
}
