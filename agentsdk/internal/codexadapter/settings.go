// SPDX-License-Identifier: Apache-2.0

package codexadapter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

const (
	bypass    = string(types.PermissionBypass)
	workspace = string(types.PermissionWorkspace)
	auto      = string(types.PermissionAuto)
	standard  = string(types.SpeedStandard)
	fast      = string(types.SpeedFast)
)

var takes = adaptercore.Takes{Name: "codexadapter", Rules: true, Marketplaces: true, Plugins: true, Fast: "fast service tier"}

func Refuse(l adaptercore.Launch, s *corev1.Config) adapter.Refused {
	refused := takes.Refuse(s, tokensOf(l), cmp.Or(l.Model, &adapter.ModelEndpoint{}).Models)
	if _, has := policyOf(s.GetPermissionMode()); !has {
		refused["permissionMode"] = fmt.Errorf("%w: %q", types.ErrPermissionModeUnsupported, s.GetPermissionMode())
	}
	return refused
}

// tokensOf are the variables that only the adapter sets.
func tokensOf(l adaptercore.Launch) map[string]string {
	env := map[string]string{}
	if e := l.Model; e != nil {
		env[endpointTokenEnv] = e.Token
	}
	if t := l.ToolServer; t != nil {
		env[toolTokenEnv] = t.Token
	}
	return env
}

// valid are the variables of the settings, but for those that Codex cannot have.
func valid(l adaptercore.Launch, s *corev1.Config) map[string]string {
	env := maps.Clone(s.Env)
	maps.DeleteFunc(env, func(k, v string) bool { return Refuse(l, &corev1.Config{Env: map[string]string{k: v}})["env"] != nil })
	return env
}

// environment is that of the process, without what the settings take out. What they set goes to Codex's commands by
// config.toml.
func environment(l adaptercore.Launch, s *corev1.Config) map[string]string {
	out, own := valid(l, s), tokensOf(l)
	maps.DeleteFunc(out, func(_, v string) bool { return v != "" })
	own["CODEX_HOME"] = l.Home
	return adaptercore.Environment(l.Env, out, own)
}

// filed is what of the settings is in CODEX_HOME.
func filed(s *corev1.Config) *corev1.Config {
	return &corev1.Config{Env: s.Env, Rules: s.Rules, McpServers: s.McpServers, Marketplaces: s.Marketplaces, Plugins: s.Plugins, Skills: s.Skills}
}

// atStart is what of that Codex reads only when it starts.
func atStart(l adaptercore.Launch, s *corev1.Config) *corev1.Config {
	return &corev1.Config{Env: valid(l, s), Rules: s.Rules}
}

// Set says that a new process is needed also when it has not come to an end: then the files can hold only a part.
func (a *Adapter) Set(ctx context.Context, now *corev1.Config) (had map[string]any, refused adapter.Refused, reopen bool, err error) {
	had, refused, err = a.apply(ctx, now, a.settings)
	switch {
	case err != nil:
	case !proto.Equal(filed(now), filed(a.settings)):
		err = a.file(ctx, now, had)
	case a.failed["rules"] != nil:
		had["rules"] = a.rules
		a.takeRules(ctx, now.Rules)
	}
	if err != nil {
		return nil, nil, true, err
	}
	a.settings = now
	maps.Copy(refused, a.failed)
	return had, refused, a.waits || a.effort && now.GetEffort() == "", nil
}

func (a *Adapter) file(ctx context.Context, now *corev1.Config, had map[string]any) error {
	failed := Refuse(a.launch, filed(now))
	lists, err := a.putLists(ctx, now, a.settings, failed)
	if err != nil {
		return err
	}
	waits := adaptercore.Had(atStart(a.launch, now), a.started, &corev1.LiveFacts{Env: a.variables(), Rules: a.rules}, nil)
	maps.Copy(had, lists)
	maps.Copy(had, waits)
	a.failed, a.waits = failed, waits["env"] != nil
	if waits["rules"] != nil {
		a.takeRules(ctx, now.Rules)
	}
	return nil
}

// takeRules has the rules wait for the next process. The check can fail by chance, so Set asks again until they are taken.
func (a *Adapter) takeRules(ctx context.Context, r *corev1.Rules) {
	delete(a.failed, "rules")
	if err := a.checkRules(ctx, r); err != nil {
		a.failed["rules"] = err
	} else {
		a.waits = true
	}
}

type threadSettings struct {
	Model, ApprovalsReviewer string
	ServiceTier              *string
	ApprovalPolicy           json.RawMessage
	Sandbox, SandboxPolicy   *struct {
		Type          string
		NetworkAccess bool
	}
}

type policy struct{ mode, approval, reviewer, sandbox string }

var policies = []policy{
	{bypass, "never", "user", "danger-full-access"},
	{workspace, "never", "user", "workspace-write"},
	{auto, "on-request", "auto_review", "workspace-write"},
}

// policyOf is how Codex runs in a mode, and that of workspace for one that it does not have.
func policyOf(mode string) (policy, bool) {
	i := slices.IndexFunc(policies, func(p policy) bool { return p.mode == cmp.Or(mode, bypass) })
	if i < 0 {
		return policies[1], false
	}
	return policies[i], true
}

func (p policy) params(writable []string) map[string]any {
	sandbox := map[string]any{"type": "dangerFullAccess"}
	if p.mode != bypass {
		sandbox = map[string]any{"type": "workspaceWrite", "writableRoots": append([]string{}, writable...), "networkAccess": true}
	}
	return map[string]any{"approvalPolicy": p.approval, "approvalsReviewer": p.reviewer, "sandboxPolicy": sandbox}
}

// mode is "" for settings that no mode has, such as those of a load: it takes no network access.
func (s threadSettings) mode() string {
	switch box, approval := cmp.Or(s.SandboxPolicy, s.Sandbox), string(s.ApprovalPolicy); {
	case box == nil:
	case box.Type == "dangerFullAccess" && approval == `"never"`:
		return bypass
	case box.Type != "workspaceWrite" || !box.NetworkAccess:
	case approval == `"never"`:
		return workspace
	case approval == `"on-request"` && (s.ApprovalsReviewer == "auto_review" || s.ApprovalsReviewer == "guardian_subagent"):
		return auto
	}
	return ""
}

// speed is "" for a service tier that no speed has.
func (a *Adapter) speed() string {
	switch {
	case a.tier == nil || *a.tier == "default":
		return standard
	case *a.tier == "priority" || *a.tier == "fast":
		return fast
	}
	return ""
}

// apply puts the settings of a turn in force, which Codex takes while it runs. Codex checks none of them, so the
// adapter asks again what it has.
func (a *Adapter) apply(ctx context.Context, now, last *corev1.Config) (map[string]any, adapter.Refused, error) {
	model, effort, err := a.has(ctx)
	if err != nil {
		return nil, nil, err
	}
	a.Lock()
	known, speed, mode := a.model, a.speed(), a.mode
	a.Unlock()
	had := adaptercore.Had(now, last, &corev1.LiveFacts{Model: &model, SmallModel: new(string), Effort: &effort, Speed: &speed, PermissionMode: &mode}, nil)
	want := &corev1.Config{Model: now.Model, SmallModel: now.SmallModel, Effort: now.Effort, Speed: now.Speed, PermissionMode: now.PermissionMode}
	if now.Model == nil {
		want.Model = &model
	}
	refused := Refuse(a.launch, want)
	if now.Model == nil && a.launch.Model != nil && known != model {
		refused["model"] = errors.New("codexadapter: cannot confirm the loaded thread's default model")
	}
	run := cmp.Or(now.GetSpeed(), speed)
	if a.launch.Model != nil {
		if m, is := a.launch.Model.Models[*want.Model]; is && !m.Fast && run == fast {
			run = standard
		}
	}
	var tier *string
	if run == fast {
		tier = proto.String("priority")
	}
	p, _ := policyOf(now.GetPermissionMode())
	sent := false
	update := func(path string, due bool, params map[string]any, took func()) {
		if why := refused["model"]; due && why != nil && path != "permissionMode" {
			refused[path], due = why, false
		}
		if !due {
			return
		}
		sent, params["threadId"] = true, a.main.id
		if err := a.ask(ctx, "thread/settings/update", params, nil); err != nil {
			refused[path] = err
			return
		}
		a.Lock()
		defer a.Unlock()
		took()
	}
	update("model", *want.Model != model, map[string]any{"model": want.Model}, func() {})
	update("effort", want.GetEffort() != "" && want.GetEffort() != effort && refused["effort"] == nil,
		map[string]any{"effort": want.Effort}, func() { a.effort = true })
	update("speed", run != speed, map[string]any{"serviceTier": tier}, func() { a.tier = tier })
	update("permissionMode", p.mode != mode && refused["permissionMode"] == nil, p.params(a.launch.WritableDirs), func() { a.mode = p.mode })
	if !sent {
		return had, refused, nil
	}
	if model, effort, err = a.has(ctx); err != nil {
		return nil, nil, err
	}
	switch {
	case refused["model"] != nil:
	case model != *want.Model:
		refused["model"] = fmt.Errorf("codexadapter: requested model %s, Codex reports %s", *want.Model, model)
	case refused["effort"] == nil && want.GetEffort() != "" && effort != want.GetEffort():
		refused["effort"] = fmt.Errorf("codexadapter: requested %s effort %s, Codex reports %s effort %q", *want.Model, *want.Effort, model, effort)
	}
	a.Lock()
	defer a.Unlock()
	a.runs(model)
	return had, refused, nil
}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlKey(s string) string {
	if bareKey.MatchString(s) {
		return s
	}
	return strconv.Quote(s)
}

type config struct {
	Servers      map[string]server                       `json:"mcp_servers"`
	Marketplaces map[string]struct{ Source, Ref string } `json:"marketplaces"`
	Policy       struct{ Set map[string]string }         `json:"shell_environment_policy"`
}

type server struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"http_headers,omitempty"`
	Enabled *bool             `json:"enabled,omitempty"`
}

type layers struct {
	Config config
	Layers []struct {
		Name   struct{ Type string }
		Config config
	}
}

// config is what Codex reads from all its files. What cannot be read of it is left out.
func (a *Adapter) config(ctx context.Context) (cfg layers, err error) {
	var raw json.RawMessage
	err = a.ask(ctx, "config/read", map[string]any{"cwd": a.launch.WorkDir, "includeLayers": true}, &raw)
	_ = json.Unmarshal(raw, &cfg)
	return cfg, err
}

type edit struct {
	KeyPath       string `json:"keyPath"`
	Value         any    `json:"value"`
	MergeStrategy string `json:"mergeStrategy"`
}

// write changes config.toml. Without an edit, the running conversation reads it again.
func (a *Adapter) write(ctx context.Context, edits ...edit) error {
	return a.ask(ctx, "config/batchWrite", map[string]any{"edits": append([]edit{}, edits...), "reloadUserConfig": len(edits) == 0}, nil)
}

func replace(key string, value any) edit { return edit{key, value, "replace"} }

// putEnv writes the variables that Codex's commands get, for the next load.
func (a *Adapter) putEnv(ctx context.Context, now, last *corev1.Config) error {
	want, before := &corev1.Config{Env: valid(a.launch, now)}, &corev1.Config{Env: valid(a.launch, last)}
	if len(want.Env)+len(before.Env) == 0 {
		return nil
	}
	cfg, err := a.config(ctx)
	if err != nil {
		return err
	}
	has := &corev1.LiveFacts{Env: adaptercore.EnvFact(cfg.Config.Policy.Set)}
	differ, _ := adaptercore.Had(want, before, has, nil)["env"].(map[string]*string)
	var edits []edit
	for _, k := range slices.Sorted(maps.Keys(differ)) {
		edits = append(edits, replace("shell_environment_policy.set."+tomlKey(k), adaptercore.Optional(want.Env[k])))
	}
	if edits == nil {
		return nil
	}
	return a.write(ctx, edits...)
}

// putLists gives Codex the servers, marketplaces, plugins and skills of now, and takes out those that only last has.
// had is what it had at each path that changed.
func (a *Adapter) putLists(ctx context.Context, now, last *corev1.Config, refused adapter.Refused) (map[string]any, error) {
	if len(now.McpServers)+len(now.Marketplaces)+len(now.Plugins)+len(now.Skills)+
		len(last.McpServers)+len(last.Marketplaces)+len(last.Plugins)+len(last.Skills) == 0 {
		return nil, nil
	}
	cfg, err := a.config(ctx)
	if err != nil {
		return nil, err
	}
	offers, err := a.marketplaces(ctx)
	if err != nil {
		return nil, err
	}
	skills, err := a.skills(ctx, false)
	if err != nil {
		return nil, err
	}
	skills.Values = slices.DeleteFunc(skills.Values, func(s *corev1.LiveSkill) bool { return s.GetScope() != string(types.ScopeHome) })
	had := adaptercore.Had(filed(now), filed(last), &corev1.LiveFacts{McpServers: cfg.Config.servers(),
		Marketplaces: cfg.Config.marketplaces(offers), Skills: skills}, adaptercore.SkillIn(filepath.Join(a.launch.Home, "skills")))
	todo := maps.Clone(had)
	put := func(path string, do func() (changed bool, err error)) {
		if _, due := todo[path]; !due || refused[path] != nil {
			return
		}
		delete(todo, path)
		if changed, err := do(); err != nil {
			refused[path] = err
		} else if !changed {
			delete(had, path)
		}
	}
	for _, m := range now.Marketplaces {
		put("marketplaces."+m.Name, func() (bool, error) { return a.addMarketplace(ctx, m, cfg.Config) })
	}
	if len(now.Marketplaces) > 0 {
		if offers, err = a.marketplaces(ctx); err != nil {
			return nil, err
		}
	}
	hadPlugins := adaptercore.Had(filed(now), filed(last), &corev1.LiveFacts{Plugins: plugins(offers)}, nil)
	maps.Copy(had, hadPlugins)
	maps.Copy(todo, hadPlugins)
	for _, p := range now.Plugins {
		put("plugins."+p.Name, func() (bool, error) { return a.putPlugin(ctx, offers, p) })
	}
	for _, p := range last.Plugins {
		put("plugins."+p.Name, func() (bool, error) { return true, a.uninstall(ctx, offers, p.Name, "") })
	}
	for _, m := range last.Marketplaces {
		put("marketplaces."+m.Name, func() (bool, error) {
			if _, ours := cfg.Config.Marketplaces[m.Name]; !ours {
				return false, nil
			}
			return true, a.removeMarketplace(ctx, m.Name)
		})
	}
	for _, s := range now.McpServers {
		entry := server{Command: s.Command, Args: s.Args.GetValues(), Env: s.Env.GetValues(), URL: s.Url, Headers: s.Headers.GetValues()}
		if !s.Enabled {
			entry.Enabled = &s.Enabled
		}
		put("mcpServers."+s.Name, func() (bool, error) { return true, a.write(ctx, replace("mcp_servers."+tomlKey(s.Name), entry)) })
	}
	for _, s := range last.McpServers {
		put("mcpServers."+s.Name, func() (bool, error) { return true, a.write(ctx, replace("mcp_servers."+tomlKey(s.Name), nil)) })
	}
	if slices.ContainsFunc(slices.Collect(maps.Keys(had)), func(path string) bool { return strings.HasPrefix(path, "skills.") }) {
		if err := a.putSkills(ctx, now.Skills, last.Skills, refused); err != nil {
			return nil, err
		}
	}
	if len(had) == 0 {
		return nil, nil
	}
	return had, a.write(ctx)
}

// addMarketplace adds a marketplace, which names itself. Codex takes no other source for a name that it has, so ours
// goes first.
func (a *Adapter) addMarketplace(ctx context.Context, m *corev1.MarketplaceConfig, has config) (bool, error) {
	var added struct {
		MarketplaceName string
		AlreadyAdded    bool
	}
	add := func() error { return a.ask(ctx, "marketplace/add", map[string]any{"source": m.Source}, &added) }
	err := add()
	if _, ours := has.Marketplaces[m.Name]; err != nil && ours {
		if err = a.removeMarketplace(ctx, m.Name); err == nil {
			err = add()
		}
	}
	if err == nil && added.MarketplaceName != m.Name {
		if !added.AlreadyAdded {
			_ = a.removeMarketplace(ctx, added.MarketplaceName)
		}
		err = fmt.Errorf("codexadapter: marketplace at %s is %q, not %q", m.Source, added.MarketplaceName, m.Name)
	}
	return !added.AlreadyAdded, err
}

func (a *Adapter) removeMarketplace(ctx context.Context, name string) error {
	return a.ask(ctx, "marketplace/remove", map[string]any{"marketplaceName": name}, nil)
}

// putPlugin has Codex install the plugin or switch it, in place of one of the same name from elsewhere.
func (a *Adapter) putPlugin(ctx context.Context, offers []marketplace, p *corev1.PluginConfig) (changed bool, err error) {
	var from marketplace
	var offer plugin
	for _, m := range offers {
		fits := p.Source == nil || *p.Source == m.Name || m.Path != nil && *p.Source == *m.Path
		for _, o := range m.Plugins {
			if fits && o.Name == p.Name && (offer.ID == "" || o.Installed && !offer.Installed) {
				from, offer = m, o
			}
		}
	}
	if offer.ID == "" {
		return false, fmt.Errorf("codexadapter: no marketplace offers plugin %q", p.Name)
	}
	if err := a.uninstall(ctx, offers, p.Name, offer.ID); err != nil {
		return true, err
	}
	on := offer.Enabled
	if !offer.Installed {
		params := map[string]any{"pluginName": p.Name, "marketplacePath": from.Path}
		if from.Path == nil {
			params = map[string]any{"pluginName": p.Name, "remoteMarketplaceName": from.Name}
		}
		if err := a.ask(ctx, "plugin/install", params, nil); err != nil {
			return true, err
		}
		on = true
	}
	if on != p.Enabled {
		err = a.write(ctx, replace("plugins."+strconv.Quote(offer.ID)+".enabled", p.Enabled))
	}
	return !offer.Installed || on != p.Enabled, err
}

// uninstall takes out the plugins of a name, but for the one with the id keep.
func (a *Adapter) uninstall(ctx context.Context, offers []marketplace, name, keep string) error {
	for _, m := range offers {
		for _, p := range m.Plugins {
			if p.Name != name || !p.Installed || p.ID == keep {
				continue
			}
			if err := a.ask(ctx, "plugin/uninstall", map[string]any{"pluginId": p.ID}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// putSkills writes the skills that are off, too, because Codex switches a skill by its name.
func (a *Adapter) putSkills(ctx context.Context, now, last []*corev1.SkillConfig, refused adapter.Refused) error {
	adaptercore.WriteSkills(a.launch.User, filepath.Join(a.launch.Home, "skills"), now, last, refused)
	has, err := a.skills(ctx, true)
	if err != nil {
		return err
	}
	for _, s := range now {
		if !slices.ContainsFunc(has.Values, func(l *corev1.LiveSkill) bool { return l.Name == s.Name && l.Enabled != s.Enabled }) {
			continue
		}
		if err := a.ask(ctx, "skills/config/write", map[string]any{"name": s.Name, "enabled": s.Enabled}, nil); err != nil {
			refused["skills."+s.Name] = err
		}
	}
	return nil
}

const allowHeader, denyHeader = "# paddock: allow\n", "# paddock: deny\n"

func rulesText(r *corev1.Rules) string {
	var b strings.Builder
	for _, rule := range r.GetAllow() {
		b.WriteString(allowHeader + rule + "\n")
	}
	for _, rule := range r.GetDeny() {
		b.WriteString(denyHeader + rule + "\n")
	}
	return b.String()
}

func readRules(text string) *corev1.Rules {
	out := &corev1.Rules{}
	for _, part := range strings.Split("\n"+strings.TrimSuffix(text, "\n"), "\n# paddock: ")[1:] {
		if rule, is := strings.CutPrefix(part, "allow\n"); is {
			out.Allow = append(out.Allow, rule)
		} else if rule, is := strings.CutPrefix(part, "deny\n"); is {
			out.Deny = append(out.Deny, rule)
		}
	}
	return out
}

// writeRules puts the rules into a file of their own, which Codex reads when it starts. Rules that it cannot read
// leave the file as it is.
func (a *Adapter) writeRules(ctx context.Context, now, last *corev1.Rules) error {
	path := filepath.Join(a.launch.Home, "rules", "paddock.rules")
	has, _ := os.ReadFile(path)
	a.rules = readRules(string(has))
	text := rulesText(now)
	if now == nil && last == nil || text == string(has) {
		return nil
	}
	err := a.checkRules(ctx, now)
	if err != nil {
		return err
	}
	if text == "" {
		err = adaptercore.As(a.launch.User, func() error { return os.Remove(path) })
	} else {
		err = adaptercore.WriteFileAtomic(a.launch.User, path, []byte(text), 0o644)
	}
	if err != nil {
		return fmt.Errorf("write rules: %w", err)
	}
	a.rules = readRules(text)
	return nil
}

var rulesTimeout = 10 * time.Second

// oneDecision goes before the rules of a list, on one line, because Codex says the line of what it cannot read. A rule
// with another decision would do the opposite of its list.
const oneDecision = `def prefix_rule(*args, **kwargs): return None if kwargs.get("decision", args[1] if len(args) > 1 else "none") in [%s] else fail(%q)`

func (a *Adapter) checkRules(ctx context.Context, r *corev1.Rules) error {
	if len(r.GetAllow())+len(r.GetDeny()) == 0 {
		return nil
	}
	private, args, dir := adaptercore.NewPrivateDir(a.launch.User), []string{"execpolicy", "check"}, ""
	defer private.Remove()
	for _, file := range [][2]string{
		{"allow.rules", fmt.Sprintf(oneDecision, `"allow", "none"`, `a rule under allow has decision="allow"`) + "\n" + strings.Join(r.Allow, "\n")},
		{"deny.rules", fmt.Sprintf(oneDecision, `"forbidden"`, `a rule under deny has decision="forbidden"`) + "\n" + strings.Join(r.Deny, "\n")},
		{"paddock.rules", rulesText(r)},
	} {
		path, err := private.Write(file[0], []byte(file[1]))
		if err != nil {
			return fmt.Errorf("check rules: %w", err)
		}
		dir, args = filepath.Dir(path), append(args, "--rules", file[0])
	}
	ctx, cancel := context.WithTimeout(ctx, rulesTimeout)
	defer cancel()
	check := a.launch.Command("Codex", "codex", a.env, append(args, "--", "true")...)
	check.Dir = dir
	_, err := check.Output(ctx)
	if err == nil {
		return nil
	}
	says, exit := "", (*exec.ExitError)(nil)
	if errors.As(err, &exit) {
		says = strings.TrimSpace(string(exit.Stderr))
	}
	if _, why, read := strings.Cut(says, "Error: "); read {
		return fmt.Errorf("Codex cannot take the rules. A rule of Codex looks like `prefix_rule(pattern=[\"git\", \"push\"], decision=\"forbidden\")`. Codex says: %s", why)
	}
	return fmt.Errorf("check rules: codex execpolicy check: %w: %s", cmp.Or(ctx.Err(), err), cmp.Or(says, "no output"))
}
