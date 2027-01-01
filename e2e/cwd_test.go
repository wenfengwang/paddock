// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"strings"
	"testing"

	"go.paddockai.dev/paddock"
)

// A session whose cwd does not exist ends its turn failed at once, with the
// directory named in the turn's error in the view, and starts no harness, so no
// model is called.
func TestMissingCwd(t *testing.T) {
	s := setup(t)
	t.Parallel()
	l := createAgent(t, s, "missing-cwd", nil)
	cwd := "e2e-missing-" + run
	r := l.send(sessionTarget{Harness: paddock.Ptr("claude-code"), Cwd: &cwd}, "Reply with only the word: pong.")
	turn := l.turnOf(r.MessageID, 0)
	if _, d := l.ended(turn, turnTimeout); d.Outcome != paddock.SessionTurnEndedDataOutcomeFailed || deref(d.Reason) != "harness_failed" {
		l.fatalf("turn ended %s (reason %s)", d.Outcome, deref(d.Reason))
	}
	view, err := l.c.Session(r.SessionID).View(ctxFor(t, callTimeout), paddock.ViewOptions{Turns: 1})
	if err != nil || len(view.Turns) != 1 || view.Turns[0].ID != turn {
		l.fatalf("view %+v: %v", view, err)
	}
	want := "the session's working directory /home/user/workspace/" + cwd + " does not exist"
	if e := view.Turns[0].Error; e == nil || e.Type != "harness_failed" || e.Message != want {
		l.fatalf("turn error %+v, want harness_failed %q", e, want)
	}
	if n := len(l.all(func(e paddock.Event) bool { return strings.HasPrefix(string(e.Type), "session.harness.") })); n != 0 {
		l.fatalf("%d harness events", n)
	}
}
