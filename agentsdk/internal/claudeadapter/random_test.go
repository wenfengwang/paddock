// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// fed is an adapter on a process that says nothing: a test gives it the lines.
func fed(t *testing.T, c adaptercore.HarnessConfig) adaptertest.Fed {
	launch := adaptercore.Launch{Launch: adapter.Launch{Home: t.TempDir(), WorkDir: t.TempDir()}}
	a := &Adapter{launch: launch, private: adaptercore.NewPrivateDir(nil), now: &corev1.Config{},
		sent: map[string]any{}, work: map[string]*work{}}
	a.forget()
	c.Interrupt, c.Gone = a.interrupt, a.gone
	if err := a.Run(c); err != nil {
		t.Fatal(err)
	}
	return adaptertest.Fed{Adapter: a, Holder: &a.Harness, Handle: a.handle}
}

func brief(events []adapter.Event) []string {
	var out []string
	for _, ev := range events {
		s := ev.ThreadID + " "
		switch e := ev.Data.(type) {
		case threadStarted:
			s += "started under " + deref(e.ParentThreadId)
		case threadEnded:
			s += e.Outcome
		case turnStarted:
			s += "turn"
		case turnEnded:
			s += "turn " + e.Outcome
		case created:
			s += msgText(e.Message)
		case errorRaised:
			s += "error " + e.Message
		case taskStarted:
			s += "task " + e.TaskId
		case taskEnded:
			s += "task " + e.TaskId + " " + e.Outcome
		case harnessEmitted:
			s += e.RawType
		default:
			s = fmt.Sprintf("%T", ev.Data)
		}
		out = append(out, s)
	}
	return out
}

func TestAnIDHasOneRecord(t *testing.T) {
	const (
		says   = `{"type":"assistant","agent_id":"%s","message":{"content":[{"type":"text","text":"%s"}]}}`
		starts = `{"type":"system","subtype":"task_started","task_id":"%s","task_type":"%s"}`
		under  = `{"type":"system","subtype":"task_started","task_id":"%s","task_type":"%s","parent_task_id":"%s"}`
		ends   = `{"type":"system","subtype":"task_notification","task_id":"%s","status":"%s"}`
	)
	for _, c := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"a task never speaks", []string{
			fmt.Sprintf(starts, "x", "new_kind"), fmt.Sprintf(says, "x", "hi"),
			`{"type":"assistant","agent_id":"x","error":"overloaded","message":{"content":[]}}`,
			`{"type":"system","subtype":"api_retry","agent_id":"x","error":"overloaded"}`,
			`{"type":"control_request","request_id":"q","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","agent_id":"x","input":{"questions":[{"question":"?","options":[{"label":"a"},{"label":"b"}]}]}}}`,
			fmt.Sprintf(starts, "w", "local_workflow"),
			`{"type":"system","subtype":"task_progress","task_id":"w","workflow_progress":[{"type":"workflow_agent","agentId":"x","state":"done"}]}`,
		}, []string{"main task x", "w started under main", "w turn", "main task x stopped", "w turn stopped", "w stopped"}},
		{"a task that ended stays ended", []string{
			fmt.Sprintf(starts, "b", "local_bash"), fmt.Sprintf(ends, "b", "completed"), fmt.Sprintf(starts, "b", "local_bash"), fmt.Sprintf(starts, "b", "local_agent"),
		}, []string{"main task b", "main task b completed"}},
		{"a thread that starts again keeps its parent", []string{
			fmt.Sprintf(starts, "a", "local_agent"), fmt.Sprintf(under, "child", "local_agent", "a"), fmt.Sprintf(ends, "a", "stopped"),
			fmt.Sprintf(under, "a", "local_agent", "child"), fmt.Sprintf(says, "a", "again"), fmt.Sprintf(ends, "a", "stopped"),
			fmt.Sprintf(under, "a", "local_bash", "a"), `{"type":"system","subtype":"background_tasks_changed","tasks":[]}`,
		}, []string{"a started under main", "a turn", "child started under a", "child turn", "a turn stopped", "a stopped",
			"a started under main", "a turn", "a again", "a turn stopped", "a stopped",
			"a started under main", "a turn", "a turn stopped", "a stopped", "child turn stopped", "child stopped"}},
		{"an ambient start changes nothing", []string{
			fmt.Sprintf(starts, "a", "local_agent"), fmt.Sprintf(under, "child", "local_agent", "a"),
			`{"type":"system","subtype":"task_started","task_id":"a","task_type":"local_agent","ambient":true}`, fmt.Sprintf(says, "a", "hi"),
			`{"type":"system","subtype":"background_tasks_changed","tasks":[]}`, fmt.Sprintf(ends, "a", "completed"),
			`{"type":"system","subtype":"task_started","task_id":"new","task_type":"local_agent","ambient":true}`, fmt.Sprintf(says, "new", "hi"), fmt.Sprintf(starts, "new", "local_agent"),
		}, []string{"a started under main", "a turn", "child started under a", "child turn", "a hi", "a turn completed", "child turn stopped", "child stopped"}},
		{"an error is on a thread that has started and not ended", []string{
			`{"type":"assistant","agent_id":"a","error":"overloaded","message":{"content":[]}}`, fmt.Sprintf(ends, "a", "stopped"),
			`{"type":"assistant","agent_id":"a","error":"overloaded","message":{"content":[]}}`,
		}, []string{"a started under main", "a turn", "a error overloaded", "a turn stopped", "a stopped"}},
		{"a task's reports go on after the end of its thread", []string{
			fmt.Sprintf(starts, "a", "local_agent"), fmt.Sprintf(under, "b", "local_bash", "a"),
			`{"type":"system","subtype":"task_started","task_id":"late","task_type":"local_bash","parent_task_id":"a","is_backgrounded":false}`, fmt.Sprintf(ends, "a", "stopped"),
			`{"type":"system","subtype":"task_updated","task_id":"late","patch":{"is_backgrounded":true}}`, fmt.Sprintf(ends, "b", "completed"), fmt.Sprintf(ends, "late", "failed"),
		}, []string{"a started under main", "a turn", "a task b", "a turn stopped", "a stopped", "a task late", "a task b completed", "a task late failed"}},
		{"a child is known before the call that started it", []string{
			`{"type":"system","subtype":"task_started","task_id":"a","task_type":"local_agent","tool_use_id":"c"}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c","name":"Agent"}]}}`,
			`{"type":"assistant","parent_tool_use_id":"c","message":{"content":[{"type":"text","text":"hi"}]}}`,
		}, []string{"a started under main", "a turn", "a hi", "a turn stopped", "a stopped"}},
		{"what is no line", []string{
			`[]`, `null`, `"x"`, `5`, `{}`, `{"type":5}`, `{"message":{}}`, fmt.Sprintf(starts, "", "local_agent"), fmt.Sprintf(starts, "", "local_bash"),
			`{"type":"system","subtype":"task_updated","patch":{"status":"completed"}}`, `{"type":"new"}`,
		}, []string{"main new"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var events []adapter.Event
			a := fed(t, adaptercore.HarnessConfig{Command: adaptercore.Command{Name: "Claude Code", Path: "cat"}, Handle: func([]byte) {},
				Options: adapter.Options{Report: func(ev adapter.Event) { events = append(events, ev) }}})
			a.Holder.Lock()
			for _, l := range c.lines {
				a.Handle([]byte(l))
			}
			a.Holder.Unlock()
			a.Holder.Process.Kill()
			<-a.Holder.Process.Done()
			if err := a.Adapter.Close(); err != nil {
				t.Fatal(err)
			}
			if got := brief(events); !slices.Equal(got, c.want) {
				t.Errorf("events %q, want %q", got, c.want)
			}
		})
	}
}

const (
	anyID    = `$(a|a|x|w|b|m)%i`
	ofThread = `$(||||,"agent_id":"` + anyID + `"|,"parent_tool_use_id":"%c")`
	flags    = `$(|,"tool_use_id":"%c")$(||,"is_backgrounded":$(true|false))$(|,"run_id":"r$(1|2)")$(|||,"parent_task_id":"` + anyID + `")`
	blocks   = `$({"type":"text","text":"$(hi||there)"}|{"type":"thinking","thinking":"hm"}|` +
		`{"type":"tool_use","id":"%C","name":"$(Bash|Monitor|Agent|Agent|mcp__x__y|New)","input":{"command":"ls"}}|` +
		`{"type":"tool_use","id":"%P","name":"TaskCreate"}|` +
		`{"type":"web_search_tool_result","tool_use_id":"%c","content":{"type":"web_search_tool_result_error"}})`
)

var randomLines = []string{
	`{"type":"system","subtype":"init","model":"claude-$(a|b)","permissionMode":"bypassPermissions","skills":["s"]}`,
	`{"type":"system","subtype":"status","status":"$(requesting|requesting|compacting|)","compact_result":"$(|||failed)"` + ofThread + `}`,
	`{"type":"assistant","uuid":"l%n","request_id":"$(|q1|q2)","message":{"id":"$(|msg1|msg2)","model":"claude-a","content":[` + blocks + `],"usage":{"input_tokens":3},"stop_reason":"$(|end_turn|tool_use)"}` + ofThread + `}`,
	`{"type":"assistant","uuid":"l%n","message":{"model":"$(claude-a|<synthetic>)","content":[` + blocks + `,` + blocks + `]}` + ofThread + `}`,
	`{"type":"assistant","uuid":"l%n","error":"$(rate_limit|server_error)","is_api_error_message":$(true|false),"message":{"content":[` + blocks + `]}` + ofThread + `}`,
	`{"type":"user","uuid":"l%n","message":{"content":[{"type":"tool_result","tool_use_id":"$(%c|%c|%p)","content":"out","is_error":$(true|false)}]},"tool_use_result":{"a":1}` + ofThread + `}`,
	`{"type":"user","uuid":"%u","isReplay":true,"message":{"content":"x"}}`,
	`{"type":"result","subtype":"$(success|success|error_during_execution)","is_error":false,"result":"$(|done)","num_turns":$(0|1),"user_message_uuids":["%u"]}`,
	`{"type":"command_lifecycle","command_uuid":"%u","state":"$(queued|started|completed|completed|cancelled|discarded)"}`,
	`{"type":"stream_event","api_message_id":"$(|msg1|msg2)","event":{"type":"$(message_start|content_block_start|content_block_delta|content_block_delta|content_block_stop|message_delta|message_stop)",` +
		`"index":$(0|1),"message":{"id":"$(msg1|msg2)"},"content_block":{"type":"$(text|thinking|tool_use)","id":"$(|%c)"},"delta":{"type":"$(text_delta|thinking_delta)","text":"t","thinking":"h","stop_reason":"end_turn"}}` + ofThread + `}`,
	`{"type":"system","subtype":"task_started","task_id":"a%i","task_type":"local_agent"` + flags + `}`,
	`{"type":"system","subtype":"task_started","task_id":"a%i","task_type":"local_agent"` + flags + `}`,
	`{"type":"system","subtype":"task_started","task_id":"b%i","task_type":"local_bash"` + flags + `}`,
	`{"type":"system","subtype":"task_started","task_id":"w%i","task_type":"$(local_workflow|local_workflow|monitor_mcp)"` + flags + `}`,
	`{"type":"system","subtype":"task_started","task_id":"$(|` + anyID + `|` + anyID + `)","task_type":"$(local_bash|local_agent|local_workflow|new)","ambient":$(true|false|false)` + flags + `}`,
	`{"type":"system","subtype":"task_progress","task_id":"w%i","workflow_progress":[{"type":"workflow_agent","agentId":"` + anyID + `","state":"$(running|running|done|error)","skipped":$(true|false)}]}`,
	`{"type":"system","subtype":"task_updated","task_id":"$(|` + anyID + `|` + anyID + `)","patch":{"status":"$(|running|completed|failed|killed)"$(|,"is_backgrounded":$(true|false))}}`,
	`{"type":"system","subtype":"task_notification","uuid":"n%i","task_id":"$(|` + anyID + `|` + anyID + `|` + anyID + `)","status":"$(completed|failed|stopped)","run_id":"$(||r1|r2)"}`,
	`{"type":"system","subtype":"background_tasks_changed","tasks":[$(|{"task_id":"` + anyID + `"}|{"task_id":"` + anyID + `"},{"task_id":"` + anyID + `"})]}`,
	`{"type":"system","subtype":"$(compact_boundary|api_retry|api_retry)","compact_metadata":{"trigger":"manual","post_tokens":5},"error":"overloaded","attempt":1` + ofThread + `}`,
	`{"type":"tool_progress","tool_use_id":"%c","tool_name":"Bash","elapsed_time_seconds":3}`,
	`{"type":"$(control_request|control_request|control_cancel_request)","request_id":"k%i","request":{"subtype":"can_use_tool","tool_name":"$(AskUserQuestion|AskUserQuestion|Bash)"$(||,"agent_id":"` + anyID + `"),"input":{"questions":[{"question":"?","options":[{"label":"a"},{"label":"b"}]}]}}}`,
	`$([]|null|"x"|{}|{"type":5}|{"type":"new"}|{"type":"system"}|{"type":"result"}|{"type":"assistant","message":"x"}|{"type":"user","message":{"content":3}}|{"type":"system","subtype":"task_updated","patch":4})`,
}

func randomReply(request []byte) string {
	var r struct {
		Type string
		ID   string `json:"request_id"`
	}
	_ = json.Unmarshal(request, &r)
	if r.Type != "control_request" {
		return ""
	}
	return `{"type":"control_response","response":{"request_id":"` + r.ID + `",$("subtype":"success","response":{}|"subtype":"success"|"subtype":"error","error":"no")}}`
}

func TestRandomLines(t *testing.T) {
	adaptertest.Random{Capabilities: Capabilities(), Lines: randomLines, Reply: randomReply, Thread: anyID, Task: anyID, Open: fed}.Run(t)
}
