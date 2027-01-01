// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"

	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func waitEnd(t *testing.T, ch <-chan sseFrame, reason string) {
	t.Helper()
	for {
		f := next(t, ch)
		if f.event == "end" {
			if f.data["reason"] != reason {
				t.Fatalf("end %v, want %s", f.data, reason)
			}
			return
		}
	}
}

func TestWatchesEndWhenTheTokenExpires(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	for _, path := range []string{"/v1/sessions/" + s + "/watch", "/v1/agents/" + e.agent + "/watch"} {
		tok := e.token(s, []string{"sessions:send"}, e.clock.Now().Add(time.Second))
		ctx, cancel := context.WithCancel(e.ctx)
		ch, res := e.stream(ctx, path, bearer(tok))
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
		waitEnd(t, ch, "token_expired")
		cancel()
	}
}

func taskOf(t *testing.T, snap map[string]any, id string) map[string]any {
	t.Helper()
	for _, v := range snap["tasks"].([]any) {
		if tk := v.(map[string]any); tk["id"] == id {
			return tk
		}
	}
	t.Fatalf("no task %s in %v", id, snap["tasks"])
	return nil
}

func TestWatchServesTheViewReadsServe(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	e.gone(s)
	read := e.do("GET", "/v1/sessions/"+s+"/view?turns=50", "")
	e.want(read, 200, "")
	killed := taskOf(t, read.body, "bash_1")
	if killed["state"] != "killed" || killed["reason"] != "not_running" {
		t.Fatalf("the daemon ended the task, which is %v", killed)
	}
	if end, _ := killed["endedAt"].(map[string]any); end == nil || end["occurredAt"] == nil || end["recordedAt"] == nil {
		t.Errorf("the end of the task: %v", killed["endedAt"])
	}
	killedTurns := 0
	for _, v := range read.body["threads"].([]any) {
		th := v.(map[string]any)
		if th["state"] != "killed" || th["reason"] != "not_running" {
			continue
		}
		h := e.do("GET", "/v1/sessions/"+s+"/history?threadId="+th["id"].(string), "")
		e.want(h, 200, "")
		for _, tv := range h.body["turns"].([]any) {
			tr := tv.(map[string]any)
			if tr["state"] != "killed" || tr["reason"] != "not_running" {
				continue
			}
			killedTurns++
			if end, _ := tr["endedAt"].(map[string]any); end == nil || end["occurredAt"] == nil || end["recordedAt"] == nil {
				t.Errorf("the end of turn %v: %v", tr["id"], tr["endedAt"])
			}
		}
	}
	if killedTurns == 0 {
		t.Errorf("no turn was killed: %v", read.body["threads"])
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := e.stream(ctx, "/v1/sessions/"+s+"/watch?turns=50")
	if res.StatusCode != 200 {
		t.Fatalf("watch: %d", res.StatusCode)
	}
	snap := next(t, ch)
	if snap.event != "snapshot" {
		t.Fatalf("first frame %v", snap)
	}
	watched := taskOf(t, snap.data["session"].(map[string]any), "bash_1")
	if watched["state"] != "killed" || !reflect.DeepEqual(watched["endedAt"], killed["endedAt"]) {
		t.Fatalf("the watch shows %v, a read showed %v", watched, killed)
	}
}

func TestReadsHoldStreamingItems(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	msg := ids.New("msg")
	e.partial(s, "trn_1", msg, "Hello")
	find := func(turns []any) map[string]any {
		for _, tr := range turns {
			for _, it := range tr.(map[string]any)["items"].([]any) {
				if it := it.(map[string]any); it["id"] == msg {
					return it
				}
			}
		}
		return nil
	}
	snap := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(snap, 200, "")
	if it := find(snap.body["turns"].([]any)); it == nil || it["state"] != "streaming" || textOf(it) != "Hello" {
		t.Fatalf("the snapshot holds %v", it)
	}
	turn := e.do("GET", "/v1/sessions/"+s+"/turns/trn_1", "")
	e.want(turn, 200, "")
	if it := find([]any{turn.body}); it == nil || it["state"] != "streaming" {
		t.Fatalf("the turn holds %v", it)
	}
}

func sessionFrame(t *testing.T, ch <-chan sseFrame, until string) map[string]map[string]any {
	t.Helper()
	got := map[string]map[string]any{}
	for {
		f := next(t, ch)
		if f.event == "session" {
			ses := f.data["session"].(map[string]any)
			got[ses["id"].(string)] = ses
		}
		if f.event == until || (until == "" && f.event == "session") {
			return got
		}
	}
}

// tasksRun says whether a task of the session runs, or may run.
func tasksRun(ses map[string]any) bool {
	return slices.ContainsFunc(summaryIn(ses)["background"].([]any), func(w any) bool {
		kind := w.(map[string]any)
		return !slices.Contains([]any{"subagent", "workflow", "workflow_agent"}, kind["kind"]) && kind["running"] != 0.0
	})
}

func TestAgentWatchPushesSessionsAgentEventsChange(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	busy := e.session(`{}`)
	e.replay(busy, "threads", 0, 0)
	idle := e.session(`{}`)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	var cursor string
	for {
		f := next(t, ch)
		if f.event == "synced" {
			cursor = cursorOf(f)
			break
		}
	}
	e.agentEvent("agent.sandbox.slept", `{}`)
	got := sessionFrame(t, ch, "")
	if got[busy] == nil || tasksRun(got[busy]) {
		t.Fatalf("after the sleep %v", got)
	}
	rctx, rcancel := context.WithCancel(e.ctx)
	defer rcancel()
	rch, _ := e.stream(rctx, "/v1/agents/"+e.agent+"/sessions/watch?since="+cursor)
	resumed := sessionFrame(t, rch, "synced")
	if resumed[busy] == nil || tasksRun(resumed[busy]) || resumed[idle] != nil {
		t.Fatalf("the resumed catch-up pushed %v", resumed)
	}
}

func TestAgentWatchPushesTheDaemonsKills(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	e.gone(s)
	for {
		if got := sessionFrame(t, ch, ""); got[s] != nil && !tasksRun(got[s]) {
			return
		}
	}
}

func TestReconnectAfterManyPartialsCatchesUp(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	msg := ids.New("msg")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	var cursor string
	for {
		f := next(t, ch)
		if f.event == "synced" {
			cursor = cursorOf(f)
			break
		}
	}
	text, seen, deltas := "", "", 0
	for i := 0; i < 600; i++ {
		text += "x"
		e.clock.add(time.Millisecond)
		e.partial(s, "trn_1", msg, text)
		for seen != text {
			f := next(t, ch)
			switch f.event {
			case "item":
				if it := f.data["item"].(map[string]any); it["id"] == msg {
					seen = textOf(it).(string)
				}
			case "delta":
				seen += f.data["append"].(string)
				deltas++
			}
		}
	}
	if deltas <= 500 {
		t.Fatalf("the watch got %d deltas", deltas)
	}
	rctx, rcancel := context.WithCancel(e.ctx)
	defer rcancel()
	rch, _ := e.stream(rctx, "/v1/sessions/"+s+"/watch?since="+cursor)
	got := ""
	for {
		f := next(t, rch)
		switch f.event {
		case "snapshot":
			t.Fatal("the reconnect got a snapshot")
		case "item":
			if it := f.data["item"].(map[string]any); it["id"] == msg {
				got = textOf(it).(string)
			}
		}
		if f.event == "synced" {
			break
		}
	}
	if got != text {
		t.Fatalf("the catch-up holds %d characters, want %d", len(got), len(text))
	}
}

func TestConcurrentWritesWithASmallPool(t *testing.T) {
	e := newEnv(t, 2)
	type target struct{ agent, session string }
	var targets []target
	for i := 0; i < 4; i++ {
		e.agent = ids.New("agt")
		e.createAgent(false)
		s := e.session(`{}`)
		e.want(e.do("GET", "/v1/sessions/"+s+"/view", ""), 200, "")
		targets = append(targets, target{e.agent, s})
	}
	ctx, cancel := context.WithTimeout(e.ctx, time.Minute)
	defer cancel()
	call := func(method, path, body string) error {
		req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, strings.NewReader(body))
		if err != nil {
			return err
		}
		asKey(req)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, raw)
		}
		return nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2*len(targets))
	for _, tg := range targets {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if err := call("PATCH", "/v1/sessions/"+tg.session, fmt.Sprintf(`{"metadata":{"n":%d}}`, j)); err != nil {
					errs <- err
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if err := call("POST", "/v1/agents/"+tg.agent+"/sessions", `{}`); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func (e *env) task(session, turn, id string, ended bool) {
	e.t.Helper()
	e.daemonEvent(session, "main", turn, &corev1.EventData{Data: &corev1.EventData_SessionTaskStarted{
		SessionTaskStarted: &corev1.SessionTaskStartedData{TaskId: id, Kind: "shell"}}})
	if ended {
		e.daemonEvent(session, "main", turn, &corev1.EventData{Data: &corev1.EventData_SessionTaskEnded{
			SessionTaskEnded: &corev1.SessionTaskEndedData{TaskId: id, Outcome: "completed"}}})
	}
}

func pushedUntil(t *testing.T, ch <-chan sseFrame, sentinel string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for {
		f := next(t, ch)
		if f.event != "session" {
			continue
		}
		id := f.data["session"].(map[string]any)["id"].(string)
		if id == sentinel {
			return got
		}
		got[id] = true
	}
}

func TestSleepsLeaveEndedAndKilledWorkAlone(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	for i := 0; i < 2; i++ {
		s := e.session(`{}`)
		e.startTurn(s, "trn_1")
		e.task(s, "trn_1", "bash_9", true)
		e.endTurn(s, "trn_1")
	}
	killed := e.session(`{}`)
	e.replay(killed, "threads", 0, 0)
	e.gone(killed)
	read := e.do("GET", "/v1/sessions/"+killed+"/view", "")
	e.want(read, 200, "")
	if tk := taskOf(t, read.body, "bash_1"); tk["state"] != "killed" || tk["reason"] != "not_running" {
		t.Fatalf("the daemon ended the task, which is %v", tk)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	for i := 0; i < 3; i++ {
		e.agentEvent("agent.sandbox.slept", `{}`)
		e.agentEvent("agent.sandbox.woke", `{"trigger":"message"}`)
	}
	pushedUntil(t, ch, e.session(`{}`))
	read = e.do("GET", "/v1/sessions/"+killed+"/view", "")
	e.want(read, 200, "")
	if tk := taskOf(t, read.body, "bash_1"); tk["state"] != "killed" || tk["reason"] != "not_running" {
		t.Fatalf("after the sleeps the task is %v", tk)
	}
}

func TestAgentKillsBoundBackgroundWork(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	before := e.session(`{}`)
	e.startTurn(before, "trn_1")
	e.task(before, "trn_1", "bash_1", false)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/sessions/watch")
	for next(t, ch).event != "synced" {
	}
	e.agentEvent("agent.sandbox.lost", `{}`)
	if got := pushedUntil(t, ch, e.session(`{}`)); !got[before] {
		t.Fatalf("the kill pushed %v", got)
	}
	after := e.session(`{}`)
	e.startTurn(after, "trn_1")
	e.task(after, "trn_1", "bash_1", false)
	pushedUntil(t, ch, e.session(`{}`))
	e.agentEvent("agent.sandbox.slept", `{}`)
	if got := pushedUntil(t, ch, e.session(`{}`)); !got[after] || !got[before] {
		t.Fatalf("the sleep pushed %v", got)
	}
	e.agentEvent("agent.sandbox.recreated", `{}`)
	if got := pushedUntil(t, ch, e.session(`{}`)); !got[after] {
		t.Fatalf("the later kill pushed %v", got)
	}
	read := e.do("GET", "/v1/sessions/"+after+"/view", "")
	e.want(read, 200, "")
	if tk := taskOf(t, read.body, "bash_1"); tk["state"] != "killed" {
		t.Fatalf("the unknown task after the kill is %v", tk)
	}
}

func TestStalledWatchDoesNotBlockReads(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.startTurn(s, "trn_1")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/v1/sessions/"+s+"/watch", nil)
	if err != nil {
		t.Fatal(err)
	}
	asKey(req)
	stalled := &http.Client{Transport: &http.Transport{}}
	res, err := stalled.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	chunk := strings.Repeat("x", 64<<10)
	for i := 0; i < 160; i++ {
		e.partial(s, "trn_1", ids.New("msg"), chunk)
	}
	time.Sleep(time.Second)
	done := make(chan int, 1)
	go func() {
		rctx, rcancel := context.WithTimeout(e.ctx, time.Minute)
		defer rcancel()
		r, err := http.NewRequestWithContext(rctx, http.MethodGet, e.srv.URL+"/v1/projects/"+testProject+"/sessions", nil)
		if err != nil {
			done <- 0
			return
		}
		asKey(r)
		got, err := (&http.Client{Transport: &http.Transport{}}).Do(r)
		if err != nil {
			done <- 0
			return
		}
		io.Copy(io.Discard, got.Body)
		got.Body.Close()
		done <- got.StatusCode
	}()
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("the read got %d", code)
		}
	case <-time.After(time.Minute):
		t.Fatal("a stalled watch blocks the session's reads")
	}
}

func TestWriteSummaryMatchesReadsAfterAKill(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	e.gone(s)
	read := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(read, 200, "")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch")
	for next(t, ch).event != "synced" {
	}
	write := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"n":"1"}}`)
	e.want(write, 200, "")
	got, want := write.body["summary"].(map[string]any), read.body["summary"].(map[string]any)
	for _, k := range []string{"background", "lastTurn", "running"} {
		if g, w := summaryJSON(t, got[k]), summaryJSON(t, want[k]); g != w {
			t.Fatalf("the write's %s is %s, the read's %s", k, g, w)
		}
	}
}

func summaryIn(body map[string]any) map[string]any {
	if ses, ok := body["session"].(map[string]any); ok {
		body = ses
	}
	sum, _ := body["summary"].(map[string]any)
	return sum
}

func TestWriteResponsesFoldOntoTheCachedView(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.session(`{}`)
	e.replay(s, "threads", 0, 0)
	e.gone(s)
	read := e.do("GET", "/v1/sessions/"+s+"/view", "")
	e.want(read, 200, "")
	want := summaryIn(read.body)["background"]
	if len(want.([]any)) == 0 || tasksRun(read.body) {
		t.Fatalf("the daemon did not end the background tasks: %v", want)
	}
	for i, opts := range [][]opt{nil, {idem("k-patch")}} {
		r := e.do("PATCH", "/v1/sessions/"+s, `{"metadata":{"n":`+strconv.Itoa(i)+`}}`, opts...)
		e.want(r, 200, "")
		if got := summaryIn(r.body)["background"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("write %d answered background %v, the view has %v", i, got, want)
		}
	}
}
