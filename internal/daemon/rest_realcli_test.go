// SPDX-License-Identifier: AGPL-3.0-only

package daemon

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wenfengwang/paddock/internal/daemon/clock"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
)

// TestTheProcessOfAnIdleConversationEndsRealCLI: nothing is left of it, and the next one knows what was said.
func TestTheProcessOfAnIdleConversationEndsRealCLI(t *testing.T) {
	for _, h := range slices.Sorted(maps.Keys(realModels)) {
		t.Run(string(h), func(t *testing.T) {
			e, stub := newRealRunEnv(t, map[string]string{"paddock.yaml": "config: {}\n"})
			stub.script(func(modelCall) modelAnswer { return modelAnswer{text: "I keep the word."} })
			now, minutes := clock.NewFake(t0), 0
			e.clock = now
			e.boot(linkv1.Start_START_FIRST_BOOT, "")
			e.realSession("ses_1", h, "bypass")
			if end := e.ask("ses_1", "The word is plum."); !strings.Contains(end, " completed") {
				t.Fatalf("the first turn ended %q", end)
			}
			for end := time.Now().Add(time.Minute); len(processesOf(e.paths.Root)) > 0; minutes++ {
				if time.Now().After(end) {
					t.Fatalf("after %d minutes there are still %v", minutes, processesOf(e.paths.Root))
				}
				now.Advance(time.Minute)
				time.Sleep(20 * time.Millisecond)
			}
			if minutes < 30 {
				t.Errorf("the process ended after %d minutes, want half an hour", minutes)
			}
			if end := e.ask("ses_1", "What is the word?"); !strings.Contains(end, " completed") {
				t.Fatalf("the second turn ended %q", end)
			}
			for _, said := range []string{"The word is plum.", "I keep the word."} {
				if n := strings.Count(stub.asked("What is the word?"), said); n != 1 {
					t.Errorf("the next process has %q %d times, want once", said, n)
				}
			}
			for _, told := range []string{"session.thread.started", "session.config.applied"} {
				if n := len(e.logged(told)); n != 1 {
					t.Errorf("the log has %s %d times, want once", told, n)
				}
			}
			if n := len(e.logged("session.harness.changed")); n > 1 {
				t.Errorf("the log has session.harness.changed %d times, though nothing changed", n)
			}
		})
	}
}
