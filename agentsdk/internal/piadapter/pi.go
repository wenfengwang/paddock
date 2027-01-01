// SPDX-License-Identifier: Apache-2.0

// Package piadapter runs Pi as `pi --mode rpc`.
package piadapter

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

type Adapter struct {
	adaptercore.Harness
	launch  adaptercore.Launch
	private *adaptercore.PrivateDir
	session string
	env     map[string]string
	started *corev1.Config // what this process read when it started
	took    bool           // it has run the model that it was to run

	// The rest is under the lock.
	settings *corev1.Config    // what Pi's files hold
	failed   adapter.Refused   // what they could not take
	down     map[string]string // the MCP servers that Pi could not reach, and why
	known    state

	run     run
	settled func() // ends the turn whose run is over, once no steer is on its way
	steers  []*steer
	queued  int
	seq     int
	lastTS  int64
	dup     int
}

func Capabilities() types.Capabilities {
	c := types.Capabilities{DeliverIntoRunningTurn: true}
	for _, t := range types.ImageMediaTypes {
		c.Attachments = append(c.Attachments, types.NativeAttachment{MediaType: t, MaxSize: 3_932_160, Inline: true})
	}
	return c
}

func Open(ctx context.Context, l adaptercore.Launch, o adapter.Options, now, last *corev1.Config) (*Adapter, adapter.Refused, error) {
	a := &Adapter{launch: l, private: adaptercore.NewPrivateDir(l.User), session: adaptercore.NewUUID(), settings: &corev1.Config{}, run: newRun()}
	if id := o.Conversation; id != nil {
		a.session = *id
		if ConversationFile(l.Home, l.WorkDir, a.session) == "" {
			return nil, nil, fmt.Errorf("%w: piadapter: no session file for %s", types.ErrConversationLost, a.session)
		}
	}
	refused, err := a.start(ctx, o, now, last)
	if err != nil {
		a.private.Remove()
		return nil, nil, err
	}
	return a, refused, nil
}

func (a *Adapter) start(ctx context.Context, o adapter.Options, now, last *corev1.Config) (adapter.Refused, error) {
	want := a.wanted(now)
	failed, err := a.configure(ctx, want, last)
	if err != nil {
		return nil, err
	}
	if _, err := a.register(want.GetModel()); err != nil {
		return nil, err
	}
	args, err := a.args(o, want)
	if err != nil {
		return nil, err
	}
	a.settings, a.failed, a.down = want, failed, map[string]string{}
	a.started, a.env = filed(want), environment(a.launch, want)
	err = a.Run(adaptercore.HarnessConfig{Command: a.launch.Command("Pi", "pi", a.env, args...), Options: o, StopGrace: a.launch.Testing.StopGrace,
		Handle: a.handle, Interrupt: a.interrupt, Gone: a.gone})
	if err != nil {
		return nil, err
	}
	s, err := a.state(ctx)
	outdated := false
	if err == nil && want.Model == nil && a.runs(s, "") == nil {
		outdated, err = a.register(s.Model.ID)
	}
	var refused adapter.Refused
	if err == nil && !outdated {
		refused, _, err = a.apply(ctx, now, s)
	}
	if err != nil {
		return nil, a.Discard(err)
	}
	if outdated {
		a.Harness.Close()
		now = proto.CloneOf(now)
		now.Model = &s.Model.ID
		return a.start(ctx, o, now, now)
	}
	a.Lock()
	defer a.Unlock()
	if m := now.Model; m != nil && *m != last.GetModel() && refused["model"] == nil {
		a.Changed(&corev1.HarnessSections{Model: m})
		if refused["effort"] != nil {
			a.Changed(&corev1.HarnessSections{Effort: &s.ThinkingLevel})
		}
	}
	return refused, nil
}

// conversations is where Pi keeps those of a work directory.
func conversations(home, workDir string) string {
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}
	return filepath.Join(home, "sessions", "--"+strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(strings.TrimLeft(workDir, "/\\"))+"--")
}

func ConversationFile(home, workDir, id string) string {
	matches, _ := filepath.Glob(filepath.Join(conversations(home, workDir), "*_"+id+".jsonl"))
	if len(matches) == 0 {
		return ""
	}
	return matches[0]
}

func (a *Adapter) args(o adapter.Options, s *corev1.Config) ([]string, error) {
	extension, err := a.private.Write("ask_user.js", askUserExtension)
	prompt, promptErr := a.private.Write("system-prompt.md", []byte(o.SystemPrompt))
	if err := errors.Join(err, promptErr); err != nil {
		return nil, err
	}
	args := []string{"--mode", "rpc", "--session-id", a.session}
	if s.Model != nil && a.launch.Model != nil {
		args = append(args, "--provider", providerName)
	}
	for _, option := range [][2]string{{"--model", s.GetModel()}, {"--thinking", s.GetEffort()}} {
		if option[1] != "" {
			args = append(args, option[:]...)
		}
	}
	if o.SystemPrompt != "" {
		args = append(args, "--system-prompt", prompt)
	}
	if o.Probe {
		args = append(args, "--no-mcp")
	}
	return append(args, "--extension", extension), nil
}

func (a *Adapter) Close() error {
	a.Harness.Close()
	return a.private.Remove()
}

func command(name string, params map[string]any) func(id string) any {
	return func(id string) any {
		msg := map[string]any{"id": id, "type": name}
		maps.Copy(msg, params)
		return msg
	}
}

func (a *Adapter) ask(ctx context.Context, name string, params map[string]any, out any) error {
	return a.Get(ctx, "pi: "+name, command(name, params), out)
}

func input(msgs ...adapter.Message) map[string]any {
	var texts []string
	var images []map[string]any
	for _, m := range msgs {
		texts = append(texts, adaptercore.Text(m))
		for _, f := range m.Files {
			images = append(images, map[string]any{"type": "image", "data": base64.StdEncoding.EncodeToString(f.Data), "mimeType": f.MediaType})
		}
	}
	params := map[string]any{"message": strings.Join(texts, "\n\n")}
	if len(images) > 0 {
		params["images"] = images
	}
	return params
}

// StartTurn gives Pi all messages as one prompt, so that it takes all of them or none.
func (a *Adapter) StartTurn(msgs []adapter.Message) error {
	return a.Start(msgs, func() {
		a.Conversation = a.session
		a.Ask(command("prompt", input(msgs...)), func(r adaptercore.Reply) {
			if r.Err != nil {
				a.Refuse(fmt.Errorf("pi: prompt: %w", r.Err))
				return
			}
			a.beginTurn()
			var d struct{ Disposition string }
			if json.Unmarshal(r.Data, &d) == nil && d.Disposition == "handled" {
				a.endTurn(nil)
			}
		})
	})
}

// Compact makes a turn of Pi's compact command. That writes no conversation: an empty one stays empty.
func (a *Adapter) Compact(msg adapter.Message) error {
	return a.Start([]adapter.Message{msg}, func() {
		a.Conversation = ""
		a.Ask(command("compact", nil), a.compacted)
		a.beginTurn()
	})
}

func (a *Adapter) beginTurn() {
	a.run, a.settled, a.steers = newRun(), nil, nil
	a.Answer(nil, a.Unanswered...)
}

// steer is a message that Pi queues for its run. It has taken the message when the run begins with it.
type steer struct {
	id       string
	text     string
	answered bool
	queued   bool
}

func (a *Adapter) Deliver(msg adapter.Message) error {
	return a.Give(msg, func() {
		if a.settled != nil {
			a.Answer(&types.RefusedError{Reason: "the turn ended before the harness took the message"}, msg.GetId())
			return
		}
		s := &steer{id: msg.GetId()}
		a.steers = append(a.steers, s)
		a.Ask(command("steer", input(msg)), func(r adaptercore.Reply) {
			s.answered = true
			if no, is := r.Err.(*adaptercore.Refusal); is {
				a.steers = slices.DeleteFunc(a.steers, func(x *steer) bool { return x == s })
				a.Answer(&types.RefusedError{Reason: no.Message}, s.id)
			}
			if a.settled != nil {
				a.withdraw()
			} else if a.Stopping() {
				a.interrupt()
			}
		})
	})
}

func (a *Adapter) steerOnItsWay() bool {
	return slices.ContainsFunc(a.steers, func(s *steer) bool { return !s.answered })
}

// interrupt clears Pi's queue first, because an aborted tool call still takes a steer into the conversation. Pi can
// queue a steer after the clear_queue that was meant for it, so both wait until no steer is on its way.
func (a *Adapter) interrupt() {
	if a.State != adaptercore.Running || a.settled != nil || a.steerOnItsWay() {
		return
	}
	if len(a.steers) > 0 {
		a.Process.Send(map[string]string{"type": "clear_queue"})
	}
	a.Process.Send(map[string]string{"type": "abort"})
}

// withdraw takes the steers back that the run did not take, or else Pi would add them to the next prompt.
func (a *Adapter) withdraw() {
	switch {
	case a.steerOnItsWay():
	case len(a.steers) == 0:
		a.settled()
	default:
		a.Ask(command("clear_queue", nil), func(adaptercore.Reply) { a.gone() })
	}
}

func (a *Adapter) gone() {
	a.steers = nil
	if a.settled != nil {
		a.settled()
	}
}

func (a *Adapter) StopThread(context.Context, string) error { return types.ErrUnsupported }

func (a *Adapter) StopTask(context.Context, string) error { return types.ErrUnsupported }

func (a *Adapter) Work(context.Context) (*corev1.LiveWork, error) {
	a.Lock()
	defer a.Unlock()
	return &corev1.LiveWork{Threads: []*corev1.LiveThread{a.MainThread(a.settings.GetModel(), nil)}}, nil
}
