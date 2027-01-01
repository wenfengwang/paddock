// SPDX-License-Identifier: AGPL-3.0-only

package apitest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"go.paddockai.dev/agentsdk/types"

	"github.com/wenfengwang/paddock/internal/agentdir"
	"github.com/wenfengwang/paddock/internal/daemon"
	"github.com/wenfengwang/paddock/internal/daemon/account"
	daemonclock "github.com/wenfengwang/paddock/internal/daemon/clock"
	"github.com/wenfengwang/paddock/internal/daemon/directory"
	"github.com/wenfengwang/paddock/internal/daemon/fakeadapter"
	"github.com/wenfengwang/paddock/internal/daemon/fakegateway"
	"github.com/wenfengwang/paddock/internal/daemon/setup"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/control"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/eventstore/storetest"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/projection"
	"github.com/wenfengwang/paddock/internal/gatewaysvc/view"
	"github.com/wenfengwang/paddock/internal/modelcatalog"
	"github.com/wenfengwang/paddock/internal/modelcatalog/catalogtest"
	"github.com/wenfengwang/paddock/internal/modelcatalog/remedy"
	"github.com/wenfengwang/paddock/internal/platform/ids"
	"github.com/wenfengwang/paddock/internal/platform/signedtoken"
	linkv1 "github.com/wenfengwang/paddock/internal/proto/paddock/link/v1"
	publicv1 "github.com/wenfengwang/paddock/internal/proto/paddock/public/v1"
)

type credentialed struct {
	grpc.ClientConnInterface
	token string
}

func (c credentialed) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.ClientConnInterface.Invoke(signedtoken.WithBearer(ctx, c.token), method, args, reply, opts...)
}

func (c credentialed) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.ClientConnInterface.NewStream(signedtoken.WithBearer(ctx, c.token), desc, method, opts...)
}

type countingClient struct {
	linkv1.DaemonGatewayClient
	endpoints *atomic.Int32
}

func (c countingClient) Connect(ctx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame], error) {
	s, err := c.DaemonGatewayClient.Connect(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &countingStream{BidiStreamingClient: s, endpoints: c.endpoints}, nil
}

type countingStream struct {
	grpc.BidiStreamingClient[linkv1.DaemonFrame, linkv1.GatewayFrame]
	endpoints *atomic.Int32
	pending   bool
}

func (s *countingStream) Recv() (*linkv1.GatewayFrame, error) {
	if s.pending {
		s.pending = false
		s.endpoints.Add(1)
	}
	f, err := s.BidiStreamingClient.Recv()
	s.pending = f.GetModelEndpoints() != nil
	return f, err
}

func (e *env) startDaemon(agentID string, op *fakeadapter.Opener) {
	e.t.Helper()
	e.startDaemonBy(daemonclock.Real(), agentID, op)
}

func (e *env) startDaemonBy(clk daemonclock.Clock, agentID string, op *fakeadapter.Opener) {
	e.t.Helper()
	token, err := e.credKey.Issue(signedtoken.AudienceGateway, agentID, e.project, time.Now(), time.Now().Add(time.Hour))
	if err != nil {
		e.t.Fatal(err)
	}
	tools, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		e.t.Fatal(err)
	}
	log, user, paths := slog.New(slog.NewTextHandler(io.Discard, nil)), account.Current(), daemon.Paths{Root: e.t.TempDir()}
	if err := errors.Join(os.MkdirAll(paths.Workspace(), 0o755), os.MkdirAll(paths.Memory(), 0o755)); err != nil {
		e.t.Fatal(err)
	}
	script, err := setup.Open(setup.Options{Record: paths.SetupRecord(), Workspace: paths.Workspace(), User: user})
	if err != nil {
		e.t.Fatal(err)
	}
	gateway := countingClient{linkv1.NewDaemonGatewayClient(credentialed{e.gwConn, token}), &e.endpointFrames}
	d := daemon.New(daemon.Config{User: user, AgentID: agentID, Version: "0.1.0", Start: linkv1.Start_START_FIRST_BOOT,
		Tools: tools, ToolKey: []byte("test-tool-key"), Gateway: gateway, Open: op.Open, Clock: clk, Log: log, Setup: script,
		Workspace: paths.Workspace(), HomeRoot: paths.Sessions(), Memory: paths.Memory(),
		Directory: directory.New(directory.Options{AgentID: agentID, Copy: paths.PaddockHome(), Dir: paths.AgentDir(), Hook: "paddockd", User: user, Gateway: gateway, Log: log})})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()
	e.t.Cleanup(func() {
		cancel()
		<-done
	})
}

func (e *env) queueUserText(agentID, sessionID, text string) {
	e.t.Helper()
	storetest.Append(e.t, e.store.Log(agentID), &corev1.Event{SessionId: &sessionID, Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")},
		Data: &corev1.EventData{Data: &corev1.EventData_MessageQueued{MessageQueued: &corev1.MessageQueuedData{
			Message: &corev1.Message{Id: ids.New("msg"), Kind: "user.text", Content: &corev1.Message_Text{Text: &corev1.TextContent{Text: text}}, Metadata: &structpb.Struct{}}}}}})
}

func (e *env) configApplied(agentID, sessionID string, n int) map[string]map[string]any {
	e.t.Helper()
	var all []map[string]map[string]any
	waitFor(e.t, "session.config.applied", func() bool {
		all = e.configApplies(agentID, sessionID)
		return len(all) >= n
	})
	return all[n-1]
}

func (e *env) configApplies(agentID, sessionID string) []map[string]map[string]any {
	e.t.Helper()
	evs, _, err := e.store.Log(agentID).Read(e.ctx, eventstore.ReadOptions{Limit: 10,
		Filter: eventstore.Filter{SessionID: &sessionID, Types: []string{"session.config.applied"}}})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []map[string]map[string]any
	for _, ev := range evs {
		changes := map[string]map[string]any{}
		for _, c := range fakegateway.Changes(ev.GetData().GetSessionConfigApplied()) {
			changes[c.Change] = map[string]any{"action": c.Action, "to": c.To.AsInterface()}
			if c.Error != nil {
				changes[c.Change]["error"] = *c.Error
			}
		}
		out = append(out, changes)
	}
	return out
}

func (e *env) openSession(agentID string) (*fakeadapter.Adapter, string) {
	e.t.Helper()
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	e.startDaemon(agentID, op)
	a, sessionID, start := e.startTurn(agentID, op, "")
	start.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser))
	return a, sessionID
}

func (e *env) startTurn(agentID string, op *fakeadapter.Opener, harness string) (*fakeadapter.Adapter, string, *fakeadapter.Call) {
	e.t.Helper()
	sessionID := ids.New("ses")
	if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: harness,
		Metadata: &structpb.Struct{}, Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
		e.t.Fatal(err)
	}
	e.queueUserText(agentID, sessionID, "review the PR")
	a := op.Next(e.t)
	c := a.NextCall(e.t)
	if c.Method != "StartTurn" {
		e.t.Fatalf("call %s", c.Method)
	}
	return a, sessionID, c
}

func TestTemplateSkillReachesTheDaemon(t *testing.T) {
	e := newEnv(t)
	doc := strings.Replace(reviewer("claude-sonnet-5-5"), "  skills: []", "  skills:\n    - name: review\n      path: skills/review", 1)
	doc = strings.Replace(doc, "  mcp_servers: []", "  mcp_servers:\n    - name: lint\n      kind: stdio\n      command: lint-mcp\n      args: [\"--stdio\", \"$${HOME}\"]", 1)
	files := map[string]string{"AGENTS.md": "Review.", "skills/review/SKILL.md": "# Review\n", "skills/review/notes/checklist.md": "- tests\n"}
	e.want(e.createVersion("reviewer", bundle(t, doc, files)), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	a, sessionID := e.openSession(agentID)

	changes := e.configApplied(agentID, sessionID, 1)
	skill := changes["skills.review"]
	if skill == nil || skill["action"] != "added" || skill["error"] != nil {
		t.Fatalf("skills.review in %v", changes)
	}
	if to := skill["to"]; get(to, "enabled") != true || !reflect.DeepEqual(get(to, "files"), map[string]any{}) {
		t.Fatalf("skills.review to %v", to)
	}
	if mcp := changes["mcpServers.lint"]; mcp == nil || mcp["action"] != "added" || mcp["error"] != nil {
		t.Fatalf("mcpServers.lint in %v", changes)
	}

	st := a.State()
	i := slices.IndexFunc(st.Skills, func(s *corev1.SkillConfig) bool { return s.Name == "review" })
	if i < 0 || !st.Skills[i].Enabled || string(st.Skills[i].Files["SKILL.md"]) != "# Review\n" || string(st.Skills[i].Files["notes/checklist.md"]) != "- tests\n" {
		t.Fatalf("the harness's skills %+v", st.Skills)
	}
	j := slices.IndexFunc(st.McpServers, func(m *corev1.MCPServerConfig) bool { return m.Name == "lint" })
	if j < 0 || st.McpServers[j].Command != "lint-mcp" || !slices.Equal(st.McpServers[j].GetArgs().GetValues(), []string{"--stdio", "${HOME}"}) {
		t.Fatalf("the harness's MCP servers %+v", st.McpServers)
	}
}

func TestTemplatePluginIsAppliedOnce(t *testing.T) {
	e := newEnv(t)
	doc := strings.Replace(reviewer("claude-sonnet-5-5"), "  marketplaces: []\n  plugins: []",
		"  marketplaces:\n    - name: tools\n      source: acme/tools\n  plugins:\n    - name: fmt\n      source: tools", 1)
	e.want(e.createVersion("reviewer", bundle(t, doc, map[string]string{"AGENTS.md": "Review."})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	a, sessionID := e.openSession(agentID)

	first := e.configApplied(agentID, sessionID, 1)
	p := first["plugins.fmt"]
	if p == nil || p["action"] != "added" || p["error"] != nil || p["to"].(map[string]any)["source"] != "tools" || first["plugins.fmt@tools"] != nil {
		t.Fatalf("plugins in %v", first)
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + agentID + "/config",
		body: map[string]any{"model": "claude-opus-5-5"}}), 200, "")
	var later []map[string]map[string]any
	waitFor(t, "the apply of the model change", func() bool {
		later = e.configApplies(agentID, sessionID)[1:]
		return slices.ContainsFunc(later, func(c map[string]map[string]any) bool { return c["model"] != nil })
	})
	for _, c := range later {
		for k := range c {
			if strings.HasPrefix(k, "plugins.") || strings.HasPrefix(k, "marketplaces.") {
				t.Fatalf("a later apply changes %s: %v", k, c)
			}
		}
	}
	st := a.State()
	if i := slices.IndexFunc(st.Plugins, func(p *corev1.PluginConfig) bool { return p.Name == "fmt" }); i < 0 || st.Plugins[i].Source == nil || *st.Plugins[i].Source != "tools" {
		t.Fatalf("the harness's plugins %+v", st.Plugins)
	}
}

func TestPiDefaultTemplateKeepsClaudeCodeFields(t *testing.T) {
	e := newEnv(t)
	doc := strings.Replace(reviewer("claude-sonnet-5-5"), "harness: claude-code", "harness: pi", 1)
	doc = strings.Replace(doc, "permission_mode: bypass", "permission_mode: workspace", 1)
	doc = strings.Replace(doc, "  marketplaces: []\n  plugins: []",
		"  marketplaces:\n    - name: tools\n      source: acme/tools\n  plugins:\n    - name: fmt\n      source: tools", 1)
	e.want(e.createVersion("reviewer", bundle(t, doc, map[string]string{"AGENTS.md": "Review."})), 200, "")
	agentID := e.createAgent(map[string]any{"template": "reviewer@1"})["id"].(string)
	own := e.config(agentID)["agent"].(map[string]any)
	if own["rules"].(map[string]any)["allow"].([]any)[0] != "Bash(git:*)" || own["permissionMode"] != "workspace" ||
		own["plugins"].([]any)[0].(map[string]any)["name"] != "fmt" || own["marketplaces"].([]any)[0].(map[string]any)["name"] != "tools" {
		t.Fatalf("the agent's config %v", own)
	}
}

func codexFixtureDefault(a *fakeadapter.Adapter) {
	if a.Harness == "codex" {
		st := a.State()
		st.Model = proto.String("gpt-5.5")
		a.SetState(st)
	}
}

func TestEachHarnessReadsTheLiveInstructions(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	instruct := func(text string) string {
		r := e.do(call{method: "POST", pattern: "/v1/agents/{agentId}/commits", path: "/v1/agents/" + agentID + "/commits",
			body: map[string]any{"message": "say what to review", "files": map[string]any{"AGENTS.md": text}}})
		e.want(r, 200, "")
		return r.json(t)["id"].(string)
	}
	first := "# Reviewer\n\nReview each pull request and say what you found.\n"
	commit := instruct(first)
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	op.OnOpen = codexFixtureDefault
	e.startDaemon(agentID, op)
	files := map[string]string{"claude-code": "CLAUDE.md", "codex": "AGENTS.md", "pi": "AGENTS.md"}
	sessions := map[string]string{}
	for harness, file := range files {
		a, sessionID, c := e.startTurn(agentID, op, harness)
		sessions[harness] = sessionID
		if string(a.Harness) != harness {
			t.Fatalf("the session runs %s, want %s", a.Harness, harness)
		}
		e.wantMemoryFile(a, file, first)
		c.Return(nil)
		a.Emit(fakeadapter.Began(types.OriginUser),
			fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
		e.waitTurnEnded(agentID, sessionID, 1)
		e.waitOnCommit(agentID, sessionID, commit)
	}

	second := "# Reviewer\n\nReview each pull request and list the risks.\n"
	commit = instruct(second)
	for harness, file := range files {
		e.waitOnCommit(agentID, sessions[harness], commit)
		e.queueUserText(agentID, sessions[harness], "review it again")
		a := op.Next(t)
		if string(a.Harness) != harness {
			t.Fatalf("reopened %s, want %s", a.Harness, harness)
		}
		if c := a.NextCall(t); c.Method != "StartTurn" {
			t.Fatalf("call %s", c.Method)
		}
		e.wantMemoryFile(a, file, second)
	}
}

func (e *env) wantMemoryFile(a *fakeadapter.Adapter, file, instructions string) {
	e.t.Helper()
	facts, err := a.Facts(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	path := filepath.Join(a.Launch.Home, file)
	if files := facts.GetContext().GetMemoryFiles().GetValues(); len(files) != 1 || files[0].Path != path {
		e.t.Fatalf("%s loaded the memory files %+v, want %s", a.Harness, files, path)
	}
	want := agentdir.Prompt(true) + "\n" + instructions
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		e.t.Fatalf("%s: %s = %q, %v, want %q", a.Harness, file, got, err, want)
	}
}

func (e *env) waitOnCommit(agentID, sessionID, commit string) {
	e.t.Helper()
	var on string
	waitFor(e.t, "the session on "+commit[:7], func() bool {
		evs, _, err := e.store.Log(agentID).Read(e.ctx, eventstore.ReadOptions{Limit: 100,
			Filter: eventstore.Filter{SessionID: &sessionID, Types: []string{"session.config.applied"}}})
		if err != nil {
			e.t.Fatal(err)
		}
		if len(evs) == 0 {
			return false
		}
		on = evs[len(evs)-1].GetData().GetSessionConfigApplied().GetCommit()
		return on == commit
	})
}

func TestRetriedStreamOnWatchReconnectAndReplay(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	op.OnOpen = codexFixtureDefault
	e.startDaemon(agentID, op)
	a, sessionID, start := e.startTurn(agentID, op, "codex")
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	sub := storetest.Read(ctx, t, e.store.Log(agentID), 0, eventstore.Filter{SessionID: &sessionID})
	live, replay := view.New(sessionID), view.New(sessionID)
	through := func(typ string) *corev1.Event {
		t.Helper()
		for {
			it, err := sub.Next()
			if err != nil {
				t.Fatalf("reading through %s: %v", typ, err)
			}
			var ev *corev1.Event
			switch {
			case it.Event != nil:
				ev = it.Event
			case it.Live != nil:
				ev = it.Live.Event
			default:
				t.Fatalf("empty subscription item before %s", typ)
			}
			live.Apply(ev)
			if it.Event != nil {
				replay.Apply(ev)
			}
			if ev.Type == typ {
				return ev
			}
		}
	}
	start.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser))
	through("message.accepted")
	path := "/v1/sessions/" + sessionID + "/watch"
	watch := e.watch(ctx, path)
	var cursor string
	for f := range watch {
		if f.event == "synced" {
			cursor = f.data["cursor"].(string)
			break
		}
	}
	delta := func(text string) *corev1.MessagePartialData {
		return &corev1.MessagePartialData{MessageId: "draft", Kind: "assistant.text", Text: text}
	}
	a.Emit(fakeadapter.On("main", delta("par")))
	partial := through("message.partial")
	id := partial.GetData().GetMessagePartial().GetMessageId()
	wantItem := func(ch <-chan watchFrame, state, text string) {
		t.Helper()
		for f := range ch {
			if item, ok := f.data["item"].(map[string]any); ok && item["id"] == id {
				if state == "superseded" && item["state"] == "streaming" {
					continue
				}
				if item["state"] != state || get(item, "message", "text") != text {
					t.Fatalf("watch item %v, want %s %q", item, state, text)
				}
				return
			}
			if f.event == "synced" {
				break
			}
		}
		t.Fatalf("watch did not send %s as %s", id, state)
	}
	wantItem(watch, "streaming", "par")
	a.Emit(fakeadapter.On("main", delta("tial")), fakeadapter.On("main", &corev1.SessionErrorRaisedData{Type: "rate_limited", Retrying: true}))
	through("session.error.raised")
	live.Apply(partial)
	wantSuperseded := func() {
		t.Helper()
		for name, fold := range map[string]*view.Fold{"live": live, "replay": replay} {
			item, ok := fold.Item(partial.GetTurnId(), id)
			if !ok || item.GetState() != "superseded" || item.GetMessage().GetAssistantText().GetText() != "partial" {
				t.Fatalf("%s: expected the superseded draft %s, got %v", name, id, item)
			}
		}
	}
	wantSuperseded()
	wantItem(watch, "superseded", "partial")
	wantItem(e.watch(ctx, path+"?since="+url.QueryEscape(cursor)), "superseded", "partial")
	a.Emit(fakeadapter.Finished("main", fakeadapter.Message(types.KindAssistantText, "", `{"text":"answer"}`)),
		fakeadapter.Over("main", types.OutcomeCompleted))
	through("session.turn.ended")
	turn, _ := replay.Turn(partial.GetTurnId())
	if slices.ContainsFunc(turn.GetItems(), func(it *publicv1.Item) bool { return it.GetState() == "unfinished" }) {
		t.Fatalf("completed turn: %v", turn)
	}
	wantSuperseded()
}

func TestTheMarkersOfAConfigShowNoMoreThanTheConfig(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	e.startDaemon(agentID, op)
	a, sessionID, start := e.startTurn(agentID, op, "claude-code")
	start.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser), fakeadapter.Over("main", types.OutcomeCompleted))
	path, reader := "/v1/sessions/"+sessionID, e.token(agentID, map[string]any{"author": map[string]any{"id": "usr_reader"}})
	read := func(what string) map[string]any {
		t.Helper()
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}" + what, path: path + what, cred: reader})
		e.want(r, 200, "")
		return r.json(t)
	}
	var each func(v any, do func(string))
	each = func(v any, do func(string)) {
		switch v := v.(type) {
		case string:
			do(v)
		case []any:
			for _, x := range v {
				each(x, do)
			}
		case map[string]any:
			for k, x := range v {
				do(k)
				each(x, do)
			}
		}
	}
	shown := map[string]bool{}
	each(read("/config"), func(s string) { shown[s] = true })
	for i, at := range []string{"OLD", "NEW"} {
		e.want(e.patch(sessionConfig, path+"/config", map[string]any{"env": map[string]any{"TOKEN": at},
			"mcpServers": map[string]any{"docs": map[string]any{"kind": "http", "url": "https://mcp.example.com", "headers": map[string]any{"Authorization": "Bearer ${secrets." + at + "_DOCS}"}},
				"db": map[string]any{"kind": "stdio", "command": "db", "env": map[string]any{"PASSWORD": "${secrets." + at + "_DB}"}}},
			"skills": map[string]any{"review": map[string]any{"files": map[string]any{"SKILL.md": []byte("# " + at)}}}}), 200, "")
		each(read("/config"), func(s string) { shown[s] = true })
		e.configApplied(agentID, sessionID, i+2)
	}
	markers := map[string]int{}
	for _, m := range read("/view")["markers"].([]any) {
		markers[get(m, "type").(string)]++
		for _, field := range []string{"from", "to", "config"} {
			each(get(m, "data", field), func(s string) {
				if !shown[s] {
					t.Errorf("%s of %s shows %q, which the config does not", field, get(m, "type"), s)
				}
			})
		}
	}
	if markers["session.config.updated"] != 2 || markers["session.config.applied"] < 3 {
		t.Fatalf("the markers are %v", markers)
	}
}

func TestModelMessagesOnWatchAndReconnect(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	e.startDaemon(agentID, op)
	a, sessionID, start := e.startTurn(agentID, op, "claude-code")
	start.Return(nil)
	path := "/v1/sessions/" + sessionID
	read := func(suffix string) map[string]any {
		t.Helper()
		resource, _, _ := strings.Cut(suffix, "?")
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}" + resource, path: path + suffix})
		e.want(r, 200, "")
		return r.json(t)
	}
	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	watch := e.watch(ctx, path+"/watch")
	next := func(ch <-chan watchFrame, kind string) map[string]any {
		t.Helper()
		for f := range ch {
			if f.event == kind {
				return f.data
			}
			switch f.event {
			case "snapshot", "item", "delta", "synced":
				t.Fatalf("watch: got %s %v before %s", f.event, f.data, kind)
			}
		}
		t.Fatalf("watch ended before %s", kind)
		return nil
	}
	block := func(v any, group string, index int) {
		t.Helper()
		if get(v, "modelMessageId") != group || get(v, "blockIndex") != float64(index) {
			t.Fatalf("want %s block %d, got %v", group, index, v)
		}
	}
	next(watch, "snapshot")
	next(watch, "synced")
	a.Emit(fakeadapter.Conversation("conversation"),
		fakeadapter.Began(types.OriginUser))
	if head := next(watch, "turn"); !reflect.DeepEqual(get(head, "turn", "modelMessageStops"), map[string]any{}) {
		t.Fatalf("new turn: %v", head)
	}
	input := next(watch, "item")["item"]
	a.Emit(fakeadapter.On("main", &corev1.MessagePartialData{MessageId: "first", Kind: "assistant.text", Text: "o", ModelMessageId: proto.String("m1"), BlockIndex: proto.Int64(0)}))
	first := next(watch, "item")
	block(first["item"], "m1", 0)
	if first["cursor"] != nil || get(first, "item", "message", "kind") != "assistant.text" || get(first, "item", "state") != "streaming" || get(first, "item", "message", "text") != "o" {
		t.Fatalf("first token: %v", first)
	}
	text := fakeadapter.On("main", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantText, "first", `{"text":"ok"}`), ModelMessageId: proto.String("m1"), BlockIndex: proto.Int64(0)})
	a.Emit(text)
	body := next(watch, "item")["item"].(map[string]any)
	bodyID := body["id"].(string)
	block(body, "m1", 0)
	if bodyID != get(first, "item", "id") || !strings.HasPrefix(bodyID, "msg_") || get(body, "message", "kind") != "assistant.text" ||
		body["state"] != "complete" || get(body, "message", "text") != "ok" || get(body, "message", "phase") != nil {
		t.Fatalf("completed text: %v", body)
	}
	a.Emit(fakeadapter.On("main", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantToolCall, "spawn", `{"tool":"subagent","rawName":"Agent","input":{}}`), ModelMessageId: proto.String("m1"), BlockIndex: proto.Int64(2)}))
	call := next(watch, "item")
	block(call["item"], "m1", 2)
	cursor := call["cursor"].(string)
	const events = "/events?types=message.created,session.model_message.stopped"
	before := read(events)["data"].([]any)
	if len(before) != 2 || get(before[0], "data", "message", "id") != bodyID || get(before[1], "data", "message", "id") != get(call, "item", "id") {
		t.Fatalf("messages before stop: %v", before)
	}
	block(get(before[0], "data"), "m1", 0)
	block(get(before[1], "data"), "m1", 2)
	a.Emit(fakeadapter.On("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "tool_use"}))
	stopped := next(watch, "turn")
	if get(stopped, "turn", "id") != body["turnId"] || !reflect.DeepEqual(get(stopped, "turn", "modelMessageStops"), map[string]any{"m1": "tool_use"}) || get(stopped, "turn", "items") != nil {
		t.Fatalf("stop update: %v", stopped)
	}
	after := read(events)["data"].([]any)
	if len(after) != 3 || !reflect.DeepEqual(after[:2], before) || get(after[2], "type") != "session.model_message.stopped" ||
		get(after[2], "threadId") != "main" || get(after[2], "turnId") != body["turnId"] ||
		!reflect.DeepEqual(get(after[2], "data"), map[string]any{"modelMessageId": "m1", "stopReason": "tool_use"}) {
		t.Fatalf("expected one appended stop, got %v", after)
	}
	block(get(after[0], "data"), "m1", 0)
	block(get(after[1], "data"), "m1", 2)
	resumed := e.watch(ctx, path+"/watch?since="+url.QueryEscape(cursor))
	replay, synced := next(resumed, "turn"), next(resumed, "synced")
	if !reflect.DeepEqual(replay["turn"], stopped["turn"]) || synced["cursor"] == cursor || synced["cursor"] != stopped["cursor"] {
		t.Fatalf("stop replay: %v at %v, live: %v", replay, synced, stopped)
	}

	text = fakeadapter.On("main", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantText, "", `{"text":"ok"}`), ModelMessageId: proto.String("m3"), BlockIndex: proto.Int64(0)})
	a.Emit(fakeadapter.On("child", &corev1.SessionThreadStartedData{Kind: "subagent", ParentThreadId: proto.String("main"), SpawnedBy: &corev1.MessageRef{MessageId: "spawn"}}),
		fakeadapter.On("child", &corev1.SessionTurnStartedData{}),
		fakeadapter.On("child", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantReason, "", `{"text":"why"}`), ModelMessageId: proto.String("m1")}),
		fakeadapter.On("child", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m1", StopReason: "end_turn"}),
		fakeadapter.Over("child", types.OutcomeCompleted),
		fakeadapter.Finished("main", fakeadapter.Message(types.KindAssistantToolResult, "", `{"tool":"subagent","output":"done","isError":false}`, "spawn")),
		fakeadapter.On("main", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantToolCall, "search", `{"tool":"web_search","rawName":"web_search","input":{}}`), ModelMessageId: proto.String("m2"), BlockIndex: proto.Int64(0)}),
		fakeadapter.On("main", &corev1.SessionModelMessageStoppedData{ModelMessageId: "m2", StopReason: "tool_use"}),
		fakeadapter.On("main", &corev1.MessageCreatedData{Message: fakeadapter.Message(types.KindAssistantToolResult, "", `{"tool":"web_search","output":[],"isError":false}`, "search"), ModelMessageId: proto.String("m2"), BlockIndex: proto.Int64(1)}),
		fakeadapter.On("main", &corev1.SessionRunEndedData{Subtype: "success", Text: proto.String("one")}),
		text,
		fakeadapter.On("main", &corev1.SessionRunEndedData{Subtype: "success", Text: proto.String("two")}),
		fakeadapter.On("main", &corev1.SessionTurnEndedData{Outcome: "completed", Summary: &corev1.TurnStats{Usage: &corev1.Usage{}, StopReason: proto.String("end_turn")}}))
	heads := map[string]map[string]any{}
	items := map[string]any{get(input, "id").(string): input, bodyID: body}
	for f := range watch {
		switch f.event {
		case "snapshot", "delta":
			t.Fatalf("unexpected %s: %v", f.event, f.data)
		case "item":
			it := f.data["item"].(map[string]any)
			if it["id"] == bodyID || reflect.DeepEqual(it, call["item"]) {
				t.Fatalf("unchanged block sent again: %v", it)
			}
			items[it["id"].(string)] = it
		case "turn":
			if h := f.data["turn"].(map[string]any); h["state"] == "completed" {
				heads[h["threadId"].(string)] = h
			}
		}
		if len(heads) == 2 {
			break
		}
	}
	if len(heads) != 2 {
		t.Fatalf("watch ended before both turns completed: %v", heads)
	}
	for thread, head := range heads {
		page := read("/history?threadId=" + thread)["turns"].([]any)
		if len(page) != 1 || thread == "main" && !reflect.DeepEqual(page, read("/view")["turns"]) {
			t.Fatalf("unexpected %s history: %v", thread, page)
		}
		var ordered []any
		for _, it := range get(page[0], "items").([]any) {
			ordered = append(ordered, items[get(it, "id").(string)])
		}
		head["items"] = ordered
		if !reflect.DeepEqual(head, page[0]) {
			t.Fatalf("watch turn %v, history %v", head, page[0])
		}
	}
	main, child := heads["main"], heads["child"]
	blocks := main["items"].([]any)
	results := main["results"].([]any)
	if len(blocks) != 5 || !reflect.DeepEqual(blocks[1], body) || get(main, "stats", "stopReason") != "end_turn" ||
		!reflect.DeepEqual(main["modelMessageStops"], map[string]any{"m1": "tool_use", "m2": "tool_use"}) {
		t.Fatalf("main turn: %v", main)
	}
	if len(results) != 2 || get(results[0], "data", "text") != "one" || get(results[1], "data", "text") != "two" || get(results[0], "id") == get(results[1], "id") {
		t.Fatalf("run results: %v", results)
	}
	if get(blocks[2], "id") != get(call, "item", "id") || get(blocks[2], "spawnedThreadId") != "child" || get(blocks[2], "result", "message", "output") != "done" ||
		get(blocks[2], "result", "modelMessageId") != nil || get(blocks[2], "result", "blockIndex") != nil {
		t.Fatalf("tool result: %v", blocks[2])
	}
	block(blocks[2], "m1", 2)
	block(blocks[3], "m2", 0)
	block(get(blocks[3], "result"), "m2", 1)
	block(blocks[4], "m3", 0)
	if get(blocks[3], "message", "kind") != "assistant.tool_call" || get(blocks[4], "message", "text") != "ok" || get(blocks[4], "id") == bodyID {
		t.Fatalf("pure tool and next run: %v", blocks[3:])
	}
	reason := child["items"].([]any)
	if len(reason) != 1 || get(reason[0], "message", "kind") != "assistant.reason" || get(reason[0], "modelMessageId") != "m1" || get(reason[0], "blockIndex") != nil ||
		!reflect.DeepEqual(child["modelMessageStops"], map[string]any{"m1": "end_turn"}) {
		t.Fatalf("child turn: %v", child)
	}
}

func TestCodexDefaultNeedsAnExactRoute(t *testing.T) {
	deployment := modelcatalog.FromFile(catalogtest.Models(t, modelcatalog.Provider{Name: "primary", Protocols: []string{"openai"}, Models: []string{"gpt-6.3-astra"}}))
	if _, known := deployment.Lookup("gpt-5.5"); !known {
		t.Fatal("fixture requires metadata without a deployment binding")
	}
	e := newCatalogEnv(t, deployment)
	for n := range 105 {
		e.modelProvider(fmt.Sprintf("a%d", n+1), "openai", "other")
	}
	e.modelProvider("byok", "openai", "gpt-5.5")
	agentID := e.createAgent(nil)["id"].(string)
	sessionID := ids.New("ses")
	if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: "codex", Metadata: &structpb.Struct{}, Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
		t.Fatal(err)
	}
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	op.OnOpen = func(a *fakeadapter.Adapter) { st := a.State(); st.Model = proto.String("gpt-5.5"); a.SetState(st) }
	e.startDaemon(agentID, op)
	e.queueUserText(agentID, sessionID, "missing route")
	a := op.Next(t)
	e.waitTurnEnded(agentID, sessionID, 1)
	a.NoCall(t)
	if got := e.failedTurnError(sessionID, "model_unavailable"); !strings.Contains(got, "gpt-5.5") || !strings.Contains(got, "config.model") {
		t.Fatalf("turn error: %s", got)
	}
	st, err := projection.SessionState(e.ctx, e.pool, sessionID, 0)
	if err != nil || st.GetConfig().GetModel() != "" || st.GetLastApplied().GetModel() != "" || len(st.GetQueued()) != 0 {
		t.Fatalf("default became config or input was left queued: %v, %v", st, err)
	}
	e.want(e.do(call{method: "PATCH", pattern: "/v1/agents/{agentId}/config", path: "/v1/agents/" + agentID + "/config", body: map[string]any{"model": "byok/gpt-5.5"}}), 200, "")
	e.queueUserText(agentID, sessionID, "only new input")
	c := a.NextCall(t)
	if c.Method != "StartTurn" || len(c.Messages) != 1 || !strings.Contains(c.Messages[0].GetText().GetText(), "only new input") || a.State().GetModel() != "byok/gpt-5.5" {
		t.Fatalf("call %s %v on %s", c.Method, c.IDs(), a.State().GetModel())
	}
	c.Return(nil)
}

func TestModelUnavailableEndsTheNextTurn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		harness   string
		config    *corev1.LayerConfig
		connected bool
	}{
		{"model, deleted before the daemon connects", "claude-code", &corev1.LayerConfig{Model: proto.String("byok/m1")}, false},
		{"model, deleted while the daemon is connected", "claude-code", &corev1.LayerConfig{Model: proto.String("byok/m1")}, true},
		{"small model, deleted while the daemon is connected", "claude-code", &corev1.LayerConfig{SmallModel: proto.String("byok/m1")}, true},
		{"native, deleted while the daemon is connected", "native", &corev1.LayerConfig{Model: proto.String("byok/m1"), PermissionMode: proto.String("bypass")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			providers := "/v1/projects/" + e.project + "/model-providers"
			e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: providers,
				body: map[string]any{"name": "byok", "protocols": []string{"openai", "anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1"}}}), 200, "")
			agentID := e.createAgent(nil)["id"].(string)
			sessionID := ids.New("ses")
			if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: tc.harness,
				Config: tc.config, Metadata: &structpb.Struct{},
				Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
				t.Fatal(err)
			}
			op := fakeadapter.NewOpener(fakeadapter.AllCaps)
			if tc.connected {
				e.startDaemon(agentID, op)
				e.queueUserText(agentID, sessionID, "first")
				a := op.Next(t)
				c := a.NextCall(t)
				if c.Method != "StartTurn" {
					t.Fatalf("call %s", c.Method)
				}
				c.Return(nil)
				a.Emit(fakeadapter.Began(types.OriginUser),
					fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
				e.waitTurnEnded(agentID, sessionID, 1)
			}
			e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: providers + "/byok"}), 204, "")
			if !tc.connected {
				e.startDaemon(agentID, op)
			}
			e.queueUserText(agentID, sessionID, "hello")
			want := 1
			if tc.connected {
				want = 2
			}
			e.waitTurnEnded(agentID, sessionID, want)
			if got := e.failedTurnError(sessionID, "model_unavailable"); got != remedy.NoProvider("byok/m1", tc.harness) {
				t.Fatalf("the turn's error %q", got)
			}
			st, err := projection.SessionState(e.ctx, e.pool, sessionID, 0)
			if err != nil || st.GetConfig().GetModel() != tc.config.GetModel() || st.GetConfig().GetSmallModel() != tc.config.GetSmallModel() {
				t.Fatalf("the session's config %v, %v", st.GetConfig(), err)
			}
		})
	}
}

func TestModelUnavailableEndsAHeldTurn(t *testing.T) {
	e := newEnv(t)
	providers := "/v1/projects/" + e.project + "/model-providers"
	e.want(e.do(call{method: "POST", pattern: "/v1/projects/{projectId}/model-providers", path: providers,
		body: map[string]any{"name": "byok", "protocols": []string{"openai", "anthropic"}, "baseUrl": e.provider.srv.URL, "apiKey": goodKey, "models": []string{"m1"}}}), 200, "")
	agentID := e.createAgent(nil)["id"].(string)
	sessionID := ids.New("ses")
	if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: "claude-code",
		Config: &corev1.LayerConfig{Model: proto.String("byok/m1")}, Metadata: &structpb.Struct{},
		Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
		t.Fatal(err)
	}
	op := fakeadapter.NewOpener(types.Capabilities{})
	e.startDaemon(agentID, op)
	e.queueUserText(agentID, sessionID, "first")
	a := op.Next(t)
	c := a.NextCall(t)
	if c.Method != "StartTurn" {
		t.Fatalf("call %s", c.Method)
	}
	c.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser))
	e.queueUserText(agentID, sessionID, "held")
	before := e.endpointFrames.Load()
	e.want(e.do(call{method: "DELETE", pattern: "/v1/projects/{projectId}/model-providers/{name}", path: providers + "/byok"}), 204, "")
	waitFor(t, "the model endpoints without byok", func() bool { return e.endpointFrames.Load() > before })
	a.Emit(fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
	e.waitTurnEnded(agentID, sessionID, 2)
	if got := e.failedTurnError(sessionID, "model_unavailable"); got != remedy.NoProvider("byok/m1", "claude-code") {
		t.Fatalf("the held turn's error %q", got)
	}
}

func TestQueuedAndFailedErrorViews(t *testing.T) {
	e := newEnv(t)
	agentID := e.createAgent(nil)["id"].(string)
	sessionID := ids.New("ses")
	if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: "claude-code", Metadata: &structpb.Struct{}, Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
		t.Fatal(err)
	}
	op := fakeadapter.NewOpener(fakeadapter.AllCaps)
	e.startDaemon(agentID, op)
	e.queueUserText(agentID, sessionID, "first")
	a := op.Next(t)
	c := a.NextCall(t)
	servers := []*corev1.LiveMCPServer{{Name: "local", State: string(types.MCPLoaded), Env: &corev1.StringMap{Values: map[string]string{"VALUE": "MASK7"}}}}
	a.Emit(fakeadapter.On("main", &corev1.SessionHarnessChangedData{Sections: &corev1.HarnessSections{McpServers: &corev1.LiveMCPServerList{Values: servers}}}))
	c.Return(errors.New("cannot launch MASK7"))
	view := func() string {
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/view", path: "/v1/sessions/" + sessionID + "/view"})
		e.want(r, 200, "")
		return string(r.body)
	}
	waitFor(t, "a queued error outside a turn", func() bool { return strings.Contains(view(), "cannot launch [redacted]") })
	if got := view(); strings.Contains(got, "MASK7") || !strings.Contains(got, `"turns":[]`) || !strings.Contains(got, `"turnId":null`) {
		t.Fatalf("queued view %s", got)
	}
	e.queueUserText(agentID, sessionID, "trigger")
	c = a.NextCall(t)
	if len(c.IDs()) != 2 {
		t.Fatalf("queued inputs %v", c.IDs())
	}
	c.Return(nil)
	a.Emit(fakeadapter.Began(types.OriginUser), fakeadapter.On("main", &corev1.SessionTurnEndedData{Outcome: "failed", Error: &corev1.HarnessError{Type: "harness_failed", Message: "final MASK7"}}))
	e.waitTurnEnded(agentID, sessionID, 1)
	if got := e.failedTurnError(sessionID, "harness_failed"); got != "final [redacted]" || strings.Contains(view(), "MASK7") {
		t.Fatalf("turn cause %q", got)
	}
}

// TestTurnThatCannotStartShowsItsCause: a turn whose session's cwd does not
// exist, or whose harness cannot be opened, is failed in the session view with
// its cause as the turn's error and as the turn's one error item.
func TestTurnThatCannotStartShowsItsCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cwd   *string
		open  error
		cause string
	}{
		{"cwd missing", proto.String("missing"), nil, "/workspace/missing does not exist"},
		{"open failed", nil, errors.New("the harness CLI is not installed"), "the harness CLI is not installed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			agentID := e.createAgent(nil)["id"].(string)
			sessionID := ids.New("ses")
			if _, err := e.control.CreateSession(e.ctx, control.CreateSession{AgentID: agentID, SessionID: sessionID, EventID: ids.New("evt"), Harness: "claude-code",
				Cwd: tc.cwd, Metadata: &structpb.Struct{}, Requester: control.Requester{Actor: &corev1.Actor{Kind: "user", Id: proto.String("usr_1")}}}); err != nil {
				t.Fatal(err)
			}
			op := fakeadapter.NewOpener(fakeadapter.AllCaps)
			if tc.open != nil {
				op.FailNext(tc.open)
			}
			e.startDaemon(agentID, op)
			e.queueUserText(agentID, sessionID, "hello")
			e.waitTurnEnded(agentID, sessionID, 1)
			if got := e.failedTurnError(sessionID, "harness_failed"); !strings.HasSuffix(got, tc.cause) {
				t.Fatalf("the turn's error %q, want it to end with %q", got, tc.cause)
			}
		})
	}
}

// TestNobodySeesAnIdleProcessEnd: a watch gets no frame of it, and the facts that its harness said last still answer.
func TestNobodySeesAnIdleProcessEnd(t *testing.T) {
	e := newEnv(t)
	agentID, op, clk := e.createAgent(nil)["id"].(string), fakeadapter.NewOpener(fakeadapter.AllCaps), daemonclock.NewFake(time.Now())
	e.startDaemonBy(clk, agentID, op)
	a, sessionID, start := e.startTurn(agentID, op, "claude-code")
	start.Return(nil)
	a.Says(func(f *corev1.LiveFacts) { f.Model = proto.String("the last") })
	a.Emit(fakeadapter.Began(types.OriginUser), fakeadapter.Over(types.MainThreadID, types.OutcomeCompleted))
	path := "/v1/sessions/" + sessionID
	model := func() any {
		r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/view", path: path + "/view"})
		e.want(r, 200, "")
		return get(r.json(t), "live", "facts", "model")
	}
	e.waitTurnEnded(agentID, sessionID, 1)
	waitFor(t, "the facts", func() bool { return model() == "the last" })

	ctx, cancel := context.WithTimeout(e.ctx, wait)
	defer cancel()
	watch := e.watch(ctx, path+"/watch")
	for f := range watch {
		if f.event == "synced" {
			break
		}
	}
	waitFor(t, "the end of the process", func() bool { clk.Advance(time.Minute); return a.Closed() })
	if got := model(); got != "the last" {
		t.Fatalf("then the model is %v", got)
	}
	e.queueUserText(agentID, sessionID, "still there?")
	if f := <-watch; get(f.data, "session", "summary", "queued") != 1.0 {
		t.Fatalf("before the next message came the watch was told %s %v", f.event, f.data)
	}
	op.Next(t)
}

func (e *env) failedTurnError(sessionID, reason string) string {
	e.t.Helper()
	r := e.do(call{method: "GET", pattern: "/v1/sessions/{sessionId}/view", path: "/v1/sessions/" + sessionID + "/view"})
	e.want(r, 200, "")
	type said struct{ Type, Message string }
	var view struct {
		Turns []struct {
			ID     string  `json:"id"`
			State  string  `json:"state"`
			Reason *string `json:"reason"`
			Error  *said   `json:"error"`
			Items  []struct {
				Type string `json:"type"`
				Data said   `json:"data"`
			} `json:"items"`
		} `json:"turns"`
	}
	if err := json.Unmarshal(r.body, &view); err != nil {
		e.t.Fatal(err)
	}
	if len(view.Turns) == 0 {
		e.t.Fatalf("view %s", r.body)
	}
	turn := view.Turns[len(view.Turns)-1]
	if turn.State != "failed" || turn.Reason == nil || *turn.Reason != reason || turn.Error == nil || turn.Error.Type != reason {
		e.t.Fatalf("turn %s", r.body)
	}
	var errs []said
	for _, it := range turn.Items {
		if it.Type == "session.error.raised" {
			errs = append(errs, it.Data)
		}
	}
	if len(errs) != 1 || errs[0] != *turn.Error {
		e.t.Fatalf("turn %s error %v, error items %v", turn.ID, *turn.Error, errs)
	}
	return turn.Error.Message
}

func (e *env) waitTurnEnded(agentID, sessionID string, n int) (ended, raised *corev1.EventData) {
	e.t.Helper()
	waitFor(e.t, "the turn's end", func() bool {
		evs, _, err := e.store.Log(agentID).Read(e.ctx, eventstore.ReadOptions{Limit: 1000, Filter: eventstore.Filter{SessionID: &sessionID}})
		if err != nil {
			e.t.Fatal(err)
		}
		count := 0
		ended, raised = nil, nil
		for _, ev := range evs {
			switch ev.Type {
			case "session.error.raised":
				raised = ev.Data
			case "session.turn.ended":
				ended = ev.Data
				count++
			}
		}
		return count >= n
	})
	return ended, raised
}
