// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	resumeAgent  = `{"type":"system","subtype":"task_notification","session_id":"@SESSION_ID@","task_id":"agent","status":"failed","uuid":"n1"}`
	resumeBash   = `{"type":"system","subtype":"task_notification","session_id":"@SESSION_ID@","task_id":"shell","tool_use_id":"call","status":"stopped","uuid":"n2"}`
	resumeResult = `{"type":"result","session_id":"@SESSION_ID@","subtype":"success","is_error":false,"duration_ms":7,"duration_api_ms":0,"num_turns":0,"result":"","stop_reason":null,"usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},"origin":{"kind":"task-notification"}}`
)

func (tr *traffic) resume(version string, notifications ...string) {
	tr.send(`{"type":"control_request","request_id":"hello","request":{"subtype":"initialize"}}`)
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"unrelated","response":{}}}`)
	for _, n := range notifications {
		if version == "2.1.352" {
			n = strings.Replace(n, `"status":`, `"reason":"unfinished_at_resume","status":`, 1)
		}
		tr.recv(n)
	}
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"hello","response":{}}}`)
}

func openResume(t *testing.T, tr traffic) (*env, *session) {
	t.Helper()
	e := newEnv(t)
	e.writeTranscript("conversation", `{}`)
	e.process(tr, fakeharness.Invocation{})
	a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: ptr("conversation")}, &corev1.Config{})
	a.runs()
	return e, a
}

func (tr *traffic) barrier(frames ...string) {
	tr.send(`{"type":"control_request","request_id":"barrier","request":{"subtype":"get_context_usage"}}`)
	for _, frame := range frames {
		tr.recv(frame)
	}
	tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"barrier","response":{"maxTokens":7}}}`)
}

func barrier(t *testing.T, a *session) {
	t.Helper()
	c, err := a.claude().contextUsage(ctx(t))
	if errors.Is(err, adapter.ErrEnded) {
		a.runs()
		c, err = a.claude().contextUsage(ctx(t))
	}
	if err != nil || c.WindowTokens != 7 {
		t.Fatalf("Context = %+v, %v", c, err)
	}
}

// reported is what Claude Code reported so far, but for its answers to messages.
func reported(a *session) []adapter.Event {
	return slices.DeleteFunc(a.All(), on[*corev1.MessageAcceptedData](""))
}

func TestResumeNotificationBatches(t *testing.T) {
	for _, version := range []string{"2.1.300", "2.1.352"} {
		for _, when := range []string{"before init", "during init", "between batches", "after batches", "query only"} {
			t.Run(version+"/"+when, func(t *testing.T) {
				var tr traffic
				tr.resume(version, resumeAgent, resumeAgent, resumeBash, strings.Replace(resumeAgent, "n1", "n3", 1))
				send := func(at string) {
					if when == at {
						tr.barrier()
						tr.sendUser("m")
						tr.lifecycle("m", "queued")
					}
				}
				send("before init")
				tr.init()
				send("during init")
				tr.recv(resumeResult)
				send("between batches")
				tr.init()
				tr.recv(`{"type":"system","subtype":"status","permissionMode":"auto"}`)
				tr.recv(resumeResult)
				send("after batches")
				if when != "query only" {
					tr.lifecycle("m", "started")
					if version == "2.1.352" {
						tr.recv(`{"type":"system","subtype":"init","session_id":"@SESSION_ID@","user_message_uuids":["m"]}`)
					} else {
						tr.init()
					}
					tr.recv(`{"type":"system","subtype":"status","status":"requesting","user_message_uuids":["m"]}`)
					tr.echo("m")
					tr.result("success", "m")
				}
				tr.barrier()
				e, a := openResume(t, tr)
				barrier(t, a)
				if st := a.state(); st != adaptercore.Idle {
					t.Fatalf("resume opened a turn before input: %v", st)
				}
				var want []string
				if when != "query only" {
					if err := a.StartTurn(text("m", "x")); err != nil {
						t.Fatal(err)
					}
					barrier(t, a)
					want = []string{"user", "done", "completed"}
				}
				var facts, work []string
				for _, ev := range reported(a) {
					switch x := ev.Data.(type) {
					case harnessChanged:
					case harnessEmitted:
						n := x.Raw.AsMap()
						if x.RawType != "system/task_notification" || len(work) > 0 || (version == "2.1.352" && n["reason"] != "unfinished_at_resume") {
							t.Fatalf("invalid notification %s", x)
						}
						facts = append(facts, fmt.Sprintf("%s:%s:%s", n["uuid"], n["task_id"], n["status"]))
					case turnStarted:
						if len(x.Triggers) > 0 {
							t.Errorf("triggers: %v", x.Triggers)
						}
						work = append(work, x.GetOrigin())
					case runEnded:
						work = append(work, deref(x.Text))
					case turnEnded:
						work = append(work, x.Outcome)
						if x.Summary == nil || x.Summary.DurationMs == nil || *x.Summary.DurationMs != 10 || x.Summary.Usage.InputTokens != 5 {
							t.Errorf("summary: %+v", x.Summary)
						}
					default:
						t.Errorf("unexpected event %T", ev.Data)
					}
				}
				if !slices.Equal(facts, []string{"n1:agent:failed", "n2:shell:stopped", "n3:agent:failed"}) || !slices.Equal(work, want) {
					t.Errorf("facts %v, work %v", facts, work)
				}
				var sent []string
				for _, l := range received(t, e, 1) {
					if l["type"] == "user" {
						sent = append(sent, fmt.Sprint(l["uuid"]))
					}
				}
				if when == "query only" && len(sent) != 0 || when != "query only" && !slices.Equal(sent, []string{"m"}) {
					t.Errorf("input lines %v", sent)
				}
			})
		}
	}
}

func TestARunInWhichNothingHappenedOpensNoTurn(t *testing.T) {
	for name, notice := range map[string]string{
		"new conversation":  resumeAgent,
		"after initialize":  resumeAgent,
		"different session": strings.Replace(resumeAgent, "@SESSION_ID@", "other", 1),
		"known run":         strings.Replace(resumeAgent, `"status":`, `"run_id":"r","status":`, 1),
		"different reason":  strings.Replace(resumeAgent, `"status":`, `"reason":"other","status":`, 1),
		"completed":         strings.Replace(resumeAgent, "failed", "completed", 1),
	} {
		t.Run(name, func(t *testing.T) {
			var tr traffic
			if name == "after initialize" {
				tr.resume("2.1.300")
				tr.recv(notice)
			} else {
				tr.resume("2.1.300", notice)
			}
			tr.init()
			tr.recv(resumeResult)
			tr.barrier()
			var a *session
			if name == "new conversation" {
				e := newEnv(t)
				e.process(tr, fakeharness.Invocation{})
				a = e.open(adapter.Launch{})
			} else {
				_, a = openResume(t, tr)
			}
			barrier(t, a)
			evs := reported(a)
			if slices.ContainsFunc(evs, mainTurnEnded) {
				t.Fatal("a run in which nothing happened opened a turn")
			}
			if _, ok := evs[0].Data.(harnessEmitted); !ok {
				t.Errorf("lost unmatched notification, got %T", evs[0].Data)
			}
		})
	}
}

func TestResumeLiveTaskStillStartsAndTakesDelivery(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		t.Run(status, func(t *testing.T) {
			var tr traffic
			tr.resume("2.1.300", resumeBash)
			tr.init()
			tr.recv(`{"type":"system","subtype":"task_started","task_id":"live","run_id":"run","is_backgrounded":true,"task_type":"local_bash"}`)
			tr.recv(`{"type":"system","subtype":"task_notification","task_id":"live","run_id":"previous","status":"stopped","uuid":"stale","session_id":"@SESSION_ID@"}`)
			tr.recv(resumeResult)
			tr.recv(`{"type":"system","subtype":"task_notification","task_id":"live","status":"` + status + `","uuid":"live-notice","session_id":"@SESSION_ID@","run_id":"run"}`)
			tr.init()
			tr.recv(`{"type":"system","subtype":"status","status":"requesting"}`)
			tr.barrier()
			tr.sendUser("m")
			tr.lifecycle("m", "queued")
			tr.recv(`{"type":"result","subtype":"success","result":"task","origin":{"kind":"task-notification","producer":"session-task","runId":"run"}}`)
			tr.lifecycle("m", "started")
			tr.init()
			tr.result("success", "m")
			tr.barrier()
			_, a := openResume(t, tr)
			barrier(t, a)
			if err := a.Deliver(text("m", "more")); err != nil {
				t.Fatal(err)
			}
			barrier(t, a)
			var got []string
			for _, ev := range reported(a) {
				switch x := ev.Data.(type) {
				case harnessEmitted:
					got = append(got, "fact")
				case taskEnded:
					got = append(got, x.TaskId+":"+x.Outcome)
				case turnStarted:
					if len(x.Triggers) != 1 || !proto.Equal(x.Triggers[0], &corev1.Trigger{Kind: string(types.TriggerTask), Id: "live", Outcome: status}) {
						t.Errorf("triggers %v", x.Triggers)
					}
					got = append(got, x.GetOrigin())
				case runEnded:
					got = append(got, deref(x.Text))
				case turnEnded:
					got = append(got, x.Outcome)
				}
			}
			if !slices.Equal(got, []string{"fact", "fact", "live:" + status, "harness", "task", "done", "completed"}) {
				t.Errorf("work %v", got)
			}
		})
	}
}

func TestResumeProcessRestart(t *testing.T) {
	for _, query := range []string{"Model", "SmallModel", "StartTurn"} {
		t.Run(query, func(t *testing.T) {
			var first, second traffic
			first.resume("2.1.352", resumeAgent)
			first.init()
			first.recv(`{"type":"system","subtype":"task_started","task_id":"shell","is_backgrounded":true,"task_type":"local_bash"}`)
			first.barrier()
			second.resume("2.1.300", resumeAgent, resumeBash)
			second.init()
			second.recv(resumeResult)
			if query == "StartTurn" {
				second.sendUser("m")
				second.init()
				second.echo("m")
				second.result("success", "m")
			}
			second.barrier()
			e := newEnv(t)
			e.process(first, fakeharness.Invocation{})
			e.process(second, fakeharness.Invocation{})
			e.writeTranscript("conversation", `{}`)
			a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: ptr("conversation")}, &corev1.Config{})
			barrier(t, a)
			a.kill()
			switch query {
			case "StartTurn":
				if err := a.StartTurn(text("m", "hi")); err != nil {
					t.Fatal(err)
				}
				barrier(t, a)
			case "SmallModel":
				a.Live()
			default:
				barrier(t, a)
			}
			var facts, turns, ends int
			for _, ev := range reported(a) {
				switch x := ev.Data.(type) {
				case harnessEmitted:
					facts++
				case taskEnded:
					ends++
					if x.TaskId != "shell" || x.Outcome != string(types.OutcomeStopped) {
						t.Errorf("unexpected end %+v", x)
					}
				case turnStarted:
					turns++
					if x.GetOrigin() != string(types.OriginUser) || len(x.Triggers) > 0 {
						t.Errorf("unexpected turn %+v", x)
					}
				case runEnded:
					if deref(x.Text) != "done" {
						t.Error("empty resume run")
					}
				}
			}
			if facts != 3 || ends != 1 || query == "StartTurn" && turns != 1 || query != "StartTurn" && turns != 0 {
				t.Errorf("facts %d, ends %d, turns %d", facts, ends, turns)
			}
			if tasks := a.Works().Tasks; len(tasks) != 0 {
				t.Errorf("the ended process left tasks %+v", tasks)
			}
		})
	}
}

func TestResumeSkipsResultsWithoutOutput(t *testing.T) {
	work := []string{"text", "failed", "errors", "read", "write"}
	for name, edit := range map[string][2]string{
		"absent result":      {`"result":"",`, ``},
		"text":               {`"result":""`, `"result":"reply"`},
		"missing error flag": {`"is_error":false,`, ``},
		"failed":             {`"is_error":false`, `"is_error":true`},
		"errors":             {`"stop_reason":null`, `"errors":["failed"]`},
		"stop":               {`"stop_reason":null`, `"stop_reason":"end_turn"`},
		"turns":              {`"num_turns":0`, `"num_turns":1`},
		"API time":           {`"duration_api_ms":0`, `"duration_api_ms":1`},
		"missing API time":   {`"duration_api_ms":0,`, ``},
		"missing tokens":     {`"output_tokens":0,`, ``},
		"read":               {`"cache_read_input_tokens":0`, `"cache_read_input_tokens":1`},
		"write":              {`"cache_creation_input_tokens":0`, `"cache_creation_input_tokens":1`},
		"user":               {`"stop_reason":null`, `"user_message_uuid":"u"`},
		"users":              {`"stop_reason":null`, `"user_message_uuids":["u"]`},
		"begun":              {`"stop_reason":null`, `"begun_message_ids":["b"]`},
		"producer":           {`"kind":`, `"producer":"session-task","kind":`},
		"run":                {`"kind":`, `"runId":"live","kind":`},
		"other origin":       {`task-notification`, `prompt`},
		"other session":      {`@SESSION_ID@`, `elsewhere`},
	} {
		t.Run(name, func(t *testing.T) {
			var tr traffic
			tr.resume("2.1.300", resumeAgent)
			tr.init()
			tr.recv(strings.Replace(resumeResult, edit[0], edit[1], 1))
			tr.barrier()
			_, a := openResume(t, tr)
			barrier(t, a)
			if turn, want := slices.ContainsFunc(reported(a), mainTurnEnded), slices.Contains(work, name); turn != want {
				t.Fatalf("the run opened a turn: %v, want %v", turn, want)
			}
		})
	}
}

func TestResumeFirstWorkFrame(t *testing.T) {
	for name, frame := range map[string]string{
		"requesting": `{"type":"system","subtype":"status","status":"requesting"}`,
		"stream":     `{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_repeat"}}}`,
		"assistant":  `{"type":"assistant","uuid":"a","message":{"content":[{"type":"text","text":"answer"}]}}`,
		"error":      `{"type":"assistant","error":"authentication_failed","is_api_error_message":true,"message":{"content":"denied"}}`,
		"retry":      `{"type":"system","subtype":"api_retry","error":"retrying"}`,
		"tool":       `{"type":"tool_progress","tool_use_id":"call"}`,
		"question":   `{"type":"control_request","request_id":"perm","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":` + askInputJSON + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var tr traffic
			tr.resume("2.1.352", resumeAgent)
			tr.init()
			tr.barrier()
			tr.barrier(frame)
			if name == "stream" {
				tr.textBlock(2, "first")
			}
			tr.barrier(resumeResult)
			_, a := openResume(t, tr)
			barrier(t, a)
			if a.state() != adaptercore.Idle {
				t.Fatal("opened before the first work frame")
			}
			barrier(t, a)
			if a.state() != adaptercore.Running {
				t.Fatal("first work frame did not open a turn")
			}
			barrier(t, a)
			var events []string
			for _, ev := range reported(a) {
				switch x := ev.Data.(type) {
				case harnessChanged, harnessEmitted:
				case turnStarted:
					events = append(events, x.GetOrigin())
				case runEnded:
					events = append(events, "run")
				case turnEnded:
					events = append(events, x.Outcome)
				case partial:
					if x.ModelMessageId == nil || x.BlockIndex == nil || *x.BlockIndex != 2 || x.Text != "first" {
						t.Fatalf("lost the stream's first block: %+v", x)
					}
					events = append(events, "frame")
				default:
					events = append(events, "frame")
				}
			}
			want := []string{"harness", "frame", "run", "completed"}
			if name == "requesting" {
				want = []string{"harness", "run", "completed"}
			}
			if !slices.Equal(events, want) {
				t.Fatalf("event order %v, want %v", events, want)
			}
		})
	}
}

func TestResumeStoppedDuringControl(t *testing.T) {
	for _, method := range []string{"initialize", "get_settings"} {
		t.Run(method, func(t *testing.T) {
			var tr traffic
			if method == "get_settings" {
				tr.resume("2.1.352", resumeAgent)
				tr.init()
			}
			tr.send(`{"type":"control_request","request_id":"pending","request":{"subtype":"` + method + `"}}`)
			tr.recv(resumeBash)
			e := newEnv(t)
			e.writeTranscript("conversation", `{}`)
			e.process(tr, fakeharness.Invocation{})
			a := e.openWith(adapter.Launch{}, adapter.Options{Conversation: ptr("conversation")}, &corev1.Config{})
			c, stop := context.WithCancel(ctx(t))
			opened := make(chan error, 1)
			go func() { _, _, err := a.Config.Open(c, a.Options, a.Now, a.Last); opened <- err }()
			a.Wait("the notification before the reply", func(ev adapter.Event) bool {
				f, ok := ev.Data.(harnessEmitted)
				return ok && f.Raw.AsMap()["task_id"] == "shell"
			})
			stop()
			if err := waitErr(t, opened); !errors.Is(err, context.Canceled) {
				t.Fatalf("pending %s returned %v", method, err)
			}
		})
	}
}

func TestResumeInputFates(t *testing.T) {
	for _, fate := range []string{"partial", "system", "refused", "stopped", "failed", "cost", "compact"} {
		t.Run(fate, func(t *testing.T) {
			var tr traffic
			tr.resume("2.1.352", resumeBash)
			tr.init()
			tr.barrier()
			tr.sendUser("m")
			tr.lifecycle("m", "queued")
			tr.recv(resumeResult)
			msgs := []adapter.Message{text("m", "first")}
			origin := types.OriginUser
			var want []string
			switch fate {
			case "system":
				msgs[0].Kind = string(types.KindSystem)
				origin = types.OriginSystem
				tr.lifecycle("m", "completed")
				want = []string{"completed"}
			case "partial":
				msgs[0].Kind = string(types.KindSystem)
				msgs = append(msgs, text("n", "second"))
				tr.sendUser("n")
				tr.lifecycle("n", "discarded")
				tr.init()
				tr.echo("m")
				tr.result("success", "m")
				want = []string{"done", "completed"}
			case "refused":
				tr.lifecycle("m", "refused")
			case "stopped":
				tr.init()
				tr.lifecycle("m", "started")
				tr.send(`{"type":"control_request","request_id":"interrupt","request":{"subtype":"interrupt"}}`)
				tr.result("error_during_execution", "m")
				want = []string{"done", "stopped"}
			case "failed":
				tr.init()
				tr.recv(`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["failed after resume"],"user_message_uuid":"m"}`)
				want = []string{"", "failed after resume"}
			case "cost":
				msgs[0] = text("m", "/cost")
				tr.init()
				tr.recv(`{"type":"result","session_id":"@SESSION_ID@","subtype":"success","result":"total cost","num_turns":0,"duration_api_ms":0,"user_message_uuid":"m"}`)
				want = []string{"total cost", "completed"}
			case "compact":
				tr.lifecycle("m", "started")
				tr.init()
				tr.result("success", "m")
				want = []string{"done", "completed"}
			}
			if fate != "stopped" {
				tr.barrier()
			}
			_, a := openResume(t, tr)
			barrier(t, a)
			var err error
			switch fate {
			case "compact":
				err = a.Compact(adaptertest.CompactMessage("m"))
			default:
				err = a.StartTurn(msgs...)
			}
			switch fate {
			case "refused":
				if err == nil {
					t.Fatal("unclaimed input was accepted")
				}
			case "partial":
				if ids := taken(a.All()); err == nil || !slices.Equal(ids, []string{"m"}) {
					t.Fatalf("partial: %v, and Claude Code took %v", err, ids)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			var events []adapter.Event
			if fate == "stopped" {
				a.StopTurn()
				a.Wait("the interrupted run's end", mainTurnEnded)
				events = a.All()
			} else {
				barrier(t, a)
				events = reported(a)
			}
			var got []string
			for _, ev := range events {
				switch x := ev.Data.(type) {
				case turnStarted:
					if x.GetOrigin() != string(origin) || len(want) == 0 {
						t.Errorf("unexpected start %+v", x)
					}
				case runEnded:
					got = append(got, deref(x.Text))
				case turnEnded:
					if !isFailed(ev) {
						got = append(got, x.Outcome)
						continue
					}
					if x.Summary != nil || failure(ev).Type != types.ErrorHarnessFailed {
						t.Fatalf("resume changed the failure: %+v", ev)
					}
					got = append(got, failure(ev).Message)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("events %v, want %v", got, want)
			}
		})
	}
}
