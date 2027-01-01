// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func TestConformance(t *testing.T) {
	adaptertest.Run(t, adaptertest.Harness{
		Capabilities: Capabilities(),
		Use: func(t *testing.T, s adaptertest.Scenario) (adaptertest.Config, *corev1.Config) {
			a := useScenario(t, s)
			return a.Config, a.Now
		},
		UseEndpoint: func(t *testing.T, ep *adapter.ModelEndpoint) (adaptertest.Config, *corev1.Config) {
			e := newEnv(t)
			e.process(nil, fakeharness.Invocation{})
			a := e.open(adapter.Launch{Model: ep})
			return a.Config, a.Now
		},
		Process:      fakeharness.Process,
		Questions:    conformanceQuestions,
		Plan:         conformancePlan,
		Commands:     conformanceCommands,
		PartialStart: true,
		Credential:   authTokenKey,
		Effort:       types.EffortHigh,
		NoEffort:     types.EffortMax,
		Fast:         true,
	})
}

var conformanceQuestions = []*corev1.Question{
	{Id: "1", Header: ptr("Library"), Prompt: "Which library?", FreeText: true,
		Options: []*corev1.QuestionOption{{Id: "date-fns", Label: "date-fns", Description: ptr("Small")}, {Id: "moment", Label: "moment", Description: ptr("Big")}}},
	{Id: "2", Header: ptr("Features"), Prompt: "Which features?", MultiSelect: true, FreeText: true,
		Options: []*corev1.QuestionOption{{Id: "a", Label: "a", Description: ptr("The first")}, {Id: "b", Label: "b"}}},
}

const askInputJSON = `{"questions":[{"question":"Which library?","header":"Library","options":[{"label":"date-fns","description":"Small"},{"label":"moment","description":"Big"}],"multiSelect":false},{"question":"Which features?","header":"Features","options":[{"label":"a","description":"The first"},{"label":"b","description":""}],"multiSelect":true}]}`

var conformancePlan = []*corev1.PlanItem{{Text: "Read the code", Status: string(types.PlanCompleted)}, {Text: "Write the fix", Status: string(types.PlanInProgress)}}

var conformanceCommands = []*corev1.Command{
	{Name: "compact", Description: ptr("Free up context"), ArgumentHint: ptr("<instructions>"), Scope: ptr(string(types.ScopeBuiltin))},
	{Name: "deploy", Description: ptr("Deploys the app")},
}

func (tr *traffic) askQuestion() {
	tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_Q","name":"AskUserQuestion","input":` + askInputJSON + `}]}}`)
	tr.recv(`{"type":"control_request","request_id":"perm-1","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","display_name":"AskUserQuestion","input":` + askInputJSON + `,"tool_use_id":"toolu_Q"}}`)
}

func (tr *traffic) reportedCall(n int, tool, input, result string, isError bool, report string) {
	id := fmt.Sprintf("toolu_F%d", n)
	tr.recv(fmt.Sprintf(`{"type":"assistant","uuid":"f%d","parent_tool_use_id":null,"message":{"id":"msg_f%d","content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`, n, n, id, tool, input))
	tr.recv(fmt.Sprintf(`{"type":"user","uuid":"g%d","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q,"is_error":%t}]},"tool_use_result":%s}`, n, id, result, isError, report))
}

func (tr *traffic) planCall(n int, tool, input, result string) {
	id := fmt.Sprintf("toolu_P%d", n)
	tr.recv(fmt.Sprintf(`{"type":"assistant","uuid":"p%d","parent_tool_use_id":null,"message":{"id":"msg_p%d","content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}]}}`, n, n, id, tool, input))
	tr.recv(fmt.Sprintf(`{"type":"user","uuid":"r%d","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]}}`, n, id, result))
}

func (tr *traffic) taskFile(home, list string, id int, subject, status string) {
	change := map[string]any{"path": fmt.Sprintf("%s/tasks/%s/%d.json", home, list, id)}
	if status != "deleted" {
		change["data"] = map[string]any{"id": fmt.Sprint(id), "subject": subject, "description": subject, "status": status, "blocks": []string{}, "blockedBy": []string{}}
	}
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirFile, Line: mustJSON(change)})
}

func useScenario(t *testing.T, s adaptertest.Scenario) *session {
	e := newEnv(t)
	var tr traffic
	inv := fakeharness.Invocation{}
	start := func(ids ...string) {
		for _, id := range ids {
			tr.sendUser(id)
		}
		tr.init()
		for _, id := range ids {
			tr.echo(id)
		}
	}
	switch s {
	case adaptertest.ScenarioTurn:
		start("m1", "m2")
		tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"message_start","message":{"id":"msg_1"}}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}}`)
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","model":"claude-test","content":[{"type":"text","text":"Hello"}],"usage":{"input_tokens":5,"output_tokens":2}}}`)
		tr.recv(`{"type":"brand_new_event","detail":1}`)
		tr.result("success", "m1", "m2")
	case adaptertest.ScenarioTurnRejected:
		tr.sendUser("m1")
		tr.recv(`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: x"]}`)
		inv.ExitAtEnd = true
	case adaptertest.ScenarioDeliver:
		start("m1")
		tr.sendUser("m2")
		tr.echo("m2")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"noted"}]}}`)
		tr.result("success", "m1", "m2")
	case adaptertest.ScenarioDeliverRefused:
		start("m1")
		tr.sendUser("m2")
		tr.recv(`{"type":"command_lifecycle","command_uuid":"m2","state":"refused"}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioStop:
		start("m1")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_A","name":"Agent","input":{"description":"look","prompt":"look around","subagent_type":"general-purpose","run_in_background":true}}]}}`)
		tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","run_id":"r1","tool_use_id":"toolu_A","description":"look","subagent_type":"general-purpose","is_backgrounded":true,"task_type":"local_agent","prompt":"look around"}`)
		tr.recv(`{"type":"user","uuid":"s0","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"role":"user","content":[{"type":"text","text":"look around"}]}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":"toolu_A","agent_id":"agent-1","event":{"type":"message_start","message":{"id":"msg_s1"}}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":"toolu_A","agent_id":"agent-1","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}`)
		tr.recv(`{"type":"stream_event","parent_tool_use_id":"toolu_A","agent_id":"agent-1","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thinking"}}}`)
		tr.recv(`{"type":"assistant","uuid":"s1","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s1","content":[{"type":"thinking","thinking":"thinking"}]}}`)
		tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"tool_use","id":"toolu_B","name":"Bash","input":{"command":"sleep 100","run_in_background":true}}]}}`)
		tr.recv(`{"type":"system","subtype":"task_started","task_id":"shell-1","tool_use_id":"toolu_B","description":"sleep","is_backgrounded":true,"task_type":"local_bash"}`)
		tr.send(`{"type":"control_request","request_id":"i1","request":{"subtype":"interrupt"}}`)
		tr.result("error_during_execution", "m1")
		tr.send(`{"type":"control_request","request_id":"t1","request":{"subtype":"stop_task"}}`)
		tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"t1","response":{}}}`)
		tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"killed","end_time":1794870250147}}`)
		tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_A","status":"stopped","summary":"stopped"}`)
		tr.control("get_task_output", "o1", `{"output":"","total_bytes":0,"truncated":false}`)
		tr.send(`{"type":"control_request","request_id":"t2","request":{"subtype":"stop_task"}}`)
		tr.recv(`{"type":"control_response","response":{"subtype":"success","request_id":"t2","response":{}}}`)
		tr.recv(`{"type":"system","subtype":"task_updated","task_id":"shell-1","patch":{"status":"killed"}}`)
		tr.recv(`{"type":"system","subtype":"task_notification","task_id":"shell-1","tool_use_id":"toolu_B","status":"stopped","summary":"stopped"}`)
	case adaptertest.ScenarioPartialStart:
		// Claude Code takes m1 and refuses m2.
		tr.sendUser("m1")
		tr.sendUser("m2")
		tr.init()
		tr.echo("m1")
		tr.recv(`{"type":"command_lifecycle","command_uuid":"m2","state":"refused"}`)
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"ok"}]}}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioIdleChild:
		// A foreground subagent run completes: its turn ends, the thread
		// does not, since SendMessage could continue it.
		start("m1")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_A","name":"Agent","input":{"description":"count","prompt":"count the files","subagent_type":"general-purpose"}}]}}`)
		tr.recv(`{"type":"system","subtype":"task_started","task_id":"agent-1","run_id":"r1","tool_use_id":"toolu_A","description":"count","subagent_type":"general-purpose","is_backgrounded":false,"task_type":"local_agent","prompt":"count the files"}`)
		tr.recv(`{"type":"assistant","uuid":"s1","parent_tool_use_id":"toolu_A","agent_id":"agent-1","message":{"id":"msg_s1","content":[{"type":"text","text":"3 files"}]}}`)
		tr.recv(`{"type":"system","subtype":"task_updated","task_id":"agent-1","patch":{"status":"completed","end_time":1794870250147}}`)
		tr.recv(`{"type":"system","subtype":"task_notification","task_id":"agent-1","tool_use_id":"toolu_A","status":"completed","summary":"3 files"}`)
		tr.recv(`{"type":"user","uuid":"u2","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_A","content":[{"type":"text","text":"3 files"}]}]}}`)
		tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"text","text":"There are 3 files."}]}}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioStopIgnored:
		tr.transcript(e)
		start("m1")
		inv.HangAfter = &fakeharness.Hang{Lines: 2, OnInterrupt: fakeharness.OnInterruptIgnore}
	case adaptertest.ScenarioReopen:
		e.writeTranscript(adaptertest.SessionID, `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
		start("m1")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"again"}]}}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioResumeLost:
		return e.open(adapter.Launch{})
	case adaptertest.ScenarioOpenFails:
		e.writeTranscript(adaptertest.SessionID, `{"type":"user","uuid":"u1","message":{"role":"user","content":"hi"}}`)
		tr.init()
		tr.recv(`{"type":"system","subtype":"task_started","task_id":"shell-1","tool_use_id":"toolu_B","description":"sleep","is_backgrounded":true,"task_type":"local_bash"}`)
		inv.CrashAfter = &fakeharness.Crash{Lines: 2, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
	case adaptertest.ScenarioUntypedError:
		start("m1")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"error":"unknown","message":{"id":"msg_1","content":[{"type":"text","text":"` + adaptertest.UntypedError + `"}]}}`)
		tr.result("error_during_execution", "m1")
	case adaptertest.ScenarioExitMidTurn:
		tr.transcript(e)
		start("m1")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"msg_1","content":[{"type":"text","text":"half"}]}}`)
		inv.CrashAfter = &fakeharness.Crash{Lines: 3, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
	case adaptertest.ScenarioExitAfterAccept:
		tr.transcript(e)
		tr.sendUser("m1")
		tr.lifecycle("m1", "started")
		inv.CrashAfter = &fakeharness.Crash{Lines: 1, ExitCode: adaptertest.ExitStatus, Stderr: adaptertest.ExitStderr}
	case adaptertest.ScenarioFailedQuietly:
		start("m1")
		tr.recv(`{"type":"result","subtype":"error_max_turns","is_error":true,"errors":["` + adaptertest.QuietError + `"],"user_message_uuids":["m1"],"num_turns":3,"duration_ms":10,"usage":{"input_tokens":5,"output_tokens":2}}`)
	case adaptertest.ScenarioQuestion:
		start("m1")
		tr.askQuestion()
		tr.send(`{"type":"control_response","response":{"subtype":"success","request_id":"perm-1","response":{}}}`)
		tr.recv(`{"type":"user","uuid":"u2","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_Q","content":"User has answered your questions"}]}}`)
		tr.recv(`{"type":"assistant","uuid":"a2","parent_tool_use_id":null,"message":{"id":"msg_2","content":[{"type":"text","text":"date-fns it is."}]}}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioQuestionStop:
		start("m1")
		tr.askQuestion()
		tr.send(`{"type":"control_request","request_id":"i1","request":{"subtype":"interrupt"}}`)
		tr.recv(`{"type":"control_cancel_request","request_id":"perm-1"}`)
		tr.recv(`{"type":"user","uuid":"u2","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_Q","content":"The user doesn't want to proceed with this tool use.","is_error":true}]}}`)
		tr.result("error_during_execution", "m1")
	case adaptertest.ScenarioPlan:
		start("m1")
		tr.taskFile(e.home, "@SESSION_ID@", 1, "Read the code", "pending")
		tr.planCall(1, "TaskCreate", `{"subject":"Read the code","description":"Read it"}`, "Task #1 created successfully: Read the code")
		tr.taskFile(e.home, "@SESSION_ID@", 2, "Write a fix", "pending")
		tr.planCall(2, "TaskCreate", `{"subject":"Write a fix","description":"Write it"}`, "Task #2 created successfully: Write a fix")
		tr.taskFile(e.home, "@SESSION_ID@", 3, "Throw away", "pending")
		tr.planCall(3, "TaskCreate", `{"subject":"Throw away","description":"x"}`, "Task #3 created successfully: Throw away")
		tr.taskFile(e.home, "@SESSION_ID@", 1, "Read the code", "completed")
		tr.planCall(4, "TaskUpdate", `{"taskId":"1","status":"completed"}`, "Updated task #1 status")
		tr.taskFile(e.home, "@SESSION_ID@", 2, "Write the fix", "in_progress")
		tr.planCall(5, "TaskUpdate", `{"taskId":"2","status":"in_progress","subject":"Write the fix"}`, "Updated task #2 status, subject")
		tr.taskFile(e.home, "@SESSION_ID@", 3, "", "deleted")
		tr.planCall(6, "TaskUpdate", `{"taskId":"3","status":"deleted"}`, "Updated task #3 deleted")
		tr.planCall(7, "TaskUpdate", `{"taskId":"1","status":"blocked"}`, "Updated task #1 status")
		tr.recv(`{"type":"assistant","uuid":"a9","parent_tool_use_id":null,"message":{"id":"msg_9","content":[{"type":"text","text":"Planned."}]}}`)
		tr.result("success", "m1")
	case adaptertest.ScenarioCommands:
		inv.Answers = map[string]json.RawMessage{"control_request/reload_plugins": json.RawMessage(
			`{"commands":[{"name":"compact","description":"Free up context","argumentHint":"<instructions>","builtin":true},{"name":"deploy","description":"Deploys the app","argumentHint":""}]}`)}
	case adaptertest.ScenarioCompact:
		tr.compactStart()
		tr.recv(`{"type":"system","subtype":"status","status":null,"compact_result":"success"}`)
		tr.init()
		tr.recv(`{"type":"system","subtype":"compact_boundary","compact_metadata":{"trigger":"manual","pre_tokens":16631,"post_tokens":1138,"duration_ms":3215}}`)
		tr.recv(`{"type":"user","uuid":"s1","isSynthetic":true,"parent_tool_use_id":null,"message":{"role":"user","content":"This session is being continued from a previous conversation."}}`)
		tr.recv(`{"type":"user","uuid":"s2","isReplay":true,"parent_tool_use_id":null,"message":{"role":"user","content":"<local-command-stdout>Compacted </local-command-stdout>"}}`)
		tr.compactResult()
	case adaptertest.ScenarioCompactEmpty:
		tr.sendUser("c1")
		tr.init()
		tr.lifecycle("c1", "started")
		tr.recv(`{"type":"assistant","uuid":"a1","parent_tool_use_id":null,"message":{"id":"x1","model":"<synthetic>","content":[{"type":"text","text":"Error: No messages to compact"}]},"local_command_run":{"command":"compact","args":""},"local_command_outcome":{"kind":"failed"}}`)
		tr.compactResult()
	case adaptertest.ScenarioCompactStop:
		tr.compactStart()
		tr.send(`{"type":"control_request","request_id":"i1","request":{"subtype":"interrupt"}}`)
		tr.recv(`{"type":"system","subtype":"status","status":null,"compact_result":"failed","compact_error":"Request was aborted."}`)
		tr.result("error_during_execution", "c1")
	case adaptertest.ScenarioConfig:
		e.process(tr, inv)
		return e.openWith(adapter.Launch{}, adapter.Options{}, &corev1.Config{Model: ptr("claude-haiku-5-5")}) // it has no effort max
	default:
		t.Fatalf("no script for scenario %s", s)
	}
	e.process(tr, inv)
	if slices.Contains([]adaptertest.Scenario{adaptertest.ScenarioStopIgnored, adaptertest.ScenarioExitMidTurn, adaptertest.ScenarioExitAfterAccept}, s) {
		tr = nil
		start("m2")
		tr.result("success", "m2")
		e.process(tr, fakeharness.Invocation{})
	}
	return e.open(adapter.Launch{})
}

// transcript has Claude Code write the conversation.
func (tr *traffic) transcript(e *env) {
	path := filepath.Join(e.home, "projects", EncodeWorkDir(resolve(e.work)), "@SESSION_ID@.jsonl")
	*tr = append(*tr, fakeharness.TrafficLine{Dir: fakeharness.DirFile, Line: mustJSON(map[string]any{"path": path, "data": map[string]any{}})})
}

func (tr *traffic) compactStart() {
	tr.sendUser("c1")
	tr.init()
	tr.lifecycle("c1", "started")
	tr.recv(`{"type":"system","subtype":"status","status":"compacting"}`)
}

func (tr *traffic) compactResult() {
	tr.recv(`{"type":"result","subtype":"success","is_error":false,"result":"","user_message_uuids":["c1"],"local_command":"compact","num_turns":0,"total_cost_usd":0.003,"usage":{"input_tokens":0,"output_tokens":0}}`)
	tr.lifecycle("c1", "completed")
}
