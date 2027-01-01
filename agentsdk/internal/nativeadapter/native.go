// SPDX-License-Identifier: Apache-2.0

// Package nativeadapter runs Paddock Harness in a process of its own: this executable, called with Command.
package nativeadapter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
	"go.paddockai.dev/harness"
	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/mcp"
)

// Adapter has no process while the settings let nothing run.
type Adapter struct {
	adaptercore.Harness
	launch  adaptercore.Launch
	probe   bool
	started *corev1.Config  // what the worker read when it started
	left    adapter.Refused // what of that it was not given
	env     map[string]string

	// The rest is under the lock.
	settings *corev1.Config
	effort   string           // the one that the next turn has
	barred   *types.TurnError // why nothing may run
	files    []string         // the instructions that the worker read
	servers  []mcp.Status
	start    string           // the call that asks for a turn
	turn     string           // the main turn that began last
	waking   bool             // the harness begins one for background results next
	work     map[string]*work // the children and the tasks
	steps    map[string]*step // the answer of the model that comes in, by thread
}

// work keeps the id of a child or a task for good, so that none starts twice.
type work struct {
	child bool
	state string
}

const running, idle = "running", "idle" // the states of a child, and running that of a task, too

func Capabilities() types.Capabilities {
	c := types.Capabilities{DeliverIntoRunningTurn: true, ChildThreads: true, Tasks: true, HarnessTurns: true}
	for _, t := range types.ImageMediaTypes {
		c.Attachments = append(c.Attachments, types.NativeAttachment{MediaType: t, MaxSize: 3_932_160, Inline: true})
	}
	return c
}

func Open(ctx context.Context, l adaptercore.Launch, o adapter.Options, now, _ *corev1.Config) (*Adapter, adapter.Refused, error) {
	a := &Adapter{launch: l, probe: o.Probe, started: now, env: environment(l, now), work: map[string]*work{}, steps: map[string]*step{}}
	if o.Conversation != nil {
		a.Conversation = *o.Conversation
		if ConversationFile(l.Home, l.WorkDir, a.Conversation) == "" {
			return nil, nil, fmt.Errorf("native: open: %w", types.ErrConversationLost)
		}
	}
	a.left = a.take(now)
	if a.barred != nil {
		return a, a.left, nil
	}
	path, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("native: executable: %w", err)
	}
	err = a.Run(adaptercore.HarnessConfig{Command: l.Command("Native", path, a.env, Command), Options: o, StopGrace: l.Testing.StopGrace,
		Handle: a.handle, Interrupt: a.interrupt, Gone: a.gone})
	if err != nil {
		return nil, nil, err
	}
	opened, err := a.ask(ctx, harness.Command{Op: "open", Config: a.config(o)})
	if err != nil {
		return nil, nil, a.Discard(err)
	}
	a.Lock()
	defer a.Unlock()
	a.files, a.servers = opened.Files, opened.Servers
	for _, t := range opened.Snapshot.Threads {
		a.work[t.ID] = &work{child: true, state: t.State}
	}
	if servers := a.mcpServers(); len(servers.Values) > 0 {
		a.Changed(&corev1.HarnessSections{McpServers: servers})
	}
	return a, a.left, nil
}

func ConversationFile(home, _, id string) string {
	path := harness.ConversationFile(home, id)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

func command(cmd harness.Command) func(id string) any {
	return func(id string) any {
		cmd.ID = id
		return cmd
	}
}

func (a *Adapter) ask(ctx context.Context, cmd harness.Command) (f harness.Frame, err error) {
	err = a.Get(ctx, "native: "+cmd.Op, command(cmd), &f)
	return f, err
}

func input(msgs ...adapter.Message) []core.Message {
	out := make([]core.Message, len(msgs))
	for i, m := range msgs {
		out[i] = core.Message{ID: m.GetId(), Role: "user", Text: adaptercore.Text(m)}
		if m.GetKind() == string(types.KindSystem) {
			out[i].Role = "developer"
		}
		for _, f := range m.Files {
			out[i].Images = append(out[i].Images, core.Image{MediaType: f.MediaType, Data: f.Data})
		}
	}
	return out
}

func (a *Adapter) StartTurn(msgs []adapter.Message) error {
	return a.Start(msgs, func() { a.request(harness.Command{Op: "start", Messages: input(msgs...)}) })
}

func (a *Adapter) Compact(msg adapter.Message) error {
	return a.Start([]adapter.Message{msg}, func() { a.request(harness.Command{Op: "compact"}) })
}

// request asks for the turn after the last one that the adapter knows. The harness refuses it when it has begun one of
// its own since, whose start is then the answer.
func (a *Adapter) request(cmd harness.Command) {
	ids := slices.Clone(a.Unanswered)
	cmd.TurnID = a.turn
	a.Ask(func(id string) any {
		a.start = id
		return command(cmd)(id)
	}, func(r adaptercore.Reply) {
		if r.Err != nil {
			r.Err = fmt.Errorf("native: %s: %w", cmd.Op, r.Err)
		}
		a.Answer(r.Err, ids...)
	})
}

func (a *Adapter) Deliver(msg adapter.Message) error {
	return a.Give(msg, func() {
		if a.barred != nil {
			a.Answer(&types.RefusedError{Reason: "native: permission to accept new input was revoked"}, msg.GetId())
			return
		}
		turn := a.turn
		a.Ask(command(harness.Command{Op: "deliver", TurnID: turn, Messages: input(msg)}), func(r adaptercore.Reply) {
			if a.State == adaptercore.Running && a.turn == turn {
				a.Answer(r.Err, msg.GetId())
			}
		})
	})
}

func (a *Adapter) interrupt() {
	if a.State == adaptercore.Running {
		a.Process.Send(harness.Command{ID: "stop", Op: "stop", TurnID: a.turn})
	}
}

func (a *Adapter) StopThread(ctx context.Context, id string) error {
	return a.stop(ctx, id, harness.Command{Op: "stop_thread", ThreadID: id})
}

func (a *Adapter) StopTask(ctx context.Context, id string) error {
	return a.stop(ctx, id, harness.Command{Op: "stop_task", TaskID: id})
}

func (a *Adapter) stop(ctx context.Context, id string, cmd harness.Command) error {
	a.Lock()
	runs := a.runs(id)
	a.Unlock()
	if !runs {
		return nil
	}
	_, err := a.ask(ctx, cmd)
	return err
}

func (a *Adapter) runs(id string) bool { return a.work[id] != nil && a.work[id].state == running }

// Idle waits for the children and the tasks, too, and for a turn that is about to begin.
func (a *Adapter) Idle() bool {
	a.Lock()
	defer a.Unlock()
	return a.State == adaptercore.Idle && !a.waking && !slices.ContainsFunc(slices.Collect(maps.Keys(a.work)), a.runs)
}

func (a *Adapter) gone() {
	a.waking = false
	stopped := string(types.OutcomeStopped)
	for _, id := range slices.Sorted(maps.Keys(a.work)) {
		if !a.runs(id) {
			continue
		}
		w := a.work[id]
		w.state = stopped
		if w.child {
			a.Emit(id, &corev1.SessionTurnEndedData{Outcome: stopped})
			a.Emit(id, &corev1.SessionThreadEndedData{Outcome: stopped})
		} else {
			a.Emit(types.MainThreadID, &corev1.SessionTaskEndedData{TaskId: id, Outcome: stopped})
		}
	}
}

// turnError keeps the kind of a model's error: the harness has the types of the platform.
func turnError(err error) *types.TurnError {
	var model *core.ModelError
	if errors.As(err, &model) {
		return &types.TurnError{Type: types.ErrorType(model.Kind), Message: model.Message, HTTPStatus: model.HTTPStatus}
	}
	return &types.TurnError{Type: types.ErrorHarnessFailed, Message: fmt.Sprint(err)}
}
