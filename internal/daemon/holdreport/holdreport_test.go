// SPDX-License-Identifier: AGPL-3.0-only

package holdreport

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
)

type sink struct {
	mu    sync.Mutex
	state map[string]Report
	ages  []time.Duration
	gone  int
	said  Answer
}

func (s *sink) Hold(source string, r Report) Answer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.TouchAge != nil {
		s.ages = append(s.ages, *r.TouchAge)
	}
	r.TouchAge = nil
	s.state[source] = r
	return s.said
}

func (s *sink) say(a Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.said = a
}

func (s *sink) touches() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.ages...)
}

func (s *sink) Release(source string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state, source)
	s.gone++
}

func (s *sink) total() (execs, ptys, sources int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state {
		execs += r.Execs
		ptys += r.PTYs
	}
	return execs, ptys, len(s.state)
}

func serve(t *testing.T, path string, s *sink) context.CancelFunc {
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Serve(ctx, ln, s); close(done) }()
	return func() { cancel(); <-done }
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReportsReachTheDaemonAndSurviveItsRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.sock")
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	c := NewClient(path, clk)
	if _, err := c.Report(1, 0, true); err == nil {
		t.Fatal("a report with no daemon succeeded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	s1 := &sink{state: map[string]Report{}}
	stop := serve(t, path, s1)
	waitFor(t, func() bool { clk.Advance(time.Second); e, _, n := s1.total(); return n == 1 && e == 1 })
	if _, err := c.Report(2, 1, true); err != nil {
		t.Fatal(err)
	}
	if e, p, _ := s1.total(); e != 2 || p != 1 || len(s1.touches()) != 2 || s1.touches()[1] != 0 {
		t.Fatalf("execs %d, ptys %d, touches %v", e, p, s1.touches())
	}
	touched := clk.Now()
	clk.Advance(2 * time.Minute)
	stop()
	if _, _, n := s1.total(); n != 0 {
		t.Fatal("a closed connection kept its hold")
	}

	s2 := &sink{state: map[string]Report{}}
	stop = serve(t, path, s2)
	defer stop()
	waitFor(t, func() bool { clk.Advance(time.Second); e, p, _ := s2.total(); return e == 2 && p == 1 })
	if got := s2.touches(); len(got) != 1 || got[0] < 2*time.Minute || got[0] > clk.Now().Sub(touched) {
		t.Fatalf("the resent state gave touch ages %v, want the latest touch's", got)
	}
	if _, err := c.Report(0, 0, false); err != nil {
		t.Fatal(err)
	}
	if e, p, _ := s2.total(); e != 0 || p != 0 {
		t.Fatalf("execs %d, ptys %d", e, p)
	}
}

func TestTheLastAnswerCountsWhileTheDaemonIsAway(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.sock")
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	c := NewClient(path, clk)
	if a, err := c.Report(1, 0, false); err == nil || a.Env != nil {
		t.Fatalf("before any daemon: %v, %v", a, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	s := &sink{state: map[string]Report{}}
	stop := serve(t, path, s)
	waitFor(t, func() bool { clk.Advance(time.Second); _, _, n := s.total(); return n == 1 })
	said := []Answer{{Env: map[string]string{}}, {Error: "not permitted"}, {Env: map[string]string{"A": "1", "B": "2"}}}
	for n := range 600 { // whatever its length, an answer leaves nothing in the connection that looks like its end
		said = append(said, Answer{Env: map[string]string{"B": strings.Repeat("x", n)}})
	}
	for _, a := range said {
		s.say(a)
		if got, err := c.Report(1, 0, false); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("the daemon said %v, the client %v, %v", a, got, err)
		}
		c.connect()
	}
	if s.gone > 0 {
		t.Fatalf("the client has left a daemon that answers %d times", s.gone)
	}
	stop()
	if got, err := c.Report(1, 0, false); err == nil || !reflect.DeepEqual(got, said[len(said)-1]) {
		t.Fatalf("while the daemon is away: %v, %v", got, err)
	}
}

func TestADaemonThatDoesNotAnswerHoldsNobodyUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewClient(path, clock.Real())
	go c.Run(ctx)
	for range 2 {
		told := make(chan error, 8)
		for range cap(told) {
			go func() {
				_, err := c.Report(1, 0, true)
				told <- err
			}()
		}
		limit, waited := time.After(time.Minute), 0
		for range cap(told) {
			select {
			case err := <-told:
				if err == nil {
					t.Fatal("the daemon knows a report that it did not read")
				}
				if errors.Is(err, os.ErrDeadlineExceeded) {
					waited++
				}
			case <-limit:
				t.Fatal("a report waits for a daemon that does not answer")
			}
		}
		if waited > 1 {
			t.Fatalf("%d reports waited in vain, each for itself", waited)
		}
	}

	s := &sink{state: map[string]Report{}}
	go Serve(ctx, ln, s)
	waitFor(t, func() bool { e, _, _ := s.total(); return e == 1 })
}
