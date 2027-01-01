// SPDX-License-Identifier: Apache-2.0

package adapter

import "go.paddockai.dev/agentsdk/types"

// Launch says where and how one session's harness process runs. It stays the
// same for the adapter's whole life.
type Launch struct {
	// WorkDir is the directory the harness works in: the session's cwd, or
	// the agent's workspace when the session has none.
	WorkDir string
	// Home is the session's own home directory. The harness keeps its
	// conversation files and settings there, apart from other sessions', and
	// loads the memory file there (harnesses.MemoryFile) as the user's
	// instructions.
	Home string
	// WritableDirs are the directories besides WorkDir that permission mode
	// workspace lets the harness write: the agent's directory.
	WritableDirs []string
	// Memory is the directory in which every session of the agent keeps what
	// it learned, when the harness keeps its own memory there
	// (harnesses.LoadsMemory).
	// Empty turns Claude Code's own memory off. No settings file and no
	// variable changes either while the adapter is open. Codex's own memory
	// is always off, and Pi and Native have none.
	Memory string
	// Env is set in the environment of the harness process, and so of what
	// it starts.
	Env map[string]string
	// Model is where the harness reaches the model: the model endpoint of
	// the session's harness. The adapter writes it
	// into the harness's own provider config. nil keeps the harness's own
	// provider.
	Model *ModelEndpoint
	// ToolServer is the daemon's tool server for this session.
	// The adapter puts it in the harness's MCP config at every process
	// start. nil when the session has none.
	ToolServer *ToolServer
	// User is the account the harness process and every command the
	// adapter runs for it run as. The adapter also writes and removes the
	// harness's files as it, with its file-system ids, so a link in a
	// directory the user controls cannot lead a write outside what the
	// user may write. Acting as another user needs Linux. nil runs and
	// writes everything as the calling process.
	User *User
	// Redact takes the secrets out of what the harness process wrote to its
	// standard error, whose last lines end the error of a process that
	// exited. nil keeps the text as it is.
	Redact func(text string) string
}

// User is a Unix account by its ids.
type User struct {
	UID uint32
	GID uint32
	// Groups are the supplementary group ids.
	Groups []uint32
}

// ModelEndpoint is paddock's model endpoint for one harness.
type ModelEndpoint struct {
	// BaseURL is the model forwarder's route for the session.
	BaseURL string
	// Token is the session's bearer token for the model forwarder. It goes
	// in the process environment, not the harness's model configuration.
	Token string
	// ProviderProtocols holds, for Pi only, the protocol Pi calls each of
	// the project's model providers with, by name: "anthropic" or "openai".
	ProviderProtocols map[string]string
	// Models holds what each model of the catalog offers, by the id the
	// harness names it. The Claude Code and Pi adapters register such a
	// model with the harness as offering exactly this; the Codex adapter
	// checks an effort and the fast speed against it. Native uses the
	// selected model's effort levels and token limits.
	Models map[string]ModelInfo
	// Session is the session's id. The harness sends it in the header
	// Paddock-Session on every model request, by which the model endpoint
	// records the call's usage under the session.
	Session string
}

// ModelInfo is what one model the endpoint serves offers.
type ModelInfo struct {
	// Protocol is "anthropic" for a model of an Anthropic Messages
	// provider and "openai" for any other. Pi calls the model with it;
	// Claude Code reaches a model that is not "anthropic" through the
	// endpoint's translation.
	Protocol string
	// Efforts are the effort levels the model offers.
	Efforts []types.Effort
	// Fast reports that the model offers the fast speed to this harness.
	Fast bool
	// ContextWindow is the model's context window in tokens.
	ContextWindow int64
	// MaxInputTokens is the independent input limit, or zero if unknown.
	MaxInputTokens int64
	// MaxOutputTokens is the most tokens the model outputs in one response.
	MaxOutputTokens int64
}

// Window returns how many tokens a request can have: the context window, or
// the input limit when that is less. Zero says that neither is known.
func (m ModelInfo) Window() int64 {
	window, limit := max(m.ContextWindow, 0), max(m.MaxInputTokens, 0)
	if limit > 0 && (window == 0 || limit < window) {
		return limit
	}
	return window
}

// ToolServer is the daemon's MCP endpoint for one session, served over
// streamable HTTP on the sandbox's loopback interface.
type ToolServer struct {
	// Name is the MCP server's name in the harness's config.
	Name string
	// URL is the session's endpoint, such as http://127.0.0.1:7781/mcp/ses_1.
	URL string
	// Token is the session's bearer token, sent in the Authorization
	// header.
	Token string
}
