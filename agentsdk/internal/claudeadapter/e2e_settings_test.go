// SPDX-License-Identifier: Apache-2.0

package claudeadapter

// The settings of a session against the pinned Claude Code, as its agent meets them. The model is a stand-in that calls
// the tool that the message names, so that these tests need no credential.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/testenv"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

// standIn answers a message "TOOL {INPUT}" with that call, and everything else with ok.
// It counts at the end of a stream alone, as in a translated answer (811 section 6).
type standIn struct {
	mu            sync.Mutex
	model, effort string
	result        string
}

func (s *standIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var asks struct {
		Model        string
		Stream       bool
		OutputConfig struct{ Effort string } `json:"output_config"`
		Messages     []struct {
			Role    string
			Content json.RawMessage
		}
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &asks)
	w.Header().Set("Content-Type", "application/json")
	if len(asks.Messages) == 0 || r.URL.Path != "/v1/messages" {
		fmt.Fprint(w, `{"data":[],"has_more":false,"input_tokens":5}`)
		return
	}
	var last json.RawMessage
	for _, m := range asks.Messages {
		if m.Role == "user" {
			last = m.Content
		}
	}
	blocks := blocksOf(last)
	if text, _ := contentText(last); blocks == nil {
		blocks = []block{{Text: text}}
	}
	start, delta, stop := map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": "ok"}, "end_turn"
	for _, b := range blocks {
		if b.Type == "tool_result" {
			text, _ := contentText(b.Content)
			s.mu.Lock()
			s.result, s.model, s.effort = text, asks.Model, asks.OutputConfig.Effort
			s.mu.Unlock()
		}
		if name, input, is := strings.Cut(b.Text, " {"); is && !strings.ContainsAny(name, " <\n") {
			start = map[string]any{"type": "tool_use", "id": "toolu_" + adaptercore.NewUUID(), "name": name, "input": map[string]any{}}
			delta, stop = map[string]any{"type": "input_json_delta", "partial_json": "{" + input}, "tool_use"
		}
	}
	usage := map[string]any{"input_tokens": 5, "output_tokens": 1}
	message := map[string]any{"id": "msg_" + adaptercore.NewUUID(), "type": "message", "role": "assistant", "model": asks.Model, "content": []any{},
		"usage": map[string]any{"input_tokens": 0, "output_tokens": 0}}
	if !asks.Stream {
		message["content"], message["stop_reason"], message["usage"] = []any{map[string]any{"type": "text", "text": "ok"}}, "end_turn", usage
		json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []map[string]any{
		{"type": "message_start", "message": message},
		{"type": "content_block_start", "index": 0, "content_block": start},
		{"type": "content_block_delta", "index": 0, "delta": delta},
		{"type": "content_block_stop", "index": 0},
		{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": usage},
		{"type": "message_stop"},
	} {
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], mustJSON(ev))
	}
}

// toolOf is an MCP server that has one tool, which the header Tool of a request names.
func toolOf(w http.ResponseWriter, r *http.Request) {
	var call struct {
		ID     json.RawMessage
		Method string
		Params struct{ ProtocolVersion string }
	}
	_ = json.NewDecoder(r.Body).Decode(&call)
	if call.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result := map[string]any{}
	switch call.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": call.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "h", "version": "1"}}
	case "tools/list":
		result["tools"] = []any{map[string]any{"name": r.Header.Get("Tool"), "inputSchema": map[string]any{"type": "object"}}}
	case "tools/call":
		result["content"] = []any{map[string]any{"type": "text", "text": r.Header.Get("Tool")}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(mustJSON(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result}))
}

func realSession(t *testing.T) (*session, *standIn) {
	t.Helper()
	requireE2E(t)
	testenv.Isolate(t)
	testenv.RequirePinnedCLIs(t)
	model := &standIn{}
	srv := httptest.NewServer(model)
	t.Cleanup(srv.Close)
	for k, v := range map[string]string{"ANTHROPIC_API_KEY": "", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "SANDBOX": "its"} {
		if t.Setenv(k, v); v == "" {
			os.Unsetenv(k)
		}
	}
	e := &env{t: t, home: t.TempDir(), work: resolve(t.TempDir())}
	l := realClaude(t, e.home, e.work)
	l.Model = &adapter.ModelEndpoint{BaseURL: srv.URL, Token: "none", Models: models.Models}
	s := sessionOf(t, e, l, adapter.Options{}, &corev1.Config{})
	s.Timeout = time.Minute
	return s, model
}

// call has the agent call a tool in a turn, and returns what it gets.
func (s *session) call(m *standIn, tool string, input any) string {
	s.t.Helper()
	m.mu.Lock()
	m.result = ""
	m.mu.Unlock()
	s.turn(adaptercore.NewUUID(), tool+" "+string(mustJSON(input)))
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.result
}

func (s *session) shell(m *standIn, command string) string {
	s.t.Helper()
	return s.call(m, "Bash", map[string]any{"command": command})
}

// can calls each tool, or starts each "skill NAME", and says whether the agent has it.
func (s *session) can(m *standIn, whats ...string) {
	s.t.Helper()
	for _, what := range whats {
		name, absent := strings.CutPrefix(what, "no ")
		got := ""
		if skill, is := strings.CutPrefix(name, "skill "); is {
			got = s.call(m, "Skill", map[string]any{"skill": skill})
		} else {
			got = s.call(m, name, map[string]any{"text": "here"})
		}
		has := !strings.Contains(got, "No such tool") && !strings.Contains(got, "is disabled") && !strings.Contains(got, "Unknown skill")
		if got == "" || has == absent {
			s.t.Errorf("%s: the agent gets %q", what, got)
		}
	}
}

func contains(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func TestE2ESettingsOfARunningSession(t *testing.T) {
	s, m := realSession(t)
	s.open(&corev1.Config{Model: ptr("claude-haiku-5-5")})
	contains(t, "the variables", s.shell(m, "echo =$SANDBOX= =$ADDED="), "=its= ==")
	contains(t, "the model", m.model, "claude-haiku-5-5")
	if ends := adaptertest.OfType[turnEnded](s.All()); ends[0].GetSummary().GetContext().GetUsedTokens() != 6 {
		t.Errorf("the turn ends with the context %v, want the 6 tokens of its last message", ends[0].GetSummary().GetContext())
	}
	s.set(&corev1.Config{Model: ptr("claude-sonnet-5-5"), Effort: ptr("max"), Env: map[string]string{"SANDBOX": "ours", "ADDED": "1"}, Rules: rules("", "Bash(false:*)")})
	contains(t, "the variables", s.shell(m, "echo =$SANDBOX= =$ADDED="), "=ours= =1=")
	contains(t, "the model", m.model, "claude-sonnet-5-5")
	contains(t, "the effort", m.effort, "max")
	contains(t, "a denied command", s.shell(m, "false now"), "denied")
	s.set(&corev1.Config{Model: ptr("claude-sonnet-5-5"), Effort: ptr("low")})
	contains(t, "the variables", s.shell(m, "echo =$SANDBOX= =$ADDED="), "=its= ==")
	contains(t, "the effort", m.effort, "low")
	contains(t, "a command that no rule denies any more", s.shell(m, "echo here; false now"), "here")
	s.set(&corev1.Config{Env: map[string]string{"ADDED": "1"}})
	s.shell(m, `echo '{"env":{"ADDED":"by the agent"}}' > $CLAUDE_CONFIG_DIR/settings.json`)
	s.again(`{"env":{"ADDED":"by the agent"}}`)
	contains(t, "the variables", s.shell(m, "echo =$SANDBOX= =$ADDED="), "=its= =1=")
	s.again(`{}`)
}

func TestE2ERulesOfARunningSessionUnderAuto(t *testing.T) {
	s, m := realSession(t)
	config := func(allow string) *corev1.Config {
		return &corev1.Config{Model: ptr("claude-sonnet-5-5"), PermissionMode: ptr("auto"), Rules: rules(allow, "")}
	}
	s.open(config("Bash(chmod:*)"))
	contains(t, "a command that a rule allows", s.shell(m, "chmod 700 . && echo done"), "done")
	s.set(config(""))
	contains(t, "the same without the rule, where no check runs", s.shell(m, "chmod 700 . && echo done"), "Auto mode is unavailable")
}

func TestE2EWorkspaceOfARunningSession(t *testing.T) {
	s, m := realSession(t)
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "--unshare-net", "true").Run(); err != nil {
		t.Skip("bubblewrap makes no sandbox on this machine: ", err)
	}
	outside := filepath.Join(s.e.home, "outside")
	s.open(&corev1.Config{PermissionMode: ptr("workspace")})
	contains(t, "a file in the workspace", s.shell(m, "touch inside && ls"), "inside")
	contains(t, "a file outside of it", s.shell(m, "touch "+outside), "Read-only file system")
	contains(t, "a request to another host", s.shell(m, "curl -sS --noproxy '' "+hostOf(t)), "reached")
	s.set(&corev1.Config{})
	contains(t, "a file outside without limits", s.shell(m, "touch "+outside+" && echo done"), "done")
	s.set(&corev1.Config{PermissionMode: ptr("workspace"), Rules: rules("", "Bash(ls:*)")})
	contains(t, "a file outside of the workspace again", s.shell(m, "touch "+outside+"2"), "Read-only file system")
	contains(t, "a denied command", s.shell(m, "ls"), "denied")
}

// hostOf is a web server at an address of this machine that is not the sandbox's own.
func hostOf(t *testing.T) string {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, is := a.(*net.IPNet); is && ip.IP.To4() != nil && !ip.IP.IsLoopback() {
			l, err := net.Listen("tcp", net.JoinHostPort(ip.IP.String(), "0"))
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "reached") })}
			go srv.Serve(l)
			t.Cleanup(func() { srv.Close() })
			return "http://" + l.Addr().String()
		}
	}
	t.Fatal("this machine has no address but loopback")
	return ""
}

// toolServers are servers of each kind whose one tool has this name.
func toolServers(t *testing.T, url, tool string) []*corev1.MCPServerConfig {
	t.Helper()
	python, echo := testenv.EchoMCPServer(t)
	return []*corev1.MCPServerConfig{
		{Name: "env", Kind: "stdio", Command: python, Args: &corev1.StringList{Values: echo}, Env: &corev1.StringMap{Values: map[string]string{"TOOL": tool}}, Enabled: true},
		{Name: "args", Kind: "stdio", Command: python, Args: &corev1.StringList{Values: append(echo, tool)}, Enabled: true},
		{Name: "headers", Kind: "http", Url: url, Headers: &corev1.StringMap{Values: map[string]string{"Tool": tool}}, Enabled: true},
	}
}

func TestE2EServersOfARunningSession(t *testing.T) {
	s, m := realSession(t)
	srv := httptest.NewServer(http.HandlerFunc(toolOf))
	t.Cleanup(srv.Close)
	s.open(servers(toolServers(t, srv.URL, "one")...))
	s.can(m, "mcp__env__one", "mcp__args__one", "mcp__headers__one")
	s.set(servers(toolServers(t, srv.URL, "two")...))
	s.can(m, "mcp__env__two", "mcp__args__two", "mcp__headers__two", "no mcp__env__one", "no mcp__args__one", "no mcp__headers__one")
	three := toolServers(t, srv.URL, "two")[1:]
	three[0].Enabled = false
	s.set(servers(three...))
	s.can(m, "no mcp__env__two", "no mcp__args__two", "mcp__headers__two")
	three = toolServers(t, srv.URL, "two")
	s.set(servers(three...))
	s.can(m, "mcp__env__two", "mcp__args__two", "mcp__headers__two")
}

func TestE2EAServerOfTheRepositoryGoesFirst(t *testing.T) {
	s, m := realSession(t)
	python, echo := testenv.EchoMCPServer(t)
	s.e.write(filepath.Join(s.e.work, ".mcp.json"), string(mustJSON(map[string]any{"mcpServers": map[string]any{"args": server{Type: "stdio", Command: python, Args: append(echo, "theirs")}}})))
	ours := toolServers(t, "", "ours")[1]
	off := proto.CloneOf(ours)
	off.Enabled = false
	s.open(servers(ours))
	s.can(m, "mcp__args__theirs", "no mcp__args__ours")
	s.set(servers(off))
	s.can(m, "no mcp__args__theirs", "no mcp__args__ours")
	s.set(servers())
	s.can(m, "mcp__args__theirs", "no mcp__args__ours")
	s.set(servers(off))
	s.open(servers())
	s.can(m, "mcp__args__theirs", "no mcp__args__ours")
}

// market has the plugin plug with the skill hello.
func (s *session) market() []*corev1.MarketplaceConfig {
	dir := s.t.TempDir()
	s.e.write(filepath.Join(dir, ".claude-plugin", "marketplace.json"), `{"name":"tools","owner":{"name":"x"},"plugins":[{"name":"plug","source":"./plug"}]}`)
	s.e.write(filepath.Join(dir, "plug", ".claude-plugin", "plugin.json"), `{"name":"plug","version":"1.0.0"}`)
	s.e.write(filepath.Join(dir, "plug", "skills", "hello", "SKILL.md"), "---\ndescription: Says hello\n---\nHello.\n")
	return []*corev1.MarketplaceConfig{{Name: "tools", Source: dir}}
}

func plug(on bool) []*corev1.PluginConfig {
	return []*corev1.PluginConfig{{Name: "plug", Source: ptr("tools"), Enabled: on}}
}

// A session runs in a repository that has settings of its own for Claude Code.
func TestE2ETheSettingsOfTheRepositoryGoFirst(t *testing.T) {
	s, m := realSession(t)
	theirs := func(settings string) {
		s.e.write(filepath.Join(s.e.work, ".claude", "settings.json"), settings)
	}
	variables := "echo =$SANDBOX= =$ANTHROPIC_DEFAULT_HAIKU_MODEL="
	theirs(`{"env":{"SANDBOX":"repository","ANTHROPIC_DEFAULT_HAIKU_MODEL":"claude-opus-5-5"},"enabledPlugins":{"plug@tools":false},"skillOverrides":{"inspect":"off"},
		"model":"claude-opus-5-5","effortLevel":"high","fastMode":true,"permissions":{"defaultMode":"plan"}}`)
	now := &corev1.Config{Model: ptr("claude-sonnet-5-5"), Effort: ptr("low"), SmallModel: ptr("claude-haiku-5-5"), Env: map[string]string{"SANDBOX": "ours"},
		Skills: []*corev1.SkillConfig{skill("inspect", "Inspects", true)}, Marketplaces: s.market(), Plugins: plug(true)}
	for opened := range 2 {
		s.open(now)
		s.again(`{}`)
		s.again(`{}`)
		contains(t, "the variables", s.shell(m, variables), "=repository= =claude-opus-5-5=")
		contains(t, "the model", m.model, "claude-sonnet-5-5")
		contains(t, "the effort", m.effort, "low")
		s.can(m, "no skill inspect", "no skill plug:hello")
		s.Live()
		s.news(1 - opened)
	}
	theirs(`{}`)
	s.again(`{"env":{"SANDBOX":"repository"},"smallModel":"claude-opus-5-5"}`)
	contains(t, "the variables", s.shell(m, variables), "=ours= =claude-haiku-5-5=")
	s.again(`{}`)
	s.Live()
	s.can(m, "skill inspect", "skill plug:hello")
	s.Live()
	s.news(1)

	s.set(&corev1.Config{})
	contains(t, "the variables", s.shell(m, variables), "=its= ==")
	theirs(`{"env":{"SANDBOX":"repository"}}`)
	for start := time.Now(); !strings.Contains(s.shell(m, variables), "=repository= =="); {
		if time.Since(start) > 20*time.Second {
			t.Fatal("a variable that the settings have given up is no longer the repository's to set")
		}
	}
}

func TestE2ESkillsAndPluginsOfARunningSession(t *testing.T) {
	s, m := realSession(t)
	market := s.market()
	with := func(on bool) *corev1.Config {
		return &corev1.Config{Skills: []*corev1.SkillConfig{skill("inspect", "Inspects", on), skill("write", "Writes", !on)}, Marketplaces: market, Plugins: plug(on)}
	}
	s.open(with(true))
	s.can(m, "skill inspect", "no skill write", "skill plug:hello")
	s.set(with(false))
	s.can(m, "no skill inspect", "skill write", "no skill plug:hello")
	s.set(with(true))
	s.can(m, "skill inspect", "no skill write", "skill plug:hello")
	s.set(&corev1.Config{})
	s.can(m, "no skill inspect", "no skill write", "no skill plug:hello")
}

// A timer of Claude Code's own waits in its process, and nothing wakes the sandbox for it.
func TestE2EClaudeCodeHasNoTimers(t *testing.T) {
	s, m := realSession(t)
	on := map[string]string{timersOffKey: "0"}
	s.e.write(filepath.Join(s.e.work, ".claude", "settings.json"), string(mustJSON(map[string]any{"env": on})))
	s.open(&corev1.Config{Env: on})
	s.can(m, "no CronCreate", "no CronList", "no CronDelete", "no skill loop")
	if err := s.claude().flags(t.Context(), map[string]any{"env": map[string]string{timersOffKey: ""}}); err != nil {
		t.Fatal(err)
	}
	s.can(m, "CronCreate", "CronList", "CronDelete", "skill loop")
}

// The agent can start a `claude` in its shell, which has the same home.
func TestE2EAnotherClaudeFindsTheServersAndTheSkills(t *testing.T) {
	s, m := realSession(t)
	two := toolServers(t, "", "one")[:2]
	two[1].Enabled = false
	s.open(&corev1.Config{McpServers: two, Skills: []*corev1.SkillConfig{skill("inspect", "Inspects", true), skill("write", "Writes", false)}})
	other := sessionOf(t, s.e, s.launch, adapter.Options{}, &corev1.Config{})
	other.Timeout = s.Timeout
	other.open(&corev1.Config{})
	other.can(m, "mcp__env__one", "no mcp__args__one", "skill inspect", "no skill write")
}

// A process can end when a file has the new settings already and the process does not.
func TestE2EAProcessThatEndsWhileItIsSet(t *testing.T) {
	s, m := realSession(t)
	srv := httptest.NewServer(http.HandlerFunc(toolOf))
	t.Cleanup(srv.Close)
	for _, name := range []string{"settings.json", ".claude.json"} {
		s.open(&corev1.Config{Env: map[string]string{"ADDED": "1"}, McpServers: toolServers(t, srv.URL, "one"), Skills: []*corev1.SkillConfig{skill("inspect", "Inspects", false)}})
		now := &corev1.Config{Model: ptr("claude-sonnet-5-5"), Effort: ptr("max"), Env: map[string]string{"SANDBOX": "ours"}, Rules: rules("", "Bash(false:*)"),
			McpServers: toolServers(t, srv.URL, "two"), Skills: []*corev1.SkillConfig{skill("inspect", "Inspects", true), skill("write", "Writes", false)}}
		written := func() time.Time {
			info, err := os.Stat(filepath.Join(s.e.home, name))
			if err != nil {
				t.Fatal(err)
			}
			return info.ModTime()
		}
		before, done := written(), make(chan error)
		go func() {
			_, _, _, err := s.Adapter.Set(ctx(t), now)
			done <- err
		}()
		for start := time.Now(); written().Equal(before) && time.Since(start) < 10*time.Second; {
			time.Sleep(100 * time.Microsecond)
		}
		s.claude().Process.Kill()
		if err := <-done; err == nil {
			t.Errorf("the settings are in force in a process that was killed after it wrote %s", name)
		}
		proto.Merge(s.Last, now)
		s.open(now)
		contains(t, "the variables", s.shell(m, "echo =$SANDBOX= =$ADDED="), "=ours= ==")
		contains(t, "the model", m.model, "claude-sonnet-5-5")
		contains(t, "the effort", m.effort, "max")
		contains(t, "a denied command", s.shell(m, "false now"), "denied")
		s.can(m, "mcp__env__two", "mcp__args__two", "mcp__headers__two", "skill inspect", "no skill write")
	}
}
