// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.paddockai.dev/harness/core"
	"go.paddockai.dev/harness/filestore"
	"go.paddockai.dev/harness/local"
	"go.paddockai.dev/harness/mcp"
	"go.paddockai.dev/harness/responses"
)

type engine = core.Session

type Session struct {
	*engine
	files  []string
	client *mcp.Client
}

func Open(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.PermissionMode != "bypass" {
		return nil, fmt.Errorf("%w: permissionMode must be explicitly set to bypass", core.ErrRefused)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	home, err := sessionHome(cfg.Home)
	if err != nil {
		return nil, err
	}
	config, files, err := cfg.load(home)
	if err != nil {
		return nil, err
	}
	if cfg.ResumeID == "" {
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, fmt.Errorf("create session home: %w", err)
		}
	}
	env := cfg.toolEnv()
	t := &tools{Tools: local.New(cfg.Dir, env)}
	model := responses.New(cfg.BaseURL, cfg.Token, cfg.Headers, config.Models)
	s, err := core.Open(ctx, config, model, t, filestore.New(home))
	if err != nil {
		return nil, fmt.Errorf("open conversation: %w", err)
	}
	t.client = mcp.Open(ctx, cfg.Servers, cfg.Dir, env)
	host := &Session{engine: s, files: files, client: t.client}
	if err := ctx.Err(); err != nil {
		host.Close()
		return nil, err
	}
	return host, nil
}

// ConversationFile returns the file under a session's home that holds
// conversation id. Every commit replaces the file and never changes it, so a
// second link to it keeps the conversation as it stood.
func ConversationFile(home, id string) string {
	return filestore.New(home).Path(core.TranscriptKey(id))
}

func (s *Session) Files() []string { return slices.Clone(s.files) }

func (s *Session) Servers() []mcp.Status { return s.client.Servers() }

func (s *Session) Close() error {
	err := s.engine.Close()
	s.client.Close()
	return err
}

type tools struct {
	core.Tools
	client *mcp.Client
}

func (t *tools) Definitions(foregroundOnly bool) []core.Definition {
	return append(t.Tools.Definitions(foregroundOnly), t.client.Definitions()...)
}

func (t *tools) Run(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if strings.HasPrefix(name, "mcp__") {
		return t.client.Run(ctx, name, args)
	}
	return t.Tools.Run(ctx, name, args)
}

func (t *tools) NewThread() core.Tools {
	return &tools{Tools: t.Tools.NewThread(), client: t.client}
}
