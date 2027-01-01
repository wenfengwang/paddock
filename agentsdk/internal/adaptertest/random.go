// SPDX-License-Identifier: Apache-2.0

package adaptertest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Random gives an adapter lines that its harness could write, each well formed, from a small set of ids and in an
// order that the harness never has, mixed with the calls of the daemon. Whatever comes, the adapter does not crash or
// hang, each message gets one answer, the events fit together, and nothing runs any more when the process has ended.
type Random struct {
	Capabilities types.Capabilities
	// Lines have choices: $(a|b) is one of the two, %i a number that grows slowly, %n one of its own, %C the id of a
	// new c, such as c7, %c that of a c of about now, and so on for every other letter.
	Lines []string
	// Reply is such a line, with which the harness answers a request of the adapter, or "".
	Reply func(request []byte) string
	// Thread and Task are ids of them as in Lines.
	Thread, Task string
	// Ignore has parts of the problems that only lines like these can cause.
	Ignore []string
	// Open runs an adapter with c, on a process that says nothing.
	Open func(t *testing.T, c adaptercore.HarnessConfig) Fed
}

// Fed is an adapter that a test gives its lines.
type Fed struct {
	Adapter adapter.Adapter
	Holder  *adaptercore.Harness
	Handle  func(line []byte)
}

func (r Random) Run(t *testing.T) {
	for seed := range randomSeeds {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			t.Parallel()
			r.run(t, uint64(seed))
		})
	}
}

const randomSeeds, randomSteps = 64, 400

// tape is what an adapter reported and what it asked its harness.
type tape struct {
	mu       sync.Mutex
	events   []adapter.Event
	requests [][]byte
	mark     chan struct{}
}

func (r Random) run(t *testing.T, seed uint64) {
	defer time.AfterFunc(time.Minute, func() { panic(fmt.Sprintf("seed %d hangs", seed)) }).Stop()
	f, tape := &filler{Rand: rand.New(rand.NewPCG(seed, 0)), last: map[byte]int{}}, &tape{mark: make(chan struct{}, 1)}
	fed := r.Open(t, adaptercore.HarnessConfig{
		Command: adaptercore.Command{Name: "cat", Path: "/bin/cat"},
		Options: adapter.Options{Report: func(ev adapter.Event) {
			tape.mu.Lock()
			defer tape.mu.Unlock()
			tape.events = append(tape.events, ev)
		}},
		StopGrace: []time.Duration{time.Hour, time.Millisecond}[seed%2],
		Handle: func(line []byte) {
			tape.mu.Lock()
			defer tape.mu.Unlock()
			if string(line) == `"mark"` {
				tape.mark <- struct{}{}
			} else {
				tape.requests = append(tape.requests, line)
			}
		},
	})
	a, holder := fed.Adapter, fed.Holder
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var said []string
	defer func() {
		if e := recover(); e != nil {
			t.Errorf("%v\n%s", e, debug.Stack())
		}
		if t.Failed() {
			t.Logf("the last lines and calls:\n%s", strings.Join(said[max(0, len(said)-20):], "\n"))
		}
	}()
	say := func(line string) {
		said = append(said, line)
		holder.Lock()
		defer holder.Unlock()
		if !holder.Process.Killed() {
			fed.Handle([]byte(line))
		}
	}
	given, refused := map[string]int{}, []string{} // a message that was refused is given again, later
	message := func(what string) adapter.Message {
		id := f.fill("%U")
		if len(refused) > 0 && f.IntN(3) > 0 {
			id, refused = refused[0], refused[1:]
		}
		said = append(said, what+" "+id)
		return adapter.Message{Message: &corev1.Message{Id: id, Kind: string(types.KindUserText), Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: f.fill("$(x|y)")}}}}
	}
	handed := func(err error, msgs ...adapter.Message) {
		for _, m := range msgs {
			if err == nil {
				given[m.GetId()]++
			}
		}
	}
	var calls sync.WaitGroup
	call := func(what string, do func()) {
		said = append(said, what)
		calls.Add(1)
		go func() { defer calls.Done(); do() }()
		time.Sleep(200 * time.Microsecond)
	}
	replied, read := 0, 0
	for ; f.step < randomSteps && !holder.Process.Killed(); f.step++ {
		tape.mu.Lock()
		events, requests := tape.events, tape.requests
		tape.mu.Unlock()
		for ; read < len(events); read++ {
			if d, is := events[read].Data.(*corev1.MessageAcceptedData); is && events[read].Err != nil {
				refused = append(refused, d.MessageId)
			}
		}
		switch n := f.IntN(100); {
		case n < 8:
			msgs := []adapter.Message{message("StartTurn")}
			if n < 2 {
				msgs = append(msgs, message("and"))
			}
			handed(a.StartTurn(msgs), msgs...)
		case n < 9:
			m := message("Compact")
			handed(a.Compact(m), m)
		case n < 13:
			m := message("Deliver")
			handed(a.Deliver(m), m)
		case n < 14:
			said = append(said, "StopTurn")
			a.StopTurn()
		case n < 15:
			id := f.fill(r.Thread)
			call("StopThread "+id, func() { _ = a.StopThread(ctx, id) })
		case n < 16:
			id := f.fill(r.Task)
			call("StopTask "+id, func() { _ = a.StopTask(ctx, id) })
		case n < 17:
			call("Facts and Work", func() {
				_, _ = a.Facts(ctx)
				_, _ = a.Work(ctx)
			})
		case n < 19:
			id, answers := "none", map[string]*corev1.QuestionAnswer{}
			for _, ev := range events {
				if d, is := ev.Data.(*corev1.SessionQuestionAskedData); is && f.IntN(2) == 0 {
					id, answers[d.Questions[0].Id] = ev.Request, &corev1.QuestionAnswer{OptionIds: []string{"a"}}
				}
			}
			said = append(said, "AnswerQuestion "+id)
			_ = a.AnswerQuestion(ctx, id, answers)
		case n < 40 && len(requests) > 0:
			which := f.IntN(len(requests))
			if n < 37 {
				which = min(replied, len(requests)-1)
				replied++
			}
			if line := f.fill(r.Reply(requests[which])); line != "" {
				say(line)
			}
		default:
			say(f.fill(r.Lines[f.IntN(len(r.Lines))]))
		}
		holder.Lock()
		holder.Process.Send("mark")
		holder.Unlock()
		select {
		case <-tape.mark:
		case <-holder.Process.Done():
		}
	}
	holder.Process.Kill()
	<-holder.Process.Done()
	for !a.Idle() {
		time.Sleep(time.Millisecond)
	}
	cancel()
	calls.Wait()
	if err := a.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	r.check(t, tape.events, given)
}

func (r Random) check(t *testing.T, events []adapter.Event, given map[string]int) {
	for _, d := range OfType[accepted](events) {
		given[d.MessageId]--
	}
	for id, n := range given {
		if n != 0 {
			t.Errorf("message %s has %d answers too few", id, n)
		}
	}
	if _, open := running(events); len(open) > 0 {
		t.Errorf("still running after the process ended: %v", open)
	}
	for _, problem := range CheckEvents(events, r.Capabilities, true, 0) {
		if !slices.ContainsFunc(r.Ignore, func(part string) bool { return strings.Contains(problem, part) }) {
			t.Error(problem)
		}
	}
}

// filler makes the choices of a line.
type filler struct {
	*rand.Rand
	step int
	last map[byte]int
}

var choice = regexp.MustCompile(`\$\(([^$()]*)\)|%[a-zA-Z]`)

func (f *filler) fill(s string) string {
	for choice.MatchString(s) {
		s = choice.ReplaceAllStringFunc(s, func(m string) string {
			if m[0] == '$' {
				options := strings.Split(m[2:len(m)-1], "|")
				return options[f.IntN(len(options))]
			}
			letter := m[1] | 0x20
			switch {
			case letter == 'i':
				return strconv.Itoa(f.step/25 + f.IntN(2))
			case letter == 'n':
				return strconv.Itoa(f.step)
			case letter != m[1]:
				f.last[letter]++
				return string(letter) + strconv.Itoa(f.last[letter])
			}
			return string(letter) + strconv.Itoa(max(0, f.last[letter]-3+f.IntN(5)))
		})
	}
	return s
}
