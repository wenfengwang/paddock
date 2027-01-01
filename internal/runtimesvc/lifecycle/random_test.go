// SPDX-License-Identifier: AGPL-3.0-only

package lifecycle_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/runtimesvc/e2b"
	"github.com/wenfengwang/paddock/internal/runtimesvc/lifecycle"
	"github.com/wenfengwang/paddock/internal/runtimesvc/sandbox"
)

// story is a row of requests to an agent and its copy, with trouble at some of the calls that they lead to. A seed
// decides both.
type story struct {
	*world
	claim string

	lock   sync.Mutex
	rand   *rand.Rand
	often  int  // how many calls of a hundred have trouble
	inside bool // a request is being made in the middle of a call
	forked bool
	asked  map[string]int  // the event of the agent's log that comes next when it gets work, 0 once it may sleep again
	older  map[string]int  // and when its snapshot becomes an older one
	tried  map[string]bool // whether somebody asked for another sandbox
	untold bool            // new secrets of which the runtime was not told
	told   []string
	wrong  []string
}

type request struct {
	name  string
	often int
	// inside says that it may come in the middle of a call.
	inside bool
	do     func(s *story, agent string) error
}

var requests = []request{
	{"message", 12, true, work(lifecycle.TriggerMessage)},
	{"inbox event", 3, true, work(lifecycle.TriggerInbox)},
	{"commit", 2, true, work(lifecycle.TriggerCommit)},
	{"file", 2, true, func(s *story, agent string) error { return s.svc.Wake(s.life, agent, lifecycle.TriggerFile, "") }},
	{"sleep", 16, true, func(s *story, agent string) error {
		undo := s.has(agent, 0)
		err := s.rest(agent)
		if errors.Is(err, lifecycle.ErrNotAwake) {
			undo()
		}
		return err
	}},
	{"daemon hangs", 8, true, func(s *story, agent string) error { return s.svc.Reboot(s.life, agent, "daemon_hung") }},
	{"new secrets", 4, true, func(s *story, _ string) error {
		err := s.change()
		s.lock.Lock()
		defer s.lock.Unlock()
		s.untold = s.untold || err != nil
		return err
	}},
	{"recreate", 12, false, func(s *story, agent string) error {
		err := s.replace(agent, ids.New("evt"))
		s.tried[agent] = s.tried[agent] || !errors.Is(err, lifecycle.ErrNotLost)
		return err
	}},
	{"fork", 3, false, (*story).fork},
	{"delete", 1, true, func(s *story, agent string) error { return s.delete(agent) }},
	{"its sandbox vanishes", 2, false, each(func(s *story, id string) {
		s.kit.e2b.Delete(id)
		s.advance(11 * time.Minute)
	})},
	{"its provider pauses it", 2, false, each(func(s *story, id string) { s.kit.e2b.Expire(id) })},
	{"its snapshot is an older one", 4, false, (*story).age},
	{"the deployment refuses", 1, false, func(s *story, _ string) error { return refuse(s.world) }},
	{"the deployment allows", 3, false, func(s *story, _ string) error {
		s.checks.set("", nil)
		return nil
	}},
	{"the process dies", 1, false, func(s *story, _ string) error {
		s.kill()
		return nil
	}},
	{"the process stops", 1, false, func(s *story, _ string) error {
		s.close()
		s.start()
		return nil
	}},
	{"the server puts all to sleep and stops", 1, false, func(s *story, _ string) error {
		ctx, cancel := context.WithTimeout(s.life, wait)
		defer cancel()
		s.has(s.agent, 0)
		s.has(s.copy, 0)
		_, err := s.svc.SleepAll(ctx)
		s.close()
		s.start()
		return err
	}},
}

func work(trigger string) func(s *story, agent string) error {
	return func(s *story, agent string) error {
		undo := s.has(agent, s.next(agent))
		err := s.svc.Wake(s.life, agent, trigger, "")
		if err != nil {
			undo()
		}
		return err
	}
}

// has sets when an agent got work. If that came to nothing, undo sets it back, unless there was other work meanwhile.
func (s *story) has(agent string, asked int) (undo func()) {
	s.lock.Lock()
	defer s.lock.Unlock()
	had := s.asked[agent]
	s.asked[agent] = asked
	return func() {
		s.lock.Lock()
		defer s.lock.Unlock()
		if s.asked[agent] == asked {
			s.asked[agent] = had
		}
	}
}

func (s *story) next(agent string) int {
	s.gw.mu.Lock()
	defer s.gw.mu.Unlock()
	return len(s.gw.logs[agent]) + 1
}

func each(do func(s *story, id string)) func(s *story, agent string) error {
	return func(s *story, agent string) error {
		for _, b := range s.boxes(agent) {
			do(s, b.ID)
		}
		return nil
	}
}

func (s *story) fork(string) error {
	if _, gone := s.deleted.Load(s.copy); gone {
		return nil
	}
	s.has(s.agent, 0)
	err := s.svc.ForkAgent(s.life, s.agent, s.copy, s.claim, s.stop)
	s.lock.Lock()
	defer s.lock.Unlock()
	s.forked = s.forked || err == nil
	return err
}

// age gives an agent that sleeps the disk of its first wake, also for a boot from the disk.
func (s *story) age(agent string) error {
	r, err := s.svc.View(context.Background(), agent)
	if err != nil || r == nil || r.WakeNumber < 2 || r.Owed > 0 {
		return err
	}
	for _, b := range s.boxes(agent) {
		if b.State == e2b.StatePaused {
			s.older[agent] = s.next(agent)
			for _, disk := range []string{"", ".disk"} {
				err = errors.Join(err, os.WriteFile(wakeFile(s.kit.root(b.ID)+disk), []byte("1"), 0o644))
			}
		}
	}
	return err
}

func (s *story) pick(n int) int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.rand.IntN(n)
}

func (s *story) tell(format string, args ...any) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.told = append(s.told, fmt.Sprintf(format, args...))
}

// ask makes one of the requests, of the agent or of its copy, and another one while it is refused.
func (s *story) ask(inside bool, where string) {
	var hat []request
	for _, r := range requests {
		if r.inside || !inside {
			hat = append(hat, slices.Repeat([]request{r}, r.often)...)
		}
	}
	for range 5 {
		r, agent, who := hat[s.pick(len(hat))], s.agent, "the agent"
		if s.pick(5) < 2 && s.there(s.copy) {
			agent, who = s.copy, "the copy"
		}
		err := r.do(s, agent)
		if err == nil {
			s.tell("%s%s: %s", where, who, r.name)
			return
		}
		s.tell("%s%s: %s, but %v", where, who, r.name, err)
	}
}

// there says whether there is such an agent.
func (s *story) there(agent string) bool {
	_, gone := s.deleted.Load(agent)
	s.lock.Lock()
	defer s.lock.Unlock()
	return !gone && (s.forked || agent == s.agent)
}

// troubles are what may happen at a call: what the cut test has that is over at once, and more.
var troubles = append(happenings[:4:4], []happening{
	{"the answer is lost", func(_ context.Context, _ *world, do func() error) error { return errors.Join(do(), errDown) }},
	{"it takes a minute", func(_ context.Context, w *world, do func() error) error {
		w.advance(time.Minute)
		return do()
	}},
}...)

// atCall lets a call be, or something happens at it: one of the troubles, an answer that its sandbox is not there, or
// another request before it or after it.
func (s *story) atCall(ctx context.Context, name string, do func() error) error {
	s.lock.Lock()
	strikes, n := s.rand.IntN(100) < s.often, s.rand.IntN(len(troubles)+5)
	asks := n > len(troubles) && !s.inside
	if strikes && asks {
		s.inside = true
	}
	s.lock.Unlock()
	method, _, provider := strings.Cut(name, " ")
	switch {
	case strikes && n < len(troubles):
		s.tell("  at %s: %s", name, troubles[n].name)
		return troubles[n].do(ctx, s.world, do)
	case strikes && n == len(troubles) && provider && method != http.MethodDelete:
		s.tell("  at %s: it is not found", name)
		return &sandbox.Answer{Status: http.StatusNotFound, Message: "not found"}
	case strikes && asks:
		var err error
		if n%2 == 0 {
			s.ask(true, "  before "+name+", ")
			err = do()
		} else if err = do(); err == nil {
			s.ask(true, "  after "+name+", ")
		}
		s.lock.Lock()
		s.inside = false
		s.lock.Unlock()
		return err
	}
	return do()
}

// goOn lets the process work and time go by, until it comes to rest or the rounds are over. An agent that is awake at rest
// must hear what it is sent.
func (s *story) goOn(rounds int) {
	for range rounds {
		s.svc.Tick(s.life)
		s.svc.Wait()
		if s.life.Err() != nil {
			s.tell("another process begins")
			s.restart()
			continue
		}
		at, waits, err := s.svc.Waits(context.Background())
		if err != nil {
			s.Fatal(err)
		}
		if !waits {
			for _, agent := range []string{s.agent, s.copy} {
				if look := s.state(agent); strings.Contains(look, "hears nothing") {
					s.wrong = append(s.wrong, "at rest: "+look)
				}
			}
			return
		}
		s.advance(max(0, at.Sub(s.clock.Now())))
	}
}

// settle ends the trouble. The runtime has the time to find out by itself what became of each sandbox.
func (s *story) settle() {
	s.lock.Lock()
	s.often = 0
	s.lock.Unlock()
	s.checks.set("", nil)
	s.do(nothing)
	if s.untold {
		s.do((*world).change)
	}
	s.advance(11 * time.Minute)
	s.do(nothing)
	s.tell("at rest: %s", s.states())
}

const anew = "recreated"

// order has for each event of an agent's log the states in which it may come, and the state after it.
var order = map[string]struct{ in, then string }{
	"woke":                 {"sleeping", lifecycle.Awake},
	"rolled_back":          {"sleeping awake recreated", lifecycle.Awake},
	"slept":                {"awake recreated", lifecycle.Sleeping},
	"rebooted daemon_hung": {"awake recreated", lifecycle.Awake},
	"rebooted cold_boot":   {"sleeping awake recreated", ""},
	"failed daemon_hung":   {"awake recreated", lifecycle.Sleeping},
	"failed refused":       {"sleeping lost recreated", ""},
	"lost":                 {"sleeping awake recreated", lifecycle.Lost},
	"recreated":            {"lost", anew},
}

// looks has how an agent may look at rest that is so by its log. The sandbox that a failed recreate made stays until the
// next one.
var looks = map[string][]string{
	lifecycle.Awake:    {"awake, running"},
	lifecycle.Sleeping: {"sleeping, paused", "sleeping, no sandbox", "none, no sandbox"},
	lifecycle.Lost:     {"lost, no sandbox"},
	triedAnew:          {"lost, running", "lost, running but not known", "lost, paused", "lost, paused but not known"},
}

const triedAnew = "lost, and a recreate failed"

// check says what is wrong with an agent at rest: what a client sees, what the provider has and what the log says must
// agree. An older snapshot is told by the start that finds it, and an agent with work is awake, or its log says why not.
func (s *story) check(agent string) string {
	look, events, _ := strings.Cut(s.state(agent), ": ")
	if _, gone := s.deleted.Load(agent); gone {
		if look != deleted {
			return "it was deleted"
		}
		return ""
	}
	state, older, failed := lifecycle.Sleeping, s.older[agent], 0
	for i, e := range strings.Split(events, ", ") {
		if e == "" {
			break
		}
		if kind, _, _ := strings.Cut(e, " "); kind == "woke" {
			e = kind
		}
		to, known := order[e]
		if !known || !slices.Contains(strings.Fields(to.in), state) {
			return fmt.Sprintf("%s, event %d, comes while it is %s", e, i+1, state)
		}
		if to.then != "" || state == anew && e == "failed refused" {
			state = cmp.Or(to.then, lifecycle.Sleeping)
		}
		if strings.HasPrefix(e, "failed") {
			failed = i + 1
		}
		switch {
		case older == 0 || i+1 < older:
		case e == "woke":
			return fmt.Sprintf("event %d does not say that the snapshot was an older one", i+1)
		case e == "rolled_back", e == "lost":
			older = 0
		}
	}
	if state == anew {
		state = lifecycle.Awake
	}
	tried := state == lifecycle.Lost && s.tried[agent] && slices.Contains(looks[triedAnew], look)
	if !tried && !slices.Contains(looks[state], look) {
		return "by its log it is " + state
	}
	if asked := s.asked[agent]; asked > failed && state == lifecycle.Sleeping {
		return fmt.Sprintf("it sleeps, and nothing came of the work that it got before event %d", asked)
	}
	return ""
}

// revive wakes an agent, or gives it another sandbox if its own is lost, and says what it looks like if it is not awake
// then.
func (s *story) revive(agent string) string {
	is := func(state string) bool { return strings.HasPrefix(s.state(agent), state) }
	if is("none") {
		return ""
	}
	if is(lifecycle.Sleeping) {
		s.do(func(w *world) error { return w.svc.Wake(w.life, agent, lifecycle.TriggerMessage, "") })
	}
	if event := ids.New("evt"); is(lifecycle.Lost) {
		s.do(func(w *world) error { return w.replace(agent, event) })
	}
	if look, _, _ := strings.Cut(s.state(agent), ": "); look == "awake, running" {
		return ""
	}
	return s.state(agent)
}

// TestRandomStories tells stories with trouble. When the trouble is over they must come to rest with nothing left of it,
// and each agent must go on well.
func TestRandomStories(t *testing.T) {
	seeds := []int{1190} // it was wrong once
	for seed := range 64 {
		seeds = append(seeds, seed)
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			s := &story{world: newWorld(t, newDatabase(t)), claim: ids.New("evt"), asked: map[string]int{}, older: map[string]int{}, tried: map[string]bool{},
				rand: rand.New(rand.NewPCG(uint64(seed), 7))}
			s.trouble, s.often = s.atCall, []int{1, 5, 10, 20}[s.pick(4)]
			if s.pick(3) == 0 {
				s.kit.e2b.SetCap(time.Hour)
			}
			both := []string{s.agent, s.copy}
			for range 4 + s.pick(16) {
				if !s.there(s.agent) && !s.there(s.copy) && s.pick(2) == 0 {
					break
				}
				s.ask(false, "")
				if s.life.Err() != nil {
					s.restart()
				}
				s.goOn(s.pick(8))
				if s.pick(2) == 0 {
					d := []time.Duration{time.Second, 20 * time.Second, 2 * time.Minute, 11 * time.Minute, 31 * time.Minute, 2 * time.Hour}[s.pick(6)]
					s.tell("%s go by", d)
					s.advance(d)
				}
				for _, agent := range both {
					if n := len(s.boxes(agent)); n > 1 {
						s.wrong = append(s.wrong, fmt.Sprintf("%d sandboxes at once", n))
					}
				}
			}
			s.settle()
			for _, agent := range both {
				if wrong := s.check(agent); wrong != "" {
					s.wrong = append(s.wrong, wrong+": "+s.state(agent))
				}
				if got := s.revive(agent); got != "" {
					s.wrong = append(s.wrong, "after a message, or a recreate: "+got)
				}
			}
			s.wrong = append(s.wrong, s.world.goOn()...)
			s.close()
			t.Log("the story:\n" + strings.Join(s.told, "\n"))
			if s.wrong != nil {
				t.Error("what is wrong:\n" + strings.Join(s.wrong, "\n"))
			}
		})
	}
}
