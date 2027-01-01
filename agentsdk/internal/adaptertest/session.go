// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Session runs a harness as the daemon does: it keeps the settings, opens the harness when none runs or when a setting
// waits for a new process, and keeps what every process reports.
type Session struct {
	adapter.Adapter // the one that was opened last, or nil
	*Recorder
	Config  Config
	Options adapter.Options
	Now     *corev1.Config
	// Last is all of the settings that the harness's files can hold.
	Last *corev1.Config
	// Had is what the last Set says that the harness had in place of the settings. A new process says nothing of that.
	Had map[string]any

	written bool
}

// Config are the functions of an adapter's package.
type Config struct {
	Open             func(ctx context.Context, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error)
	Refuse           func(*corev1.Config) adapter.Refused
	ConversationFile func(id string) string
}

func Of[A adapter.Adapter](l adaptercore.Launch,
	open func(context.Context, adaptercore.Launch, adapter.Options, *corev1.Config, *corev1.Config) (A, adapter.Refused, error),
	refuse func(adaptercore.Launch, *corev1.Config) adapter.Refused, conversationFile func(home, workDir, id string) string) Config {
	return Config{
		Open: func(ctx context.Context, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
			a, refused, err := open(ctx, l, o, now, last)
			if err != nil {
				return nil, nil, err
			}
			return a, refused, nil
		},
		Refuse:           func(now *corev1.Config) adapter.Refused { return refuse(l, now) },
		ConversationFile: func(id string) string { return conversationFile(l.Home, l.WorkDir, id) },
	}
}

// NewSession is one of a harness that does not run yet. Its first process starts with now.
func NewSession(t *testing.T, c Config, o adapter.Options, now *corev1.Config) *Session {
	s := &Session{Recorder: NewRecorder(t), Config: c, Options: o, Now: now, Last: &corev1.Config{Model: now.Model}, written: o.Conversation != nil}
	s.Options.Report = s.report
	t.Cleanup(func() { s.Close() })
	return s
}

func (s *Session) report(ev adapter.Event) {
	switch d := ev.Data.(type) {
	case threadStarted:
		if ev.ThreadID == types.MainThreadID {
			s.Options.Conversation, s.written = d.HarnessSessionId, false
		}
	case turnEnded:
		id := s.Options.Conversation
		s.written = s.written || id != nil && s.Config.ConversationFile(*id) != ""
	}
	s.Report(ev)
}

func (s *Session) ctx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	s.t.Cleanup(cancel)
	return ctx
}

// Settle has a harness run with the settings, and returns those that it refuses.
func (s *Session) Settle() (adapter.Refused, error) {
	if h := s.Adapter; h != nil {
		had, refused, reopen, err := h.Set(s.ctx(), s.Now)
		if err == nil && !reopen {
			s.Had, s.Last = had, s.Now
			return refused, nil
		}
		s.Last = proto.CloneOf(s.Last)
		proto.Merge(s.Last, &corev1.Config{Env: s.Now.Env, McpServers: s.Now.McpServers, Marketplaces: s.Now.Marketplaces, Plugins: s.Now.Plugins, Skills: s.Now.Skills})
		switch {
		case err == nil && !h.Idle():
			s.Had = had
			return refused, nil
		case err != nil && !errors.Is(err, adapter.ErrEnded):
			return nil, err
		}
	}
	return s.Reopen()
}

// Reopen ends the harness that runs, and opens one with the settings.
func (s *Session) Reopen() (adapter.Refused, error) {
	if h := s.Adapter; h != nil {
		s.Adapter = nil
		h.Close()
		s.Options.Before = h
	}
	o := s.Options
	if id := o.Conversation; id != nil && !s.written && s.Config.ConversationFile(*id) == "" {
		o.Conversation = nil // the harness has not written it
	}
	h, refused, err := s.Config.Open(s.ctx(), o, s.Now, s.Last)
	if err != nil {
		return nil, err
	}
	s.Adapter, s.Last, s.Had = h, s.Now, nil
	return refused, nil
}

// Set changes the settings, and returns those that the harness refuses.
func (s *Session) Set(change func(now *corev1.Config)) adapter.Refused {
	s.t.Helper()
	s.Now = proto.CloneOf(s.Now)
	change(s.Now)
	refused, err := s.Settle()
	if err != nil {
		s.t.Fatalf("the harness does not run with %v: %v", s.Now, err)
	}
	return refused
}

// one changes the setting at path. One that is refused is not kept.
func (s *Session) one(path string, change func(now *corev1.Config)) error {
	s.t.Helper()
	before := s.Now
	why := s.Set(change)[path]
	if why != nil {
		s.Now = before
	}
	return why
}

func (s *Session) SetModel(m string) error {
	s.t.Helper()
	return s.one("model", func(now *corev1.Config) { now.Model = adaptercore.Optional(m) })
}

func (s *Session) SetSmallModel(m string) error {
	s.t.Helper()
	return s.one("smallModel", func(now *corev1.Config) { now.SmallModel = adaptercore.Optional(m) })
}

func (s *Session) SetEffort(e types.Effort) error {
	s.t.Helper()
	return s.one("effort", func(now *corev1.Config) { now.Effort = adaptercore.Optional(string(e)) })
}

func (s *Session) SetSpeed(v types.Speed) error {
	s.t.Helper()
	return s.one("speed", func(now *corev1.Config) { now.Speed = adaptercore.Optional(string(v)) })
}

func (s *Session) SetPermissionMode(m types.PermissionMode) error {
	s.t.Helper()
	return s.one("permissionMode", func(now *corev1.Config) { now.PermissionMode = adaptercore.Optional(string(m)) })
}

func (s *Session) SetRules(allow, deny []string) error {
	s.t.Helper()
	return s.one("rules", func(now *corev1.Config) { now.Rules = &corev1.Rules{Allow: allow, Deny: deny} })
}

func (s *Session) SetEnv(env map[string]string) error {
	s.t.Helper()
	return s.one("env", func(now *corev1.Config) { now.Env = env })
}

// Live is what the harness runs with. One that does not run is opened.
func (s *Session) Live() *corev1.LiveFacts {
	s.t.Helper()
	for {
		if s.Adapter == nil {
			if _, err := s.Reopen(); err != nil {
				s.t.Fatal(err)
			}
		}
		facts, err := s.Facts(s.ctx())
		switch {
		case err == nil:
			return facts
		case !errors.Is(err, adapter.ErrEnded):
			s.t.Fatalf("Facts: %v", err)
		}
		if _, err := s.Reopen(); err != nil {
			s.t.Fatal(err)
		}
	}
}

// Works is what the harness says of its threads and tasks now.
func (s *Session) Works() *corev1.LiveWork {
	s.t.Helper()
	w, err := s.Work(s.ctx())
	if err != nil {
		s.t.Fatalf("Work: %v", err)
	}
	return w
}

// Thread is what the harness says of one thread now, or nil.
func (s *Session) Thread(id string) *corev1.LiveThread {
	s.t.Helper()
	for _, th := range s.Works().Threads {
		if th.Id == id {
			return th
		}
	}
	return nil
}

// Runs are the threads and then the tasks that run now, in the harness's order.
func (s *Session) Runs() []string {
	s.t.Helper()
	w, ids := s.Works(), []string{}
	for _, th := range w.Threads {
		if th.Running {
			ids = append(ids, th.Id)
		}
	}
	for _, tk := range w.Tasks {
		ids = append(ids, tk.Id)
	}
	return ids
}

// Env is the environment that the harness runs with.
func (s *Session) Env() map[string]string {
	s.t.Helper()
	env := map[string]string{}
	for k, v := range s.Live().Env.GetValues() {
		env[k] = v.GetValue()
	}
	return env
}

// StartTurn hands messages over for a new turn, as soon as the harness runs with the settings. It returns why the
// harness did not take them.
func (s *Session) StartTurn(msgs ...adapter.Message) error {
	return s.start(msgs, func() error { return s.Adapter.StartTurn(msgs) })
}

func (s *Session) Compact(msg adapter.Message) error {
	return s.start([]adapter.Message{msg}, func() error { return s.Adapter.Compact(msg) })
}

func (s *Session) start(msgs []adapter.Message, write func() error) error {
	for range 3 {
		if _, err := s.Settle(); err != nil {
			return err
		}
		if err := s.hand(msgs, write); !errors.Is(err, adapter.ErrEnded) {
			return err
		}
	}
	return errors.New("each process ends before it takes a message")
}

func (s *Session) Deliver(msg adapter.Message) error {
	return s.hand([]adapter.Message{msg}, func() error { return s.Adapter.Deliver(msg) })
}

// hand returns when the harness has answered each message.
func (s *Session) hand(msgs []adapter.Message, write func() error) error {
	from := len(s.All())
	if err := write(); err != nil {
		return err
	}
	var why []error
	for _, m := range msgs {
		i := s.find(from, fmt.Sprintf("answer to message %s", m.GetId()), func(ev adapter.Event) bool {
			d, is := ev.Data.(*corev1.MessageAcceptedData)
			return is && d.MessageId == m.GetId()
		})
		why = append(why, s.All()[i].Err)
	}
	return errors.Join(why...)
}

// Close ends the harness that runs. It reports nothing any more.
func (s *Session) Close() error {
	if s.Adapter == nil {
		return nil
	}
	err := s.Adapter.Close()
	s.end()
	return err
}

// Text is a message of a user.
func Text(id, body string) adapter.Message {
	return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserText),
		Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: body}}}}
}
