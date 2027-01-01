// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type object = map[string]any

// claude has the settings of a Claude Code, and takes and tells them as the pinned one does. Like that, it looks at the
// files of its home only now and then.
type claude struct {
	home, work  string
	model, mode string
	fast        string
	flags       object // the settings that its requests gave it
	args        map[string][]string
	read        object // the home's settings when it looked last
	env         object // the variables that it has had from settings: one that leaves them stays
	servers     map[string]*claudeServer
	looked      time.Time
	tell        func(line any)
}

type claudeServer struct {
	scope     string
	now, next object // what it runs with, and what the file has since
	off       bool
}

func (s *claudeServer) broken() bool {
	definition, _ := json.Marshal(s.now)
	return strings.Contains(string(definition), "/no/such")
}

// tool is the one tool of the server, which its variable or its header TOOL names.
func (s *claudeServer) tool() any {
	for _, key := range []string{"env", "headers"} {
		if name := at(s.now, key)["TOOL"]; name != nil {
			return object{"name": name}
		}
	}
	return object{"name": "look"}
}

const claudeLooks = 100 * time.Millisecond // a second in the real one

func newClaude(tell func(any)) *claude {
	c := &claude{home: os.Getenv("CLAUDE_CONFIG_DIR"), model: "claude-test", mode: "default", fast: "off", flags: object{}, env: object{},
		args: map[string][]string{}, servers: map[string]*claudeServer{}, tell: tell}
	c.work, _ = os.Getwd()
	for i, arg := range os.Args[1:] {
		if i+2 < len(os.Args) {
			c.args[arg] = append(c.args[arg], os.Args[i+2])
		}
	}
	for _, v := range c.args["--model"] {
		c.model = v
	}
	for _, v := range c.args["--permission-mode"] {
		c.mode = v
	}
	for _, v := range c.args["--settings"] {
		_ = json.Unmarshal([]byte(v), &c.flags)
	}
	c.look()
	return c
}

func (c *claude) file(name ...string) object {
	return readObject(filepath.Join(append([]string{c.home}, name...)...))
}

func readObject(path string) object {
	out := object{}
	data, _ := os.ReadFile(path)
	_ = json.Unmarshal(data, &out)
	return out
}

// readText is "" for a file that is not there.
func readText(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func writeObject(path string, v any) {
	data, _ := json.Marshal(v)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		panic(err)
	}
}

func at(o object, keys ...string) object {
	for _, k := range keys {
		o, _ = o[k].(object)
	}
	return o
}

func texts(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

type claudeSource struct {
	name     string
	settings object
}

// sources are the settings that it goes by, each behind those that it goes before.
func (c *claude) sources() []claudeSource {
	its := func(name string) object { return readObject(filepath.Join(c.work, ".claude", name)) }
	return []claudeSource{{"userSettings", c.read}, {"projectSettings", its("settings.json")},
		{"localSettings", its("settings.local.json")}, {"flagSettings", c.flags}}
}

// merged has the entries of all its settings at key.
func (c *claude) merged(key string) object {
	out := object{}
	for _, s := range c.sources() {
		maps.Copy(out, at(s.settings, key))
	}
	return out
}

func (c *claude) readSettings() {
	c.read = c.file("settings.json")
	maps.Copy(c.env, c.merged("env"))
	writeObject(filepath.Join(c.home, "variables"), c.env)
}

// look finds the servers that are new in the files, and what they say of the others.
func (c *claude) look() {
	if time.Since(c.looked) < claudeLooks {
		return
	}
	c.looked = time.Now()
	c.readSettings()
	file := c.file(".claude.json")
	off := texts(at(file, "projects", c.work)["disabledMcpServers"])
	for _, from := range []struct {
		scope   string
		servers object
	}{{"project", at(readObject(filepath.Join(c.work, ".mcp.json")), "mcpServers")}, {"user", at(file, "mcpServers")}} {
		if len(c.args["--strict-mcp-config"]) > 0 {
			continue
		}
		for name := range from.servers {
			s, definition := c.servers[name], at(from.servers, name)
			if s == nil {
				c.servers[name] = &claudeServer{scope: from.scope, now: definition, next: definition, off: slices.Contains(off, name)}
			} else if s.scope == from.scope {
				s.next = definition
			}
		}
	}
}

// take has the settings follow a request, and says what the answer to it is, or why it is refused. known is false for
// what only a script answers.
func (c *claude) take(r object) (answer any, refused string, known bool) {
	if last := filepath.Join(c.home, "exit-on"); readText(last) == r["subtype"] {
		os.Remove(last)
		os.Exit(1)
	}
	if refused := readText(filepath.Join(c.home, fmt.Sprint("refuse-", r["subtype"]))); refused != "" {
		return nil, refused, true
	}
	c.look()
	name, _ := r["serverName"].(string)
	switch r["subtype"] {
	case "initialize":
		return object{"current_permission_mode": c.mode, "fast_mode_state": c.fast}, "", true
	case "set_model":
		model, _ := r["model"].(string)
		if strings.HasPrefix(model, "bad") {
			return nil, "Model not found", true
		}
		if c.model = model; !c.auto() && c.mode == "auto" {
			c.mode = "default"
			c.tell(object{"type": "system", "subtype": "status", "status": nil, "permissionMode": c.mode})
		}
		return object{"model": model}, "", true
	case "set_permission_mode":
		if r["mode"] == "auto" && !c.auto() {
			return nil, "Cannot set permission mode to auto: auto mode unavailable for this model", true
		}
		c.mode, _ = r["mode"].(string)
		return object{"mode": c.mode}, "", true
	case "apply_flag_settings":
		refused := c.apply(at(r, "settings"))
		c.readSettings()
		return object{}, refused, true
	case "get_settings":
		return c.settings(), "", true
	case "list_permission_rules":
		return object{"state": object{"rules": c.rules()}}, "", true
	case "mcp_toggle":
		s := c.servers[name]
		if s == nil {
			return nil, "Server not found: " + name, true
		}
		c.toggle(name, r["enabled"] == true)
		if s.off = r["enabled"] != true; s.off {
			return object{}, "", true
		}
		if s.now = s.next; s.broken() {
			return nil, "Connection closed", true
		}
		return object{}, "", true
	case "mcp_status":
		return object{"mcpServers": c.status()}, "", true
	case "reload_plugins":
		return object{"plugins": c.plugins(), "mcpServers": c.status(), "agents": []any{object{"name": "Explore", "description": "Searches code"}, object{"name": "Plan"}},
			"commands": []any{object{"name": "compact", "description": "Compact the conversation", "argumentHint": "<what to keep>", "builtin": true}, object{"name": "review"}}}, "", true
	case "reload_skills":
		return object{"skills": c.skills()}, "", true
	case "get_context_usage":
		return object{"totalTokens": 1, "maxTokens": 200000}, "", true
	case "mcp_reconnect":
		return object{}, "", true
	}
	return nil, "", false
}

func (c *claude) auto() bool { return !strings.HasPrefix(c.model, "older") }

func (c *claude) apply(settings object) (refused string) {
	for key, v := range settings {
		_, is := v.(object)
		if object := key == "env" || key == "permissions" || key == "sandbox"; v != nil && is != object {
			return "Invalid settings: " + key
		}
	}
	for key, v := range settings {
		switch have := at(c.flags, key); {
		case v == nil:
			delete(c.flags, key)
		case (key == "env" || key == "permissions") && have != nil:
			maps.Copy(have, v.(object))
		default:
			c.flags[key] = v
		}
	}
	if permissions := at(c.flags, "permissions"); permissions != nil {
		for list, rules := range permissions {
			permissions[list] = readable(texts(rules))
		}
	}
	if c.fast = "off"; c.flags["fastMode"] == true {
		c.fast = "on"
	}
	return ""
}

func readable(rules []string) []any {
	out := []any{}
	for _, r := range rules {
		if strings.Count(r, "(") == strings.Count(r, ")") {
			out = append(out, r)
		}
	}
	return out
}

func (c *claude) settings() any {
	effective, sources := object{}, []any{}
	for _, s := range c.sources() {
		maps.Copy(effective, s.settings)
		sources = append(sources, object{"source": s.name, "settings": s.settings})
	}
	for _, key := range []string{"env", "enabledPlugins", "skillOverrides"} {
		effective[key] = c.merged(key)
	}
	return object{"applied": object{"model": c.model, "effort": c.effort()}, "effective": effective, "sources": sources}
}

// effort is the level that the model has of the one that is set.
func (c *claude) effort() any {
	set, _ := c.flags["effortLevel"].(string)
	switch {
	case strings.HasPrefix(c.model, "plain"):
		return nil
	case set == "", strings.Contains(c.model, "haiku") && (set == "xhigh" || set == "max"):
		return "high"
	}
	return set
}

func (c *claude) rules() []any {
	out := []any{}
	add := func(source, behavior string, rules []string) {
		for _, r := range rules {
			out = append(out, object{"source": source, "behavior": behavior, "rule": strings.Replace(r, "Task(", "Agent(", 1)})
		}
	}
	for flag, behavior := range map[string]string{"--allowedTools": "allow", "--disallowedTools": "deny"} {
		add("cliArg", behavior, strings.Split(strings.Join(c.args[flag], ","), ","))
	}
	for _, behavior := range []string{"allow", "deny", "ask"} {
		for _, s := range slices.Backward(c.sources()) {
			add(s.name, behavior, texts(at(s.settings, "permissions")[behavior]))
		}
	}
	return out
}

func (c *claude) toggle(name string, on bool) {
	file := c.file(".claude.json")
	projects := at(file, "projects")
	if projects == nil {
		projects = object{}
	}
	project := at(projects, c.work)
	if project == nil {
		project = object{}
	}
	off := slices.DeleteFunc(texts(project["disabledMcpServers"]), func(n string) bool { return n == name })
	if !on {
		off = append(off, name)
	}
	project["disabledMcpServers"], projects[c.work], file["projects"] = off, project, projects
	writeObject(filepath.Join(c.home, ".claude.json"), file)
}

var variable = regexp.MustCompile(`\$\{(\w+)(?::-([^}]*))?\}`)

// status lists the servers with their definitions, but for the env, and with the values of the variables in them.
func (c *claude) status() []any {
	out := []any{}
	for _, name := range slices.Sorted(maps.Keys(c.servers)) {
		s := c.servers[name]
		text, _ := json.Marshal(s.now)
		expanded := variable.ReplaceAllStringFunc(string(text), func(m string) string {
			parts := variable.FindStringSubmatch(m)
			if v := os.Getenv(parts[1]); v != "" {
				return v
			}
			if parts[2] == "" {
				return m
			}
			return parts[2]
		})
		config := object{}
		_ = json.Unmarshal([]byte(expanded), &config)
		delete(config, "env")
		one := object{"name": name, "scope": s.scope, "config": config, "status": "connected", "tools": []any{s.tool()}}
		if s.broken() {
			one["status"], one["error"] = "failed", "Connection closed"
		}
		if s.off {
			one["status"] = "disabled"
		}
		out = append(out, one)
	}
	return out
}

func (c *claude) skills() []any {
	out, off := []any{}, c.merged("skillOverrides")
	for _, dir := range []string{filepath.Join(c.home, "skills"), filepath.Join(c.work, ".claude", "skills")} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			data, err := os.ReadFile(filepath.Join(dir, e.Name(), "SKILL.md"))
			if err == nil && off[e.Name()] != "off" && !strings.Contains(string(data), "disable-model-invocation: true") {
				out = append(out, object{"name": e.Name(), "description": "of the skill (user)"})
			}
		}
	}
	return append(out, object{"name": "builtin-one"})
}

func (c *claude) plugins() []any {
	out, installed := []any{}, c.file("plugins", "installed_plugins.json")
	c.read = c.file("settings.json")
	enabled := c.merged("enabledPlugins")
	for _, id := range slices.Sorted(maps.Keys(at(c.read, "enabledPlugins"))) {
		if name, _, _ := strings.Cut(id, "@"); enabled[id] == true {
			out = append(out, object{"name": name, "source": id, "version": installed[id]})
		}
	}
	return out
}

// claudePlugin is `claude plugin ARGS --json`. The version of a plugin is the source of its marketplace.
func claudePlugin(state string, args []string) int {
	log, err := os.OpenFile(filepath.Join(state, "commands"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fail("record state: %v", err)
	}
	fmt.Fprintln(log, strings.Join(args, " "))
	log.Close()
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	files := map[string]string{"settings": filepath.Join(home, "settings.json"), "markets": filepath.Join(home, "plugins", "known_marketplaces.json"),
		"plugins": filepath.Join(home, "plugins", "installed_plugins.json")}
	settings, markets, plugins := readObject(files["settings"]), readObject(files["markets"]), readObject(files["plugins"])
	enabled := at(settings, "enabledPlugins")
	if enabled == nil {
		enabled = object{}
	}
	answer, code := object{"outcome": "ok"}, 0
	no := func(failure, message string) {
		answer, code = object{"outcome": "failed", "failureCode": failure, "message": message}, 1
	}
	what := args[1]
	if args[0] == "marketplace" {
		what = args[2]
	}
	_, market, _ := strings.Cut(what, "@")
	_, installed := enabled[what]
	switch args[0] + " " + args[1] {
	case "marketplace add":
		name, source := strings.TrimSuffix(filepath.Base(what), ".git"), object{"source": "github", "repo": what}
		if strings.HasPrefix(what, "/") {
			source = object{"source": "directory", "path": what}
		}
		if strings.Contains(what, "no/such") {
			no("not_found", "There is no marketplace at "+what)
			break
		}
		markets[name], answer["marketplace"] = object{"source": source}, name
	case "marketplace remove":
		if markets[what] == nil {
			no("not_configured", "Marketplace "+what+" is not configured")
			break
		}
		delete(markets, what)
		for _, of := range []object{enabled, plugins} {
			maps.DeleteFunc(of, func(id string, _ any) bool { return strings.HasSuffix(id, "@"+what) })
		}
	default:
		switch args[0] {
		case "install":
			from := at(markets, market, "source")
			if from == nil || strings.HasPrefix(what, "lost") {
				no("not_found", "Plugin "+what+" is in no marketplace")
				break
			}
			enabled[what] = true
			for _, key := range []string{"repo", "path"} {
				if v, is := from[key]; is {
					plugins[what] = v
				}
			}
		case "uninstall":
			if !installed {
				no("not_installed", "Plugin "+what+" is not installed")
			}
			delete(enabled, what)
			delete(plugins, what)
		case "enable", "disable":
			if on := args[0] == "enable"; enabled[what] == on {
				no("already_in_goal_state", "Plugin "+what+" is so already")
			} else {
				enabled[what] = on
			}
		}
	}
	settings["enabledPlugins"] = enabled
	writeObject(files["settings"], settings)
	writeObject(files["markets"], markets)
	writeObject(files["plugins"], plugins)
	line, _ := json.Marshal(answer)
	fmt.Println(string(line))
	return code
}

// answerClaude has the fake's settings follow a request, and answers it unless the script does.
func (r *replayer) answerClaude(line []byte, scripted bool) bool {
	if r.protocol != "claude" {
		return false
	}
	var l struct {
		Type    string
		Request object
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "control_request" {
		return false
	}
	answer, refused, known := r.claude.take(l.Request)
	if scripted || !known {
		return false
	}
	response := object{"subtype": "success", "request_id": requestID(r.protocol, line), "response": answer}
	if refused != "" {
		response = object{"subtype": "error", "request_id": requestID(r.protocol, line), "error": refused}
	}
	r.tell(object{"type": "control_response", "response": response})
	return true
}

func (r *replayer) tell(line any) {
	data, _ := json.Marshal(line)
	r.write(data)
}
