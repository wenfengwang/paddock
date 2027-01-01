// SPDX-License-Identifier: Apache-2.0

package claudeadapter

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptertest"
	"go.paddockai.dev/agentsdk/internal/fakeharness"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
)

func newSession(t *testing.T, l adapter.Launch, says ...traffic) *session {
	e := newEnv(t)
	for _, tr := range append(says, make([]traffic, 6)...) {
		e.process(tr, fakeharness.Invocation{})
	}
	return e.open(l)
}

// open starts a new process with the settings.
func (s *session) open(now *corev1.Config, refusals ...string) adapter.Refused {
	s.t.Helper()
	s.Now = now
	refused, err := s.Reopen()
	if err != nil {
		s.t.Fatal(err)
	}
	return s.only(refused, refusals)
}

// set gives them to the one that runs.
func (s *session) set(now *corev1.Config, refusals ...string) adapter.Refused {
	s.t.Helper()
	runs := s.Adapter
	refused := s.Set(func(all *corev1.Config) { proto.Reset(all); proto.Merge(all, now) })
	if s.Adapter != runs {
		s.t.Fatal("Set needs a new process")
	}
	return s.only(refused, refusals)
}

// had is what the last Set says that Claude Code had instead.
func (s *session) had() string { return string(mustJSON(s.Had)) }

// again gives the running process the same settings, as before each turn, and compares what it says that it had instead.
func (s *session) again(had string) {
	s.t.Helper()
	if s.set(s.Now); s.had() != had {
		s.t.Errorf("Set says that Claude Code had %s, want %s", s.had(), had)
	}
}

// turn has the agent answer a message.
func (s *session) turn(id, body string) {
	s.t.Helper()
	if err := s.StartTurn(text(id, body)); err != nil {
		s.t.Fatal(err)
	}
	s.Next("end of the turn with "+body, mainTurnEnded)
}

// news compares how many changes of Claude Code were told since the last time.
func (s *session) news(want int) {
	s.t.Helper()
	told := adaptertest.OfType[harnessChanged](s.All())[s.heard:]
	all := ""
	for _, d := range told {
		all += fmt.Sprintf("\n%.600s", mustJSON(d))
	}
	if s.heard += len(told); len(told) != want {
		s.t.Errorf("%d changes of Claude Code are told, want %d:%s", len(told), want, all)
	}
}

func (s *session) only(refused adapter.Refused, want []string) adapter.Refused {
	s.t.Helper()
	if got := slices.Sorted(maps.Keys(refused)); !slices.Equal(got, want) {
		s.t.Fatalf("refused %v, want %v", refused, want)
	}
	return refused
}

func (s *session) has(list, want string) {
	s.t.Helper()
	var out []string
	f, onOff := s.Live(), map[bool]string{true: "on", false: "off"}
	switch list {
	case "servers":
		for _, e := range f.McpServers.Values {
			out = append(out, fmt.Sprintf("%s:%s:%s", e.Name, e.State, strings.Join(e.Tools.GetValues(), ",")))
		}
	case "plugins":
		for _, e := range f.Plugins.Values {
			out = append(out, fmt.Sprintf("%s@%s:%s:%s", e.Name, e.GetSource(), onOff[e.Enabled], e.GetVersion()))
		}
	case "marketplaces":
		for _, e := range f.Marketplaces.Values {
			out = append(out, e.Name+":"+e.GetSource())
		}
	case "skills":
		for _, e := range f.Skills.Values {
			out = append(out, fmt.Sprintf("%s:%s:%s", e.Name, onOff[e.Enabled], e.GetDescription()))
		}
	}
	if got := strings.Join(out, " "); got != want {
		s.t.Errorf("%s: %s\n      want: %s", list, got, want)
	}
}

func rules(allow, deny string) *corev1.Rules {
	return &corev1.Rules{Allow: strings.Fields(allow), Deny: strings.Fields(deny)}
}

func servers(all ...*corev1.MCPServerConfig) *corev1.Config {
	return &corev1.Config{McpServers: all}
}

// local is a server that offers one tool.
func local(name, tool string) *corev1.MCPServerConfig {
	return &corev1.MCPServerConfig{Name: name, Kind: "stdio", Command: "node", Args: &corev1.StringList{Values: []string{name + ".js"}},
		Env: &corev1.StringMap{Values: map[string]string{"TOOL": tool}}, Enabled: true}
}

func remote(name, url string, on bool) *corev1.MCPServerConfig {
	return &corev1.MCPServerConfig{Name: name, Kind: "http", Url: url, Enabled: on}
}

func skill(name, description string, on bool) *corev1.SkillConfig {
	return &corev1.SkillConfig{Name: name, Files: map[string][]byte{"SKILL.md": []byte("---\ndescription: " + description + "\n---\n")}, Enabled: on}
}

func TestARefusedSettingLeavesTheOthersInForce(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	s.open(&corev1.Config{Model: ptr("claude-haiku-5-5"), Effort: ptr("high"), Rules: rules("", "WebFetch")})
	refused := s.set(&corev1.Config{Model: ptr("bad"), Effort: ptr("max"), SmallModel: ptr("small"), Rules: rules("Read", "WebSearch Bash(git"),
		McpServers: []*corev1.MCPServerConfig{{Name: "none", Kind: "smoke"}, local("docs", "one")}}, "effort", "mcpServers.none", "model", "rules")
	for path, want := range map[string]string{"model": "Model not found", "effort": "model claude-haiku-5-5 does not offer effort max",
		"rules": "cannot read the deny rule `Bash(git`", "mcpServers.none": `unknown MCP server kind "smoke"`} {
		if !strings.Contains(refused[path].Error(), want) {
			t.Errorf("%s is refused with %v, want %s", path, refused[path], want)
		}
	}
	f := s.Live()
	if f.GetModel() != "claude-haiku-5-5" || f.GetEffort() != "high" || f.GetSmallModel() != "small" || !proto.Equal(f.Rules, rules("", "WebFetch")) {
		t.Errorf("it runs with %s, %s, %s and %v", f.GetModel(), f.GetEffort(), f.GetSmallModel(), f.Rules)
	}
	s.has("servers", "docs:loaded:one")
	s.set(&corev1.Config{Model: ptr("claude-opus-5-5"), Effort: ptr("max"), Rules: rules("Read", "WebSearch")})
	if f = s.Live(); f.GetModel() != "claude-opus-5-5" || f.GetEffort() != "max" || f.GetSmallModel() != "" || !proto.Equal(f.Rules, rules("Read", "WebSearch")) {
		t.Errorf("it runs with %s, %s, %s and %v", f.GetModel(), f.GetEffort(), f.GetSmallModel(), f.Rules)
	}
}

func TestServersOfTheSettings(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	t.Setenv("TEAM", "a")
	api := &corev1.MCPServerConfig{Name: "api", Kind: "http", Url: "https://x/${TEAM}/${NONE:-b}", Headers: &corev1.StringMap{Values: map[string]string{"TOOL": "find"}}, Enabled: true}
	s.open(servers(local("docs", "one"), api))
	s.has("servers", "api:loaded:find docs:loaded:one")
	if n := len(requests(received(t, s.e, 1), "mcp_toggle")); n > 0 {
		t.Errorf("a new process has the servers from the start, and was asked %d times to switch one", n)
	}
	api = proto.CloneOf(api)
	api.Headers.Values["TOOL"] = "search"
	s.set(servers(local("docs", "two"), api, local("more", "three")))
	s.has("servers", "api:loaded:search docs:loaded:two more:loaded:three")
	if url := named(s.Live().McpServers.Values, "api").GetUrl(); url != api.Url {
		t.Errorf("the url is %s, want the settings' own words", url)
	}
	api = proto.CloneOf(api)
	api.Enabled = false
	s.set(servers(local("docs", "two"), api))
	s.has("servers", "api:disabled:search docs:loaded:two more:disabled:three")
	api = proto.CloneOf(api)
	api.Enabled = true
	s.set(servers(api))
	s.has("servers", "api:loaded:search docs:disabled:two more:disabled:three")
	s.open(servers(api))
	s.has("servers", "api:loaded:search")
	s.open(servers(api, local("docs", "one")))
	s.has("servers", "api:loaded:search docs:loaded:one")
}

// A server of the repository goes before ours of the same name, which only switches it.
func TestTheSettingsSwitchAServerOfTheRepository(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	s.e.write(filepath.Join(s.e.work, ".mcp.json"), `{"mcpServers":{"gh":{"type":"http","url":"https://theirs"}}}`)
	is := func(state string) {
		t.Helper()
		s.has("servers", "gh:"+state+":look")
		if s := s.Live().McpServers.Values[0]; s.GetUrl() != "https://theirs" || s.GetScope() != "project" {
			t.Errorf("the server is %v, want the one of the repository", s)
		}
	}
	s.open(servers(remote("gh", "https://ours", true)))
	is("loaded")
	for _, begin := range []func(*corev1.Config, ...string) adapter.Refused{s.set, s.open} {
		s.set(servers(remote("gh", "https://ours", false)))
		is("disabled")
		begin(servers())
		is("loaded")
		begin(servers(remote("gh", "https://ours", false)))
		is("disabled")
		begin(servers(remote("gh", "https://ours", true)))
		is("loaded")
	}
}

func TestMarketplacesAndPluginsOfTheSettings(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	log := filepath.Join(s.e.state.Dir, "commands")
	ran := func(want ...string) {
		t.Helper()
		data, _ := os.ReadFile(log)
		os.Remove(log)
		got := strings.NewReplacer(" --scope user", "", " -s user", "", " --json", "").Replace(strings.TrimSpace(string(data)))
		if got := strings.Split(got, "\n"); !slices.Equal(got, want) {
			t.Errorf("commands %q, want %q", got, want)
		}
	}
	market := func(name, source string) *corev1.MarketplaceConfig {
		return &corev1.MarketplaceConfig{Name: name, Source: source}
	}
	plugin := func(name, source string, on bool) *corev1.PluginConfig {
		return &corev1.PluginConfig{Name: name, Source: &source, Enabled: on}
	}
	s.e.write(filepath.Join(s.e.home, "settings.json"), `{"enabledPlugins":{"its@own":true}}`)

	now := &corev1.Config{Marketplaces: []*corev1.MarketplaceConfig{market("tools", "acme/tools"), market("x", "acme/other")},
		Plugins: []*corev1.PluginConfig{plugin("lint", "tools", true), plugin("fmt", "tools", false), plugin("lost", "tools", true)}}
	refused := s.open(now, "marketplaces.x", "plugins.lost")
	ran("marketplace add acme/tools", "marketplace add acme/other", "marketplace remove other",
		"install lint@tools -y", "install fmt@tools -y", "disable fmt@tools", "install lost@tools -y")
	for path, want := range map[string]string{
		"marketplaces.x": "claudeadapter: the marketplace at acme/other is named other, not x",
		"plugins.lost":   "claudeadapter: claude plugin install lost@tools: exit status 1: Plugin lost@tools is in no marketplace"} {
		if refused[path].Error() != want {
			t.Errorf("%s is refused with %v, want %s", path, refused[path], want)
		}
	}
	s.has("marketplaces", "tools:acme/tools")
	s.has("plugins", "its@own:on: lint@tools:on:acme/tools fmt@tools:off:")

	// Adding a marketplace again would take its plugins away for a while.
	now = proto.CloneOf(now)
	now.Marketplaces, now.Plugins[2] = now.Marketplaces[:1], plugin("vet", "tools", true)
	s.set(now)
	ran("install vet@tools -y")

	now = proto.CloneOf(now)
	now.Marketplaces[0].Source = "other/tools"
	s.set(now)
	ran("marketplace add other/tools", "install lint@tools -y", "install fmt@tools -y", "disable fmt@tools", "install vet@tools -y")
	s.has("marketplaces", "tools:other/tools")
	s.has("plugins", "its@own:on: lint@tools:on:other/tools vet@tools:on:other/tools fmt@tools:off:")

	now = proto.CloneOf(now)
	now.Marketplaces, now.Plugins = append(now.Marketplaces, market("more", "acme/more")), []*corev1.PluginConfig{plugin("lint", "more", true), plugin("fmt", "tools", true)}
	s.set(now)
	ran("marketplace add acme/more", "uninstall lint@tools", "install lint@more -y", "enable fmt@tools", "uninstall vet@tools")
	s.has("plugins", "fmt@tools:on:other/tools its@own:on: lint@more:on:acme/more")

	s.set(&corev1.Config{})
	ran("uninstall lint@more", "uninstall fmt@tools", "marketplace remove tools", "marketplace remove more")
	s.has("marketplaces", "")
	s.has("plugins", "its@own:on:")
}

func TestSkillsOfTheSettings(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	home := filepath.Join(s.e.home, "skills")
	s.e.write(filepath.Join(home, "its", "SKILL.md"), "---\ndescription: Its own\n---\n")
	s.e.write(filepath.Join(s.e.home, "settings.json"), `{"skillOverrides":{"theirs":"off"}}`)
	s.e.write(filepath.Join(s.e.work, ".claude", "skills", "theirs", "SKILL.md"), "")
	s.open(&corev1.Config{Skills: []*corev1.SkillConfig{skill("review", "Reviews", true), skill("write", "Writes", false), skill("../x", "", true)}}, "skills.../x")
	s.has("skills", "its:on:Its own review:on:Reviews write:off:Writes theirs:off: builtin-one:on:")
	s.set(&corev1.Config{Skills: []*corev1.SkillConfig{skill("review", "Reviews code", true), skill("write", "Writes", true)}})
	if got := slices.Sorted(maps.Keys(s.Had)); !slices.Equal(got, []string{"skills.review", "skills.write"}) {
		t.Errorf("Set changes %v, want the skill with another text and the one that is on now", got)
	}
	last := map[any]int{}
	for i, l := range received(t, s.e, 1) {
		if r, is := l["request"].(map[string]any); is {
			last[r["subtype"]] = i
		}
	}
	if last["reload_skills"] < last["apply_flag_settings"] {
		t.Error("Claude Code did not read the skills again")
	}
	s.has("skills", "its:on:Its own review:on:Reviews code write:on:Writes theirs:off: builtin-one:on:")
	s.e.write(filepath.Join(home, "write", "more"), "the agent's")
	s.set(&corev1.Config{Skills: s.Now.Skills, Env: map[string]string{"ADDED": "1"}})
	if _, err := os.Stat(filepath.Join(home, "write", "more")); err == nil || s.Had["skills.write"] == nil || s.Had["skills.review"] != nil {
		t.Errorf("a file that the agent put into a skill of ours: Set says %v, and the file: %v", s.Had, err)
	}
	s.set(&corev1.Config{})
	s.has("skills", "its:on:Its own theirs:off: builtin-one:on:")
	if doc := settingsDoc(t, s.e); fmt.Sprint(doc) != "map[skillOverrides:map[theirs:off]]" {
		t.Errorf("settings.json = %v, want what the agent wrote there", doc)
	}
}

func TestEnvOfTheSettings(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: &adapter.ModelEndpoint{BaseURL: "http://models.local", Token: "sandbox-credential"}})
	t.Setenv("SANDBOX", "its")
	s.e.write(filepath.Join(s.e.home, "settings.json"), `{"env":{"AGENTS":"own"}}`)
	is := func(want string) {
		t.Helper()
		env, got := s.Live().Env.Values, []string{}
		for _, k := range []string{"SANDBOX", "ADDED", baseURLKey} {
			got = append(got, env[k].GetValue())
		}
		if strings.Join(got, " ") != want+" http://models.local" || env[authTokenKey] != nil {
			t.Errorf("SANDBOX, ADDED and the endpoint are %q, want %s; the token is told: %v", got, want, env[authTokenKey] != nil)
		}
	}
	s.open(&corev1.Config{Env: map[string]string{"SANDBOX": "ours", "ADDED": "1"}})
	is("ours 1")
	s.set(&corev1.Config{Env: map[string]string{"ADDED": "2"}})
	is("its 2")
	why := s.set(&corev1.Config{Env: map[string]string{"ADDED": "3", baseURLKey: "other", authTokenKey: "other"}}, "env")["env"].Error()
	if !strings.Contains(why, baseURLKey) || !strings.Contains(why, authTokenKey) {
		t.Errorf("the variables are refused with %s, want both named", why)
	}
	is("its 2")
	s.set(&corev1.Config{})
	is("its ")
	if doc := settingsDoc(t, s.e); fmt.Sprint(doc) != "map[env:map[AGENTS:own]]" {
		t.Errorf("settings.json = %v, want what the agent wrote there", doc)
	}
}

// What the repository's settings say goes before ours, and is told as a change when it is no longer there.
func TestTheSettingsOfTheRepositoryGoFirst(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	t.Setenv("FOO", "sandbox")
	theirs := func(name, settings string) { s.e.write(filepath.Join(s.e.work, ".claude", name), settings) }
	theirs("settings.json", `{"env":{"FOO":"repository","ANTHROPIC_DEFAULT_HAIKU_MODEL":"theirs"},"enabledPlugins":{"lint@tools":false,"fmt@tools":true},
		"skillOverrides":{"review":"off"},"model":"claude-opus-5-5","effortLevel":"low","fastMode":true,"permissions":{"defaultMode":"plan"}}`)
	runs := func(foo, small, plugins string) {
		t.Helper()
		f := s.Live()
		if got := f.Env.Values["FOO"].GetValue() + " " + f.GetSmallModel(); got != foo+" "+small {
			t.Errorf("FOO and the small model are %s, want %s %s", got, foo, small)
		}
		if f.GetModel() != "claude-haiku-5-5" || f.GetEffort() != "high" || f.GetSpeed() != "standard" || f.GetPermissionMode() != "bypass" {
			t.Errorf("it runs with %s, %s, %s, %s", f.GetModel(), f.GetEffort(), f.GetSpeed(), f.GetPermissionMode())
		}
		s.has("plugins", plugins)
	}
	now := &corev1.Config{Model: ptr("claude-haiku-5-5"), Effort: ptr("high"), SmallModel: ptr("small"), Env: map[string]string{"FOO": "ours"},
		Marketplaces: []*corev1.MarketplaceConfig{{Name: "tools", Source: "acme/tools"}}, Skills: []*corev1.SkillConfig{skill("review", "Reviews", true)},
		Plugins: []*corev1.PluginConfig{{Name: "lint", Source: ptr("tools"), Enabled: true}, {Name: "fmt", Source: ptr("tools"), Enabled: false}}}
	for range 2 {
		s.open(now)
		runs("repository", "theirs", "fmt@tools:on:acme/tools")
		s.again(`{}`)
		s.again(`{}`)
	}
	other := proto.CloneOf(now)
	other.Effort = ptr("low")
	if s.set(other); s.had() != `{"effort":"high"}` {
		t.Errorf("another effort is told with %s", s.had())
	}
	s.set(now)

	theirs("settings.json", `{}`)
	s.again(`{"env":{"FOO":"repository"},"smallModel":"theirs"}`)
	runs("ours", "small", "lint@tools:on:acme/tools fmt@tools:off:")
	s.again(`{}`)
	theirs("settings.local.json", `{"env":{"FOO":"local"}}`)
	s.again(`{}`)
	runs("local", "small", "lint@tools:on:acme/tools fmt@tools:off:")
	theirs("settings.local.json", `{}`)
	s.again(`{"env":{"FOO":"local"}}`)

	theirs("settings.local.json", `{"env":{"FOO":"local"}}`)
	other = proto.CloneOf(now)
	other.Env = nil
	if s.set(other); s.had() != `{}` || variablesOf(t, s.e)["FOO"] != "local" {
		t.Errorf("ours is given up with %s, and the process has %v", s.had(), variablesOf(t, s.e)["FOO"])
	}
	if env, _ := layerOf(t, s.e, 2)["env"].(map[string]any); env[memoryOffKey] != "1" {
		t.Errorf("the adapter's own variables are given up with it: %v", env)
	}
	theirs("settings.local.json", `{}`)
	s.again(`{}`)
}

func TestNobodySwitchesTheTimersOn(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	on := map[string]string{timersOffKey: "0"}
	s.e.write(filepath.Join(s.e.work, ".claude", "settings.json"), string(mustJSON(map[string]any{"env": on})))
	s.open(&corev1.Config{Env: on})
	s.again(`{}`)
	if got := variablesOf(t, s.e)[timersOffKey]; got != "1" {
		t.Errorf("Claude Code has %s=%v, want 1", timersOffKey, got)
	}
}

// The agent can write into its home's settings itself.
func TestAVariableThatTheAgentChangesIsPutBack(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	s.open(&corev1.Config{Env: map[string]string{"FOO": "ours", haikuKey: "other"}, SmallModel: ptr("small")})
	s.again(`{}`)
	s.e.write(filepath.Join(s.e.home, "settings.json"), `{"env":{"FOO":"agent","ITS":"own"}}`)
	time.Sleep(200 * time.Millisecond)
	s.again(`{"env":{"FOO":"agent"},"smallModel":""}`)
	s.again(`{}`)
	if doc := settingsDoc(t, s.e); fmt.Sprint(doc) != "map[env:map[ANTHROPIC_DEFAULT_HAIKU_MODEL:small FOO:ours ITS:own]]" {
		t.Errorf("settings.json = %v", doc)
	}
}

// The line that begins a run has servers, skills and plugins by name only, so it does not say whether they changed.
func TestATurnTellsOnlyWhatHasChanged(t *testing.T) {
	var tr traffic
	for _, id := range []string{"msg_01", "msg_02"} {
		tr.sendUser(id)
		tr.recv(`{"type":"system","subtype":"init","session_id":"@SESSION_ID@","model":"claude-test","mcp_servers":[{"name":"docs","status":"connected"}],"skills":["builtin-one"],"plugins":[{"name":"its","source":"its@own"}]}`)
		tr.echo(id)
		tr.result("success", id)
	}
	s := newSession(t, adapter.Launch{}, tr, tr)
	now := servers(local("docs", "one"))
	now.Model = ptr("claude-test")
	for opened := range 2 {
		s.open(now)
		s.news(1 - opened)
		for _, id := range []string{"msg_01", "msg_02"} {
			s.again(`{}`)
			s.turn(id, "hi")
			s.Live()
		}
		s.news(0)
	}
	now = proto.CloneOf(now)
	now.McpServers[0].Enabled = false
	s.set(now)
	s.Live()
	s.news(1)
}

// everything has a setting of each kind that needs a file of the home.
func everything() *corev1.Config {
	return &corev1.Config{Model: ptr("claude-sonnet-5-5"), SmallModel: ptr("small"), Effort: ptr("max"), PermissionMode: ptr("workspace"), Rules: rules("Grep", "WebFetch"),
		Env: map[string]string{"ADDED": "1"}, McpServers: []*corev1.MCPServerConfig{local("docs", "one"), remote("gh", "https://x", false)},
		Skills: []*corev1.SkillConfig{skill("review", "Reviews", true), skill("write", "Writes", false)}}
}

func TestAFileThatCannotBeReadRefusesOnlyWhatGoesThere(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	path := filepath.Join(s.e.home, "settings.json")
	s.e.write(path, `{"env":`)
	refused := s.open(everything(), "env", "skills.write", "smallModel")
	if err := refused["env"]; !strings.Contains(err.Error(), "read "+path) {
		t.Errorf("the variables are refused with %v", err)
	}
	f := s.Live()
	if f.GetModel() != "claude-sonnet-5-5" || f.GetEffort() != "max" || f.GetPermissionMode() != "workspace" || !proto.Equal(f.Rules, rules("Grep", "WebFetch")) {
		t.Errorf("it runs with %s, %s, %s and %v", f.GetModel(), f.GetEffort(), f.GetPermissionMode(), f.Rules)
	}
	s.has("servers", "docs:loaded:one gh:disabled:look")
	if data, err := os.ReadFile(path); err != nil || string(data) != `{"env":` {
		t.Errorf("settings.json is now %s, %v", data, err)
	}
	s.e.write(path, `{}`)
	s.e.write(filepath.Join(s.e.home, ".claude.json"), `[]`)
	s.open(everything(), "mcpServers.docs", "mcpServers.gh")
}

func TestListsThatClaudeCodeDoesNotTellRefuseOnlyTheirEntries(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	refuse := filepath.Join(s.e.home, "refuse-reload_plugins")
	s.e.write(refuse, "loadAllPlugins failed")
	now := everything()
	for path, why := range s.open(now, "mcpServers.docs", "mcpServers.gh", "skills.review", "skills.write") {
		if why.Error() != "claudeadapter: reload_plugins: loadAllPlugins failed" {
			t.Errorf("%s is refused with %v", path, why)
		}
	}
	now = proto.CloneOf(now)
	now.Effort = ptr("high")
	os.Remove(refuse)
	s.set(now)
	f := s.Live()
	if f.GetModel() != "claude-sonnet-5-5" || f.GetEffort() != "high" || f.GetPermissionMode() != "workspace" || f.Env.Values["ADDED"].GetValue() != "1" || !proto.Equal(f.Rules, rules("Grep", "WebFetch")) {
		t.Errorf("it runs with %s, %s, %s and %v", f.GetModel(), f.GetEffort(), f.GetPermissionMode(), f.Rules)
	}
	s.has("servers", "docs:loaded:one gh:disabled:look")
	s.has("skills", "review:on:Reviews write:off:Writes builtin-one:on:")
}

func TestANewProcessRunsWithTheSettings(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	s.open(everything())
	want := s.Live()
	s.open(everything())
	if got := s.Live(); !proto.Equal(got, want) {
		t.Error("the facts of the second process are others")
	}
}

// A process can end before it has taken what stands in the files already.
func TestAProcessThatEndsWhileItIsSet(t *testing.T) {
	for _, on := range []string{"set_model", "set_permission_mode", "apply_flag_settings", "mcp_toggle"} {
		s := newSession(t, adapter.Launch{Model: models})
		s.open(servers(local("docs", "none")))
		s.e.write(filepath.Join(s.e.home, "exit-on"), on)
		if _, _, _, err := s.Adapter.Set(ctx(t), everything()); err == nil {
			t.Errorf("%s: the settings are in force in a process that has ended", on)
		}
		s.open(everything())
		s.has("servers", "docs:loaded:one gh:disabled:look")
		s.has("skills", "review:on:Reviews write:off:Writes builtin-one:on:")
		if f := s.Live(); f.GetModel() != "claude-sonnet-5-5" || f.GetEffort() != "max" || f.GetPermissionMode() != "workspace" || f.Env.Values["ADDED"].GetValue() != "1" {
			t.Errorf("%s: then it runs with %s, %s, %s", on, f.GetModel(), f.GetEffort(), f.GetPermissionMode())
		}
	}
}

// The agent can start a `claude` in its shell, which reads the same home.
func TestAnotherClaudeFindsTheServersAndTheSkills(t *testing.T) {
	s := newSession(t, adapter.Launch{Model: models})
	s.open(everything())
	other := sessionOf(t, s.e, s.launch, adapter.Options{}, &corev1.Config{})
	other.open(&corev1.Config{})
	other.has("servers", "docs:loaded:one gh:disabled:look")
	other.has("skills", "review:on:Reviews write:off:Writes builtin-one:on:")
}

func TestEveryListIsThere(t *testing.T) {
	s := newSession(t, adapter.Launch{})
	s.open(&corev1.Config{})
	f := s.Live().ProtoReflect()
	fields := f.Descriptor().Fields()
	for i := range fields.Len() {
		if field := fields.Get(i); !f.Has(field) {
			t.Errorf("%s is missing, which says that it is not known", field.Name())
		}
	}
}
