// SPDX-License-Identifier: Apache-2.0

package types

// PermissionMode is what the harness may do without asking. Each mode's
// exact behaviour per harness may be tuned; the three names are fixed.
type PermissionMode string

const (
	// PermissionBypass allows everything and asks nothing.
	//   - Claude Code: permission mode bypassPermissions, with the OS
	//     sandbox off. AskUserQuestion still reaches the adapter through
	//     can_use_tool (section 8.2).
	//   - Codex: sandbox danger-full-access, approvalPolicy never.
	//   - Pi: its native behaviour, since Pi has no permission system.
	//   - Native: required explicitly, since tools run without checks.
	PermissionBypass PermissionMode = "bypass"

	// PermissionAuto lets the harness's own automatic reviewer decide each
	// risky call. No human is asked.
	//   - Claude Code: permission mode auto (its classifier).
	//   - Codex: sandbox workspace-write, approvalPolicy on-request and
	//     approvalsReviewer auto_review, so the Guardian auto-reviewer
	//     decides each escalation.
	//   - Pi and Native: unsupported (ErrPermissionModeUnsupported).
	PermissionAuto PermissionMode = "auto"

	// PermissionWorkspace allows writes only inside the workspace and the
	// writable directories, and asks nothing.
	//   - Claude Code: permission mode default, with allow/deny rules that
	//     limit writes to the writable directories. Of the permission
	//     requests that reach it through can_use_tool, the adapter allows
	//     the calls of MCP tools, unless a rule asks for them, and denies
	//     every other one except AskUserQuestion (section 8.2), so no
	//     person is asked for a permission. Mode dontAsk is not used,
	//     because it denies AskUserQuestion too.
	//   - Codex: sandbox workspace-write with the writable directories as
	//     writable roots, network on, approvalPolicy never.
	//   - Pi and Native: unsupported (ErrPermissionModeUnsupported).
	PermissionWorkspace PermissionMode = "workspace"
)

// Effort is how much the main thread's model reasons.
// The five levels mean the same in every harness; a model offers some or
// all of them.
type Effort string

const (
	EffortLow    Effort = "low"
	EffortMedium Effort = "medium"
	EffortHigh   Effort = "high"
	EffortXHigh  Effort = "xhigh"
	EffortMax    Effort = "max"
)

// Efforts are the effort levels, lowest first.
var Efforts = []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}

// Speed is the main thread's model speed.
type Speed string

const (
	// SpeedStandard is the model's normal speed.
	SpeedStandard Speed = "standard"
	// SpeedFast is a faster, more expensive run of the same model.
	//   - Claude Code: fast mode, on models that offer it.
	//   - Codex: the service tier priority, on models that offer it.
	//   - Pi and Native: unsupported (ErrUnsupported).
	SpeedFast Speed = "fast"
)

// Scope is where an MCP server, skill, subagent definition or command is
// configured.
type Scope string

const (
	// ScopeHome is the harness's user-level configuration.
	ScopeHome Scope = "home"
	// ScopeProject is the workspace's own configuration.
	ScopeProject Scope = "project"
	// ScopePlugin comes with a plugin.
	ScopePlugin Scope = "plugin"
	// ScopeBuiltin is built into the harness.
	ScopeBuiltin Scope = "builtin"
)

// MCPState is an MCP server's state.
type MCPState string

const (
	// MCPLoaded means the server is connected and its tools are usable.
	MCPLoaded MCPState = "loaded"
	// MCPFailed means the server is enabled but not usable: it failed to
	// start, still waits to start, or needs authentication. Error says
	// which.
	MCPFailed MCPState = "failed"
	// MCPDisabled means the server is configured but switched off.
	MCPDisabled MCPState = "disabled"
)

// MCPKind is how the harness talks to an MCP server.
type MCPKind string

const (
	// MCPStdio runs the server as a child process and talks over its
	// standard input and output.
	MCPStdio MCPKind = "stdio"
	// MCPHTTP talks to the server over streamable HTTP.
	MCPHTTP MCPKind = "http"
)
