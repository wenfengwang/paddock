// SPDX-License-Identifier: Apache-2.0

// Package codexadapter runs Codex as `codex app-server`.
package codexadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	endpointProvider = "paddock"
	endpointTokenEnv = "PADDOCK_MODEL_TOKEN"
	toolTokenEnv     = "PADDOCK_TOOL_TOKEN"
)

type Adapter struct {
	adaptercore.Harness
	launch   adaptercore.Launch
	settings *corev1.Config    // what Codex was last given
	failed   adapter.Refused   // what of its files it did not take
	started  *corev1.Config    // what of them the process read when it started
	env      map[string]string // the variables that it and its commands have
	rules    *corev1.Rules     // those that it read
	effort   bool              // it was given an effort
	waits    bool              // something of the files waits for a new one

	// The rest is under the lock.
	model   string
	tier    *string
	mode    string
	memory  *corev1.MemoryFileList
	context *corev1.ContextUsage

	main    *thread
	threads map[string]*thread // by Codex's id
	order   []*thread          // the children
	items   map[string]*item
	tasks   []*item
	plans   int
	compact string          // the message that asks for a compaction, until its turn has ended
	packing *bool           // whether Codex compacts, once it has
	heard   int             // how often Codex told something of its threads
	due     map[string]bool // the lists that are read again soon
}

// thread is one of Codex's, with the turn that it has open. A child that has not ended rests when it does not run.
type thread struct {
	*corev1.LiveThread
	id     string // Codex's
	parent string // of a child, and the call that it was spawned with
	call   string
	ended  bool
	turn   string
	sum    *corev1.TurnStats
	window int64
	failed *turnError
	open   []*item // the commands of the turn that have not ended
	last   string  // the text of its last message
	stop   bool    // its next turn is to stop
}

// item is one of Codex's in a turn. Its thread and its kind never change. A command that goes on after the turn is a
// task, and stays.
type item struct {
	id, kind         string
	thread           *thread
	told, over       bool // its call or a piece of its text, and its end
	command, process string
	task, runs       bool // as a task
	stopping         bool
}

func Capabilities() types.Capabilities {
	c := types.Capabilities{DeliverIntoRunningTurn: true, ChildThreads: true, HarnessTurns: true, Tasks: true}
	for _, t := range types.ImageMediaTypes {
		c.Attachments = append(c.Attachments, types.NativeAttachment{MediaType: t})
	}
	return c
}

func Open(ctx context.Context, l adaptercore.Launch, o adapter.Options, now, last *corev1.Config) (*Adapter, adapter.Refused, error) {
	if id := o.Conversation; id != nil && ConversationFile(l.Home, l.WorkDir, *id) == "" {
		return nil, nil, fmt.Errorf("codexadapter: thread %s: %w: no rollout under %s", *id, types.ErrConversationLost,
			filepath.Join(l.Home, "sessions"))
	}
	a := &Adapter{launch: l, settings: now, failed: Refuse(l, filed(now)), started: atStart(l, now), env: environment(l, now),
		context: &corev1.ContextUsage{}, main: &thread{LiveThread: &corev1.LiveThread{Id: types.MainThreadID}},
		threads: map[string]*thread{}, items: map[string]*item{}, due: map[string]bool{}}
	if o.Probe {
		return a, adapter.Refused{}, nil
	}
	if before, is := o.Before.(*Adapter); is {
		a.follow(before)
	}
	if err := adaptercore.As(l.User, func() error { return os.MkdirAll(l.Home, 0o755) }); err != nil {
		return nil, nil, fmt.Errorf("codexadapter: create CODEX_HOME: %w", err)
	}
	if err := a.writeRules(ctx, now.Rules, last.Rules); err != nil {
		a.failed["rules"], a.started.Rules = err, a.rules
	}
	err := a.Run(adaptercore.HarnessConfig{Command: l.Command("Codex", "codex", a.env, args(l)...), Options: o, StopGrace: l.Testing.StopGrace,
		Handle: a.handle, Interrupt: a.interrupt, Gone: a.gone})
	if err != nil {
		return nil, nil, err
	}
	refused, err := a.start(ctx, o, now, last)
	if err != nil {
		return nil, nil, a.Discard(err)
	}
	return a, refused, nil
}

func (a *Adapter) start(ctx context.Context, o adapter.Options, now, last *corev1.Config) (adapter.Refused, error) {
	err := a.ask(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "codex_cli_rs", "title": "agentsdk", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}, nil)
	if err != nil {
		return nil, err
	}
	a.Process.Send(map[string]any{"method": "initialized"})
	if _, err := a.putLists(ctx, now, last, a.failed); err != nil {
		return nil, err
	}
	if err := a.putEnv(ctx, now, last); err != nil {
		return nil, err
	}
	if err := a.load(ctx, o, now); err != nil {
		return nil, err
	}
	_, refused, err := a.apply(ctx, now, now)
	if err != nil {
		return nil, err
	}
	maps.Copy(refused, a.failed)
	if m := now.Model; m != nil && *m != last.GetModel() && refused["model"] == nil {
		a.Lock()
		defer a.Unlock()
		a.Changed(&corev1.HarnessSections{Model: m})
	}
	return refused, nil
}

func args(l adaptercore.Launch) []string {
	out := []string{"app-server"}
	set := func(key, value string) { out = append(out, "-c", key+"="+value) }
	set("features.default_mode_request_user_input", "true")
	set("features.memories", "false")
	set("features.shell_snapshot", "false")
	set("features.login_shell_package_path", "true")
	if t := l.ToolServer; t != nil {
		server := "mcp_servers." + tomlKey(t.Name)
		set(server+".url", strconv.Quote(t.URL))
		set(server+".bearer_token_env_var", strconv.Quote(toolTokenEnv))
		set(server+".default_tools_approval_mode", `"approve"`)
	}
	if e := l.Model; e != nil {
		headers := ""
		if e.Session != "" {
			headers = `,http_headers={"Paddock-Session"=` + strconv.Quote(e.Session) + "}"
		}
		set("model_provider", strconv.Quote(endpointProvider))
		set("model_providers."+endpointProvider, fmt.Sprintf(`{name=%q,base_url=%q,env_key=%q,wire_api="responses"%s}`,
			endpointProvider, strings.TrimSuffix(e.BaseURL, "/")+"/v1", endpointTokenEnv, headers))
	}
	return out
}

func ConversationFile(home, _, id string) (found string) {
	_ = filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), "-"+id+".jsonl") {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// load opens the conversation. One that goes on would keep its last effort, so the load names a model: then it has
// the effort of config.toml.
func (a *Adapter) load(ctx context.Context, o adapter.Options, now *corev1.Config) error {
	cfg, err := a.config(ctx)
	if err != nil {
		return err
	}
	config := map[string]any{"features.multi_agent_v2": true}
	for _, layer := range cfg.Layers {
		for name := range layer.Config.Servers {
			if layer.Name.Type == "user" {
				config["mcp_servers."+tomlKey(name)+".default_tools_approval_mode"] = "approve"
			}
		}
	}
	p, _ := policyOf(now.GetPermissionMode())
	method, model := "thread/start", now.GetModel()
	params := map[string]any{"cwd": a.launch.WorkDir, "config": config,
		"approvalPolicy": p.approval, "approvalsReviewer": p.reviewer, "sandbox": p.sandbox}
	if o.SystemPrompt != "" {
		params["baseInstructions"] = o.SystemPrompt
	}
	if a.launch.Model != nil {
		params["modelProvider"] = endpointProvider
	}
	if id := o.Conversation; id != nil {
		method, params["threadId"], params["excludeTurns"] = "thread/resume", *id, true
		a.know(*id)
		if model == "" && a.launch.Model == nil {
			was, err := a.read(ctx, *id)
			if err != nil {
				return err
			}
			model = was.Model
		}
	}
	if model != "" {
		params["model"] = model
	}
	var loaded struct {
		threadSettings
		Thread             threadInfo
		InstructionSources []string
	}
	err = a.ask(ctx, method, params, &loaded)
	switch id := loaded.Thread.ID; {
	case err != nil:
		return err
	case id == "":
		return fmt.Errorf("codexadapter: %s returned no thread id", method)
	case o.Conversation != nil && id != *o.Conversation:
		return errors.New("codexadapter: thread/resume returned a different conversation")
	}
	a.know(loaded.Thread.ID)
	maps.Copy(a.env, cfg.Config.Policy.Set)
	a.Lock()
	defer a.Unlock()
	a.model, a.tier, a.mode, a.memory = loaded.Model, loaded.ServiceTier, loaded.mode(), &corev1.MemoryFileList{}
	for _, path := range loaded.InstructionSources {
		a.memory.Values = append(a.memory.Values, &corev1.MemoryFile{Path: path})
	}
	return nil
}

func (a *Adapter) know(id string) {
	a.Lock()
	defer a.Unlock()
	a.Conversation, a.main.id, a.threads[id] = id, id, a.main
}

func request(method string, params map[string]any) func(id string) any {
	return func(id string) any { return map[string]any{"id": id, "method": method, "params": params} }
}

func (a *Adapter) ask(ctx context.Context, method string, params map[string]any, out any) error {
	return a.Get(ctx, "codexadapter: "+method, request(method, params), out)
}

// pages asks for all pages of a list.
func pages[T any](ctx context.Context, a *Adapter, method string, params map[string]any) (all []T, err error) {
	for {
		var page struct {
			Data       []T
			NextCursor string
		}
		if err := a.ask(ctx, method, params, &page); err != nil {
			return nil, err
		}
		if page.Data == nil {
			return nil, fmt.Errorf("codexadapter: incomplete %s", method)
		}
		all = append(all, page.Data...)
		if page.NextCursor == "" {
			return all, nil
		}
		params["cursor"] = page.NextCursor
	}
}

func input(msgs ...adapter.Message) []map[string]any {
	var out []map[string]any
	for _, m := range msgs {
		out = append(out, map[string]any{"type": "text", "text": adaptercore.Text(m), "text_elements": []any{}})
		for _, f := range m.Files {
			out = append(out, map[string]any{"type": "localImage", "path": f.Path})
		}
	}
	return out
}

func (a *Adapter) StartTurn(msgs []adapter.Message) error {
	return a.Start(msgs, func() {
		ids := slices.Clone(a.Unanswered)
		params := map[string]any{"threadId": a.Conversation, "input": input(msgs...), "summary": "auto"}
		if len(ids) == 1 {
			params["clientUserMessageId"] = ids[0]
		}
		a.Ask(request("turn/start", params), func(r adaptercore.Reply) {
			if r.Err != nil {
				a.Answer(fmt.Errorf("codexadapter: turn/start: %w", r.Err), ids...)
				return
			}
			var began struct{ Turn turn }
			_ = json.Unmarshal(r.Data, &began)
			if slices.Contains(a.Unanswered, ids[0]) {
				a.begin(began.Turn.ID)
			}
			a.Answer(nil, ids...)
		})
	})
}

// Compact asks for a compaction. Codex has taken that when its turn starts.
func (a *Adapter) Compact(msg adapter.Message) error {
	return a.Start([]adapter.Message{msg}, func() {
		a.compact = msg.GetId()
		a.Ask(request("thread/compact/start", map[string]any{"threadId": a.Conversation}), func(r adaptercore.Reply) {
			if r.Err != nil {
				a.compact = ""
				a.Answer(fmt.Errorf("codexadapter: thread/compact/start: %w", r.Err), msg.GetId())
			}
		})
	})
}

// Deliver steers the turn. Codex has taken the message when it is an item of the turn.
func (a *Adapter) Deliver(msg adapter.Message) error {
	return a.Give(msg, func() {
		params := map[string]any{"threadId": a.Conversation, "expectedTurnId": a.main.turn, "input": input(msg),
			"clientUserMessageId": msg.GetId()}
		a.Ask(request("turn/steer", params), func(r adaptercore.Reply) {
			if no, is := r.Err.(*rpcError); is {
				a.Answer(&types.RefusedError{Reason: no.Message}, msg.GetId())
			}
		})
	})
}

func (a *Adapter) interrupt() {
	if a.main.turn != "" {
		a.Ask(a.main.interrupt(), func(adaptercore.Reply) {})
	}
}

func (t *thread) interrupt() func(id string) any {
	return request("turn/interrupt", map[string]any{"threadId": t.id, "turnId": t.turn})
}

// StopThread ends the child's turn, or its next one when none is open yet.
func (a *Adapter) StopThread(ctx context.Context, id string) error {
	a.Lock()
	t := a.threads[id]
	if t == nil || !t.Running || t.turn == "" {
		if t != nil {
			t.stop = t.Running
		}
		a.Unlock()
		return nil
	}
	stop := t.interrupt()
	a.Unlock()
	return a.Get(ctx, "codexadapter: turn/interrupt", stop, nil)
}

func (a *Adapter) StopTask(ctx context.Context, id string) error {
	a.Lock()
	i := a.items[id]
	if i == nil || !i.runs {
		a.Unlock()
		return nil
	}
	process, params := i.process, map[string]any{"threadId": i.thread.id, "processId": i.process}
	i.stopping = process != ""
	a.Unlock()
	if process == "" {
		return fmt.Errorf("codexadapter: task %s has no process id to terminate", id)
	}
	var reply struct{ Terminated bool }
	err := a.ask(ctx, "thread/backgroundTerminals/terminate", params, &reply)
	if err == nil && !reply.Terminated {
		err = fmt.Errorf("codexadapter: task %s: Codex terminated no process %s", id, process)
	}
	if err != nil {
		a.Lock()
		defer a.Unlock()
		i.stopping = false
	}
	return err
}

// follow takes over the children of the adapter before this one.
func (a *Adapter) follow(before *Adapter) {
	before.Lock()
	defer before.Unlock()
	a.main.Usage = before.main.Usage
	for _, t := range before.order {
		now := &thread{LiveThread: proto.CloneOf(t.LiveThread), id: t.id, parent: t.parent, call: t.call, ended: t.ended || t.Running}
		a.threads[t.id], a.order, now.Running = now, append(a.order, now), false
	}
}

const idleTimeout = 10 * time.Second

// Idle asks Codex, which can have work that it told nothing of. Whatever it tells meanwhile can be the start of some.
func (a *Adapter) Idle() bool {
	a.Lock()
	heard, idle := a.heard, a.State == adaptercore.Idle
	a.Unlock()
	if !idle {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), idleTimeout)
	defer cancel()
	rests, err := a.rests(ctx)
	a.Lock()
	defer a.Unlock()
	return errors.Is(err, adapter.ErrEnded) || rests && a.heard == heard && a.State == adaptercore.Idle
}

// gone reports the end of what runs in the process, but for the main thread's turn.
func (a *Adapter) gone() {
	for _, i := range a.tasks {
		a.endTask(i, types.OutcomeStopped, nil)
	}
	for _, t := range a.order {
		t.open = nil
		if t.Running {
			a.endThread(t, types.OutcomeStopped)
		}
	}
	a.main.turn, a.main.open = "", nil
	if a.packing != nil {
		a.packing = proto.Bool(false)
	}
}
