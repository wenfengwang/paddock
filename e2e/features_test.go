// SPDX-License-Identifier: AGPL-3.0-only

//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.paddockai.dev/paddock"
)

func featureDoc(name, harness, model string) string {
	return fmt.Sprintf("name: %s\ndescription: paddock's end-to-end feature test\nharness: %s\ninstructions: AGENTS.md\nconfig:\n  %s\n  permission_mode: bypass\n", name, harness, modelConfig(harness, model))
}

func featureAgent(t *testing.T, s *stack, h harness) (*agentLog, string) {
	name := "feat-" + h.name + "-" + strings.ReplaceAll(run, "-", "")
	ref := createTemplate(t, s, name, featureDoc(name, h.name, h.modelFor()), map[string]string{"AGENTS.md": instructions})
	l := createAgent(t, s, "feat-"+h.name, &ref)
	r := l.send(sessionTarget{ExternalID: paddock.Ptr("main")}, "Reply with only the word: ready.")
	turn := l.turnOf(r.MessageID, 0)
	l.completed(turn)
	checkLocalUsage(t, l, h)
	t.Logf("%s: first turn completed: %q", h.name, truncate(l.reply(turn), 80))
	return l, r.SessionID
}

func lastSeq(l *agentLog) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 {
		return 0
	}
	return l.events[len(l.events)-1].Seq
}

func sessionLive(ctx context.Context, s *paddock.SessionHandle) (*paddock.SessionLive, error) {
	snap, err := s.View(ctx, paddock.ViewOptions{Turns: 1})
	if err != nil {
		return nil, err
	}
	return snap.Live, nil
}

func liveFacts(t testing.TB, l *agentLog, session string, ok func(*paddock.LiveFacts) bool) *paddock.LiveFacts {
	t.Helper()
	var last *paddock.LiveFacts
	for i := 0; i < 30; i++ {
		live, err := sessionLive(ctxFor(t, callTimeout), l.c.Session(session))
		if err == nil && live != nil {
			last = &live.Facts
			if ok(last) {
				return last
			}
		}
		time.Sleep(2 * time.Second)
	}
	if last == nil {
		t.Fatalf("session %s: no live facts", session)
	}
	return last
}

// applied says whether a setting was not as the config has it, and why the harness refused it.
func applied(l *agentLog, e paddock.Event, field string) (refused *string, changed bool) {
	d := decode[paddock.SessionConfigAppliedData](l, e)
	if why, ok := d.Refused[field]; ok {
		return &why, true
	}
	_, changed = d.Had[field]
	return nil, changed
}

func strOr(p any) string {
	switch v := p.(type) {
	case *paddock.LiveFactsEffort:
		if v == nil {
			return "<nil>"
		}
		return string(*v)
	case *paddock.LiveFactsSpeed:
		if v == nil {
			return "<nil>"
		}
		return string(*v)
	}
	return fmt.Sprint(p)
}

func checkLowEffort(l *agentLog, session, harness, model, wantError string) {
	t := l.t
	after := lastSeq(l)
	if _, err := l.c.Session(session).Config.Update(ctxFor(t, callTimeout), paddock.ConfigPatch{Effort: paddock.Set(paddock.ConfigPatchEffortLow)}); err != nil {
		t.Fatalf("effort: UpdateConfig: %v", err)
	}
	l.wait("config.updated effort", after, callTimeout, is(paddock.EventTypeSessionConfigUpdated, session))
	ap := l.wait("config.applied effort", after, turnTimeout, is(paddock.EventTypeSessionConfigApplied, session))
	refused, changed := applied(l, ap, "effort")
	if !changed {
		t.Fatalf("effort: config.applied has no effort change: %s", ap.Data)
	}
	if (refused == nil) != (wantError == "") || (refused != nil && *refused != wantError) {
		t.Fatalf("effort: low on %s: %s, want %q", model, deref(refused), wantError)
	}
	inForce := func(f *paddock.LiveFacts) bool {
		if wantError != "" {
			return f.Effort == nil
		}
		return f.Effort != nil && *f.Effort == "low"
	}
	lf := liveFacts(t, l, session, inForce)
	if !inForce(lf) || deref(lf.Model) != model {
		t.Fatalf("effort: low on %s: live effort %s, model %s", model, strOr(lf.Effort), deref(lf.Model))
	}
	t.Logf("%s: effort low on %s: error %s, live effort %s", harness, model, deref(refused), strOr(lf.Effort))
}

func TestFeatures(t *testing.T) {
	s := setup(t)
	if os.Getenv("PADDOCK_E2E_LOCAL_MODEL") != "" {
		const model = "paddock-unknown"
		for harness, want := range map[string]string{
			"claude-code": "claudeadapter: model " + model + " does not offer effort low: unsupported reasoning effort",
			"pi":          "piadapter: the model does not offer thinking level low (it offers [off]): unsupported reasoning effort",
		} {
			if only := os.Getenv("PADDOCK_E2E_HARNESS"); only != "" && only != harness {
				continue
			}
			t.Run("unknown-effort/"+harness, func(t *testing.T) {
				l := createAgent(t, s, "unknown-"+harness, nil)
				res, err := l.c.Agent(l.id).Sessions.Create(ctxFor(t, callTimeout), paddock.CreateSessionRequest{
					Harness: &harness, Config: &paddock.LayerConfigInput{Model: paddock.Ptr(model)},
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := l.c.Session(res.Session.ID).Compact(ctxFor(t, callTimeout), paddock.ControlRequest{}); err != nil {
					t.Fatal(err)
				}
				l.wait("adapter open", 0, callTimeout, is(paddock.EventTypeSessionConfigApplied, res.Session.ID))
				checkLowEffort(l, res.Session.ID, harness, model, want)
			})
		}
	}
	for _, h := range harnesses {
		if !h.selected() {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			l, session := featureAgent(t, s, h)

			checkLowEffort(l, session, h.name, h.modelFor(), "")

			after := lastSeq(l)
			if _, err := l.c.Session(session).Config.Update(ctxFor(t, callTimeout), paddock.ConfigPatch{Speed: paddock.Set(paddock.ConfigPatchSpeedFast)}); err != nil {
				t.Fatalf("speed: UpdateConfig: %v", err)
			}
			l.wait("config.updated speed", after, callTimeout, is(paddock.EventTypeSessionConfigUpdated, session))
			ap := l.wait("config.applied speed", after, turnTimeout, is(paddock.EventTypeSessionConfigApplied, session))
			refused, changed := applied(l, ap, "speed")
			if !changed {
				t.Fatalf("speed: config.applied has no speed change: %s", ap.Data)
			}
			lf := liveFacts(t, l, session, func(f *paddock.LiveFacts) bool {
				return (refused == nil) == (f.Speed != nil && *f.Speed == "fast")
			})
			if h.name == "native" && (refused == nil || lf.Speed == nil || *lf.Speed != "standard") {
				t.Fatalf("native must refuse fast and keep standard speed: error %s, live speed %s", deref(refused), strOr(lf.Speed))
			}
			if refused == nil {
				if lf.Speed == nil || *lf.Speed != "fast" {
					t.Fatalf("speed: fast applied but live speed is %s", strOr(lf.Speed))
				}
				t.Logf("%s: speed fast applied; live speed %s", h.name, strOr(lf.Speed))
			} else {
				if lf.Speed != nil && *lf.Speed == "fast" {
					t.Fatalf("speed: fast refused (%s) but live speed is fast", *refused)
				}
				t.Logf("%s: speed fast refused as expected for this model: %s; live speed %s", h.name, *refused, strOr(lf.Speed))
			}
			r := l.send(sessionTarget{ID: &session}, "Reply with only the word: second.")
			turn := l.turnOf(r.MessageID, 0)
			l.completed(turn)

			if h.name == "pi" {
				for i := 1; i <= 3; i++ {
					r := l.send(sessionTarget{ID: &session}, fmt.Sprintf("Run exactly this shell command, with no pipe added: `seq -f 'fill %d line %%g of the paddock compaction test' 1 1000`. Then reply with only the last line of its output.", i))
					ft := l.turnOf(r.MessageID, 0)
					l.completed(ft)
					if reply := l.reply(ft); !strings.Contains(reply, fmt.Sprintf("fill %d line 1000 of the paddock compaction test", i)) {
						t.Fatalf("fill %d: reply %q, want the last line of the command's output", i, truncate(reply, 300))
					}
				}
			}
			before := liveFacts(t, l, session, func(f *paddock.LiveFacts) bool { return f.Context != nil })
			if h.name == "pi" && (before.Context == nil || before.Context.UsedTokens == nil || *before.Context.UsedTokens <= 20000) {
				var used any
				if before.Context != nil && before.Context.UsedTokens != nil {
					used = *before.Context.UsedTokens
				}
				t.Fatalf("fill: live context used %v, want above Pi's 20000-token keep window", used)
			}
			cr, err := l.c.Session(session).Compact(ctxFor(t, callTimeout), paddock.ControlRequest{})
			if err != nil {
				t.Fatalf("compact: %v", err)
			}
			ct := l.turnOf(cr.MessageID, 0)
			ce := l.wait("session.context.compacted", 0, turnTimeout, func(e paddock.Event) bool {
				return inTurn(paddock.EventTypeSessionContextCompacted, ct)(e) || inTurn(paddock.EventTypeSessionTurnEnded, ct)(e)
			})
			if ce.Type == paddock.EventTypeSessionTurnEnded {
				d := decode[paddock.SessionTurnEndedData](l, ce)
				t.Fatalf("compact: turn %s ended %s (reason %s, error %s) without session.context.compacted", ct, d.Outcome, deref(d.Reason), said(d.Error))
			}
			cd := decode[paddock.SessionContextCompactedData](l, ce)
			if cd.Trigger != "manual" {
				t.Fatalf("compact: trigger %q, want manual", cd.Trigger)
			}
			l.completed(ct)
			i64 := func(p *int64) string {
				if p == nil {
					return "null"
				}
				return fmt.Sprint(*p)
			}
			var usedBefore *int64
			if before.Context != nil {
				usedBefore = before.Context.UsedTokens
			}
			after2 := liveFacts(t, l, session, func(f *paddock.LiveFacts) bool { return f.Context != nil })
			var usedAfter *int64
			if after2.Context != nil {
				usedAfter = after2.Context.UsedTokens
			}
			t.Logf("%s: compacted (manual) tokensBefore=%s tokensAfter=%s; live context used %s -> %s", h.name,
				i64(cd.TokensBefore), i64(cd.TokensAfter), i64(usedBefore), i64(usedAfter))
			wantBefore, wantAfter := map[string]bool{"claude-code": true, "pi": true, "native": true}[h.name], h.name == "claude-code"
			if (cd.TokensBefore != nil) != wantBefore || (cd.TokensAfter != nil) != wantAfter {
				t.Errorf("compact: tokensBefore=%s tokensAfter=%s; %s reports before %v, after %v", i64(cd.TokensBefore), i64(cd.TokensAfter), h.name, wantBefore, wantAfter)
			}

			r = l.send(sessionTarget{ID: &session}, "Reply with only the word: third.")
			turn = l.turnOf(r.MessageID, 0)
			l.completed(turn)
			t.Logf("%s: turn after compact completed: %q", h.name, truncate(l.reply(turn), 80))
		})
	}
}

func TestStopChild(t *testing.T) {
	s := setup(t)
	var h harness
	for _, candidate := range harnesses {
		if (candidate.name == "claude-code" || candidate.name == "native") && candidate.selected() {
			h = candidate
			break
		}
	}
	if h.name == "" {
		t.Skip("the child thread and task tests run on claude-code or native")
	}
	l, session := featureAgent(t, s, h)

	t.Run("thread", func(t *testing.T) {
		after := lastSeq(l)
		prompt := "Use the Agent tool exactly once, with subagent_type general-purpose and run_in_background set to true, and give it this prompt: \"Run the Bash command `sleep 240` in the foreground, then reply done.\" Do not wait for it. Then reply with exactly the word ok."
		if h.name == "native" {
			prompt = `Call Agent exactly once with {"prompt":"Run Bash with command 'sleep 240' and timeout 300000 in the foreground, then reply done.","run_in_background":true}. Do not wait for it. Then reply with exactly the word ok.`
		}
		r := l.send(sessionTarget{ID: &session}, prompt)
		main := l.turnOf(r.MessageID, after)
		ts := l.wait("background session.thread.started", after, turnTimeout, func(e paddock.Event) bool {
			if e.Type != paddock.EventTypeSessionThreadStarted || e.ThreadID == nil {
				return false
			}
			d := decode[paddock.SessionThreadStartedData](l, e)
			return d.Background != nil && *d.Background
		})
		child := *ts.ThreadID
		ct := l.wait("child turn started", after, turnTimeout, func(e paddock.Event) bool {
			return e.Type == paddock.EventTypeSessionTurnStarted && e.ThreadID != nil && *e.ThreadID == child
		})
		childTurn := deref(ct.TurnID)
		l.wait("child tool call", after, turnTimeout, func(e paddock.Event) bool {
			return e.ThreadID != nil && *e.ThreadID == child && e.TurnID != nil && *e.TurnID == childTurn &&
				e.Type == paddock.EventTypeMessageCreated && strings.Contains(string(e.Data), "assistant.tool_call")
		})
		stopAt := lastSeq(l)
		if _, err := l.c.Session(session).Stop(ctxFor(t, callTimeout), paddock.StopRequest{Target: &paddock.StopTarget{ThreadID: &child}}); err != nil {
			t.Fatalf("stop the thread: %v", err)
		}
		te := l.wait("child turn ended", stopAt, turnTimeout, inTurn(paddock.EventTypeSessionTurnEnded, childTurn))
		if d := decode[paddock.SessionTurnEndedData](l, te); d.Outcome != "stopped" {
			t.Fatalf("child turn outcome %q, want stopped", d.Outcome)
		}
		the := l.wait("session.thread.ended", stopAt, turnTimeout, func(e paddock.Event) bool {
			return e.Type == paddock.EventTypeSessionThreadEnded && e.ThreadID != nil && *e.ThreadID == child
		})
		if d := decode[paddock.SessionThreadEndedData](l, the); d.Outcome != "stopped" {
			t.Fatalf("thread outcome %q, want stopped", d.Outcome)
		}
		_, md := l.ended(main, turnTimeout)
		t.Logf("child thread stopped (turn and thread outcome stopped); main turn %s", md.Outcome)
		if _, err := l.c.Session(session).Stop(ctxFor(t, callTimeout), paddock.StopRequest{Target: &paddock.StopTarget{ThreadID: paddock.Ptr("main")}}); err == nil {
			t.Fatal("a stop that targets main succeeded, want invalid_request")
		} else {
			wantCode(t, "a stop that targets main", err, paddock.ErrorCodeInvalidRequest)
		}
	})

	t.Run("task", func(t *testing.T) {
		after := lastSeq(l)
		prompt := "Run the Bash command `sleep 300` with run_in_background set to true. Do not wait for it. Then reply with exactly the word started."
		if h.name == "native" {
			prompt = `Call Bash with {"command":"sleep 300","run_in_background":true,"timeout":360000}. Do not wait for it. Then reply with exactly the word started.`
		}
		r := l.send(sessionTarget{ID: &session}, prompt)
		main := l.turnOf(r.MessageID, after)
		ts := l.wait("session.task.started", after, turnTimeout, is(paddock.EventTypeSessionTaskStarted, session))
		task := decode[paddock.SessionTaskStartedData](l, ts)
		l.completed(main)
		if task.Kind != "shell" || !strings.Contains(deref(task.Command), "sleep 300") {
			t.Fatalf("task %s: kind %s command %q, want a shell running sleep 300", task.TaskID, task.Kind, deref(task.Command))
		}
		stopAt := lastSeq(l)
		if _, err := l.c.Session(session).Stop(ctxFor(t, callTimeout), paddock.StopRequest{Target: &paddock.StopTarget{TaskID: &task.TaskID}}); err != nil {
			t.Fatalf("stop the task: %v", err)
		}
		te := l.wait("session.task.ended", stopAt, turnTimeout, func(e paddock.Event) bool {
			if e.Type != paddock.EventTypeSessionTaskEnded {
				return false
			}
			return decode[paddock.SessionTaskEndedData](l, e).TaskID == task.TaskID
		})
		if d := decode[paddock.SessionTaskEndedData](l, te); d.Outcome != "stopped" {
			t.Fatalf("task outcome %q, want stopped", d.Outcome)
		}
		t.Logf("task %s (%s) stopped", task.TaskID, deref(task.Command))
	})
}
