// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	randomThread  = `"threadId":"$(s|s|s|s|a%i|a%i|a%i|new|)"`
	randomOn      = randomThread + `,"turnId":"$(t1|t1|t2|new)"`
	randomError   = `$(null|{"message":"$(overloaded|)","codexErrorInfo":$(null|"serverOverloaded"|"new"|{"httpConnectionFailed":{"httpStatusCode":$(null|503|401)}})})`
	randomTokens  = `{"totalTokens":9,"inputTokens":5,"cachedInputTokens":2,"outputTokens":4}`
	randomCommand = `{"id":"$(%C|%c|%c|%c)","type":"commandExecution","command":"ls","processId":"p1","status":"$(completed|failed)"}`
	randomItem    = `{"id":"$(%C|%c|%c|%c)",$(` +
		`"type":"agentMessage","text":"$(hi||there)","phase":$(null|"commentary")|` +
		`"type":"reasoning","summary":[$(|"hm"|"hm","so")]|` +
		`"type":"commandExecution","command":"ls","processId":"$(p1|p2|)","status":"$(completed|failed|declined)","aggregatedOutput":$(null|"out"),"exitCode":$(null|0|1)|` +
		`"type":"fileChange","status":"completed","changes":[{"path":"b","kind":{"type":"update","move_path":$(null|"c")},"diff":"d"},{"path":"a","kind":{"type":"add"}}]|` +
		`"type":"mcpToolCall","server":"x","tool":"y","arguments":$(null|{"a":1}),"error":$(null|{"message":"no"})|` +
		`"type":"$(webSearch|sleep|functionCallOutput)"|` +
		`"type":"subAgentActivity","kind":"$(started|started|started|interacted|new)","agentThreadId":"$(a%i|a%i|a%i|s|)","model":$(null|"m")|` +
		`"type":"subAgentActivity","kind":"$(interrupted|completed)","agentThreadId":"$(a%i|a%i|a%i|s|)"|` +
		`"type":"contextCompaction"|` +
		`"type":"userMessage","clientId":$(null|"%u"|"%u")|` +
		`"type":"new")}`
)

var randomLines = []string{
	`{"method":"turn/started","params":{` + randomThread + `,"turn":{"id":"t$(1|1|2)"}}}`,
	`{"method":"turn/completed","params":{` + randomThread + `,"turn":{"id":"t$(1|1|2)","status":"$(completed|completed|interrupted|failed|inProgress)","error":` + randomError + `,"durationMs":$(null|5)}}}`,
	`{"method":"$(item/started|item/completed)","params":{` + randomOn + `,"item":` + randomItem + `}}`,
	`{"method":"$(item/started|item/completed)","params":{` + randomOn + `,"item":` + randomItem + `}}`,
	`{"method":"$(item/started|item/completed)","params":{` + randomOn + `,"item":` + randomItem + `}}`,
	`{"method":"$(turn/started|turn/completed|turn/completed)","params":{"threadId":"$(s|a%i)","turn":{"id":"t1","status":"$(completed|completed|failed)"}}}`,
	`{"method":"$(item/started|item/completed)","params":{"threadId":"$(s|a%i)","turnId":"t1","item":` + randomCommand + `}}`,
	`{"method":"item/$(agentMessage/delta|reasoning/summaryTextDelta|reasoning/summaryPartAdded|commandExecution/outputDelta)","params":{` + randomOn + `,"itemId":"%c","delta":"$(t|t|)","summaryIndex":$(0|1)}}`,
	`{"method":"thread/started","params":{"thread":{"id":"$(a%i|a%i|s|)","parentThreadId":$("s"|"a%i"|null),"model":$(null|"m")}}}`,
	`{"method":"thread/tokenUsage/updated","params":{` + randomOn + `,"tokenUsage":$(null|{"total":` + randomTokens + `,"last":` + randomTokens + `,"modelContextWindow":$(null|100)})}}`,
	`{"method":"thread/settings/updated","params":{` + randomThread + `,"threadSettings":$(null|{"model":"$(m|n|)","serviceTier":$(null|"priority"),"approvalPolicy":"never","sandboxPolicy":$(null|{"type":"dangerFullAccess"})})}}`,
	`{"method":"turn/plan/updated","params":{` + randomOn + `,"plan":[$(|{"step":"x","status":"$(completed|new)"})]}}`,
	`{"method":"error","params":{` + randomOn + `,"error":` + randomError + `,"willRetry":$(true|false)}}`,
	`{"method":"$(thread/status/changed|thread/closed|turn/diff/updated|item/new|new)","params":{` + randomThread + `}}`,
	`{"method":"$(mcpServer/startupStatus/updated|skills/changed)","params":{}}`,
	`{"method":"$(item/tool/requestUserInput|item/tool/requestUserInput|item/new)","id":$(%i|"q%i"),"params":{` + randomOn + `,"questions":[$(|{"id":"q","question":"?","options":[{"label":"a"}]}|{"id":"q","question":"?"}|{"id":"q"})]}}`,
	`{"method":"serverRequest/resolved","params":{` + randomThread + `,"requestId":$(%i|"q%i")}}`,
	`{"id":"$(1|%i|%n|)",$("result":{}|"error":{"code":1,"message":"no"}|"result":null)}`,
	`$([]|null|"x"|5|{}|{"method":5}|{"method":"turn/started"}|{"method":"turn/completed","params":null}|{"method":"item/started","params":{"threadId":"s","item":$(null|5|{"type":"agentMessage"})}}|{"method":"thread/started","params":{}}|{"method":"item/tool/requestUserInput","id":1})`,
}

func randomReply(request []byte) string {
	var r struct {
		ID, Method string
		Params     struct{ ThreadID string }
	}
	if _ = json.Unmarshal(request, &r); r.Method == "" {
		return ""
	}
	result := map[string]string{
		"turn/start":                           `{"turn":{"id":"t$(1|1|2)"}}`,
		"thread/loaded/list":                   `{"data":["s"$(|,"a%i"|,"a%i","new")]}`,
		"thread/read":                          `{"thread":{"id":"` + r.Params.ThreadID + `","model":"$(m|m|)","parentThreadId":$(null|"s"|"a%i"),"status":{"type":"$(idle|active|systemError|notLoaded)"}}}`,
		"mcpServerStatus/list":                 `{"data":[$(|{"name":"x","tools":{"y":{}}})]}`,
		"thread/backgroundTerminals/list":      `{"data":[$(|{"itemId":"%c","processId":"p1","command":"ls"})]}`,
		"thread/backgroundTerminals/terminate": `{"terminated":$(true|false)}`,
	}[r.Method]
	if result == "" {
		result = `{}`
	}
	return `{"id":"` + r.ID + `",$("result":` + result + `|"result":` + result + `|"error":{"code":1,"message":"no"})}`
}

// fed is an adapter on a process that says nothing: a test gives it the lines.
func fed(t *testing.T, c adaptercore.HarnessConfig) adaptertest.Fed {
	a := &Adapter{settings: &corev1.Config{}, started: &corev1.Config{}, context: &corev1.ContextUsage{}, due: map[string]bool{},
		main: &thread{LiveThread: &corev1.LiveThread{Id: types.MainThreadID}}, threads: map[string]*thread{}, items: map[string]*item{},
		launch: adaptercore.Launch{Launch: adapter.Launch{Home: t.TempDir(), WorkDir: t.TempDir()}}}
	c.Interrupt, c.Gone = a.interrupt, a.gone
	if err := a.Run(c); err != nil {
		t.Fatal(err)
	}
	a.know("s")
	return adaptertest.Fed{Adapter: a, Holder: &a.Harness, Handle: a.handle}
}

func TestRandomLines(t *testing.T) {
	adaptertest.Random{Capabilities: Capabilities(), Lines: randomLines, Reply: randomReply, Thread: "$(s|a%i|a%i)", Task: "%c", Open: fed,
		Ignore: []string{"add up to", "completed twice", "after the message that completed it"}}.Run(t)
}

func brief(events []adapter.Event) []string {
	var out []string
	for _, ev := range events {
		s := ev.ThreadID + " "
		switch d := ev.Data.(type) {
		case threadStarted:
			s += "started under " + d.GetParentThreadId()
		case threadEnded:
			s += d.Outcome
		case turnStarted:
			s += "turn"
		case turnEnded:
			s += "turn " + d.Outcome
		case partial:
			s += "piece of " + d.MessageId
		case created:
			s += d.Message.Kind + " " + d.Message.Id
		case taskStarted:
			s += "task " + d.TaskId
		case taskEnded:
			s += "task " + d.TaskId + " " + d.Outcome
		case harnessEmitted:
			s += d.RawType
		default:
			s = fmt.Sprintf("%T", d)
		}
		out = append(out, s)
	}
	return out
}

func TestAnIDHasOneRecord(t *testing.T) {
	const (
		turn    = `{"method":"turn/%s","params":{"threadId":"%s","turn":{"id":"t","status":"completed"}}}`
		command = `{"method":"item/%s","params":{"threadId":"%s","item":{"type":"commandExecution","id":"%s"}}}`
		says    = `{"method":"item/completed","params":{"threadId":"%s","item":{"type":"agentMessage","id":"%s","text":"hi"}}}`
		piece   = `{"method":"item/agentMessage/delta","params":{"threadId":"%s","itemId":"%s","delta":"hi"}}`
		child   = `{"method":"item/completed","params":{"threadId":"%s","item":{"type":"subAgentActivity","id":"%s","kind":"%s","agentThreadId":"%s"}}}`
		begins  = `{"method":"thread/started","params":{"thread":{"id":"%s","parentThreadId":"%s"}}}`
	)
	begin := fmt.Sprintf(turn, "started", "s")
	for _, c := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"an item keeps its kind and its thread", []string{
			begin, fmt.Sprintf(begins, "a", "s"), fmt.Sprintf(turn, "started", "a"), fmt.Sprintf(command, "started", "s", "x"),
			fmt.Sprintf(says, "s", "x"), fmt.Sprintf(piece, "s", "x"), fmt.Sprintf(command, "completed", "a", "x"), fmt.Sprintf(command, "completed", "s", "x"),
		}, []string{"main turn", "a started under main", "a turn", "main assistant.tool_call x", "main assistant.tool_result x/result", "a turn stopped", "a stopped", "main turn failed"}},
		{"what comes late for an item is dropped", []string{
			begin, fmt.Sprintf(piece, "s", "x"), fmt.Sprintf(says, "s", "x"), fmt.Sprintf(piece, "s", "x"), fmt.Sprintf(says, "s", "x"), fmt.Sprintf(turn, "completed", "s"), fmt.Sprintf(piece, "s", "x"),
		}, []string{"main turn", "main piece of x", "main assistant.text x", "main turn completed"}},
		{"a call that starts again is another one", []string{
			begin, fmt.Sprintf(command, "started", "s", "x"), fmt.Sprintf(command, "completed", "s", "x"), fmt.Sprintf(command, "started", "s", "x"), fmt.Sprintf(command, "completed", "s", "x"),
		}, []string{"main turn", "main assistant.tool_call x", "main assistant.tool_result x/result", "main assistant.tool_call x", "main assistant.tool_result x/result", "main turn failed"}},
		{"a task that ended stays ended", []string{
			begin, fmt.Sprintf(command, "started", "s", "x"), fmt.Sprintf(turn, "completed", "s"), fmt.Sprintf(command, "completed", "s", "x"),
			begin, fmt.Sprintf(command, "started", "s", "x"), fmt.Sprintf(turn, "completed", "s"), fmt.Sprintf(command, "completed", "s", "x"),
		}, []string{"main turn", "main assistant.tool_call x", "main turn completed", "main task x", "main task x completed", "main turn", "main turn completed"}},
		{"a thread that starts again keeps its parent", []string{
			begin, fmt.Sprintf(begins, "a", "s"), fmt.Sprintf(begins, "b", "a"), fmt.Sprintf(begins, "s", "b"), fmt.Sprintf(child, "s", "x", "interrupted", "a"),
			fmt.Sprintf(begins, "a", "b"), fmt.Sprintf(begins, "a", "a"),
		}, []string{"main turn", "a started under main", "b started under a", "a stopped", "a started under main", "a stopped", "b stopped", "main turn failed"}},
		{"nothing comes from a thread that has ended", []string{
			begin, fmt.Sprintf(begins, "a", "s"), fmt.Sprintf(child, "s", "x", "interrupted", "a"),
			fmt.Sprintf(turn, "started", "a"), fmt.Sprintf(says, "a", "y"), fmt.Sprintf(command, "started", "a", "z"), fmt.Sprintf(turn, "completed", "a"),
			fmt.Sprintf(says, "nobody", "y"), fmt.Sprintf(turn, "started", "nobody"),
		}, []string{"main turn", "a started under main", "a stopped", "main turn failed"}},
		{"what is no line", []string{
			`[]`, `null`, `"x"`, `5`, `{}`, `{"method":5}`, `{"method":"turn/started"}`, `{"method":"item/started","params":{"threadId":"s","item":5}}`, `{"method":"new"}`,
		}, []string{"main item/started", "main new"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var events []adapter.Event
			a := fed(t, adaptercore.HarnessConfig{Command: adaptercore.Command{Name: "Codex", Path: "cat"}, Handle: func([]byte) {},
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
			events = slices.DeleteFunc(events, func(ev adapter.Event) bool {
				return ev.Data.ProtoReflect().Descriptor().Name() == "SessionThreadStartedData" && ev.ThreadID == types.MainThreadID
			})
			if got := brief(events); !slices.Equal(got, c.want) {
				t.Errorf("events %q, want %q", got, c.want)
			}
		})
	}
}
