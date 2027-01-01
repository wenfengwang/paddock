// SPDX-License-Identifier: AGPL-3.0-only

package public_test

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/platform/ids"
)

func seqs(r resp) []int64 {
	var out []int64
	for _, it := range r.list() {
		out = append(out, int64(it.(map[string]any)["seq"].(float64)))
	}
	return out
}

func TestEventPages(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	a := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	b := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	for i := range 3 {
		e.do("POST", "/v1/sessions/"+a+"/messages", fmt.Sprintf(`{"message":{"text":"m%d"}}`, i))
	}
	e.do("POST", "/v1/sessions/"+b+"/messages", `{"message":{"text":"other"}}`)
	head := e.head()

	pages := func(route, filters, start string, backward bool) ([]int64, int) {
		var got []int64
		q := route + "?" + filters + "&" + start
		for n := 1; ; n++ {
			if n > int(head) {
				t.Fatalf("paging %s does not end: %v", route, got)
			}
			r := e.do("GET", q, "")
			e.want(r, 200, "")
			if backward {
				got = append(seqs(r), got...)
			} else {
				got = append(got, seqs(r)...)
			}
			c, _ := r.body["nextCursor"].(string)
			if c == "" {
				return got, n
			}
			q = route + "?" + filters + "&cursor=" + url.QueryEscape(c)
		}
	}
	agentLog := "/v1/agents/" + e.agent + "/events"
	all, n := pages(agentLog, "limit=4", "after=0", false)
	if n < 2 || len(all) != int(head) || all[0] != 1 || all[len(all)-1] != head {
		t.Fatalf("forward pages read %v of %d in %d pages", all, head, n)
	}
	r := e.do("GET", agentLog+"?before=head&limit=1", "")
	if s := seqs(r); len(s) != 1 || s[0] != head || r.str("nextCursor") == "" {
		t.Fatalf("the newest event %s", r.raw)
	}
	back, n := pages(agentLog, "limit=5", "before=head", true)
	if n < 2 || fmt.Sprint(back) != fmt.Sprint(all) {
		t.Fatalf("backward pages read %v in %d pages", back, n)
	}
	viaAgent, n := pages(agentLog, "limit=1&session="+a+"&types=message.queued", "after=0", false)
	viaSession, m := pages("/v1/sessions/"+a+"/events", "limit=1&types=message.queued", "after=0", false)
	if n != 3 || m != 3 || len(viaAgent) != 3 || fmt.Sprint(viaAgent) != fmt.Sprint(viaSession) {
		t.Fatalf("a session's queued messages: agent route %v in %d pages, session route %v in %d", viaAgent, n, viaSession, m)
	}

	c := e.do("GET", "/v1/agents/"+e.agent+"/events?limit=1", "").str("nextCursor")
	for _, q := range []string{
		"&cursor=" + url.QueryEscape(c) + "&after=1",
		"&cursor=" + url.QueryEscape(c) + "&before=head",
		"&cursor=" + url.QueryEscape(c) + "&session=" + a,
		"&cursor=" + url.QueryEscape(c) + "&types=message.queued",
		"&cursor=2",
	} {
		r := e.do("GET", "/v1/agents/"+e.agent+"/events?limit=1"+q, "")
		e.want(r, 400, "invalid_request")
		if f := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; f != "cursor" {
			t.Fatalf("%s: field %v", q, f)
		}
	}
	e.want(e.do("GET", "/v1/sessions/"+b+"/events?cursor="+url.QueryEscape(c), ""), 400, "invalid_request")
	for _, types := range []string{"message.queued%00x", "message.queued%0A", "a%01b"} {
		r := e.do("GET", agentLog+"?types="+types, "")
		e.want(r, 400, "invalid_request")
		if f := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; f != "types" {
			t.Fatalf("types %s: field %v", types, f)
		}
	}

	agentA := e.agent
	e.agent = ids.New("agt")
	e.createAgent(false)
	for range 2 {
		e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`)
	}
	if r := e.do("GET", "/v1/agents/"+e.agent+"/events?limit=1", ""); r.str("nextCursor") == "" {
		t.Fatalf("agent B's first page has no next page: %s", r.raw)
	}
	r = e.do("GET", "/v1/agents/"+e.agent+"/events?limit=1&cursor="+url.QueryEscape(c), "")
	e.want(r, 400, "invalid_request")
	if f := r.body["error"].(map[string]any)["details"].(map[string]any)["field"]; f != "cursor" {
		t.Fatalf("agent A's cursor on agent B: field %v", f)
	}
	e.agent = agentA

	r = e.do("GET", "/v1/agents/"+e.agent+"/events?session="+a+"&types=message.queued", "")
	if len(r.list()) != 3 || r.body["nextCursor"] != nil {
		t.Fatalf("the session view of queued messages %s", r.raw)
	}
	for _, it := range r.list() {
		if it.(map[string]any)["sessionId"] != a {
			t.Fatalf("another session's event in the view: %v", it)
		}
	}
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/events?after=1&before=3", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/events?limit=1001", ""), 400, "invalid_request")
	e.want(e.do("GET", "/v1/agents/"+e.agent+"/events?session=ses_nope", ""), 404, "not_found")
}

func (e *env) publishFrame(session, thread, turn, key string, d *corev1.EventData) {
	e.t.Helper()
	log := e.store.Log(e.agent)
	head, err := log.Head(e.ctx)
	if err == nil {
		err = log.Publish(e.ctx, head.Epoch, eventstore.LiveFrame{Key: key, Event: &corev1.Event{SessionId: &session, ThreadId: &thread, TurnId: &turn, Actor: &corev1.Actor{Kind: "agent"}, Data: d}})
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) publish(session, turn, typ, key string) {
	e.t.Helper()
	d := &corev1.EventData{Data: &corev1.EventData_MessagePartial{MessagePartial: &corev1.MessagePartialData{
		MessageId: key, Kind: "assistant.text", Text: "so far"}}}
	if typ == "message.progress" {
		d = &corev1.EventData{Data: &corev1.EventData_MessageProgress{MessageProgress: &corev1.MessageProgressData{
			CallId: key, Text: "so far"}}}
	}
	e.publishFrame(session, "main", turn, key, d)
}

func TestStream(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	a := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	b := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.do("POST", "/v1/sessions/"+a+"/messages", `{"message":{"text":"one"}}`)
	head := e.head()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/stream")
	for i := int64(1); i <= head; i++ {
		f := next(t, ch)
		if f.event != "event" || f.id != strconv.FormatInt(i, 10) {
			t.Fatalf("replay frame %d = %+v", i, f)
		}
	}
	if f := next(t, ch); f.event != "synced" || f.data["seq"] != float64(head) {
		t.Fatalf("after the replay %+v", f)
	}
	e.do("POST", "/v1/sessions/"+b+"/messages", `{"message":{"text":"two"}}`)
	for i := head + 1; i <= e.head(); i++ {
		if f := next(t, ch); f.event != "event" || f.id != strconv.FormatInt(i, 10) {
			t.Fatalf("live frame %d = %+v", i, f)
		}
	}

	view, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/stream?session="+a+"&types=message.queued,message.partial", header("Last-Event-ID", "2"))
	f := next(t, view)
	if f.event != "event" || f.data["type"] != "message.queued" || f.data["sessionId"] != a {
		t.Fatalf("the view's replay %+v", f)
	}
	if f := next(t, view); f.event != "synced" {
		t.Fatalf("after the view's replay %+v", f)
	}
	e.publish(b, "trn_1", "message.partial", "msg_b")
	e.publish(a, "trn_1", "message.partial", "msg_a")
	f = next(t, view)
	if f.event != "live" || f.data["sessionId"] != a || f.data["id"] != nil || f.data["seq"] != nil {
		t.Fatalf("the view's live frame %+v", f)
	}
	e.do("POST", "/v1/sessions/"+a+"/messages", `{"message":{"text":"three"}}`)
	if f := next(t, view); f.event != "event" || f.data["type"] != "message.queued" {
		t.Fatalf("the view's next stored frame %+v", f)
	}
	e.do("DELETE", "/v1/sessions/"+a, "")
	if f := next(t, view); f.event != "end" || f.data["reason"] != "deleted" {
		t.Fatalf("a deleted session's stream %+v", f)
	}
	if _, ok := <-view; ok {
		t.Fatal("the stream goes on after end")
	}

	last := strconv.FormatInt(e.head()-1, 10)
	resumed, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/stream?after=1", header("Last-Event-ID", last))
	if f := next(t, resumed); f.id != strconv.FormatInt(e.head(), 10) {
		t.Fatalf("the resumed stream starts at %+v", f)
	}
	if f := next(t, resumed); f.event != "synced" {
		t.Fatalf("after one replayed event %+v", f)
	}
}

func TestStreamLiveAfterStored(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	a := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	created := func(turn string, m *corev1.Message) {
		m.Metadata = &structpb.Struct{}
		e.daemonEvent(a, "main", turn, &corev1.EventData{Data: &corev1.EventData_MessageCreated{
			MessageCreated: &corev1.MessageCreatedData{Message: m, State: "complete"}}})
	}
	text := func(id, s string) *corev1.Message {
		return &corev1.Message{Id: id, Kind: "assistant.text", Content: &corev1.Message_AssistantText{AssistantText: &corev1.AssistantTextContent{Text: s}}}
	}

	e.startTurn(a, "trn_1")
	e.publish(a, "trn_1", "message.partial", "msg_reply")
	created("trn_1", text("msg_reply", "好的，这是回复"))
	created("trn_1", &corev1.Message{Id: "msg_call", Kind: "assistant.tool_call", Content: &corev1.Message_ToolCall{ToolCall: &corev1.ToolCallContent{
		Tool: "shell", RawName: "Bash", Input: structpb.NewStructValue(&structpb.Struct{})}}})
	e.publish(a, "trn_1", "message.progress", "msg_call")
	created("trn_1", &corev1.Message{Id: "msg_result", Kind: "assistant.tool_result", ReplyTo: &corev1.MessageRef{TurnId: "trn_1", MessageId: "msg_call"}, Content: &corev1.Message_ToolResult{
		ToolResult: &corev1.ToolResultContent{Tool: "shell", Output: structpb.NewStringValue("ok")}}})
	e.publish(a, "trn_1", "message.partial", "msg_cut")
	e.endTurn(a, "trn_1")
	e.startTurn(a, "trn_2")
	created("trn_2", text("msg_first", "first"))
	e.publish(a, "trn_2", "message.partial", "msg_second")
	head := e.head()
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	ch, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/stream?session="+a, header("Last-Event-ID", strconv.FormatInt(head-2, 10)))
	for i := head - 1; i <= head; i++ {
		if f := next(t, ch); f.event != "event" || f.id != strconv.FormatInt(i, 10) {
			t.Fatalf("replay frame %d = %+v", i, f)
		}
	}
	if f := next(t, ch); f.event != "synced" {
		t.Fatalf("after the replay %+v", f)
	}
	f := next(t, ch)
	if d, _ := f.data["data"].(map[string]any); f.event != "live" || d["messageId"] != "msg_second" {
		t.Fatalf("the first live frame %+v, want the message in progress and none that a stored event finished", f)
	}
	e.endTurn(a, "trn_2")
	if f := next(t, ch); f.event != "event" || f.id != strconv.FormatInt(head+1, 10) {
		t.Fatalf("after the live frame %+v, want the turn's end", f)
	}

	again, _ := e.stream(ctx, "/v1/agents/"+e.agent+"/stream?session="+a, header("Last-Event-ID", strconv.FormatInt(head+1, 10)))
	if f := next(t, again); f.event != "synced" {
		t.Fatalf("a stream from the head %+v", f)
	}
	e.startTurn(a, "trn_3")
	if f := next(t, again); f.event != "event" || f.id != strconv.FormatInt(head+2, 10) {
		t.Fatalf("after an ended turn %+v, want the next event and no frame of the ended turn", f)
	}
}

func TestStreamOfADeletedSessionEnds(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	s := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.want(e.do("DELETE", "/v1/sessions/"+s, ""), 204, "")
	deleted := strconv.FormatInt(e.head(), 10)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	path := "/v1/agents/" + e.agent + "/stream?session=" + s
	for _, ch := range []<-chan sseFrame{
		first(e.stream(ctx, path+"&after="+deleted)),
		first(e.stream(ctx, path, header("Last-Event-ID", deleted))),
	} {
		if f := next(t, ch); f.event != "synced" {
			t.Fatalf("%+v", f)
		}
		if f := next(t, ch); f.event != "end" || f.data["reason"] != "deleted" {
			t.Fatalf("a deleted session's stream from its deletion %+v", f)
		}
		if _, ok := <-ch; ok {
			t.Fatal("the stream goes on after end")
		}
	}
}

func first[A, B any](a A, _ B) A { return a }

func TestSessionEventRoutes(t *testing.T) {
	e := newEnv(t)
	e.createAgent(false)
	a := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	b := e.do("POST", "/v1/agents/"+e.agent+"/sessions", `{}`).session()
	e.do("POST", "/v1/sessions/"+a+"/messages", `{"message":{"text":"one"}}`)
	e.do("POST", "/v1/sessions/"+b+"/messages", `{"message":{"text":"other"}}`)

	agentView := e.do("GET", "/v1/agents/"+e.agent+"/events?session="+a, "")
	sessionView := e.do("GET", "/v1/sessions/"+a+"/events", "")
	e.want(sessionView, 200, "")
	if string(sessionView.raw) != string(agentView.raw) || len(sessionView.list()) == 0 {
		t.Fatalf("the session's page %s, the agent's page with session set %s", sessionView.raw, agentView.raw)
	}
	for _, it := range sessionView.list() {
		if sid, _ := it.(map[string]any)["sessionId"].(string); sid != "" && sid != a {
			t.Fatalf("another session's event in the session's page: %v", it)
		}
	}
	typed := e.do("GET", "/v1/sessions/"+a+"/events?types=message.queued&before=head&limit=1", "")
	if len(typed.list()) != 1 || typed.list()[0].(map[string]any)["type"] != "message.queued" {
		t.Fatalf("a typed backward page %s", typed.raw)
	}

	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ch, res := e.stream(ctx, "/v1/sessions/"+a+"/stream")
	if res.StatusCode != 200 {
		t.Fatalf("stream = %d", res.StatusCode)
	}
	var replayed []string
	var last string
	for {
		f := next(t, ch)
		if f.event == "synced" {
			break
		}
		if f.event != "event" {
			t.Fatalf("replay frame %+v", f)
		}
		if sid, _ := f.data["sessionId"].(string); sid != "" && sid != a {
			t.Fatalf("a stored frame of another session %+v", f)
		}
		replayed, last = append(replayed, f.id), f.id
	}
	if len(replayed) != len(sessionView.list()) {
		t.Fatalf("replayed %v, the page has %d", replayed, len(sessionView.list()))
	}
	e.do("POST", "/v1/sessions/"+b+"/messages", `{"message":{"text":"not mine"}}`)
	e.publish(b, "trn_1", "message.partial", "msg_b")
	e.publish(a, "trn_1", "message.partial", "msg_a")
	var after []string
	for {
		f := next(t, ch)
		if f.event == "live" {
			if f.data["sessionId"] != a {
				t.Fatalf("a live frame of another session %+v", f)
			}
			break
		}
		if sid, _ := f.data["sessionId"].(string); f.event != "event" || (sid != "" && sid != a) {
			t.Fatalf("a live stored frame outside the session %+v", f)
		}
		after = append(after, f.id)
	}
	e.do("POST", "/v1/sessions/"+a+"/messages", `{"message":{"text":"two"}}`)
	for {
		f := next(t, ch)
		if sid, _ := f.data["sessionId"].(string); f.event != "event" || (sid != "" && sid != a) {
			t.Fatalf("a live stored frame outside the session %+v", f)
		}
		after = append(after, f.id)
		if f.data["type"] == "message.queued" {
			break
		}
	}

	resumed, _ := e.stream(ctx, "/v1/sessions/"+a+"/stream", header("Last-Event-ID", last))
	var replay []string
	for {
		f := next(t, resumed)
		if f.event == "synced" {
			break
		}
		replay = append(replay, f.id)
	}
	if fmt.Sprint(replay) != fmt.Sprint(after) {
		t.Fatalf("a resume after %s replays %v, want %v", last, replay, after)
	}
	e.do("POST", "/v1/sessions/"+a+"/messages", `{"message":{"text":"three"}}`)
	for {
		f := next(t, resumed)
		if f.event == "event" {
			break
		}
		if f.event != "live" || f.data["sessionId"] != a {
			t.Fatalf("after the replay %+v, want the session's live frames and then the new event", f)
		}
	}

	all := e.token("", []string{"sessions:send", "sessions:manage", "files:read", "files:write", "terminal"}, e.clock.Now().Add(time.Hour))
	for _, path := range []string{"/v1/agents/" + e.agent + "/events", "/v1/agents/" + e.agent + "/stream", "/v1/sessions/" + a + "/events", "/v1/sessions/" + a + "/stream"} {
		e.want(e.do("GET", path, "", bearer(all)), 403, "forbidden")
	}
	e.want(e.do("GET", "/v1/sessions/"+ids.New("ses")+"/events", ""), 404, "not_found")
}
