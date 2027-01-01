// SPDX-License-Identifier: AGPL-3.0-only

package fakeadapter

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"

	"github.com/wenfengwang/paddock/internal/corejson"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func Scripted(_ context.Context, h harnesses.Harness, l harnesses.Launch, opts adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
	conversation := filepath.Join(l.Home, "fake-conversation")
	if opts.Conversation != nil {
		if b, err := os.ReadFile(conversation); err != nil || string(b) != *opts.Conversation {
			return nil, nil, fmt.Errorf("fakeadapter: conversation %s: %w: not under %s", *opts.Conversation, types.ErrConversationLost, l.Home)
		}
	}
	a := newAdapter(h, l, opts, now, last)
	caps, _ := harnesses.Capabilities(h)
	a.delivers = caps.DeliverIntoRunningTurn
	st := a.State()
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && v != "" {
			st.Env[k] = v
		}
	}
	a.SetState(st)
	var once sync.Once
	turn := &fakeInput{}
	if opts.Conversation != nil {
		turn.transcript = fakeTranscript(l, *opts.Conversation)
	}
	a.OnStart = func(msgs []adapter.Message) error {
		go func() {
			if opts.Conversation == nil {
				once.Do(func() {
					hs := "hs_" + ids.New("x")
					if err := os.MkdirAll(l.Home, 0o755); err == nil {
						_ = os.WriteFile(conversation, []byte(hs), 0o644)
					}
					turn.transcript = fakeTranscript(l, hs)
					a.Emit(Conversation(hs))
				})
			}
			turn.write(msgs...)
			fakeTurn(a, msgs, turn)
		}()
		return nil
	}
	a.OnDeliver = turn.deliver
	return a, a.start(), nil
}

// fakeTranscript is where Claude Code keeps a conversation.
func fakeTranscript(l harnesses.Launch, id string) string {
	return filepath.Join(l.Home, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(l.WorkDir, "-"), id+".jsonl")
}

type fakeInput struct {
	transcript string

	mu        sync.Mutex
	taking    bool
	delivered []adapter.Message
}

func (in *fakeInput) write(msgs ...adapter.Message) {
	if err := os.MkdirAll(filepath.Dir(in.transcript), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(in.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	for _, m := range msgs {
		if b, err := corejson.Marshal(m.Message); err == nil {
			fmt.Fprintf(f, "%s\n", b)
		}
	}
}

func (in *fakeInput) take(on bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.taking, in.delivered = on, nil
}

func (in *fakeInput) deliver(m adapter.Message) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if !in.taking {
		return &types.RefusedError{Reason: "hold"}
	}
	in.delivered = append(in.delivered, m)
	in.write(m)
	return nil
}

func (in *fakeInput) next() (adapter.Message, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.taking = len(in.delivered) > 0; !in.taking {
		return adapter.Message{}, false
	}
	m := in.delivered[0]
	in.delivered = in.delivered[1:]
	return m, true
}

func fakeText(m adapter.Message) string {
	return cmp.Or(m.GetText().GetText(), m.GetSystem().GetText())
}

func fakeSay(a *Adapter, s string) {
	fakeStream(a, nil, s)
}

func fakeStream(a *Adapter, ack func(string) bool, pieces ...string) {
	key := ids.New("stream")
	text := ""
	for i, p := range pieces {
		if i > 0 && ack == nil {
			time.Sleep(400 * time.Millisecond)
		}
		a.Emit(fakePiece(key, types.KindAssistantText, p))
		text += p
		if ack != nil && !ack(text) {
			return
		}
	}
	a.Emit(Finished(types.MainThreadID, Text(key, text)))
}

func fakePiece(id string, kind types.Kind, text string) adapter.Event {
	return On(types.MainThreadID, &corev1.MessagePartialData{MessageId: id, Kind: string(kind), Text: text})
}

func fakeWait(f func() bool) {
	for !f() {
		time.Sleep(20 * time.Millisecond)
	}
}

func fakeTurn(a *Adapter, msgs []adapter.Message, in *fakeInput) {
	stops, answers := a.Stops(), len(a.Answers())
	in.take(true)
	origin := types.OriginSystem
	if slices.ContainsFunc(msgs, func(m adapter.Message) bool { return m.GetKind() != string(types.KindSystem) }) {
		origin = types.OriginUser
	}
	a.Emit(Began(origin))
	if model := a.State().GetModel(); strings.Contains(model, "does-not-start") {
		in.take(false)
		a.Emit(On(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: string(types.OutcomeFailed), Error: &corev1.HarnessError{Type: string(types.ErrorModelUnavailable),
			Message: "There's an issue with the selected model (" + model + "). It may not exist or you may not have access to it."}}))
		return
	}
	stopped := func() {
		in.take(false)
		if !a.Closed() {
			a.Emit(Over(types.MainThreadID, types.OutcomeStopped))
		}
	}
	prompts := []string{""}
	for _, m := range msgs {
		if m.GetKind() != string(types.KindSystem) {
			prompts = append(prompts, fakeText(m))
		}
	}
	prompt := prompts[len(prompts)-1]
	for _, p := range prompts[1:max(1, len(prompts)-1)] {
		fakeReply(a, stops, p)
	}
	switch prompt {
	case "stream":
		fakeStream(a, nil, "one ", "two ", "three ", "four ", "five ", "six")
	case "stream with acknowledgements":
		ack := filepath.Join(a.Launch.WorkDir, "stream-ack")
		deadline := time.Now().Add(time.Minute)
		fakeStream(a, func(text string) bool {
			for !a.Closed() && a.Stops() == stops && time.Now().Before(deadline) {
				if b, err := os.ReadFile(ack); err == nil && string(b) == text {
					return true
				}
				time.Sleep(20 * time.Millisecond)
			}
			return false
		}, "one", " ", "two ", "three ", "four ", "five ", "six")
	case "wait", "plan", "hold":
		if prompt == "plan" {
			fakePlan(a)
		}
		in.take(prompt != "hold")
		fakeWait(func() bool { return a.Stops() > stops || a.Closed() })
		stopped()
		return
	case "cut":
		a.Emit(fakePiece(ids.New("stream"), types.KindAssistantReason, "half a thought"), fakePiece(ids.New("stream"), types.KindAssistantText, "half a reply"))
		fakeWait(func() bool { return a.Stops() > stops || a.Closed() })
		stopped()
		return
	case "child":
		a.Emit(On("sub-1", &corev1.SessionThreadStartedData{Kind: string(types.ThreadSubagent), Background: proto.Bool(true)}), On("sub-1", &corev1.SessionTurnStartedData{}))
		go func() {
			fakeWait(func() bool { return slices.Contains(a.TargetStops(), "thread:sub-1") || a.Closed() })
			if !a.Closed() {
				a.Emit(Over("sub-1", types.OutcomeStopped), On("sub-1", &corev1.SessionThreadEndedData{Outcome: string(types.OutcomeStopped)}))
			}
		}()
		fakeSay(a, "echo: child")
	case "work":
		fakeWork(a)
		fakeSay(a, "echo: work")
	case "ask":
		a.Emit(adapter.Event{ThreadID: types.MainThreadID, Request: ids.New("req"), Data: &corev1.SessionQuestionAskedData{Questions: []*corev1.Question{
			{Id: "q1", Prompt: "Which database?", Options: []*corev1.QuestionOption{{Id: "pg", Label: "Postgres"}, {Id: "my", Label: "MySQL"}}},
		}}})
		fakeWait(func() bool { return len(a.Answers()) > answers || a.Stops() > stops || a.Closed() })
		if got := a.Answers(); len(got) > answers {
			fakeSay(a, "answered "+got[len(got)-1].JSON())
		} else {
			stopped()
			return
		}
	default:
		fakeReply(a, stops, prompt)
	}
	for more, ok := in.next(); ok; more, ok = in.next() {
		fakeReply(a, stops, fakeText(more))
	}
	if a.Closed() {
		return
	}
	outcome := types.OutcomeCompleted
	if a.Stops() > stops {
		outcome = types.OutcomeStopped
	}
	a.Emit(On(types.MainThreadID, &corev1.SessionTurnEndedData{Outcome: string(outcome), Summary: &corev1.TurnStats{Usage: &corev1.Usage{InputTokens: 3, OutputTokens: 5}}}))
}

func fakeReply(a *Adapter, stops int, prompt string) {
	if _, command, ok := strings.Cut("\n"+prompt, "\nrun: "); ok {
		id := ids.New("toolu")
		fakeCall(a, types.MainThreadID, id, "shell", "Bash", map[string]string{"command": command})
		out := fakeShell(a, stops, command)
		fakeResult(a, types.MainThreadID, id, "shell", out)
		fakeSay(a, out)
		return
	}
	if _, call, ok := strings.Cut("\n"+prompt, "\ntool: "); ok {
		name, args, _ := strings.Cut(call, " ")
		id := ids.New("toolu")
		fakeCall(a, types.MainThreadID, id, "other", "mcp__"+a.Launch.ToolServer.Name+"__"+name, json.RawMessage(args))
		out := fakeTool(a.Launch.ToolServer, name, json.RawMessage(args))
		fakeResult(a, types.MainThreadID, id, "other", out)
		fakeSay(a, out)
		return
	}
	fakeSay(a, "echo: "+prompt)
}

func fakeShell(a *Adapter, stops int, command string) string {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		fakeWait(func() bool { return a.Stops() > stops || a.Closed() || ctx.Err() != nil })
		cancel()
	}()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = a.Launch.WorkDir
	for k, v := range a.State().GetEnv() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range a.Launch.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	b, err := cmd.CombinedOutput()
	out := strings.TrimSpace(string(b))
	if err != nil {
		out += "\n" + err.Error()
	}
	return cmp.Or(strings.TrimSpace(out), "no output")
}

func fakeTool(s *adapter.ToolServer, name string, args json.RawMessage) string {
	var list struct {
		Tools []struct{ Name string }
	}
	var result struct {
		Content []struct{ Text string }
		IsError bool
	}
	err := fakeRPC(s, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fake", "version": "1"}}, nil)
	if err == nil {
		err = fakeRPC(s, "tools/list", map[string]any{}, &list)
	}
	if err == nil && !slices.ContainsFunc(list.Tools, func(t struct{ Name string }) bool { return t.Name == name }) {
		err = fmt.Errorf("there is no tool %s", name)
	}
	if err == nil {
		err = fakeRPC(s, "tools/call", map[string]any{"name": name, "arguments": args}, &result)
	}
	if err != nil {
		return err.Error()
	}
	var out []string
	if result.IsError {
		out = append(out, "Error:")
	}
	for _, c := range result.Content {
		out = append(out, c.Text)
	}
	return strings.Join(out, "\n")
}

func fakeRPC(s *adapter.ToolServer, method string, params, result any) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	answer := struct {
		Result any
		Error  *struct{ Message string }
	}{Result: result}
	switch err := json.NewDecoder(resp.Body).Decode(&answer); {
	case err != nil:
		return fmt.Errorf("%s answers %s: %w", method, resp.Status, err)
	case answer.Error != nil:
		return fmt.Errorf("%s: %s", method, answer.Error.Message)
	}
	return nil
}

func fakeCall(a *Adapter, threadID, id, tool, rawName string, input any) {
	b, _ := json.Marshal(map[string]any{"tool": tool, "rawName": rawName, "input": input})
	a.Emit(Finished(threadID, Message(types.KindAssistantToolCall, id, string(b))))
}

func fakeResult(a *Adapter, threadID, callID, tool string, output any) {
	b, _ := json.Marshal(map[string]any{"tool": tool, "output": output, "isError": false})
	a.Emit(Finished(threadID, Message(types.KindAssistantToolResult, ids.New("msg"), string(b), callID)))
}

func fakePlan(a *Adapter) {
	a.Emit(Finished(types.MainThreadID, Message(types.KindAssistantPlan, ids.New("plan"),
		`{"items":[{"text":"List the files","status":"completed"},{"text":"Summarize the README","status":"pending"}]}`)))
}

func fakeWork(a *Adapter) {
	fakePlan(a)
	shell := ids.New("toolu")
	fakeCall(a, types.MainThreadID, shell, "shell", "Bash", map[string]string{"command": "ls"})
	fakeResult(a, types.MainThreadID, shell, "shell", "README.md\nmain.go")
	spawn, sub, main := ids.New("toolu"), ids.New("sub"), types.MainThreadID
	agentType, description := "general-purpose", "Read the README"
	fakeCall(a, main, spawn, "subagent", "Task", map[string]string{"description": description, "prompt": "Read README.md"})
	a.Emit(
		On(sub, &corev1.SessionThreadStartedData{ParentThreadId: &main, SpawnedBy: adapter.Call(&spawn), Kind: string(types.ThreadSubagent), AgentType: &agentType, Description: &description}),
		On(sub, &corev1.SessionTurnStartedData{}),
	)
	read := ids.New("toolu")
	fakeCall(a, sub, read, "shell", "Bash", map[string]string{"command": "cat README.md"})
	fakeResult(a, sub, read, "shell", "hello")
	a.Emit(
		Finished(sub, Text(ids.New("msg"), "The README says hello.")),
		Over(sub, types.OutcomeCompleted),
		On(sub, &corev1.SessionThreadEndedData{Outcome: string(types.OutcomeCompleted)}),
	)
	fakeResult(a, main, spawn, "subagent", "The README says hello.")
}
