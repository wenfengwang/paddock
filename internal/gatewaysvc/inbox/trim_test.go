// SPDX-License-Identifier: AGPL-3.0-only

package inbox_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func (e *env) trim() {
	e.t.Helper()
	if err := e.svc.Trim(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// past stores events as they are left after their runs, from one number to another.
func (e *env) past(name, status string, from, to, size int) {
	e.t.Helper()
	e.exec(`INSERT INTO gw_inbox_events (agent_id, name, number, kind, question, status, received_at, size, run, ended_at, changed)
SELECT $1, $2, n, 'request', false, $3, $4, $5, 1, $4, nextval('gw_inbox_changes') FROM generate_series($6::bigint, $7) n`, e.agent, name, status, e.clock.Now(), size, from, to)
	e.exec(`UPDATE gw_inbox_entries SET last_number = greatest(last_number, $3) WHERE agent_id = $1 AND name = $2`, e.agent, name, to)
}

// counted are the numbers of an entry's events by status, each as first-last xcount.
func (e *env) counted(name string) string {
	e.t.Helper()
	return e.row(`SELECT coalesce(string_agg(status || ' ' || low || '-' || high || ' x' || n, ', ' ORDER BY status), '') FROM (
  SELECT status, min(number) AS low, max(number) AS high, count(*) AS n FROM gw_inbox_events WHERE agent_id = $1 AND name = $2 GROUP BY status) c`, e.agent, name)
}

func (e *env) dropped(seq int64) []string {
	e.t.Helper()
	var out []string
	for _, ev := range ofType(e.since(seq), "agent.inbox.dropped") {
		d := ev.GetData().GetAgentInboxDropped()
		out = append(out, fmt.Sprintf("%s %d %s", d.GetName(), d.GetCount(), d.GetReason()))
	}
	return out
}

func TestAFailedEventWaitsThirtyDaysForAFix(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	d := e.failing("github")
	e.clock.add(24 * time.Hour)
	e.post("github", "2")
	d.finish(d.run(), fails(typeError))
	head := e.head()
	e.clock.add(29*24*time.Hour - time.Second)
	e.trim()
	if evs := e.since(head); len(evs) != 0 || e.states("github") != "1 failed, 2 failed" {
		t.Fatalf("within 30 days %v was written and the events are %q", types(evs), e.states("github"))
	}
	e.clock.add(time.Second)
	e.trim()
	e.trim()
	if got := e.dropped(head); !slices.Equal(got, []string{"github 1 expired"}) || e.states("github") != "1 dropped, 2 failed" {
		t.Fatalf("after 30 days %q was dropped and the events are %q", got, e.states("github"))
	}
	if got := e.row(`SELECT count(*) || '' FROM gw_inbox_events WHERE request IS NOT NULL OR body IS NOT NULL`); got != "1" {
		t.Errorf("%s requests are kept", got)
	}
}

func TestOfTheFailedEventsTheOldestGo(t *testing.T) {
	const mib = 1 << 20
	e := newAgent(t)
	e.commit(e.change(webhook("many", "d1"), webhook("large", "d1"), webhook("few", "d1")))
	e.past("many", "failed", 1, 1003, 1)
	e.past("large", "failed", 1, 41, 5*mib)
	e.past("few", "failed", 1, 1000, mib/10)
	head := e.head()
	e.trim()
	e.trim()
	if got, want := e.dropped(head), []string{"large 1 overflow", "many 3 overflow"}; !slices.Equal(got, want) {
		t.Fatalf("dropped %q, want %q", got, want)
	}
	for name, want := range map[string]string{"many": "dropped 1-3 x3, failed 4-1003 x1000", "large": "dropped 1-1 x1, failed 2-41 x40", "few": "failed 1-1000 x1000"} {
		if got := e.counted(name); got != want {
			t.Errorf("%s has %q, want %q", name, got, want)
		}
	}
}

func TestOfTheFinishedEventsTheLatestThousandStay(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1"), webhook("slack", "d1")))
	e.past("github", "failed", 1, 2, 1)
	e.past("github", "done", 3, 1500, 1)
	e.past("slack", "done", 1, 1000, 1)
	e.trim()
	if got := e.counted("github"); got != "done 501-1500 x1000, failed 1-2 x2" {
		t.Fatalf("github has %q", got)
	}
	if got := e.counted("slack"); got != "done 1-1000 x1000" {
		t.Errorf("slack has %q", got)
	}

	e.clock.add(30 * 24 * time.Hour)
	d := e.connect()
	e.trim()
	if got := e.counted("github"); got != "done 501-1500 x1000, dropped 1-2 x2" {
		t.Fatalf("after the failed ones expired github has %q", got)
	}
	d.idle()
	var told []string
	for deadline := time.Now().Add(wait); len(told) < 2 && time.Now().Before(deadline); d.next(10 * time.Millisecond) {
		told = nil
		for _, st := range d.states {
			for _, ev := range st.GetEvents() {
				told = append(told, fmt.Sprintf("%d %s", ev.GetNumber(), ev.GetStatus()))
			}
		}
	}
	if !slices.Equal(told, []string{"1 dropped", "2 dropped"}) {
		t.Errorf("the daemon is told %q", told)
	}
	e.clock.add(30 * 24 * time.Hour)
	e.trim()
	if got := e.counted("github"); got != "done 501-1500 x1000" {
		t.Errorf("30 days later github has %q", got)
	}
}

func TestAnEntryTakenOutIsForgottenAfterThirtyDays(t *testing.T) {
	e := newAgent(t)
	e.commit(e.change(webhook("github", "d1")))
	address := e.url("github")
	d := e.connect()
	e.post("github", "1")
	d.finish(d.run(), sends("pr-1", "hello", "x"))
	e.commit(e.change())
	e.clock.add(30*24*time.Hour - time.Second)
	e.trim()
	if got := e.counted("github"); got != "done 1-1 x1" {
		t.Fatalf("within 30 days github has %q", got)
	}
	e.clock.add(time.Second)
	e.trim()
	if got := e.counted("github") + e.row(`SELECT count(*) || '' FROM gw_inbox_entries`); got != "0" {
		t.Fatalf("after 30 days there is %q", got)
	}

	e.commit(e.change(webhook("github", "d1")))
	if got := e.url("github"); got == address || !strings.HasPrefix(got, publicURL) {
		t.Errorf("listed again github has the address %s, before %s", got, address)
	}
	if n := e.post("github", "1"); n != 1 {
		t.Errorf("its first event has the number %d", n)
	}
	head := e.head()
	if resp := d.finish(d.run(), sends("pr-1", "hello", "x"), sends("pr-1", "bye", "y")); !resp.GetDeliveries()[0].GetDuplicate() || resp.GetDeliveries()[1].GetDuplicate() {
		t.Errorf("an id it delivered before is delivered again: %v", resp)
	}
	if got := e.messages(head); !slices.Equal(got, []string{"pr-1: bye"}) {
		t.Errorf("the messages are %q", got)
	}
}
