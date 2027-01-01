// SPDX-License-Identifier: Apache-2.0

package adaptercore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"go.paddockai.dev/agentsdk/adapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Harness is one process of a harness with its open calls, its questions and the turn of its main thread. All of them
// end with the process.
type Harness struct {
	sync.Mutex // held while the functions of HarnessConfig and the replies to calls run
	Process    *Process
	mainTurn

	config    HarnessConfig
	calls     map[string]func(Reply)
	next      int
	questions map[string]question
	told      corev1.HarnessSections
	closing   bool
	over      chan struct{}
}

const helloTimeout = 30 * time.Second

type HarnessConfig struct {
	Command
	adapter.Options
	StopGrace time.Duration
	Handle    func(line []byte)
	// Interrupt asks the harness to end the turn: when a stop comes, and again when the turn begins after that.
	Interrupt func()
	// Gone reports the end of what still runs, when the process is killed and again when it has ended by itself.
	Gone func()
}

func (h *Harness) Run(c HarnessConfig) error {
	c.OnLine = func(line []byte) {
		h.Lock()
		defer h.Unlock()
		if !h.closing && !h.Process.Killed() {
			c.Handle(line)
		}
	}
	c.StopGrace = cmp.Or(c.StopGrace, 30*time.Second)
	if before, is := c.Before.(interface{ remind(next *Harness) }); is {
		before.remind(h)
	}
	c.Before = nil // which would keep the one before it, and so on
	h.Lock()
	defer h.Unlock()
	p, err := Start(c.Command)
	if err != nil {
		return err
	}
	h.Process, h.config, h.closing, h.over = p, c, false, make(chan struct{})
	h.calls, h.next, h.questions = map[string]func(Reply){}, 0, map[string]question{}
	h.Conversation = *cmp.Or(c.Conversation, new(string))
	h.started = h.Conversation
	go h.end()
	return nil
}

func (h *Harness) end() {
	<-h.Process.Done()
	h.Lock()
	defer h.Unlock()
	why := h.Process.ExitError()
	for id := range h.calls {
		h.Resolve(id, Reply{Err: why})
	}
	if !h.closing {
		h.config.Gone()
	}
	h.End(why, nil)
	h.Refuse(why)
	clear(h.questions)
	close(h.over)
}

// Close ends the process. What runs then gets no end, but one that came before Close is reported.
func (h *Harness) Close() error {
	if h.Process == nil {
		return nil
	}
	if h.ended() {
		<-h.over
	}
	h.Lock()
	h.closing = true
	h.Refuse(adapter.ErrEnded)
	h.reset()
	h.Unlock()
	h.Process.Close()
	<-h.over
	return nil
}

// Discard ends a harness that is of no use because of err. Nobody has it yet, so what it has begun gets its end here.
// It returns err, or why the harness had ended by itself.
func (h *Harness) Discard(err error) error {
	if ended := h.Process.Err(); ended != nil && errors.Is(err, adapter.ErrEnded) {
		err = ended
	}
	h.Process.Kill()
	<-h.over
	return err
}

// ended is also so for a harness that has never run.
func (h *Harness) ended() bool {
	return h.Process == nil || h.Process.Killed() || h.Process.Err() != nil
}

// Over says that nothing starts any more. The caller holds the lock.
func (h *Harness) Over() bool { return h.closing || h.ended() }

// Ask sends the request that request builds for an id. then gets the reply, or why the process ended. The caller
// holds the lock.
func (h *Harness) Ask(request func(id string) any, then func(Reply)) {
	h.next++
	id := strconv.Itoa(h.next)
	h.calls[id] = then
	h.Process.Send(request(id))
}

// Resolve is for Handle: it gives the reply to whoever asked.
func (h *Harness) Resolve(id string, r Reply) {
	if then := h.calls[id]; then != nil {
		delete(h.calls, id)
		then(r)
	}
}

// Get asks, waits for the reply and reads it into out, unless that is nil. An error begins with what. The first reply
// says that the harness has started, which has a time limit.
func (h *Harness) Get(ctx context.Context, what string, request func(id string) any, out any) error {
	r, reply := Reply{Err: adapter.ErrEnded}, make(chan Reply, 1)
	h.Lock()
	ended := h.ended()
	if h.next == 0 {
		hello, cancel := context.WithTimeout(ctx, helloTimeout)
		defer cancel()
		ctx = hello
	}
	if !ended {
		h.Ask(request, func(r Reply) { reply <- r })
	}
	h.Unlock()
	if !ended {
		select {
		case r = <-reply:
		case <-ctx.Done():
			r.Err = ctx.Err()
		}
	}
	if r.Err == nil && out != nil {
		r.Err = json.Unmarshal(r.Data, out)
	}
	if r.Err != nil {
		return fmt.Errorf("%s: %w", what, r.Err)
	}
	return nil
}

// Reply is the answer to a call, or why there is none.
type Reply struct {
	Data json.RawMessage
	Err  error
}

// Refusal is the harness's own no to a call.
type Refusal struct{ Message string }

func (r *Refusal) Error() string { return r.Message }

func (h *Harness) Report(ev adapter.Event) { h.config.Report(ev) }

func (h *Harness) Emit(thread string, data proto.Message) {
	h.Report(adapter.Event{ThreadID: thread, Data: data})
}

// Changed reports the sections that are not as they were told last, also by the process before this one.
func (h *Harness) Changed(now *corev1.HarnessSections) {
	now = proto.CloneOf(now)
	told, news := h.told.ProtoReflect(), now.ProtoReflect()
	news.Range(func(section protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if told.Has(section) && told.Get(section).Equal(v) {
			news.Clear(section)
		} else {
			told.Set(section, v)
		}
		return true
	})
	if proto.Size(now) > 0 {
		h.Emit(types.MainThreadID, &corev1.SessionHarnessChangedData{Sections: proto.CloneOf(now)})
	}
}

func (h *Harness) remind(next *Harness) {
	h.Lock()
	defer h.Unlock()
	proto.Merge(&next.told, &h.told)
}

func (h *Harness) MainThread(model string, u *corev1.Usage) *corev1.LiveThread {
	return &corev1.LiveThread{Id: types.MainThreadID, Running: h.State == Running, Model: Optional(model), Usage: u}
}

func Optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
