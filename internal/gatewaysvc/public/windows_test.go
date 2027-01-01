// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

// longSession has 25 main turns, each spawning a subagent that goes idle
// and a task that ends, and in its first turn a subagent and a task that
// still run.
func (e *env) longSession() string {
	e.t.Helper()
	s := e.session(`{}`)
	e.startTurn(s, "trn_0")
	e.childEvent(s, "sub_open", nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":true}`)
	e.childEvent(s, "sub_open", ptr("trn_open"), "session.turn.started", `{"triggers":[]}`)
	e.task(s, "trn_0", "task_open", false)
	e.endTurn(s, "trn_0")
	for i := 1; i <= 25; i++ {
		turn, sub := fmt.Sprintf("trn_%02d", i), fmt.Sprintf("sub_%02d", i)
		e.startTurn(s, turn)
		e.childEvent(s, sub, nil, "session.thread.started", `{"kind":"subagent","parentThreadId":"main","background":false}`)
		e.childEvent(s, sub, ptr("trn_s"+sub), "session.turn.started", `{"triggers":[]}`)
		e.childEvent(s, sub, ptr("trn_s"+sub), "session.turn.ended", `{"outcome":"completed"}`)
		e.task(s, turn, fmt.Sprintf("task_%02d", i), true)
		e.endTurn(s, turn)
	}
	return s
}

func idList(list any, key string) string {
	var out []string
	for _, x := range list.([]any) {
		m := x.(map[string]any)
		if key != "" {
			m = m[key].(map[string]any)
		}
		out = append(out, m["id"].(string))
	}
	return strings.Join(out, ",")
}

func TestTheSnapshotHoldsItsPageAndOpenWork(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.longSession()
	view := e.do("GET", "/v1/sessions/"+s+"/view?turns=2", "")
	e.want(view, 200, "")
	if got := idList(view.body["threads"], ""); got != "main,sub_open,sub_24,sub_25" {
		t.Errorf("threads %s", got)
	}
	if got := idList(view.body["tasks"], ""); got != "task_open,task_24,task_25" {
		t.Errorf("tasks %s", got)
	}
	total := map[any]any{}
	for _, work := range view.body["summary"].(map[string]any)["background"].([]any) {
		total[work.(map[string]any)["kind"]] = work.(map[string]any)["total"]
	}
	if len(total) != 2 || total["subagent"] != 26.0 || total["shell"] != 26.0 {
		t.Errorf("the background work is %v", total)
	}
	page := e.do("GET", "/v1/sessions/"+s+"/history?limit=2&cursor="+url.QueryEscape(view.body["nextCursor"].(string)), "")
	e.want(page, 200, "")
	if got := idList(page.body["threads"], ""); got != "sub_22,sub_23" {
		t.Errorf("the page before: threads %s", got)
	}
	if got := idList(page.body["tasks"], ""); got != "task_22,task_23" {
		t.Errorf("the page before: tasks %s", got)
	}
}

func TestAResumedWatchPushesOnlyChangesAndOpenWork(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.longSession()
	ctx, cancel := context.WithCancel(e.ctx)
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch?turns=2")
	var cursor string
	for cursor == "" {
		if f := next(t, ch); f.event == "synced" {
			cursor = f.data["cursor"].(string)
		}
	}
	cancel()
	ctx, cancel = context.WithCancel(e.ctx)
	defer cancel()
	ch, _ = e.stream(ctx, "/v1/sessions/"+s+"/watch?since="+url.QueryEscape(cursor))
	var threads, tasks []string
	for {
		f := next(t, ch)
		if f.event == "synced" {
			break
		}
		switch f.event {
		case "snapshot":
			t.Fatal("a resume within reach sent a snapshot")
		case "thread":
			threads = append(threads, f.data["thread"].(map[string]any)["id"].(string))
		case "task":
			tasks = append(tasks, f.data["task"].(map[string]any)["id"].(string))
		}
	}
	if got := strings.Join(threads, ","); got != "sub_open" {
		t.Errorf("a resume with nothing new pushed threads %s, want only the open one", got)
	}
	if got := strings.Join(tasks, ","); got != "task_open" {
		t.Errorf("a resume with nothing new pushed tasks %s, want only the open one", got)
	}
}

func TestAReportPushesOnlyChangesOfWhatTheWatchGave(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.longSession()
	report := func(tokens int64) {
		work := &corev1.LiveWork{Threads: []*corev1.LiveThread{{Id: "main"}, {Id: "sub_open", TotalTokens: &tokens}}, Tasks: []*corev1.LiveTask{{Id: "task_open"}}}
		for i := 1; i <= 25; i++ {
			work.Threads = append(work.Threads, &corev1.LiveThread{Id: fmt.Sprintf("sub_%02d", i), TotalTokens: ptr(int64(i))})
		}
		e.hear(s, work)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, _ := e.stream(ctx, "/v1/sessions/"+s+"/watch?turns=2")
	untilEvent(t, ch, "synced")
	pushed := func(want map[any]any) {
		t.Helper()
		got := map[any]any{}
		for range want {
			f := next(t, ch)
			th, _ := f.data["thread"].(map[string]any)
			got[th["id"]] = th["totalTokens"]
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("a report pushed %v, want %v", got, want)
		}
	}
	report(1)
	pushed(map[any]any{"sub_open": 1.0, "sub_24": 24.0, "sub_25": 25.0})
	report(2)
	pushed(map[any]any{"sub_open": 2.0})
	report(2)
	e.startTurn(s, "trn_next")
	for _, f := range untilEvent(t, ch, "turn") {
		if th, _ := f.data["thread"].(map[string]any); th != nil && th["id"] != "main" {
			t.Fatalf("a report with nothing new pushed %v", th)
		}
	}
}

func TestChildListsPageNewestFirst(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.longSession()
	for _, list := range []struct{ name, want string }{
		{"threads", "sub_25,sub_24,sub_23,sub_22,sub_21,sub_20,sub_19,sub_18,sub_17,sub_16,sub_15,sub_14,sub_13,sub_12,sub_11,sub_10,sub_09,sub_08,sub_07,sub_06,sub_05,sub_04,sub_03,sub_02,sub_01,sub_open"},
		{"tasks", "task_25,task_24,task_23,task_22,task_21,task_20,task_19,task_18,task_17,task_16,task_15,task_14,task_13,task_12,task_11,task_10,task_09,task_08,task_07,task_06,task_05,task_04,task_03,task_02,task_01,task_open"},
	} {
		var got []string
		cursor, pages := "", 0
		for {
			path := "/v1/sessions/" + s + "/" + list.name + "?limit=7"
			if cursor != "" {
				path += "&cursor=" + url.QueryEscape(cursor)
			}
			page := e.do("GET", path, "")
			e.want(page, 200, "")
			pages++
			if ids := idList(page.body["data"], ""); ids != "" {
				got = append(got, ids)
			}
			next, _ := page.body["nextCursor"].(string)
			if next == "" {
				break
			}
			cursor = next
		}
		if s := strings.Join(got, ","); s != list.want || pages != 4 {
			t.Errorf("%s in %d pages: %s", list.name, pages, s)
		}
	}
	threads := e.do("GET", "/v1/sessions/"+s+"/threads?limit=1", "")
	e.want(e.do("GET", "/v1/sessions/"+s+"/tasks?cursor="+url.QueryEscape(threads.body["nextCursor"].(string)), ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/sessions/"+s+"/threads?cursor=nope", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/sessions/"+s+"/threads?limit=201", ""), 400, "invalid_request")
}

func TestResponsesAreGzippedWhenAccepted(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.longSession()
	get := func(path, encoding string) *http.Response {
		req, err := http.NewRequestWithContext(e.ctx, http.MethodGet, e.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		asKey(req)
		if encoding != "" {
			req.Header.Set("Accept-Encoding", encoding)
		}
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := get("/v1/sessions/"+s+"/view", "gzip, br")
	body, err := gzip.NewReader(res.Body)
	if err != nil || res.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(res.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("a view with gzip accepted: %v %v", res.Header, err)
	}
	if raw, err := io.ReadAll(body); err != nil || !strings.Contains(string(raw), `"threads"`) {
		t.Fatalf("the gzipped view: %v %.100s", err, raw)
	}
	res.Body.Close()
	for _, encoding := range []string{"", "br", "gzip;q=0"} {
		res = get("/v1/sessions/"+s+"/view", encoding)
		if res.Header.Get("Content-Encoding") != "" {
			t.Errorf("Accept-Encoding %q: Content-Encoding %q", encoding, res.Header.Get("Content-Encoding"))
		}
		res.Body.Close()
	}

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/v1/sessions/"+s+"/watch", nil)
	asKey(req)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err = http.DefaultTransport.RoundTrip(req)
	if err != nil || res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("a watch with gzip accepted: %v %v", res.Header, err)
	}
	defer res.Body.Close()
	synced := make(chan error, 1)
	go func() {
		zr, err := gzip.NewReader(res.Body)
		if err != nil {
			synced <- err
			return
		}
		sc := bufio.NewScanner(zr)
		sc.Buffer(make([]byte, 1<<20), 16<<20)
		for sc.Scan() {
			if sc.Text() == "event: synced" {
				synced <- nil
				return
			}
		}
		synced <- fmt.Errorf("the stream ended: %v", sc.Err())
	}()
	select {
	case err := <-synced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the gzipped watch delivered no synced frame while it stays open")
	}
}
