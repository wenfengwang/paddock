// SPDX-License-Identifier: Apache-2.0

// Package harnesses opens the adapter of a harness. The adapters live under
// agentsdk's internal packages; Open is the daemon's one way to reach them.
//
// Only the daemon imports this package; other modules import only package
// types.
package harnesses

import (
	"context"
	"fmt"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/internal/adaptercore"
	"go.paddockai.dev/agentsdk/internal/claudeadapter"
	"go.paddockai.dev/agentsdk/internal/codexadapter"
	"go.paddockai.dev/agentsdk/internal/nativeadapter"
	"go.paddockai.dev/agentsdk/internal/piadapter"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

// Harness names a harness: the agent program a session runs.
type Harness string

const (
	// ClaudeCode is Anthropic's Claude Code CLI.
	ClaudeCode Harness = "claude-code"
	// Codex is OpenAI's Codex app server.
	Codex Harness = "codex"
	// Pi is the Pi coding agent in RPC mode.
	Pi Harness = "pi"
	// Native is Paddock Harness.
	Native Harness = "native"
)

// All is every harness, in a stable order.
var All = []Harness{ClaudeCode, Codex, Pi, Native}

// NativeCommand selects the Native child process in the daemon executable.
const NativeCommand = nativeadapter.Command

// RunNative serves one Native session on the child process's standard streams.
func RunNative() error { return nativeadapter.Run() }

// Launch says where and how one session's harness process runs.
type Launch = adapter.Launch

// Open starts harness h for one session with the settings now, after it took
// out of the harness's files what only last had put there. Sessions of one
// agent may run different harnesses; every image carries them all. last is
// never nil, and empty when no process was there before; a model other than
// last's is reported as a change. The harness runs without the settings that
// are refused. The error is ErrConversationLost when the harness cannot go on
// with o.Conversation, and a *types.TurnError when its process ended.
func Open(ctx context.Context, h Harness, l Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error) {
	launch := adaptercore.Launch{Launch: l}
	switch h {
	case ClaudeCode:
		return opened(claudeadapter.Open(ctx, launch, o, now, last))
	case Codex:
		return opened(codexadapter.Open(ctx, launch, o, now, last))
	case Pi:
		return opened(piadapter.Open(ctx, launch, o, now, last))
	case Native:
		return opened(nativeadapter.Open(ctx, launch, o, now, last))
	}
	return nil, nil, fmt.Errorf("harnesses: unknown harness %q", h)
}

func opened[A adapter.Adapter](a A, refused adapter.Refused, err error) (adapter.Adapter, adapter.Refused, error) {
	if err != nil {
		return nil, nil, err
	}
	return a, refused, nil
}

// Capabilities returns what harness h supports.
func Capabilities(h Harness) (types.Capabilities, error) {
	switch h {
	case ClaudeCode:
		return claudeadapter.Capabilities(), nil
	case Codex:
		return codexadapter.Capabilities(), nil
	case Pi:
		return piadapter.Capabilities(), nil
	case Native:
		return nativeadapter.Capabilities(), nil
	}
	return types.Capabilities{}, fmt.Errorf("harnesses: unknown harness %q", h)
}

// MemoryFile returns the name of the file harness h loads from its working
// directory as the project's instructions, and from Launch.Home as the
// user's: CLAUDE.md for Claude Code, AGENTS.md for Codex, Pi and Native.
func MemoryFile(h Harness) (string, error) {
	switch h {
	case ClaudeCode:
		return "CLAUDE.md", nil
	case Codex, Pi, Native:
		return "AGENTS.md", nil
	}
	return "", fmt.Errorf("harnesses: unknown harness %q", h)
}

// LoadsMemory reports whether harness h, in a session with the variables env,
// keeps its own memory in Launch.Memory and so puts the index there,
// MEMORY.md, into each conversation itself. Claude Code does, unless env
// turns its own memory off.
func LoadsMemory(h Harness, env map[string]string) bool {
	return h == ClaudeCode && claudeadapter.LoadsMemory(env)
}
