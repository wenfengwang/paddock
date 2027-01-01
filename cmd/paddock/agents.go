// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"go.paddockai.dev/paddock"
)

var agentCommands = []command{
	cmd("agents create [--template NAME[@N] | --url URL] [--id agt_...] [--metadata K=V]... [--secret NAME=VALUE]... [--secret-from-env NAME[=VAR]]... "+
		"[--secret-host NAME=HOST[:HEADER[:AUTH[:USERNAME]]]]... [--sandbox-provider ID] [--idle-sleep SECONDS] [--self-edit true|false] [--project PROJECT] [--json]",
		"NAME is created at its latest version; without --template or --url the agent is bare.\n"+
			"URL is a template's directory on GitHub, https://github.com/OWNER/REPO/tree/REF/DIR. It is published to the project\n"+
			"first, as templates create does, and the agent is made from that version.\n"+
			"The agent needs a value of every secret its template version lists; a missing one is refused, naming them.\n"+
			"A secret is a plain environment variable; with --secret-host it is bound to those hosts.\n"+
			"With --self-edit false the agent cannot change itself: its own commits are refused, and yours take effect.", createAgent, showAgent),
	cmd("agents list [--project PROJECT] [--json]", "",
		func(c *call) ([]paddock.Agent, error) {
			return collect(c.in.Agents.List(c.ctx, paddock.AgentListOptions{}))
		},
		list("No agents.", "AGENT\tTEMPLATE\tSANDBOX\tCREATED", func(c *call, a paddock.Agent) []string {
			return []string{a.ID, templateRef(a.Template), string(a.Sandbox.State), c.time(a.CreatedAt)}
		})),
	cmd("agents get AGENT [--json]", "", func(c *call) (*paddock.Agent, error) { return c.Agent(c.args[0]).Get(c.ctx) }, showAgent),
	cmd("agents update AGENT [--sandbox-provider ID] [--idle-sleep SECONDS|none] [--self-edit true|false] [--json]",
		"--sandbox-provider names the provider instance of the agent's next sandbox. --idle-sleep overrides the\n"+
			"instance's idle sleep; none brings the instance's back. With --self-edit false the agent cannot change itself:\n"+
			"its own commits are refused from now on, and yours take effect.", updateAgent, showAgent),
	deletes("agents delete AGENT [--json]", "", func(c *call) error { return c.Agent(c.args[0]).Delete(c.ctx) }),
	cmd("agents metadata set AGENT K=V... [--json]", "V empty removes K.", func(c *call) (*paddock.Agent, error) {
		md, err := metadataPairs(c.args[1:], true)
		if err != nil {
			return nil, err
		}
		return c.Agent(c.args[0]).Update(c.ctx, paddock.UpdateAgentRequest{Metadata: paddock.Set(md)})
	}, showAgent),
	{"agents watch AGENT [--since CURSOR] [--json]",
		"Prints the agent with its sandbox's state, then each change of it and its agent-level markers, until Ctrl-C.\n" +
			"--since continues after a cursor an earlier watch printed; --json prints each update as one JSON line.", remote, watchAgent},
	cmd("agents recreate-sandbox AGENT [--json]",
		"Replaces a lost sandbox with an empty one: the files of its workspace are gone; its sessions and their log are kept.",
		func(c *call) (map[string]string, error) {
			return map[string]string{"recreating": c.args[0]}, c.Agent(c.args[0]).RecreateSandbox(c.ctx)
		}, func(c *call, v map[string]string) {
			fmt.Fprintf(c.stdout, "recreating the sandbox of %s\n", v["recreating"])
		}),
	cmd("agents fork AGENT [--sandbox-provider ID] [--json]",
		"Makes a new agent from AGENT and prints it. AGENT's sandbox is stopped first; the new agent gets its config,\n"+
			"secrets, sessions and the whole of /home/user, on its own sandbox provider instance or AGENT's. Its sandbox reads\n"+
			"sleeping until the files are copied, then awake, or lost with the reason.",
		func(c *call) (*paddock.Agent, error) {
			return c.Agent(c.args[0]).Fork(c.ctx, paddock.ForkRequest{SandboxProvider: c.given("sandbox-provider")})
		}, showAgent),
	cmd("agents secrets list AGENT [--json]", "Lists the agent's secrets, never their values.",
		func(c *call) ([]paddock.SecretInfo, error) {
			return collect(c.Agent(c.args[0]).Secrets.List(c.ctx, paddock.ListOptions{}))
		}, showSecrets),
	cmd("agents secrets set AGENT NAME [--host HOST[:HEADER[:AUTH[:USERNAME]]]]... [--json]",
		"Reads the value from standard input. Without --host the secret is a plain environment variable; with --host\n"+
			"it is bound to those hosts. AUTH is bearer, basic or raw; basic needs USERNAME.",
		func(c *call) ([]paddock.SecretInfo, error) {
			var in paddock.AgentSecretInput
			for _, spec := range c.all("host") {
				if err := bindTo(&in, "--host", spec); err != nil {
					return nil, err
				}
			}
			var err error
			if in.Value, err = c.readSecretValue(); err != nil {
				return nil, err
			}
			s, err := c.Agent(c.args[0]).Secrets.Set(c.ctx, c.args[1], in)
			if err != nil {
				return nil, err
			}
			return []paddock.SecretInfo{*s}, nil
		}, showSecrets),
	deletes("agents secrets delete AGENT NAME [--json]", "Deletes a secret of the agent, whether paddock.yaml lists its name or not.",
		func(c *call) error { return c.Agent(c.args[0]).Secrets.Delete(c.ctx, c.args[1]) }),
}

func createAgent(c *call) (*paddock.Agent, error) {
	if c.has("template") && c.has("url") {
		return nil, usageError("give --template or --url, not both")
	}
	req := paddock.CreateAgentRequest{Template: optional(c.value("template")), ID: optional(c.value("id")), SandboxProvider: c.given("sandbox-provider")}
	var err error
	if req.Secrets, err = c.secrets(); err != nil {
		return nil, err
	}
	if req.Metadata, err = metadataPairs(c.all("metadata"), false); err != nil {
		return nil, err
	}
	if c.has("idle-sleep") {
		req.IdleSleepSeconds = paddock.Ptr(c.number("idle-sleep"))
	}
	if c.has("self-edit") {
		req.SelfEdit = paddock.Ptr(c.on("self-edit"))
	}
	if c.has("url") {
		template, err := c.publishURL(c.value("url"))
		if err != nil {
			return nil, err
		}
		req.Template = &template
	}
	return c.in.Agents.Create(c.ctx, req)
}

func updateAgent(c *call) (*paddock.Agent, error) {
	if !c.has("sandbox-provider", "idle-sleep", "self-edit") {
		return nil, usageError("give --sandbox-provider, --idle-sleep or --self-edit")
	}
	var req paddock.UpdateAgentRequest
	if c.has("sandbox-provider") {
		req.SandboxProvider = paddock.Set(c.value("sandbox-provider"))
	}
	if c.value("idle-sleep") == "none" {
		req.IdleSleepSeconds = paddock.Null[int64]()
	} else if c.has("idle-sleep") {
		req.IdleSleepSeconds = paddock.Set(c.number("idle-sleep"))
	}
	if c.has("self-edit") {
		req.SelfEdit = paddock.Set(c.on("self-edit"))
	}
	return c.Agent(c.args[0]).Update(c.ctx, req)
}

var showAgent = card(func(c *call, a *paddock.Agent) [][2]string {
	md, _ := json.Marshal(a.Metadata)
	idle := fmt.Sprintf("%ds", a.Sandbox.IdleSleepSeconds)
	if a.IdleSleepSeconds == nil {
		idle += " (the instance's)"
	}
	template := templateRef(a.Template)
	if a.Template != nil && a.Template.Latest > a.Template.Version {
		template += fmt.Sprintf(" (the latest is %d)", a.Template.Latest)
	}
	return [][2]string{{"id", a.ID}, {"template", template}, {"commit", a.Commit}, {"self edit", strconv.FormatBool(a.SelfEdit)},
		{"sandbox", string(a.Sandbox.State)}, {"sandbox provider", orDash(&a.SandboxProvider)}, {"idle sleep", idle},
		{"metadata", string(md)}, {"created", c.time(a.CreatedAt)}}
})

func templateRef(t *paddock.TemplateRef) string {
	if t == nil {
		return "bare"
	}
	return fmt.Sprintf("%s@%d", t.Name, t.Version)
}

var showSecrets = list("No secrets.", "NAME\tHOSTS\tSET", func(c *call, s paddock.SecretInfo) []string {
	hosts := joined(s.Hosts, func(h paddock.SecretHost) string { return h.Host })
	return []string{s.Name, orDash(&hosts), c.time(s.SetAt)}
})

func metadataPairs(args []string, removeEmpty bool) (map[string]any, error) {
	out := map[string]any{}
	for _, kv := range args {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, usageError(fmt.Sprintf("%q: want K=V", kv))
		}
		if out[k] = jsonOrText(v); v == "" && removeEmpty {
			out[k] = nil
		}
	}
	return out, nil
}

func jsonOrText(v string) any {
	var value any
	if json.Unmarshal([]byte(v), &value) != nil {
		return v
	}
	return value
}

func (c *call) secrets() (map[string]paddock.AgentSecretInput, error) {
	out := map[string]paddock.AgentSecretInput{}
	set := func(name, value string) {
		if _, have := out[name]; !have {
			out[name] = paddock.AgentSecretInput{Value: value}
		}
	}
	for _, kv := range c.all("secret") {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			return nil, usageError(fmt.Sprintf("--secret %q: want NAME=VALUE", name))
		}
		set(name, value)
	}
	for _, spec := range c.all("secret-from-env") {
		name, variable, ok := strings.Cut(spec, "=")
		if !ok {
			variable = name
		}
		if name == "" || variable == "" {
			return nil, usageError(fmt.Sprintf("--secret-from-env %q: want NAME or NAME=VAR", spec))
		}
		value, have := os.LookupEnv(variable)
		if !have {
			return nil, fmt.Errorf("--secret-from-env %s: the environment variable %s is not set", spec, variable)
		}
		set(name, value)
	}
	for _, spec := range c.all("secret-host") {
		name, host, ok := strings.Cut(spec, "=")
		if !ok || name == "" {
			return nil, usageError(fmt.Sprintf("--secret-host %q: want NAME=HOST[:HEADER[:AUTH[:USERNAME]]]", spec))
		}
		in, have := out[name]
		if !have {
			return nil, usageError(fmt.Sprintf("--secret-host %s: give the secret's value with --secret or --secret-from-env", name))
		}
		if err := bindTo(&in, "--secret-host", host); err != nil {
			return nil, err
		}
		out[name] = in
	}
	return out, nil
}

func bindTo(in *paddock.AgentSecretInput, flag, spec string) error {
	part := append(strings.Split(spec, ":"), "", "", "")
	if part[0] == "" || len(part) > 7 {
		return usageError(fmt.Sprintf("%s %q: want HOST[:HEADER[:AUTH[:USERNAME]]]", flag, spec))
	}
	if in.Hosts == nil {
		in.Hosts = &[]paddock.SecretHost{}
	}
	*in.Hosts = append(*in.Hosts, paddock.SecretHost{Host: part[0], Header: optional(part[1]), Auth: optional(paddock.SecretHostAuth(part[2])), Username: optional(part[3])})
	return nil
}

func (a *app) readSecretValue() (string, error) {
	if a.stdinTerminal() {
		return "", usageError("the value is read from standard input, which is a terminal; pipe it in, such as printf %s \"$VALUE\" | paddock ...")
	}
	b, err := io.ReadAll(io.LimitReader(a.stdin, 16<<10+2))
	if err != nil {
		return "", fmt.Errorf("read the value: %w", err)
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if v == "" {
		return "", errors.New("the value on standard input is empty")
	}
	return v, nil
}
