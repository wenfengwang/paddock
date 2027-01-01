// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	"github.com/wenfengwang/paddock/internal/sandboxlayout"
)

type stopRound struct {
	question string
	command  bool
	once     sync.Once
	working  chan struct{}
	stopped  chan struct{}
}

type stopEnv struct {
	*runEnv
	stub   *fakeModel
	cancel bool
	mu     sync.Mutex
	round  *stopRound
	read   []string
	gone   []string
}

func newStopEnv(t *testing.T, h harnesses.Harness, cancel bool) *stopEnv {
	t.Helper()
	e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": realYAML(h, realModels[h], ""), "AGENTS.md": "Be brief.\n"})
	s := &stopEnv{runEnv: e, stub: stub, cancel: cancel}
	s.begin("", false)
	stub.script(func(m modelCall) modelAnswer {
		s.mu.Lock()
		r := s.round
		s.mu.Unlock()
		return r.answer(m)
	})
	e.boot(linkv1.Start_START_FIRST_BOOT, "")
	return s
}

func (s *stopEnv) begin(question string, command bool) *stopRound {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.round = &stopRound{question: question, command: command, working: make(chan struct{}), stopped: make(chan struct{})}
	return s.round
}

func (r *stopRound) answer(m modelCall) modelAnswer {
	if name, _ := m.shell(""); name == "" || !strings.Contains(m.body, r.question) {
		return modelAnswer{text: "ok"}
	}
	first := false
	r.once.Do(func() { first = true; close(r.working) })
	if first && r.command {
		return modelAnswer{command: "sleep 30"}
	}
	select {
	case <-r.stopped:
	case <-time.After(time.Minute):
	}
	return modelAnswer{text: "ok"}
}

func (s *stopEnv) orders(sid string, n, waiting int, attachments ...*corev1.Attachment) map[string]string {
	orders := map[string]string{}
	for i := range waiting {
		text := fmt.Sprintf("Order %d.%d.", n, i)
		orders[s.gw.UserText(sid, text, attachments...)] = text
	}
	return orders
}

func (s *stopEnv) noise() *corev1.Attachment {
	s.t.Helper()
	img := image.NewGray(image.Rect(0, 0, 1400, 1400))
	rand.NewChaCha8([32]byte{}).Read(img.Pix)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.paths.Workspace(), "noise.png"), b.Bytes(), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return &corev1.Attachment{Name: "noise.png", Path: sandboxlayout.Workspace + "/noise.png", MediaType: "image/png", Size: int64(b.Len()), Sha256: digest(b.Bytes())}
}

func (s *stopEnv) stop(sid string, from, n int, r *stopRound, orders map[string]string) (taken int) {
	s.t.Helper()
	log := func() []string { return s.gw.SessionLog(sid)[from:] }
	ended := func() []int {
		var at []int
		for i, l := range log() {
			if strings.HasPrefix(l, "session.turn.ended") {
				at = append(at, i)
			}
		}
		return at
	}
	wait := func(turns int) {
		s.t.Helper()
		for end := time.Now().Add(time.Minute); len(ended()) < turns; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				s.t.Fatalf("round %d: %d turns ended, want %d; log:\n%s", n, len(ended()), turns, strings.Join(log(), "\n"))
			}
		}
	}
	s.gw.UserStopTarget(sid, &corev1.StopContent{CancelQueued: s.cancel})
	wait(1)
	close(r.stopped)

	want := []string{"session.turn.started main origin=user", "session.turn.ended main stopped"}
	for _, l := range log()[:ended()[0]] {
		if orders[strings.TrimPrefix(l, "message.accepted main ")] != "" {
			taken++
		}
	}
	if !s.cancel && taken < len(orders) {
		want = append(want, "session.turn.started main origin=user", "session.turn.ended main completed")
		wait(2)
	}
	time.Sleep(300 * time.Millisecond)

	var turns []string
	fate := map[string][]string{}
	for _, l := range log() {
		if strings.HasPrefix(l, "session.turn.") {
			turns = append(turns, strings.TrimSuffix(l, " summary=null"))
		}
		for id, text := range orders {
			if l == "message.accepted main "+id || l == "message.cancelled "+id+" stopped" {
				fate[text] = append(fate[text], strings.Fields(l)[0])
			}
		}
	}
	if !slices.Equal(turns, want) {
		s.t.Fatalf("round %d: the turns are %q, want %q; log:\n%s", n, turns, want, strings.Join(log(), "\n"))
	}
	for _, text := range orders {
		switch f := fate[text]; {
		case slices.Equal(f, []string{"message.accepted"}):
			s.read = append(s.read, text)
		case slices.Equal(f, []string{"message.cancelled"}):
			s.gone = append(s.gone, text)
		default:
			s.t.Errorf("round %d: the log says %q of %q", n, f, text)
		}
	}
	return taken
}

func (s *stopEnv) conversation(sid string) {
	s.t.Helper()
	close(s.begin("What have I asked for?", false).stopped)
	s.ask(sid, "What have I asked for?")
	calls := s.stub.seen()
	for _, text := range s.read {
		if n := strings.Count(calls[len(calls)-1].body, text); n != 1 {
			s.t.Errorf("the model reads %q %d times, want once", text, n)
		}
	}
	for _, text := range s.gone {
		if slices.ContainsFunc(calls, func(m modelCall) bool { return strings.Contains(m.body, text) }) {
			s.t.Errorf("the model was asked with %q, which the stop cancelled", text)
		}
	}
}

func TestAStopTakesBackWhatWaitsRealCLI(t *testing.T) {
	for _, h := range slices.Sorted(maps.Keys(realModels)) {
		for _, c := range []struct {
			name    string
			waiting int
			image   bool
		}{{"1 waiting", 1, false}, {"3 waiting", 3, false}, {"1 waiting with an image", 1, true}} {
			for _, cancel := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/cancelQueued=%v", h, c.name, cancel), func(t *testing.T) {
					s := newStopEnv(t, h, cancel)
					var attachments []*corev1.Attachment
					if c.image {
						attachments = append(attachments, s.noise())
					}
					s.gw.OpenHarnessSession("ses_1", string(h), "")
					for n := range 12 {
						r := s.begin(fmt.Sprintf("Question %d.", n), c.image || n%2 == 0)
						from := len(s.gw.SessionLog("ses_1"))
						s.gw.UserText("ses_1", r.question)
						<-r.working
						if r.command {
							time.Sleep(300 * time.Millisecond)
						}
						orders := s.orders("ses_1", n, c.waiting, attachments...)
						time.Sleep(time.Duration(n) * 5 * time.Millisecond)
						if taken := s.stop("ses_1", from, n, r, orders); taken > 0 && r.command && h != harnesses.Native {
							t.Errorf("round %d: the turn that was stopped during its command took %d messages", n, taken)
						}
					}
					s.conversation("ses_1")
				})
			}
		}
	}
}

func TestAStopTakesBackWhatWaitsBehindACommandRealCLI(t *testing.T) {
	for _, waiting := range []int{1, 3} {
		for _, cancel := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d waiting/cancelQueued=%v", waiting, cancel), func(t *testing.T) {
				s := newStopEnv(t, harnesses.ClaudeCode, cancel)
				commands := filepath.Join(s.paths.UserHome(), "workspace", ".claude", "commands")
				if err := os.MkdirAll(commands, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(commands, "wait.md"), []byte("Wait for the build.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				for n := range 12 {
					sid := fmt.Sprintf("ses_%d", n)
					r := s.begin("Wait for the build.", true)
					s.gw.OpenHarnessSession(sid, string(harnesses.ClaudeCode), "")
					s.gw.UserText(sid, "/wait")
					orders := s.orders(sid, n, waiting)
					<-r.working
					time.Sleep(300*time.Millisecond + time.Duration(n)*5*time.Millisecond)
					s.stop(sid, 0, n, r, orders)
					s.conversation(sid)
					s.read = nil
				}
			})
		}
	}
}
