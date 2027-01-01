// SPDX-License-Identifier: Apache-2.0

// Package claudeadapter runs Claude Code as `claude --print`.
package claudeadapter

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"google.golang.org/protobuf/proto"
)

type Adapter struct {
	adaptercore.Harness
	launch  adaptercore.Launch
	private *adaptercore.PrivateDir
	own     map[string]string // the environment that the process started with

	refused adapter.Refused // what of the lists and the speed the last Set refused
	theirs  map[string]any  // what the repository's settings said at the last Set (facts)
	filed   time.Time       // when the running process was last given another file with servers

	// The rest is under the lock.

	// now is what the last Set asked for, and until it is done what the one before asked for, too.
	now *corev1.Config
	// sent are Paddock's own settings, which go before those of the files.
	sent map[string]any
	// loaded are the servers of the settings as the process has them.
	loaded      map[string]*corev1.MCPServerConfig
	model, mode string
	fast        string // on or off when Claude Code has said so since Paddock set it
	compacting  bool
	lost        bool // it has no such conversation

	inputs      map[string]*input
	busy        bool
	main        mainTurn
	notices     []*corev1.Trigger
	mainUsage   *corev1.Usage
	costSeen    float64
	lastContext *int64

	work     map[string]*work
	order    []string
	listed   map[string]bool
	notified map[string]bool
	calls    map[string]*call
	modelSeq uint64
	answers  map[string]*modelMessage
	tails    map[string]*tail
}

func Capabilities() types.Capabilities {
	return types.Capabilities{DeliverIntoRunningTurn: true, ChildThreads: true, HarnessTurns: true, Tasks: true,
		Attachments: nativeAttachments}
}

func Open(
	ctx context.Context, l adaptercore.Launch, o adapter.Options, now, last *corev1.Config,
) (*Adapter, adapter.Refused, error) {
	id, how := adaptercore.NewUUID(), "--session-id"
	if o.Conversation != nil {
		id, how = *o.Conversation, "--resume"
		if ConversationFile(l.Home, l.WorkDir, id) == "" {
			return nil, nil, fmt.Errorf("claudeadapter: session %s: %w: its transcript is missing",
				id, types.ErrConversationLost)
		}
	}
	a := &Adapter{
		launch:  l,
		private: adaptercore.NewPrivateDir(l.User),
		own:     environment(l),
		now:     last,
		sent:    map[string]any{},
		loaded:  map[string]*corev1.MCPServerConfig{},
		work:    map[string]*work{},
	}
	a.forget()
	if before, is := o.Before.(*Adapter); is {
		a.follow(before)
	}
	refused, err := a.start(ctx, o, now, how, id)
	if err != nil {
		a.private.Remove()
		return nil, nil, fmt.Errorf("claudeadapter: start: %w", err)
	}
	return a, refused, nil
}

func (a *Adapter) start(
	ctx context.Context, o adapter.Options, now *corev1.Config, how, id string,
) (adapter.Refused, error) {
	_, want, refused := a.plan(now)
	a.model, a.mode = want.GetModel(), claudeMode(want)
	args, err := a.args(o, want)
	if err != nil {
		return nil, err
	}
	a.file(want, a.now, refused)
	if _, err := a.fileServers(want, a.now); err == nil {
		for _, s := range want.McpServers {
			a.loaded[s.Name] = s
		}
	}
	err = a.Run(adaptercore.HarnessConfig{
		Command:   a.launch.Command("Claude Code", "claude", a.own, append(args, how, id)...),
		Options:   o,
		StopGrace: a.launch.Testing.StopGrace,
		Handle:    a.handle,
		Interrupt: a.interrupt,
		Gone:      a.gone,
	})
	if err != nil {
		return nil, err
	}
	a.Lock()
	a.Conversation = id
	a.Unlock()
	go a.readTails()
	var says struct {
		Mode string `json:"current_permission_mode"`
		Fast string `json:"fast_mode_state"`
	}
	hooks := map[string]any{modelSwitched: []any{map[string]any{"hookCallbackIds": []string{modelSwitched}}}}
	err = a.ask(ctx, "initialize", map[string]any{"perTaskStopAffordance": true, "hooks": hooks}, &says)
	if err == nil {
		a.Lock()
		a.mode, a.fast = cmp.Or(says.Mode, a.mode), says.Fast
		a.Unlock()
		_, refused, _, err = a.Set(ctx, now)
	}
	if err != nil {
		if err = a.Discard(err); a.lost {
			err = fmt.Errorf("%w: %w", types.ErrConversationLost, err)
		}
		return nil, err
	}
	return refused, nil
}

// args are those that hold for the whole process. What can change comes by request.
func (a *Adapter) args(o adapter.Options, want *corev1.Config) ([]string, error) {
	args := []string{"--print", "--output-format", "stream-json", "--input-format", "stream-json", "--verbose",
		"--replay-user-messages", "--include-partial-messages", "--forward-subagent-text",
		"--allow-dangerously-skip-permissions", "--permission-prompt-tool", "stdio", "--permission-mode", a.mode,
		"--allowedTools", "Grep,Glob", "--disallowedTools", "EnterPlanMode,ExitPlanMode"}
	if want.Model != nil {
		args = append(args, "--model", want.GetModel())
	}
	if o.SystemPrompt != "" {
		path, err := a.private.Write("system-prompt.md", []byte(o.SystemPrompt))
		if err != nil {
			return nil, fmt.Errorf("system prompt: %w", err)
		}
		args = append(args, "--system-prompt-file="+path)
	}
	if t := a.launch.ToolServer; t != nil {
		server := server{Type: "http", URL: t.URL, Headers: map[string]string{"Authorization": "Bearer " + t.Token}}
		path, err := a.private.Write("tools.json", mustJSON(map[string]any{"mcpServers": map[string]any{t.Name: server}}))
		if err != nil {
			return nil, fmt.Errorf("tool server: %w", err)
		}
		args = append(args, "--mcp-config", path)
	}
	settings := map[string]any{"env": layerEnv(a.launch, want.GetModel())}
	if a.launch.Memory != "" {
		settings["autoMemoryDirectory"], settings["autoMemoryEnabled"] = a.launch.Memory, true
	}
	if o.Probe {
		settings["disableAllHooks"] = true
		args = append(args, "--strict-mcp-config")
	}
	return append(args, "--settings", string(mustJSON(settings))), nil
}

func (a *Adapter) Close() error {
	a.Harness.Close()
	return a.private.Remove()
}

func (a *Adapter) gone() {
	a.endWork(func(string) bool { return true })
	a.forget()
}

func (a *Adapter) follow(before *Adapter) {
	before.Lock()
	defer before.Unlock()
	a.mainUsage = before.mainUsage
	for _, id := range before.order {
		if w := before.work[id]; w.thread != nil {
			now := &work{thread: proto.CloneOf(w.thread), facts: proto.CloneOf(w.facts), ended: w.ended || w.facts.Running}
			a.work[id], a.order, now.facts.Running = now, append(a.order, id), false
		}
	}
}

func (a *Adapter) forget() {
	a.inputs, a.busy, a.notices, a.main = map[string]*input{}, false, nil, mainTurn{}
	a.listed, a.notified = nil, map[string]bool{}
	a.calls, a.answers, a.tails = map[string]*call{}, map[string]*modelMessage{}, map[string]*tail{}
}

func request(subtype string, fields map[string]any) func(id string) any {
	request := map[string]any{"subtype": subtype}
	maps.Copy(request, fields)
	return func(id string) any {
		return map[string]any{"type": "control_request", "request_id": id, "request": request}
	}
}

func (a *Adapter) ask(ctx context.Context, subtype string, fields map[string]any, out any) error {
	return a.Get(ctx, "claudeadapter: "+subtype, request(subtype, fields), out)
}

// interrupt takes the messages back first: an interrupted Claude Code begins a turn of its own with what waits.
func (a *Adapter) interrupt() {
	for _, id := range a.Unanswered {
		a.Ask(request("cancel_async_message", map[string]any{"message_uuid": id}), func(adaptercore.Reply) {})
	}
	a.Ask(request("interrupt", nil), func(adaptercore.Reply) {})
}

func (a *Adapter) StopThread(ctx context.Context, threadID string) error {
	return a.stop(ctx, threadID, func(w *work) bool { return w.thread != nil && w.open })
}

func (a *Adapter) StopTask(ctx context.Context, taskID string) error {
	return a.stop(ctx, taskID, func(w *work) bool { return w.task != nil && !w.ended && w.told.outcome == "" })
}

func (a *Adapter) stop(ctx context.Context, id string, runs func(*work) bool) error {
	a.Lock()
	w := a.work[id]
	running := w != nil && runs(w)
	agent := running && w.thread != nil && w.thread.Kind == string(types.ThreadWorkflowAgent)
	a.Unlock()
	switch {
	case !running:
		return nil
	case agent:
		return fmt.Errorf("claudeadapter: stop %s: Claude Code stops a whole workflow, not one of its agents: %w",
			id, types.ErrUnsupported)
	}
	return a.ask(ctx, "stop_task", map[string]any{"task_id": id}, nil)
}

func (a *Adapter) Idle() bool {
	a.Lock()
	defer a.Unlock()
	runs := func(id string) bool { return a.work[id].open }
	return a.State == adaptercore.Idle && !a.busy && !slices.ContainsFunc(a.order, runs)
}
