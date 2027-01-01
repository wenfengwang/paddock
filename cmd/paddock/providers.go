// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"go.paddockai.dev/paddock"
)

var modelProviderCommands = []command{
	cmd("model-providers list [--project PROJECT] [--json]", "", func(c *call) ([]paddock.ModelProvider, error) {
		return collect(c.in.ModelProviders.List(c.ctx, paddock.ListOptions{}))
	}, list("No model providers.", "NAME\tPROTOCOLS\tMODELS\tSTATUS\tCREATED", func(c *call, p paddock.ModelProvider) []string {
		return []string{p.Name, joined(p.Protocols, protocolName), joined(p.Models, modelID), string(p.Status), c.time(p.CreatedAt)}
	})),
	cmd("model-providers get NAME [--project PROJECT] [--json]", "",
		func(c *call) (*paddock.ModelProvider, error) { return c.in.ModelProviders.Get(c.ctx, c.args[0]) }, showModelProvider),
	deletes("model-providers delete NAME [--project PROJECT] [--json]", "A provider whose models a template version or an agent names is refused.",
		func(c *call) error { return c.in.ModelProviders.Delete(c.ctx, c.args[0]) }),
	cmd("model-providers create NAME --protocols P1,P2 --models M1,M2 [--base-url URL] [--test-model M] (--api-key-env VAR|--api-key-stdin) [--project PROJECT] [--json]",
		"--protocols are the APIs that the provider's endpoint serves, the preferred one first: anthropic (Messages), openai\n"+
			"(Responses) or both. --base-url is its address; only a provider of one protocol can leave it out, for the official one.\n"+
			"The key comes from the environment variable --api-key-env names, or from standard input with --api-key-stdin,\n"+
			"never from the command line. The server tries each protocol with a short conversation before it stores the provider.",
		func(c *call) (*paddock.ModelProvider, error) {
			protocols, models := commaList[paddock.Protocol](c.value("protocols")), commaList[string](c.value("models"))
			if len(protocols) == 0 || len(models) == 0 {
				return nil, usageError("--protocols and --models are required")
			}
			key, err := c.apiKey()
			if err != nil {
				return nil, err
			}
			if key == nil {
				return nil, usageError("pass the key with --api-key-env VAR or --api-key-stdin")
			}
			return c.in.ModelProviders.Create(c.ctx, paddock.CreateModelProviderRequest{Name: c.args[0], Protocols: protocols,
				BaseURL: c.given("base-url"), APIKey: *key, Models: models, TestModel: c.given("test-model")})
		}, showModelProvider),
	cmd("model-providers update NAME [--protocols P1,P2] [--models M1,M2] [--base-url URL] [--test-model M] [--api-key-env VAR|--api-key-stdin] [--project PROJECT] [--json]",
		"Each flag given replaces the stored value, --protocols and --models the whole list, and a key left out is kept.\n"+
			"A new key, base URL or list of protocols is tried first. Removing a model that a template version or an agent\n"+
			"names, or a protocol that its harness needs, is refused.",
		func(c *call) (*paddock.ModelProvider, error) {
			key, err := c.apiKey()
			if err != nil {
				return nil, err
			}
			req := paddock.UpdateModelProviderRequest{BaseURL: c.given("base-url"), APIKey: key, TestModel: c.given("test-model")}
			if c.has("models") {
				req.Models = paddock.Ptr(commaList[string](c.value("models")))
			}
			if c.has("protocols") {
				req.Protocols = paddock.Ptr(commaList[paddock.Protocol](c.value("protocols")))
			}
			if req == (paddock.UpdateModelProviderRequest{}) {
				return nil, usageError("nothing to change: pass --protocols, --models, --base-url, --test-model, --api-key-env or --api-key-stdin")
			}
			return c.in.ModelProviders.Update(c.ctx, c.args[0], req)
		}, showModelProvider),
}

func (c *call) apiKey() (*string, error) {
	switch env := c.value("api-key-env"); {
	case env != "" && c.on("api-key-stdin"):
		return nil, usageError("pass one of --api-key-env and --api-key-stdin")
	case env != "":
		key := os.Getenv(env)
		if key == "" {
			return nil, fmt.Errorf("the environment variable %s, which --api-key-env names, is empty or unset", env)
		}
		return &key, nil
	case c.on("api-key-stdin"):
		key, err := c.readSecretValue()
		return &key, err
	}
	return nil, nil
}

func protocolName(p paddock.Protocol) string { return string(p) }

func modelID(m paddock.ProviderModel) string { return m.ID }

var showModelProvider = card(func(c *call, p *paddock.ModelProvider) [][2]string {
	return [][2]string{{"name", p.Name}, {"protocols", joined(p.Protocols, protocolName)}, {"base url", orDash(p.BaseURL)}, {"key", p.KeyPreview},
		{"models", joined(p.Models, modelID)}, {"status", string(p.Status)}, {"last error", orDash(p.LastError)}, {"status changed", c.time(p.StatusChangedAt)},
		{"created", c.time(p.CreatedAt)}, {"updated", c.time(p.UpdatedAt)}}
})

var sandboxProviderCommands = []command{
	cmd("sandbox-providers list [--project PROJECT] [--json]", "", func(c *call) ([]paddock.SandboxProvider, error) {
		return collect(c.in.SandboxProviders.List(c.ctx))
	}, list("No sandbox providers.", "ID\tNAME\tKIND\tSCOPE\tCREATED", func(c *call, p paddock.SandboxProvider) []string {
		return []string{p.ID, p.Name, string(p.Kind), scopeOf(&p), c.time(orDash(p.CreatedAt))}
	})),
	cmd("sandbox-providers get ID [--project PROJECT] [--json]", "",
		func(c *call) (*paddock.SandboxProvider, error) { return c.in.SandboxProviders.Get(c.ctx, c.args[0]) }, showSandboxProvider),
	deletes("sandbox-providers delete ID [--project PROJECT] [--json]", "A provider an agent names or a sandbox lives on is refused.",
		func(c *call) error { return c.in.SandboxProviders.Delete(c.ctx, c.args[0]) }),
	cmd("sandbox-providers create --kind e2b|instabox|ssh --config JSON|@FILE [--name NAME] [--idle-sleep SECONDS] [--project PROJECT] [--json]",
		"--config is the kind's configuration with its secret fields, inline JSON or @FILE of a JSON file.\n"+
			"--idle-sleep sets its idleSleepSeconds. A configuration that does not work is refused.",
		func(c *call) (*paddock.SandboxProvider, error) {
			name := c.value("kind")
			req := paddock.CreateSandboxProviderRequest{Name: name, Kind: paddock.CreateSandboxProviderRequestKind(name)}
			if name == "" || !c.has("config") {
				return nil, usageError("--kind and --config are required")
			}
			if c.has("name") {
				req.Name = c.value("name")
			}
			var err error
			if req.Config, err = c.sandboxConfig(); err != nil {
				return nil, err
			}
			return c.in.SandboxProviders.Create(c.ctx, req)
		}, showSandboxProvider),
	cmd("sandbox-providers update ID [--config JSON|@FILE] [--name NAME] [--idle-sleep SECONDS|none] [--project PROJECT] [--json]",
		"Each field of --config replaces the stored one; a field left out keeps its value. --idle-sleep sets idleSleepSeconds;\n"+
			"none removes it, so the kind's idle sleep applies.",
		func(c *call) (*paddock.SandboxProvider, error) {
			if !c.has("config", "name", "idle-sleep") {
				return nil, usageError("nothing to change: pass --config, --name or --idle-sleep")
			}
			config, err := c.sandboxConfig()
			if err != nil {
				return nil, err
			}
			now, err := c.in.SandboxProviders.Get(c.ctx, c.args[0])
			if err != nil {
				return nil, err
			}
			return c.in.SandboxProviders.Update(c.ctx, c.args[0], paddock.UpdateSandboxProviderRequest{Name: c.given("name"),
				Kind: paddock.UpdateSandboxProviderRequestKind(now.Kind), Config: config})
		}, showSandboxProvider),
}

func (c *call) sandboxConfig() (json.RawMessage, error) {
	config := map[string]json.RawMessage{}
	if c.has("config") {
		text, err := textOrFile(c.value("config"))
		if err != nil {
			return nil, err
		}
		if json.Unmarshal(text, &config) != nil || config == nil {
			return nil, usageError("--config: want a JSON object, or @FILE of one")
		}
	}
	if c.value("idle-sleep") == "none" {
		config["idleSleepSeconds"] = json.RawMessage("null")
	} else if c.has("idle-sleep") {
		config["idleSleepSeconds"] = json.RawMessage(fmt.Sprint(c.number("idle-sleep")))
	}
	return json.Marshal(config)
}

var showSandboxProvider = card(func(c *call, p *paddock.SandboxProvider) [][2]string {
	var config bytes.Buffer
	_ = json.Compact(&config, p.Config)
	fields := [][2]string{{"id", p.ID}, {"name", p.Name}, {"kind", string(p.Kind)}, {"scope", scopeOf(p)}, {"config", config.String()},
		{"created", c.time(orDash(p.CreatedAt))}}
	for _, o := range p.Orphans {
		state := "being deleted"
		if o.LastError != nil {
			state = "last delete failed: " + *o.LastError
		}
		fields = append(fields, [2]string{"orphan", o.AgentID + " (" + state + ")"})
	}
	return fields
})

func scopeOf(p *paddock.SandboxProvider) string {
	switch {
	case p.Scope != paddock.SandboxProviderScopeDeployment:
		return string(p.Scope)
	case p.Default:
		return "deployment, read-only, default"
	}
	return "deployment, read-only"
}
