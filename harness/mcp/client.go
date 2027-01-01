// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.paddockai.dev/harness/core"
)

type Server struct {
	Name    string            `json:"name"`
	Kind    string            `json:"kind"`
	URL     string            `json:"url,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Token   string            `json:"-"`
}

type Status struct {
	Name  string   `json:"name"`
	Kind  string   `json:"kind"`
	State string   `json:"state"`
	Error string   `json:"error,omitempty"`
	Tools []string `json:"tools,omitempty"`
}

type Client struct {
	peers []*peer
	defs  []core.Definition
	tools map[string]tool
}

type tool struct {
	peer *peer
	name string
}

type definition struct {
	Name, Description string
	InputSchema       json.RawMessage
}

func Open(ctx context.Context, servers []Server, dir string, env []string) *Client {
	c := &Client{peers: make([]*peer, len(servers)), tools: make(map[string]tool)}
	startup, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for i, spec := range servers {
		p := &peer{info: Status{Name: spec.Name, Kind: spec.Kind}}
		c.peers[i] = p
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.open(startup, spec, dir, env)
		}()
	}
	wg.Wait()
	for _, p := range c.peers {
		for _, d := range p.definitions {
			name := "mcp__" + p.info.Name + "__" + d.Name
			if _, exists := c.tools[name]; exists {
				continue
			}
			c.defs = append(c.defs, core.Definition{Name: name, Description: p.redact(d.Description), Parameters: d.InputSchema})
			c.tools[name] = tool{p, d.Name}
		}
	}
	return c
}

func (c *Client) Close() {
	for _, p := range c.peers {
		if p.info.State == "loaded" {
			p.close()
		}
	}
}

func (c *Client) Servers() []Status {
	var servers []Status
	for _, p := range c.peers {
		info := p.info
		info.Tools = slices.Clone(info.Tools)
		servers = append(servers, info)
	}
	return servers
}

func (c *Client) Definitions() []core.Definition { return c.defs }

func (p *peer) open(ctx context.Context, spec Server, dir string, env []string) {
	err := p.connect(spec, dir, env)
	if err == nil {
		if p.definitions, err = p.discover(ctx); err != nil {
			p.close()
		}
	}
	if errors.Is(err, errNoCommand) {
		err = errNoCommand
	}
	if err != nil {
		p.info.State, p.info.Error = "failed", err.Error()
		return
	}
	p.info.State = "loaded"
	for _, d := range p.definitions {
		p.info.Tools = append(p.info.Tools, d.Name)
	}
}

func (p *peer) connect(spec Server, dir string, env []string) error {
	switch spec.Kind {
	case "http":
		p.transport, p.token = newEndpoint(spec)
		return nil
	case "stdio":
		program, err := start(spec, dir, env)
		p.transport, p.token = program, spec.Token
		return err
	default:
		return errors.New("unsupported MCP transport")
	}
}

func (p *peer) discover(ctx context.Context) ([]definition, error) {
	var init struct{ ProtocolVersion string }
	if err := p.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": "harness", "version": "1"},
	}, &init); err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if init.ProtocolVersion == "" {
		return nil, errors.New("missing MCP protocol version")
	}
	if e, ok := p.transport.(*endpoint); ok {
		e.headers.Set("MCP-Protocol-Version", init.ProtocolVersion)
	}
	if err := p.call(ctx, "notifications/initialized", nil, nil); err != nil {
		return nil, fmt.Errorf("notify initialized: %w", err)
	}
	var defs []definition
	params := map[string]string{}
	seen := map[string]bool{}
	for {
		var page struct {
			Tools      []definition
			NextCursor string
		}
		if err := p.call(ctx, "tools/list", params, &page); err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		if page.Tools == nil || seen[page.NextCursor] {
			return nil, errors.New("invalid MCP tool list")
		}
		for _, d := range page.Tools {
			if d.Name == "" || p.redact(d.Name) != d.Name || !bytes.HasPrefix(d.InputSchema, []byte("{")) {
				return nil, errors.New("invalid MCP tool definition")
			}
		}
		defs = append(defs, page.Tools...)
		if page.NextCursor == "" {
			return defs, nil
		}
		seen[page.NextCursor] = true
		params["cursor"] = page.NextCursor
	}
}

func (c *Client) Run(ctx context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := c.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown MCP tool %q", name)
	}
	var result struct {
		Content           []struct{ Type, Text string }
		StructuredContent json.RawMessage
		IsError           bool
	}
	if err := t.peer.call(ctx, "tools/call", map[string]any{"name": t.name, "arguments": args}, &result); err != nil {
		return "", fmt.Errorf("call %s: %w", name, err)
	}
	var text []string
	for _, part := range result.Content {
		if part.Type == "text" {
			text = append(text, part.Text)
		}
	}
	out := strings.Join(text, "\n")
	if len(text) == 0 {
		out = string(result.StructuredContent)
	}
	out = t.peer.redact(out)
	if result.IsError {
		return "", fmt.Errorf("%s failed: %s", name, out)
	}
	return out, nil
}
