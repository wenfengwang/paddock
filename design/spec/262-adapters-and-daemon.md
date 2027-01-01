# paddock adapters and daemon (262)

## Contents

1. Purpose and scope
2. Package layout and the import boundary
3. The adapter core
4. The harness adapters
5. The conformance suite
6. Daemon orchestration
7. Testing

Appendix A. Where each core-model item is handled

---

## 1. Purpose and scope

### 1.1 What this document covers

Every paddock agent runs in its own sandbox, a small virtual machine. Inside the sandbox runs `paddockd`, the **daemon**. For each of the agent's sessions, the daemon runs one **harness**: the agent program that talks to the model, which is Claude Code, Codex, Pi or Native. Native is the name for Paddock Harness in the framework (section 4.5). The daemon drives each harness through an **adapter**, a Go object that turns the harness's own protocol into the adapter contract of the core model. The daemon also keeps one connection, the **link**, to the **gateway**, the server that appends every event to the agent's log.

The core model ([261-core-model.md](261-core-model.md), called "261" below) says _what_ must hold. This document says _how_ the sandbox side achieves it. The boundary between the documents:

| Document                     | Owns                                                                                                                                                                                                 |
| ---------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 261, the core model          | Semantics and contracts: the events, the states of messages, turns, threads and tasks, the lifecycle rules, and the adapter contract (261 §6)                                                        |
| 262, this document           | The mechanism inside the sandbox: agentsdk's structure, the harness adapters, harness process control, the conformance suite, and the daemon's orchestration of sessions, turns, config and recovery   |
| 263, the server and protocol | The daemon–gateway protocol (its frames, numbering, acks, epochs and version), the api, gateway and runtime services, the event log's storage, the sandbox lifecycle mechanism                       |
| 351, the agent directory     | What defines the agent: its files, commits, live version, inbox entries, notices and `status/`, and where each is in the sandbox (351 §14.2)                                                         |

The daemon speaks the protocol of [263-server-and-protocol.md](263-server-and-protocol.md) section 5 ("263 §5" below). This document names its frames (`Hello`, `Welcome`, `SessionChanged`, `Append` and so on) and says what the daemon does with them; their fields and the gateway's side are in 263 §5.

### 1.2 Terms

| Term            | Meaning                                                                                                                                                                                              |
| --------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Harness process | The operating-system process of one session's harness: the `claude` CLI, the `codex app-server`, `pi` in RPC mode or the Native child of `paddockd`. An adapter starts it and ends it                                       |
| Adapter         | The Go implementation of 261 §6.2 for one harness, driving one session's harness process                                                                                                             |
| Supervisor      | `paddockd supervise`, the parent process that starts the daemon (bare `paddockd`) and the sandbox service (`paddockd sandbox`), restarts each when it exits, and tells the daemon why it was started |
| Link            | The daemon's gRPC stream to the gateway (263 §5.3)                                                                                                                                                   |
| Stored frame    | A daemon frame that becomes events in the log. The gateway acknowledges it after the append commits, and the daemon sends it again until it is acknowledged (263 §5.6)                               |
| Held message    | A queued message (261 §3.3) that the daemon has received from the gateway and has not yet delivered to the harness. It is still `queued` in the log                                                  |
| Quiet           | No queued message, no open turn, no running child thread and no running task, in any session of the agent, except a session whose only open thing is a pending question (261 §5.1)                   |
| Hold            | An outside client using the sandbox (a file operation in progress, a running exec or a live PTY), or a commit on its way to the gateway. The agent does not sleep during a hold (261 §5.1)           |
| Sandbox service | `paddockd sandbox`, the in-sandbox process that serves the files API and the sandbox primitives: exec, PTY and file watch (261 §5.6)                                                                 |

### 1.3 Ground rules

1. **One link protocol.** The gateway accepts a daemon only if their protocol versions match (263 §5.1).
2. **The daemon owns its bookkeeping.** It decides when a message is accepted (261 §3.3), mints turn ids, decides `interrupted` for the ends it writes (261 §4.1), computes and applies the config diff (261 §7.3), and queues the `system` notices about the runtime (261 §4.5). The adapter only reports what its harness does.
3. **The daemon recovers from the server.** Everything a new daemon process needs to recover comes through `Welcome` (263 §5.5): the state of each session from the log, and the live version from the agent's repository (351 §4). A harness can keep private conversation state on disk; the daemon never interprets it to decide which messages or turns ran. The first-boot marker tells a reboot from a fresh disk (section 6.1).

---

## 2. Package layout and the import boundary

### 2.1 Packages

`go.paddockai.dev/agentsdk` supplies the adapters the daemon drives. It depends on `go.paddockai.dev/harness`, not the other way around, and beside it only on `google.golang.org/protobuf`, on which its generated types run. The two are separate Go modules. `modproxy` builds their proxy files at the same release version, pinning the dependency to that version rather than a local checkout.

| Package                               | Visibility   | Holds                                                                                                                                              |
| ------------------------------------- | ------------ | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `go.paddockai.dev/agentsdk/types`     | Every module | The values, the errors and the small types that an adapter and the daemon share beside the events (261 §6.4 to §6.6), plus `MainThreadID` |
| `go.paddockai.dev/agentsdk/proto/paddock/core/v1` | Every module | The Go types of `paddock.core.v1`, the events and messages of 261, generated from `api/proto/paddock/core/v1`; the options they carry are in `agentsdk/proto/paddock` |
| `go.paddockai.dev/agentsdk/adapter`   | Daemon only  | The `Adapter` interface of 261 §6.2, with its `Options`, `Message`, `Refused` and `Event`, and `Launch` |
| `go.paddockai.dev/agentsdk/harnesses` | Daemon only  | `Open`, which starts a harness by its name, with `Capabilities`, `MemoryFile` and `LoadsMemory` |
| `agentsdk/internal/adaptercore`       | Internal     | What every adapter shares (section 3)                                                                                                              |
| `agentsdk/internal/claudeadapter`     | Internal     | The Claude Code adapter (section 4.2) |
| `agentsdk/internal/codexadapter`      | Internal     | The Codex adapter (section 4.3) |
| `agentsdk/internal/piadapter`         | Internal     | The Pi adapter (section 4.4) |
| `agentsdk/internal/nativeadapter`     | Internal     | The framework adapter for Paddock Harness (section 4.5) |
| `go.paddockai.dev/harness`            | Separate Go module | Paddock Harness: the host and its process protocol at the module root, the execution engine in `core` (section 4.5) |
| `agentsdk/internal/adaptertest`       | Tests        | The conformance suite (section 5)                                                                                                                  |
| `agentsdk/internal/fakeharness`       | Tests        | One fake binary that plays a recorded harness protocol as `claude`, `codex`, `pi` or `refharness`                                                  |
| `agentsdk/internal/testenv`           | Tests        | Fixture recording and scrubbing, pinned real CLIs and their credentials                                                                            |

The root package `agentsdk` keeps only its package documentation, which points to the packages above.

The adapters live under `internal/`, which Go lets only agentsdk's own packages import. The daemon is in another module, so it reaches them through `harnesses.Open`:

```go
// Harness names a harness: the agent program a session runs.
type Harness string

const (
	// ClaudeCode is Anthropic's Claude Code CLI.
	ClaudeCode Harness = "claude-code"
	// Codex is OpenAI's Codex app server.
	Codex Harness = "codex"
	// Pi is the Pi coding agent in RPC mode.
	Pi Harness = "pi"
	// Native selects Paddock Harness.
	Native Harness = "native"
)

// NativeCommand selects the Native worker in the daemon executable.
const NativeCommand = "native"

// RunNative serves one Native session on the child process's standard streams.
func RunNative() error

// Launch says where and how one session's harness process runs. It stays the
// same for the adapter's whole life. The harness process starts from the
// daemon's environment, which the daemon restricts to a fixed set of
// variables (section 6.1); the variables that the config sets are a setting
// (261 §7.3).
type Launch struct {
	// WorkDir is the directory the harness works in: the session's cwd, or
	// the agent's workspace when the session has none.
	WorkDir string
	// Home is the session's own home directory. The harness keeps its
	// conversation files and settings there, apart from other sessions', and
	// loads the memory file there (MemoryFile) as the user's instructions.
	Home string
	// WritableDirs are the directories besides WorkDir that permission mode
	// workspace lets the harness write: the agent's directory, ~/.paddock,
	// and what a commit there writes (351 §14.2).
	WritableDirs []string
	// Memory is the directory in which every session of the agent keeps what
	// it learned (351 §2.3), when the harness keeps its own memory there
	// (LoadsMemory). Empty turns Claude Code's own memory off. No settings
	// file and no variable changes either while the adapter is open (section
	// 4.2). Codex's own memory is always off, and Pi and Native have none.
	Memory string
	// Env is set in the environment of the harness process, and so of what
	// it starts: PADDOCK_SESSION_ID, the session a commit names as its
	// author (351 §3.1).
	Env map[string]string
	// Model is where the harness reaches the model: the model endpoint of
	// the session's harness (263 §5.5, ModelEndpoint). The adapter configures
	// model access. nil keeps an external CLI's own provider; Native cannot
	// run without the session's forwarder.
	Model *adapter.ModelEndpoint
	// ToolServer is the daemon's tool server for this session (section
	// 6.11). The adapter puts it in the harness's MCP config at every
	// process start. nil when the session has none.
	ToolServer *adapter.ToolServer
	// User is the account the harness process and every command the
	// adapter runs for it run as. The adapter also writes and removes the
	// harness's files as it, with its file-system ids, so a link in a
	// directory the user controls cannot lead a write outside what the
	// user may write. Acting as another user needs Linux. nil runs and
	// writes everything as the calling process.
	User *adapter.User
	// Redact takes the secrets out of what the harness process wrote to its
	// standard error, whose last lines end the error of a process that
	// exited (265 §4.8). nil keeps the text as it is.
	Redact func(text string) string
}

// Open starts harness h for one session (261 §2.1) with the settings now,
// after it took out of the harness's files what only last had put there
// (section 3.5). Sessions of one agent may run different harnesses; every
// image carries them all. last is never nil, and empty when no process was
// there before; a model other than last's is reported as a change. The
// harness runs without the settings that are refused. The error is
// ErrConversationLost when the harness cannot go on with o.Conversation, and
// a *types.TurnError when its process ended.
func Open(ctx context.Context, h Harness, l Launch, o adapter.Options, now, last *corev1.Config) (adapter.Adapter, adapter.Refused, error)

// Capabilities returns what harness h supports. It needs no process.
func Capabilities(h Harness) (types.Capabilities, error)

// MemoryFile returns the name of the file harness h loads from its working
// directory as the project's instructions, and from Launch.Home as the
// user's: CLAUDE.md for Claude Code, AGENTS.md for Codex, Pi and Native.
func MemoryFile(h Harness) (string, error)

// LoadsMemory reports whether harness h, in a session with the variables env,
// keeps its own memory in Launch.Memory and so puts the index there,
// MEMORY.md, into each conversation itself. Claude Code does, unless env
// turns its own memory off (section 4.2).
func LoadsMemory(h Harness, env map[string]string) bool
```

The types `Launch` names are in package `adapter`, beside the `Adapter` interface, so that `harnesses.Open` hands them to the adapters as they are:

```go
// User is a Unix account by its ids.
type User struct {
	UID uint32
	GID uint32
	// Groups are the supplementary group ids.
	Groups []uint32
}

// ModelEndpoint is paddock's model endpoint for one harness.
type ModelEndpoint struct {
	// BaseURL is the model forwarder's route for the session (395 section 6).
	BaseURL string
	// Token is the session's bearer token for the model forwarder.
	Token string
	// ProviderProtocols holds, for Pi only, the protocol of each of the
	// project's model providers by name: "anthropic" or "openai".
	ProviderProtocols map[string]string
	// Models holds what each model the harness runs offers, by the id the
	// harness names it, for the deployment's and the project's model
	// providers alike. The Claude Code and Pi adapters register such a
	// model with the harness as offering exactly this; the Codex adapter
	// checks an effort and the fast speed against it. The Native adapter
	// passes the effort levels and token limits to the host.
	Models map[string]ModelInfo
	// Session is the session's id. The harness sends it in the header
	// Paddock-Session on every model request, by which the model endpoint
	// records the call's usage under the session (263 section 6.2): Claude
	// Code through ANTHROPIC_CUSTOM_HEADERS in its environment, which the
	// adapter refuses in env like the base URL and token; Codex through the model
	// provider's http_headers; Pi through the provider's headers in
	// models.json; Native through the adapter's configured request headers.
	Session string
}

// ModelInfo is what one model the endpoint serves offers.
type ModelInfo struct {
	// Protocol is the API the endpoint serves the model over: "anthropic"
	// or "openai". Pi registers the model on it; a model without one is an
	// error.
	Protocol string
	// Efforts are the effort levels the model offers.
	Efforts []types.Effort
	// Fast reports that the model offers the fast speed.
	Fast bool
	// ContextWindow is the model's context window in tokens.
	ContextWindow int64
	// MaxInputTokens is the independent input limit, or zero if unknown.
	MaxInputTokens int64
	// MaxOutputTokens is the most tokens the model outputs in one response.
	MaxOutputTokens int64
}

// ToolServer is the daemon's MCP endpoint for one session, served over
// streamable HTTP on the sandbox's loopback interface (section 6.11).
type ToolServer struct {
	// Name is the MCP server's name in the harness's config.
	Name string
	// URL is the session's endpoint, such as http://127.0.0.1:7781/mcp/ses_1.
	URL string
	// Token is the session's bearer token, sent in the Authorization
	// header.
	Token string
}
```

The daemon writes the agent's instructions to the `MemoryFile` in each session's home (section 6.11).

### 2.2 The import boundary

**Rule.** Only `agentsdk/` itself and `internal/daemon/` may import agentsdk's packages other than `types` and `proto`. Other consumers of agentsdk may import only `go.paddockai.dev/agentsdk/types` and the generated types in `go.paddockai.dev/agentsdk/proto`. No package in `harness/` imports the root module or any agentsdk package, including `types`. Within the framework only `agentsdk/internal/nativeadapter` may import Paddock Harness. It uses the host's public process protocol, including `core` message and event values and `mcp` server configuration and status values, and asks the host for the name of a conversation's file. It cannot open a session, inspect storage or run an MCP client in process (section 4.5).

**Enforcement.** `scripts/agentsdkimports_test.go` checks Go imports in CI. Core must run independently of host I/O. The harness module uses only its own packages and the Go standard library.

---

## 3. The adapter core

`agentsdk/internal/adaptercore` holds what the adapters share. An adapter on the core contains only the translation between its harness's protocol and the contract: which harness message means which event, which harness call carries which method.

### 3.1 The pieces

| Piece                       | What it does                                                                                                                                                                                                                                                                                                                                                                                                |
| --------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `Process`                   | Starts the harness process in its own process group, reads its stdout line by line, writes lines to its stdin, and ends it: close stdin, wait the close grace (5 s), kill the process tree, reap it. `ExitError` is the error a turn or a call fails with when the process ends while it is open: a `TurnError` with the type `harness_failed` whose message names the harness and how its process ended in the system's words (`Claude Code ended: exit status 1`, `Codex ended: signal: killed`), and then the last 2 KiB the process wrote to stderr, with every secret taken out (265 §4.8) |
| `Harness` | One process of a harness with its open calls, its questions and the turn of its main thread, all under one lock (section 3.2). They end with the process: every open call gets its `ExitError`, what runs in it is reported ended, and the turn fails with that error, or ends `stopped` when it was to stop. Every adapter stands on it |
| `Takes`, `Had`, `EditJSON`, `WriteSkills` | What these three do with settings in the same way (section 3.5): refuse what the harness never takes, compare what is asked for with what the harness says that it has, and a skill's files with the copy in the home, change single entries of its JSON files, and keep that copy of each skill's folder. A link to the folder in the agent's version would not do: Codex skips a `SKILL.md` that is a link itself, and calls a skill without a `name` by the folder that the link leads to |
| `StatusType`                | Maps an HTTP status the harness reports in a field of its own to an error type of 261 §4.2: 401 and 403 `auth_failed`, 429 `rate_limited`, 413 `context_too_long`, 408 and 5xx `model_unavailable`; any other status, and no status, is `harness_failed`. Error text is never read |

Each adapter keeps its own table of child threads and tasks, built from its harness's reports, because harnesses report them in different shapes. The conformance suite (section 5) checks those tables against the contract.

### 3.2 The main thread's turn

`Harness` holds the turn of the main thread and the messages that the harness was given. The turn is `Idle`, `Starting` (the harness was given its messages and has not begun it) or `Running` (its start is reported). That it is to stop is a mark on the turn.

| Function | When | What it does |
| --- | --- | --- |
| `Start` | `StartTurn` and `Compact` | `Idle` → `Starting`, and writes the messages. While a turn is open, the answer to each of them is `ErrTurnRunning` |
| `Give` | `Deliver` | Writes a message for the turn that runs. Without one, or when the turn is to stop, the answer is a `*RefusedError`, so a message that races the turn's end stays queued for the next turn |
| `StopTurn` | `StopTurn` | Marks the turn, sends the harness its interrupt, and starts the stop grace (section 3.3). A turn that begins only after that is interrupted again as it begins |
| `Answer` | The harness has taken a message, or says that it will not | Gives each message its one answer. The first message that is taken begins the turn that `Start` asked for. When none was taken, the turn is `Idle` again |
| `Begin` | The harness's first sign of a turn | Reports the turn's start once. The origin of a turn that `Start` asked for is `system` when every message is a `system` message, otherwise `user`, also when output arrives before the harness acknowledges the input. A turn that nobody asked for has the origin `harness`, with the harness's triggers |
| `Say` | Every message, delta and progress report of the main thread | Passes the report on only while a turn runs, so nothing reaches an ended turn |
| `End` | The harness reports the turn's end, or its process has ended | Refuses the messages that still wait, then reports the end with the harness's summary: `stopped` when the turn was to stop, whatever outcome the harness names (261 §3.5), otherwise `failed` with the error that the adapter gives, otherwise `completed` |

**A failure carries its error.** `End` takes a `types.TurnError`, and no other call ends a turn failed, so an adapter on the core can neither fail a turn without saying why nor report a main-thread turn stopped without a stop. The adapter takes the error from the harness (section 4.1, errors), or, when the process ended, from `Process.ExitError`.

**The conversation.** The adapter says in which conversation of the harness the next turn goes on or which one it creates. When a turn begins in a conversation that is not reported yet, the start of the main thread with its id comes right before the start of the turn (section 4.1).

`Close` answers the messages that still wait with `ErrEnded`, and ends no turn: an open turn at `Close` is the daemon's to end, because only the daemon decides `interrupted` (261 §4.1). Nothing is reported once it has returned. A harness that fails to open is nobody's yet, so what it had begun by itself gets its end, as when its process ends, before `Open` returns the error.

### 3.3 Ending a harness that ignores a stop

261 §3.5 requires a stop to always end the running turn. When the stop grace (30 s, configurable per adapter) runs out, the core:

1. kills the harness process tree. From here on the process counts as ended, also while it still goes down, so no message is written to it any more and nothing that it wrote is read;
2. reports the end of what else ran in that process, `stopped` (section 4.2), and then the turn's end, `stopped` and without a summary (261 §6.3), so the daemon writes it at once. A turn that the harness had not begun has neither a start nor an end: its messages are refused.

The adapter has ended with that. When the session needs a harness again, the daemon closes it, which waits until the process is gone, and opens the next one, on the same conversation when it exists (section 4.1).

This is the only escalation. There is no second timer in the daemon.

### 3.4 A setting that needs a new process

Some settings take effect only in a new process of the harness (261 Appendix A.5). `Set` writes such a setting where the harness reads it at its start, and says `reopen` each time until a process has started with it. The daemon closes the harness and opens it again on the same conversation at the first moment its session has no open turn, no running child thread and no running task (section 6.8; 261 §6.1 principle 7). It is never forced: if work keeps running, the change waits.

An adapter keeps nothing from one process to the next. The conversation, the threads that the process before had, and what the harness's files can still hold of the settings before come with `Open`.

### 3.5 Applying settings, and confirming that they took effect

An adapter takes all settings of a session as one value, and does the same when a process starts and when it runs:

1. What the harness never takes, whatever it runs, is refused at once: a server without a command, a variable that only the adapter sets, an effort that the model does not have.
2. The rest goes where the harness reads it, into its files and into requests. The adapter changes only what differs, and takes out of a file only what the settings before had put there.
3. The harness is asked what it has. What still differs is refused, with the reason that the harness gave.

A setting that is refused leaves the others in force, and `Set` says what the harness has in its place. A file of the home that the adapter cannot read refuses only what would have gone into it, and the session opens.

The daemon gives an adapter the settings before every turn (section 6.8), mostly those that it has already. The lists of MCP servers, marketplaces, plugins and skills are compared only when the settings are new: what the agent or the repository has put in the place of an entry stays until then, and is not told before each turn.

A setting counts as taken only once it is confirmed for its kind:

| How the harness takes the change | Confirmed when |
| --- | --- |
| A protocol call (for example `set_model`, `thread/settings/update`) | The harness answers the call with success |
| A file that the harness reads again (for example `.claude.json`, `settings.json`) | The harness lists the change |
| A CLI command (for example `claude plugin install`) | The command exits 0, and the harness, which reads its files again, lists the change |
| A file that the harness reads only when it starts (section 3.4) | The file is written, and `Set` says that something waits for a new process |

A successful command alone does not confirm a setting. `Set` asks the process after its changes, without a probe message or a model request, so what the harness did not take after all is refused with the others. Lack of support is `ErrEffortUnsupported` for an effort, `ErrPermissionModeUnsupported` for a permission mode and `ErrUnsupported` for the rest; a fact that could not be read is an error of its own.

The adapter decides which settings its harness requires to run: a `*types.TurnError` in `Refused` says why no turn can run (section 6.4). The daemon neither goes by the harness's name there nor infers it from another error.

---

## 4. The harness adapters

### 4.1 What every adapter does

Each adapter implements 261 §6.2 on the core. For the external CLIs, 261 Appendix A details the support for each method, event and config change. Section 4.5 covers Native.

| Capability (261 §6.2)    | Claude Code                                                                                                                                               | Codex                                                                                                                      | Pi                                                                                                                                                                                       | Native |
| ------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --- |
| `DeliverIntoRunningTurn` | true: the message is folded                                                                                                                               | true: `turn/steer`                                                                                                         | true: `steer`                                                                                                                                                                            | true: steer |
| `ChildThreads`           | true                                                                                                                                                      | true                                                                                                                       | false                                                                                                                                                                                    | true: `Agent` |
| `HarnessTurns`           | true                                                                                                                                                      | true (triggers never reported)                                                                                             | false                                                                                                                                                                                    | true, with triggers |
| `Tasks`                  | true                                                                                                                                                      | true                                                                                                                       | false                                                                                                                                                                                    | true: background Bash |
| `Attachments`            | `image/png`, `image/jpeg`, `image/gif`, `image/webp` up to 3,932,160 bytes each, as `image` blocks; `application/pdf` up to 20 MiB, as a `document` block | the same four image types, any size, as `localImage` inputs with the file's path; no limit, as Codex reads the file itself | the same four image types up to 3,932,160 bytes each, as `images` of `prompt` and `steer`; one `prompt` per turn, so the attachments of all the turn's messages follow their joined text | the same four image types and per-image limit as Pi, inline |

Shared rules:

- **The conversation exists from the turn that creates it.** A harness writes a new conversation to disk only with the turn that creates it: Claude Code its transcript with the first user line, `/compact` included; Codex its rollout with the first turn, a compaction included; Pi its session file with the first prompt, while its compaction of an empty session writes nothing; Native its transcript with the first accepted batch of user or system input (section 4.5). A harness process that has run no turn has no conversation, and resuming its id later fails. The start of the main thread, with whose `harnessSessionId` the daemon opens the conversation again, is therefore reported right before the start of the turn that creates the conversation, and never for a process that ran no such turn. Until then the log knows `main` without a harness session id, and the process after one that ends begins a new conversation.
- **Attachments** (264 §3.4). Before `StartTurn` or `Deliver`, the daemon streams each attachment of a `user.text` message from the workspace and checks its size and SHA-256 against the message. One the adapter's `Capabilities.Attachments` declares, within its size, goes in `Message.Files` with its path, and with its bytes only when the declaration is `Inline` (Claude Code, Pi and Native take the bytes, Codex only the path), so the daemon holds no file a harness does not take inline, and the adapter adds it to the user message in the harness's form, after the text: `native`. Any other is `path`, and one whose file is gone or changed is `unavailable`. The daemon ends the text it passes with an empty line and an `Attachment: <path>` line per attachment, whatever its delivery, and records the deliveries on the message's `message.accepted`. Paddock resizes, converts and parses nothing; what the harness does with a file it cannot use is the harness's own report.
- **Message ids.** `StartTurn` and `Deliver` pass paddock's message id where the harness records one: Claude Code's `uuid` on the user line, Codex's `clientUserMessageId` and Native's `core.Message.ID`. Pi cannot record one. A message that may have been handed over before goes with a longer id that begins with its own (section 6.4). These ids are also the cut point that fork and rewind will use (261 §11); nothing else of them is built.
- **Settings are edited, not rewritten.** An adapter changes one entry of a harness config file at a time and leaves every other entry as it is. A change the agent makes inside its own session, such as `codex mcp add`, therefore survives in that session: the config does not manage that entry, so no apply removes it (section 6.8), and the facts name it.
- **A spawning call comes first.** An adapter reports the message of the call that a thread's `spawnedBy` or a turn's `via` names before the start of that thread or turn (261 §6.3), because the daemon can name the call only by the id of a `message.created` already written (section 6.3). Codex reports the spawning call and the child thread in one item, so its adapter reports the call's message first and then the child's start.
- **Unmapped harness events** are passed through as `session.harness.emitted`, and unmapped tools as `tool: "other"` with their `rawName` (261 §9.1 rule 6).
- **Errors** are typed only from the harness's typed signals (261 §4.2): an HTTP status field through `StatusType`, and the harness's own error code where it has one. Every other error is `harness_failed` with the harness's message unchanged, and `httpStatus` is set only from a status field. A temporary error the harness retries by itself is a `session.error.raised` with `retrying`. An error the harness reports while a turn runs is reported at once as a `session.error.raised`, too; when the turn then fails, its end carries the error it failed with: the harness's final error for the turn, the same error when it is the one already reported, which the daemon then records once (section 6.3).
- **Lost conversations.** Each adapter maps confirmed loss to `ErrConversationLost`. It checks that the harness's conversation file is there. Claude Code also loses a conversation that its file does not hold (section 4.2), and Native one whose file its host cannot read (section 4.5). These two say so themselves; the adapter never looks inside.
- **Questions** (261 §8.2). Each harness's question becomes one `session.question.asked`, with the harness's request id in `Event.Request` and its questions in 261's shape. `AnswerQuestion` answers that request in the harness's own shape. When the turn ends first, the harness drops the request (Claude Code cancels it, Codex resolves it with the turn), and the adapter reports nothing and forgets it.
- **One id for a text.** A text or a piece of reasoning has one id from its first piece to its finished message, the harness's own or one that the adapter makes. The daemon turns it into paddock's once (section 6.3). No piece comes after the finished message.
- **Model output** (261 §3.2, §3.2.1). Report each text as `assistant.text` with its native text facts. Put `modelMessageId` and `blockIndex` on the pieces of the text and on its message where they are known; the id of the text does not depend on them. Report `session.model_message.stopped` once under 261 §9.5.21, after at least one such piece or message with that id. Do not wait for a reason to send a block or infer one from the next tool, a phase, a run result or a turn summary.
- **Plans** (261 §3.2). After each call that changes the thread's plan, the adapter reports an `assistant.plan` message holding the whole checklist as it stands, after the call's own `assistant.tool_call` and `assistant.tool_result`. The tool call and its result are reported as usual.
- **Tool results** (261 §3.2). `output` is the result the model sees, and `report` the harness's own structured result of the call, whole and unchanged, for every tool: Claude Code's `tool_use_result` (`toolUseResult` in a workflow agent's transcript) and Pi's `details`. A result whose harness reports none has no `report`. Claude Code writes one `tool_use_result` per user line, so the adapter reads it only when the line carries a single tool result. Codex reports no result beyond its item, which gives the call's `input` and `output`. A result that is too large for a frame is cut by the daemon (263 §5.6).
- **Edit tools** (261 §3.2). An adapter reports no list of changed files; the harness's own report of an edit stays on the call or its result. Each change of a Codex `fileChange` item is `{path, kind, movePath, diff}` in the call's `input.changes`, with `movePath` only when Codex moves the file. A Claude Code or Pi edit is in its result's `report`.
- **Commands and subagents.** The facts list the harness's slash commands and the subagents it can call (261 §6.2).

### 4.2 Claude Code

- **Transport.** The `claude` CLI in stream-json mode over stdin and stdout, with control requests (`initialize`, `interrupt`, `cancel_async_message`, `get_settings`, `set_model`, `set_permission_mode`, `apply_flag_settings`, `list_permission_rules`, `reload_plugins`, `reload_skills`, `mcp_status`, `mcp_toggle`, `mcp_reconnect`, `get_context_usage`, `stop_task`, `get_task_output`). The system prompt is passed with `--system-prompt-file` at every process start, a resume included. Claude Code is always started with `--permission-prompt-tool stdio`, so that AskUserQuestion reaches the adapter as a `can_use_tool` control request. Opened with `Options.Probe`, it is also started with `disableAllHooks` in its `--settings` and with `--strict-mcp-config`, so no hook and no MCP server of the home or the project runs.
- **Memory.** `Launch.Memory` decides for the adapter's whole life whether Claude Code's own memory is on. With a directory there, `--settings` names it as `autoMemoryDirectory`, sets `autoMemoryEnabled` and empties the variable `CLAUDE_CODE_DISABLE_AUTO_MEMORY` in its `env`: Claude Code keeps its own memory there and puts the index, `MEMORY.md`, in front of the model itself, when it starts and after a compaction. Without one, `--settings` sets the variable to `1`, which turns its own memory off. These settings outrank the settings files of the home and of a repository and the process's environment, so none of them can undo either. What the session's `env` says about the variable counts when the harness is opened: `LoadsMemory` takes for yes what Claude Code does (`1`, `true`, `yes` or `on`, in any case), the daemon gives the directory only to a harness that loads the index (section 6.11), and a change of the answer starts the harness again (section 6.8). The variable alone changes nothing about it while Claude Code runs, and the facts have the value the session set. With `CLAUDE_CODE_SIMPLE`, `CLAUDE_CODE_SAFE_MODE` or `CLAUDE_CODE_DISABLE_CLAUDE_MDS` on, Claude Code reads neither the index nor the memory file.
- **Timers.** Every start also sets `CLAUDE_CODE_DISABLE_CRON` to `1` in the `env` of `--settings`, so Claude Code offers no `CronCreate`, `CronList`, `CronDelete` or `/loop`, and `ScheduleWakeup` answers that nothing was scheduled. A timer of its own would wait in its process, which nothing wakes and which can end before the time comes; what an agent does later is an inbox entry (351 §5.4). The variable outranks the same as the memory's does: neither the session's `env` nor a repository turns the timers on, and the facts have the value the session set.
- **Tools.** Claude Code runs its default tools plus Grep and Glob. On Linux and macOS Claude Code leaves Grep and Glob out of its default tools, and the model searches with `grep` and `find` through Bash, whose report holds only the command's output; a Grep or Glob call's report lists the files and lines found (section 4.1, tool results). The adapter starts Claude Code with `--allowedTools Grep,Glob`, which adds both to the default set (`--tools` would limit the session to the tools it names). The flag also makes an allow rule of source `cliArg` for each tool; these allow nothing new, since both tools only read files and every permission mode lets the model read, and the facts leave them out unless the session's own rules name them. A narrower tool set wins: a deny rule naming Grep or Glob, from the session's rules or a settings file, removes that tool, and a main-session agent with its own `tools` list keeps exactly that list. `--disallowedTools EnterPlanMode,ExitPlanMode` takes away the tools with which the model changes the permission mode itself: Claude Code leaves plan mode only when a person approves the plan, and there is none. The facts leave out the deny rules of this flag in the same way.
- **Questions.** A `can_use_tool` request for AskUserQuestion is a question for the user; its questions get ids by position (`"1"` for the first) and its options by label. `AnswerQuestion` answers the request with `allow` and the answers in `updatedInput`. Under `workspace`, which runs Claude Code's `default` mode, Claude Code asks for each call of an MCP server's tool; the adapter allows it at once, whichever server it is, unless a rule of the repository's settings is what asks (`decision_reason_type` `rule`). Every other `can_use_tool` request is denied at once: under `bypass` none arrives, and under `workspace` the denial does what `dontAsk` would, without denying AskUserQuestion (261 §6.5).
- **Plans and commands.** The checklist is Claude Code's own. After each `TaskCreate` and `TaskUpdate` that succeeds, the adapter reads it from the files that Claude Code keeps it in, `tasks/<list>/<id>.json` under the session's home, and reports it whole as `assistant.plan`. Claude Code names the list after the conversation, or after `CLAUDE_CODE_TASK_LIST_ID` from any of its settings or its environment; the adapter takes the one whose folder changed last. The commands and subagents of the facts are the `commands` and the `agents` of a fresh `reload_plugins` reply, each with its name and description, built-in subagents such as `general-purpose`, `Explore` and `Plan` included.
- **Conversation.** Opening with a conversation looks for its transcript and starts the CLI with `--resume <id>`. A missing transcript makes opening fail with `ErrConversationLost`. So does a transcript without a conversation, which a Claude Code leaves that was killed right after it took the first message: the CLI ends with a `result` line whose `startup_failure_reason` is `resume_target_not_found`. The settings are in their files before the CLI starts, so the config can change one in the session's `settings.json` that kept it from starting.
- **Errors.** An assistant line's `error` field gives the type: `rate_limit` is `rate_limited`; `overloaded` and `server_error` are `model_unavailable`; `authentication_failed`, `oauth_org_not_allowed`, `account_on_hold`, `verification_required`, `billing_error` and `cloud_credential_error` are `auth_failed`; any other value is `harness_failed`. An assistant line with `error` is a `session.error.raised` without `retrying` whose message is the line's text, with `httpStatus` its `api_error_status` (`apiErrorStatus` in a workflow agent's transcript), typed from that status, then from `error`. When Claude Code marks the line as an API error message, `is_api_error_message` (`isApiErrorMessage` in a transcript), the line is that error and nothing else: its text is not something the model wrote, so none of its blocks is a message; a marked line without `error` is the same error, typed from its status alone. An `api_retry` line is typed from `error_status`, then from `error`. A `result` line, a failed `/compact` and a child thread's failure carry no typed signal and are `harness_failed`. The last CLI run decides whether the main turn fails (`is_error` or a reported non-success subtype). Its cause is that run's last non-retry error, else the nonempty entries of `result.errors` joined by `; `, the result text, or an explicit statement that no reason was reported. A later successful run does not inherit an earlier failure. A manual `/compact` failure stands even if its result says success.
- **Child failures.** A failed child run uses only its own error, else its notification's summary, its failed update's error, or a statement that no reason was reported. A workflow agent uses its `workflow_progress` error. A `task_updated` with final status `failed` can precede a richer `task_notification`. End the turn once, at that notification or, without one, when the task disappears from the live list, a new run starts on that thread, the main turn it runs inside ends, or the process exits. A previous run's notification cannot end its successor. Disappearance alone is not a failure.
- **Model messages.** A new `message_start` identifies a new instance even when the API reuses an id. Match stream events and assistant lines only within their thread and run, using `api_message_id` and `message.id` as evidence, not as public keys. Use the native stream `index` only for an unambiguously matched block. An assistant line can contain just one block of a longer response; its offset in the line is not a source index. Without a stream, preserve only facts the CLI still establishes.
- **Stop reasons.** Use an attributable `message_delta.delta.stop_reason` or an explicit `message.stop_reason` on a genuine assistant line, unchanged. Neither `message_stop` nor a `tool_use` block says why the model stopped. A stream cut off without a reason leaves it unknown. Never use synthetic error lines or a CLI `result` to fill it in.
- **Server tools.** A tool the model API runs itself, such as `web_search` or `web_fetch`, comes in the assistant message as a `server_tool_use` block, the call, and a `*_tool_result` block, the result, whose `output` is the block's `content` unchanged. Each has its own block facts, unlike the ordinary result of a tool the CLI runs. The API reports a failed server tool only in that content, as an object whose `type` is the block's type followed by `_error`, such as `web_search_tool_result_error` with its `error_code`; such a result has `isError: true`.
- **MCP servers.** The config's servers stand in the home's `.claude.json`, so a `claude` that the agent runs in its shell finds them too. A server of the repository's `.mcp.json` with the same name goes before the config's, which then only switches it on or off. A running Claude Code looks at the file once a second. It lists a new server by itself, takes a new definition when the server goes off and on (`mcp_toggle`), and never drops one that left the file from its list. So after each write the adapter waits for that look, asks for the list with `reload_plugins`, switches what differs, and does this again when Claude Code's own writing of the file has undone an entry, five times at most. A server that leaves the config is switched off, or on again when it was the repository's. Claude Code answers `mcp_toggle` with the server's own error when it enables a server that does not connect: the server is on, and the error is its state (261 §7.5). Claude Code never shows a server's `env`, and shows the rest with its `${VAR}` filled in, so for the config's servers the facts are the definitions that the running process was given.
- **Marketplaces, plugins and skills.** Marketplaces and plugins change with `claude plugin … --json`, which answers with one line that has an `outcome` and a `message`. One that is as the config wants it is not touched. A marketplace that gets another source is added again under its name, which keeps its plugins installed, and the config's plugins from it are installed again, so they come from the new source. A skill of the config is a folder of the home. One that is off, whoever brought it, has an entry in `skillOverrides` of the home's `settings.json`, which a `claude` in the agent's shell obeys too. The facts list the skills' folders of the home and of the project, each by the name of its folder, those that are off and those that the model may not call included, and then what else `reload_skills` names. When Claude Code refuses `reload_plugins` or `reload_skills`, nobody knows what it has loaded: the config's servers, marketplaces, plugins and skills are refused with its reason, and the session opens.
- **Context.** The facts ask `get_context_usage` for `summary` only. A `full` request can wait for token counts and hold up input and model changes in the CLI even after its caller stops waiting.
- **Compact.** `Compact` writes the user line `/compact` with `uuid` set to the message id, and the CLI runs it as one CLI turn: `status compacting`, a new `init`, `compact_boundary` (trigger `manual`), then `result`. The CLI reports a failed compaction in one of two ways, and each is a `session.error.raised` on the main thread that ends the turn `failed`: an assistant line whose `local_command_outcome` is `failed` when it refuses the command (for example on an empty conversation), and a `status` line with `compact_result` `failed` and the reason in `compact_error` when the compaction fails while it runs (for example when the model API call for the summary fails). `compact_error` is text only, so the error is `harness_failed` with `compact_error` as its message. A compaction that a stop interrupted is also reported as `compact_result` `failed`; that one raises no error, and the turn ends `stopped`.
- **Resuming unfinished work.** Every `--resume` process can report unfinished tasks before the reply to its `initialize` request. A notification for a task or a child's run that the adapter does not know as running, or whose end it has reported, is a `session.harness.emitted` (`system/task_notification`), once per notification UUID in that session and process. It does not end a historical task again or supply a trigger. The CLI itself carries the notification into the conversation. The adapter neither rereads the history for it nor sends it as input.
- **Runs in which nothing happens.** After a resume Claude Code can run once or more to take note of old work, an `init` followed by a successful `result` with nothing in it, independently of the number of notifications. Such a run opens no main-thread turn and is no `session.run.ended`; its `init` still updates the settings snapshot. A run counts from its first output, a request to the model, a message, a stream event, a compaction or an error, or from a `result` that has text, an error or tokens. Writing a message or seeing it queued is not acceptance. Control calls, task events and input delivery continue normally meanwhile.
- **Turns.** A CLI run starts at `init`, can contain several model messages and ends with `result` when the CLI reports its end. A main-thread turn spans one or more CLI runs: `Deliver` writes the message to the CLI, which folds it into the current run or handles it in the next one, and the main-thread turn ends at the first `result` with no delivered message left to run. The `result` lines of one main-thread turn are summed into its one summary, and each is also reported on its own as `session.run.ended`, with its subtype, `is_error`, usage, cost, duration and `result` text. The adapter reports each of them inside the open main-thread turn, before that turn's end, also when the same `result` line ends the turn. The `Summary`'s `Context` is no sum: it is the usage of the main thread's last model message, that of its `message_delta` when it counts input, as it alone does in a translated answer (811 §6), else that of its assistant line. A harness-origin turn starts with the first output of a CLI run that no message asked for, such as the one after the end of a background task or child thread, with its triggers from `task_notification`.
- **Several messages in one turn.** `StartTurn` writes one `user` line per message. Claude Code runs each line on its own, and would answer the first before it has seen the second. Every line behind which another one asks the model therefore carries `shouldQuery: false`: Claude Code adds it to the conversation at once, without asking the model, and the model reads them all with the last. The `init` and the `result` of such a line, which has zero turns, only confirm it and are no `session.run.ended`. A message that Claude Code reads as a command, because its first word is a `/` and a name without another `/`, and no attachment goes with it, keeps a run of its own, so that a skill runs with its own model and tools, and does not count as a line that asks. `Deliver` never sets `shouldQuery`: into a running turn Claude Code puts such a line behind the ones that follow it.
- **Threads and tasks.** Child threads come from `task_started` and the lines tagged with their agent id, with `parent_task_id`, `tool_use_id` and `prompt` kept (261 A.3 bug 5); workflow agents from `workflow_progress` and their transcript files. `workflow_progress` lists a workflow's phases and, per agent, its label, type, model, phase, token total, prompt and result previews and error; what of these is not in the start of a thread is in `Work` (261 §6.4), and the agents the workflow still runs when it ends end stopped. A workflow's `Result` is the `result` in the `output_file` its `task_notification` names, as compact JSON; a workflow reports no model and no phase of its own. A subagent's `Model` is the `message.model` of its latest assistant line; `<synthetic>` names no model. Child-thread text streams with `--forward-subagent-text`. Background shells and monitors are tasks; a task's command is the `command` input of the tool call its `task_started` names in `tool_use_id`. A run or a task ends at its `task_notification`, which follows its final `task_updated`: a shell's exit code is parsed from its summary, and the end of its `output_file` is the output that its end has; while it runs, `Work` reads it with `get_task_output`, for 2 seconds at most. The rest of `Work` is built from these reports; Claude Code has no list query.
- **Work without an end of its own.** The adapter reports the end of every run and task whose start it reported. When Claude Code gives no end, it is what the last `task_updated` said, or else `stopped`. Work in the background, with everything that runs under it, ends when `background_tasks_changed` does not list it any more. Work in the foreground ends right before the end of the main turn it runs inside. Everything still open ends with the process, before the end of the turn that the process's end or a forced stop (section 3.3) brings. A foreground thread whose `parent_task_id` names a thread the adapter never saw runs until its own end or the process's. After a thread's end its late lines are dropped; a stopped subagent that Claude Code starts again begins a second life with a start of its own, under the same parent (261 §10.5.3). An id stands for one thread or for one task for good: a task that ended does not start again, and what comes for the id of a task as if it were an agent's is dropped. `StopThread` and `StopTask` use `stop_task`; a target the adapter knows is idle or ended, or never saw, returns nil without a call. Claude Code acknowledges `stop_task` on a workflow agent and does nothing, so `StopThread` on one returns `ErrUnsupported`; stopping its workflow stops it. Stopping a subagent also stops the agents it spawned, and those ends are reported with actor `agent`. Claude Code reacts to a stopped background subagent or task with a harness turn on `main`, triggered by its end; paddock records it as any harness-origin turn.
- **Where a setting stands.** What also has to hold for a `claude` that the agent starts itself stands in the files of the home: the config's variables and the small model in `env` of `settings.json`, the skills that are off, the servers. What only this process has to know goes into the flag settings, which outrank every settings file, with `apply_flag_settings`: effort, speed, rules, the sandbox and the limits of a translated model. Each `apply_flag_settings` also has Claude Code read its settings files again at once. What the agent writes into these files stays: the adapter takes out only what the config before had put there. What the repository's own settings files say of a variable, the small model, a skill or a plugin goes before the config, as its MCP servers do, and is neither a change nor a refusal; a variable or small model that they no longer name is a change, from their value to the config's.
- **Env.** Claude Code keeps the value of a variable that is taken out of its settings. So when the config gives up a variable, the flag settings give it the value that the process started with, or `""`, which counts as unset, and then lose it, so that the repository's settings can still name it. The `env` of the facts is the environment that the adapter started the process with, and on it the config's variables as Claude Code has them, without the endpoint's token; a variable that something else sets is not in it.
- **Model.** Every process starts with `--model` when the session has a model, so a start makes no model check of Claude Code's own. In a running process the model changes with the `set_model` control request, which Claude Code confirms with one request of its own to the model, `max_tokens` 1, given up after 15 s; a model it cannot confirm is refused, and the one before stays. Claude Code then records the change in the conversation, with the next message, as a `/model` command, as if the user had typed it, and no request changes the model of a running process without that. A `PostModelSwitch` hook, which the adapter registers with `initialize`, therefore adds that Paddock changed the model and ran the command. Its sentence comes with the next request: after those lines when the model changed between two turns, and before them, in the middle of the turn, when it changed during one. A `/model` that the user sends as a message has another `source` and gets no such sentence. Permission mode, effort, speed, env and rules leave no command.
- **Effort and speed.** What a model offers is what paddock's model metadata says (675 §5.4), not what Claude Code judges from the model's name. So a level or `fast` that the metadata of the session's model does not have is refused before Claude Code sees it, and a model without facts has neither. For a model that `ModelEndpoint.Models` does not name, Claude Code decides: the adapter sets the level and reads `applied.effort` of `get_settings`, which names the level that Claude Code runs with, and refuses the level when that is another one. The speed is fast while Claude Code says so (`fast_mode_state`).
- **Model endpoint.** The process gets the endpoint's address and token, and what follows from them, in its environment and not in a file. `CLAUDE_CODE_MODEL_CAPABILITIES` declares what each model that `ModelEndpoint.Models` names offers, every model of the catalog, GPT and Gemini models included (811 §3.2): `effort`, `xhigh_effort` and `max_effort` from its levels and `fast_mode` from `Fast`, each negated when absent. `CLAUDE_CODE_SKIP_FAST_MODE_ORG_CHECK` is set because Claude Code asks Anthropic whether fast mode is enabled for its credential, which fails for the endpoint's credential and would keep fast mode off on every model, so the endpoint's upstream decides instead. A config cannot set these variables, nor the two limits below.
- **Limits.** Claude Code does not know a model whose `Protocol` is not `anthropic`, which it reaches through translation, and would assume a context window and an output limit of its own for it; the adapter declares such a model's limits from the metadata instead. Claude Code applies `CLAUDE_CODE_MAX_CONTEXT_TOKENS` to models it does not know and `CLAUDE_CODE_MAX_OUTPUT_TOKENS` to every model, subject to its own cap. Both are process-wide, so they are set again right after each change of the model. For a translated model the usable window is the smaller of the known positive context window and independent input limit, or the only known one. Native models keep Claude Code's own window. Either kind gets the model's output limit. A missing limit is `""`, which restores Claude Code's default. Claude Code applies the user's compaction policy, such as `CLAUDE_CODE_AUTO_COMPACT_WINDOW` in the config's `env`, within that window.
- **Permission mode.** Every process starts with `--permission-mode` in the mode that the config names, so one that replaces a process that ended while the mode was set is in that mode too. `workspace` is Claude Code's `default` together with the flag settings that turn its sandbox on: a shell command runs without being asked for, writes only in the working directory and in `WritableDirs`, and reaches every host (`sandbox.network.allowedDomains` `*`), through Claude Code's own proxy. The proxy refuses a host name that resolves to an address of the machine itself or to a link-local one, such as `metadata.google.internal`, whose address by number it lets through; and it refuses a domain that a rule `deny WebFetch(domain:…)` or `deniedDomains` in the repository's settings names. The facts name `workspace` only when the mode and the sandbox are both in force, and no mode for one that is none of the three, such as Claude Code's `plan`. Claude Code does not have `auto` on every model, such as Haiku 4.5, and a settings file can turn it off (`disableAutoMode`). It then refuses `set_permission_mode`, and no new turn starts (section 6.4). A process that is started in `auto` all the same, or whose model changes to one without it, is in `default` without the sandbox, where every permission request is denied. The adapter asks for the mode again after each change of the model, so what refuses it is Claude Code's own reason.
- **Rules.** The config's rules stand in the flag settings behind the rules that carry out the permission mode. Claude Code answers `success` to `apply_flag_settings` also when it drops a rule it cannot read, such as `Bash(git push:*`, `Bash()` or `bash(ls)`. `get_settings` lists the rules it took, each as it was written, so the adapter reads them back. When one is missing, the adapter applies the previous rules again and refuses the new ones with an error that quotes the missing one, and no new turn starts (section 6.4). Claude Code takes a rule for a tool it does not have, which includes any rule in Codex's notation, and says nothing about it: such a rule matches no call. The facts list every rule in force from any source, the agent's own in the home and the repository's among them, but for those that the adapter adds itself.

### 4.3 Codex

- **Transport.** `codex app-server`, JSON-RPC over stdio. The system prompt is `baseInstructions` on `thread/start` and `thread/resume`. It is always started with `-c features.memories=false`: the agent has one memory, for all its sessions (351 §2.3). `-c features.shell_snapshot=false` is always there too, because Codex otherwise writes its whole environment, the agent's secrets with it, into a file of the session's home, which `files:read` can read (265 §7.5). So a command runs in a login shell, unless the model asks for a plain one: its start-up files run each time and win over the config's `env`, and `-c features.login_shell_package_path=true` keeps Codex's own `rg` on the `PATH` that they set.
- **Model messages.** `agentMessage.phase` is a text fact. The app-server's item ids do not establish a shared response, native block indexes or a stop reason. Leave both block fields null and report no `session.model_message.stopped`.
- **Models.** The adapter gives Codex no model catalog and no model metadata: Codex runs a model it does not know, such as a Claude or Gemini model through translation, on its own fallback metadata, and never on metadata written for another model (811 §3.2). Codex takes any model, effort and speed without a check and sends them with the request, so the adapter checks the effort and the speed against `ModelEndpoint.Models`. A model of which the endpoint says nothing can have any.
- **Conversation.** A conversation is a Codex thread. Opening with a conversation looks for the thread's rollout file under `$CODEX_HOME/sessions`, starts Codex and sends `thread/resume`. Without a rollout, opening fails with `ErrConversationLost`. A load names the session's model endpoint as `modelProvider`. A resumed thread goes on with the model and effort in Codex's own database, which every settings update writes, also one for a model that then failed, unless its load names a model: then the effort is that of `config.toml`. So the load names the config's model, or without one and without an endpoint the model that the thread had. With an endpoint, a thread whose config names no model takes Codex's default one.
- **Errors.** `codexErrorInfo` gives the type: its `httpStatusCode` through `StatusType` first, then its name (`contextWindowExceeded`; `usageLimitExceeded`, `rateLimitExceeded` and the spend limits `apiKeySpendLimitExceeded`, `projectSpendLimitExceeded`, `organizationSpendLimitExceeded` and `gatewaySpendLimitExceeded`; `unauthorized`; the server, capacity, connection and stream failures, `policyCapacityUnavailable` among them). An error without `codexErrorInfo` is `harness_failed`. A turn whose `turn/completed` has status `failed` fails with its `turn.error`, typed by its `codexErrorInfo`, or with the turn's last `error` notification with `willRetry: false` when the terminal message is missing. Without either, the adapter says no error was reported. A main-thread turn whose status is `interrupted` without a stop fails, with its `turn.error` when it has one.
- **Turns.** `turn/started` to `turn/completed`. `Deliver` is `turn/steer` with the message id as `clientUserMessageId`; `activeTurnNotSteerable`, during a review or a compaction, is a `*RefusedError`. A successful `turn/steer` only queues the input for the turn's next step, and Codex drops queued input when the turn is interrupted, so the message counts as taken only once Codex reports a `userMessage` item whose `clientId` is its id, and as not taken when the turn ends or the app server exits first. A stop interrupts the turn only; it leaves the turn's background terminals running, because tasks survive a stop (261 §3.5).
- **Compact.** `Compact` calls `thread/compact/start`. The next main-thread `turn/started` is the compact turn, origin `user`, and the `contextCompaction` item inside it is a `session.context.compacted` with trigger `manual`. A `contextCompaction` item in any other turn is Codex's automatic compaction, trigger `auto`. Only a completed item is a compaction: Codex starts one also for a compaction that then fails or is stopped. The context of the facts says that Codex compacts from the item's start until its completion or the turn's end.
- **Threads and tasks.** Child threads come from `subAgentActivity`, followed at every depth (A.3 bug 4), and end from their own `turn/completed`, with the outcome Codex reports (A.3 bug 3). Background terminals, of the main thread and of child threads, are tasks. Each thread and each item has one record: its kind and its thread never change, and a report that does not fit them is dropped. `Work` says what Codex answers, not what the adapter remembers: a child runs while Codex has it loaded (`thread/loaded/list`) and active (`thread/read`), a task while its thread lists it (`thread/backgroundTerminals/list`). A child or a command that runs and that Codex never told of gets its start with that answer. It fails when Codex does not answer for the session as a whole; a child that cannot be read is as the adapter knows it. `StopThread` is `turn/interrupt` on the child; `StopTask` is `thread/backgroundTerminals/terminate`. A child that is idle, ended or unknown, and a task that is not running, return nil without a call. A child just spawned whose first turn has not started has no turn to interrupt: the adapter holds the stop, returns nil, and sends `turn/interrupt` when that turn's `turn/started` arrives. Interrupting a child does not release a parent turn blocked in Codex's `wait` tool on that child; a client that stops the child the main turn waits on stops the session's turn too.
- **Questions and plans.** The app-server is started with Codex's `default_mode_request_user_input` feature on, without which its `request_user_input` tool exists only in plan mode. An `item/tool/requestUserInput` request is a question for the user, with Codex's question ids; `AnswerQuestion` answers it with its `answers`. Each `update_plan` call is reported as `assistant.plan`, its steps mapped to items. Whether Codex lists its slash commands is unverified (261 Appendix A). No app-server request lists agent roles (`Thread.agentRole` only labels a child it spawned), so the facts name no subagents.
- **Config.** Model, effort, speed and permission mode through `thread/settings/update` (next turn); model and effort are read back (below). Fast is the service tier `priority`, standard is `serviceTier: null`; a model without the fast speed gets the standard tier with the switch to it. MCP servers, marketplaces, plugins and skills through `config/batchWrite` and the app server's own calls, picked up at the next turn without a restart. The adapter compares what the config asks for with what Codex has and changes only what differs; a marketplace of the same name from another source is replaced, because Codex takes no second source for a name. Rules and env are written to files that Codex reads when it starts, so a change of them needs a new process (section 3.4). A small model is refused with `ErrUnsupported` (A.3 bug 11).
- **Permission mode.** `thread/start` and `thread/resume` name the mode that was last asked for. They can carry neither the writable directories nor the network access of `workspace` and `auto`, so a `thread/settings/update` before the first turn repeats these modes whole. The mode of the facts is what Codex reports of the loaded thread, and none for a policy that is none of the three.
- **Rules.** The session's rules are the file `CODEX_HOME/rules/paddock.rules`, each rule behind a line that names its list, so the adapter reads every rule back as it was set, one of several lines included. When Codex cannot read a rules file, it starts without any custom rule and says so only in a `configWarning`. So Codex itself reads the rules before they are put in place: the adapter writes them to a private directory, as `allow.rules`, `deny.rules` and, as they would be installed, `paddock.rules`, and runs `codex execpolicy check` on these files as the session's user, with the session's home, for at most 10 seconds. The command needs no login. The error ends with Codex's own message, which names the file and shows the line that Codex cannot read; the rules in force stay, and no new turn starts (section 6.4). The check can also fail by chance, so every `Set` repeats it until it passes, also with the same config.
- **Decision of a rule.** A `prefix_rule` without a `decision` allows what it matches. A rule under `deny` therefore needs `forbidden`, and one under `allow` takes `allow` or none. `prompt` fits neither list: Codex refuses the command in `bypass` and `workspace`, and in `auto` its reviewer can let it run. The same command checks the decision: the files of the two lists begin with a `prefix_rule` of paddock's own that fails on any other decision, so every way to write a rule counts. Codex's other rules, `network_rule` and `host_executable`, are left to Codex.
- **Readback.** Load the actual main thread once with `thread/start` or `thread/resume`, including for a default model. The load response's `model` is a full name, not a provider suffix. Confirm it and settings updates with `thread/read` of that loaded id without turns. A thread whose last turn failed, as in an outage of the model, reads `systemError`: it is loaded and at rest like an `idle` one, and takes the next turn. Neither an update acknowledgement nor a settings notification substitutes for this read. A load carries no effort; a supported requested level is set after it, directly, without first clearing another level.
- **At rest.** Codex can have work that it told nothing of. So before a process is ended for a setting (section 3.4), `Idle` asks Codex: every loaded thread must be at rest, without a background terminal, a queued message or a goal that goes on, and Codex may tell nothing meanwhile. A question that gets no answer counts as work.
- **An effort that is given up.** Codex has no request that takes a level away from a thread: a null setting changes nothing. So when the config names no effort any more, the adapter asks for a new process (section 3.4), on the same conversation, with its model named and no effort. Codex then has the effort of its own `config.toml` or of the model. Until then the conversation goes on with the level that it has, and turns start. A level that the adapter did not set in this process, such as one of the agent's own `config.toml`, is no reason for a new process.

### 4.4 Pi

- **Transport.** `pi` in RPC mode, JSON lines over stdio. The system prompt is `--system-prompt <file>` at every process start. With `Options.Probe`, `pi` gets `--no-mcp`: it starts no MCP server of the home or the project.
- **Conversation.** Opening with a conversation starts `pi` on its session file. A missing file makes opening fail with `ErrConversationLost`.
- **Errors.** Pi reports a provider error, a retry and a failed compaction only as text, so each is `harness_failed` with Pi's text as the message and no `httpStatus`. A run that settles with stop reason `error` fails its turn with the `errorMessage` of its last assistant message; one that settles aborted without a stop fails with `harness_failed`; a `compact` that answers with an error fails with that error.
- **Tool results.** A `toolResult` message is the result: its text content is `output`, and its `details`, which only some tools report (`edit` reports its `diff`, `patch` and `firstChangedLine`), is `report`.
- **Compact.** Pi's `compact` command is not a turn, so the adapter makes one: `Compact` writes `compact`, reports the turn's start, and ends the turn when the command answers, `completed` with the usage and cost of its result, or `failed` with a `session.error.raised` when it answers with an error, such as "Nothing to compact". A stop is `abort`, which cancels the compaction. `compaction_start` and `compaction_end` give `session.context.compacted`, with `tokensBefore` only: Pi learns the size after from the next reply.
- **Turns.** `prompt` to `agent_settled`. `Deliver` is `steer`; an error answer is a `*RefusedError`. Pi has no harness-origin turns, no child threads and no tasks.
- **Stop.** `abort`, with a `clear_queue` before it when a delivered message still waits. Pi works on its input lines side by side, so a `clear_queue` written right behind a `steer` can run before that `steer` is queued. Pi answers a `steer` only once it is queued, so a stop sends neither line until every `steer` on its way has its answer. The turn is stopping from the start and takes no other message; if an answer does not come, the stop grace (section 3.3) ends the process.
- **Questions.** Pi has no question tool, so the adapter adds one, `ask_user`, as a Pi extension loaded at every process start. Its input is a list of questions in 261's shape. A call is a question for the user whose request id is the call's id, and `AnswerQuestion` returns the answers as the call's result. The commands of the facts come from `get_commands`. Pi has no plan tool and no subagents, so the facts name no subagents.
- **Model messages.** Group by Pi's assistant message lifecycle, not by `responseId`, which may be missing or reused. The native indexes are `contentIndex` on updates and the offsets in the full `content` array at `message_end`. Pi's final `stopReason`, such as `toolUse` or `stop`, is the reason in `session.model_message.stopped`. Do not substitute `rawStopReason` or treat `pending` as a stop.
- **Ids.** Pi records no paddock message id, and its own messages have none. The adapter names each by its millisecond timestamp, with a counter when that did not grow (A.3 bug 19), and each block by its index in the message.
- **Model registration.** On each start, including a resume, the adapter registers the selected endpoint model in `models.json` under `paddock`, looking up its full id including any project provider prefix. Pi uses Messages for `anthropic` and Responses for `openai`, including a `gemini` provider's models that the endpoint translates (811 §3.2). The registration says that the endpoint knows strict tools (`supportsStrictMode`). Otherwise Pi leaves `strict` out of every tool, OpenAI takes such a tool as strict, and the model has to make up each optional argument, such as the timeout of a command. On a resume without an explicit model, the adapter keeps what is registered and sets only the base URL and the session, and Pi identifies the active `paddock` model with `get_state`. The adapter then registers that model as the endpoint serves it now; when this changes what was registered, such as its limits, it starts Pi once more on the same session, with the model named, before a prompt or manual compaction. A conversation on a model for which the endpoint names no protocol any more opens and has its facts, but no turn starts before the session has another model. The model offers exactly its declared reasoning levels, no reasoning if it has none. Pi's own level `off` is not one of them: a conversation that has it stored, from a model without levels, goes on at the lowest level of a model with levels, as Pi clamps it, and the facts name that level. On Messages the adapter enables adaptive thinking and mid-conversation effort as in Pi's own Claude definitions, so the level is the request's effort and compaction drops thinking blocks bound to the earlier context.
- **Limits.** Pi uses one `contextWindow` for compaction and fitting the response. It gets the smaller positive value of `ContextWindow` and `MaxInputTokens`, or the only positive value. `maxTokens` independently gets a positive `MaxOutputTokens`. An unknown limit is omitted for Pi to default. The adapter leaves Pi's compaction settings, including the reserve, alone. The session reports Pi's observed window, not the registration (811 §4.3).
- **Model changes.** Another model is another process: the adapter registers it and starts Pi with `--model` on the same session id as soon as nothing runs (section 3.4). It asks that process with `get_state` what it runs, and matches the exact full id, on the endpoint also the `paddock` provider. A Pi that does not take the model goes on with one of its own choice. The model is then refused, the facts name the one that Pi runs, and no turn starts until the session has a model that Pi takes (261 §7.3). When the new model does not offer the level in force, Pi clamps it, and the adapter reports the level that `get_state` gives with `session.harness.changed`, as Pi names it.
- **Config.** Only `bypass` is supported as a permission mode (`ErrPermissionModeUnsupported` for the others), so no turn starts in a session whose config names another (section 6.4); rules and a small model are refused with `ErrUnsupported` (A.3 bugs 10 and 11), and so is the speed `fast`. Effort is checked against `get_available_thinking_levels`, since Pi clamps an unknown level silently, then set live with `set_thinking_level` and carried by `--thinking` into later processes. Pi reads MCP servers, plugins, skills and env when it starts, so a change of them is written as one and waits for a new process (section 3.4). The adapter writes into the session's home and takes out there only what the config before had put. The project's own `.pi` is the repository's: Pi takes a server or package of the same name from there over the home's, so the adapter switches that entry on or off as the config says and changes nothing else in it.
- **MCP servers.** Pi names the servers it could not reach only in a notice for its user, an `extension_ui_request` with `method: notify`: once after the servers of a process have connected or failed, and again for the servers that an extension registers later. The adapter takes the names and errors from every notice of the process, reports `session.harness.changed`, and the facts give these servers as `failed`. Until such a notice, and in a process that sends none, a server that is not disabled counts as `loaded`. A notice that also says something else, such as what is wrong in an `mcp.json`, is passed through as well.

### 4.5 Native

`native` selects **Paddock Harness**. It is a peer of Claude Code, Codex and Pi, not part of Paddock Framework or a client SDK. Each product runs without the other. Removing Paddock Harness and its adapter does not change how the framework runs the other harnesses. The integration uses the same `Adapter` contract (261 §6) and adds no public route, service, CLI or TUI.

#### Paddock Harness

The Apache-2.0 Go module `go.paddockai.dev/harness` lives in `harness/`. It owns both execution and the facilities needed to run a session:

- **Core** (`go.paddockai.dev/harness/core`) runs the model and tool loop, schedules threads and tasks, selects and compacts context, and recovers execution. It can run entirely in memory, without a host, filesystem, environment, network or processes. Its three dependencies are replaceable: `Model` streams ordered deltas and returns complete responses, supporting cancellation and concurrent threads; `Tools` supplies and runs each thread's tools, including a handle to observe or cancel the same shell command; `Store` loads and atomically saves values by opaque key. Core owns their meaning. Core also checks every answer before it runs a call, so a `Model` only translates: no output, a call without an id or a name, an id used twice, arguments that are no JSON object, or a call beside a refusal fail the turn.
- **Host** (package `harness`) provides `harness.Open(ctx, Config)`, `Session` and `Serve`. `ConversationFile` names the file that holds a conversation; every commit replaces that file as a whole, so a hard link to it keeps the conversation as it stood. It supplies the OpenAI Responses driver, file, search and Bash tools, HTTP and stdio MCP clients, instruction and skill loading, and a local store. Of what an MCP server asks, it answers `ping` and refuses the rest, each with the id of the request. It applies the configured permission policy. The in-process entry point and the process protocol run the same host and expose harness execution facts, not framework events.

For standalone use the caller supplies a model, access to a Responses service, a working directory and explicit `permissionMode: bypass`. No permission is inferred. `Home` is optional; the host can keep local session state without a caller-supplied directory for it. The host loads `AGENTS.md`; MCP servers and local skill directories are configurable. The caller need not implement `Model`, `Tools` or `Store`, run `paddockd`, deploy the framework or obtain a platform credential.

`Open` creates or resumes an idle session. The caller consumes its ordered events and closes the session when done. The host owns the public process protocol served by `Serve`, including commands, replies and semantic events for turns, model output, tool calls and results, questions, threads and tasks. The session chooses the ids of its turns. It begins a main turn by itself for the results of background work. A `start` or `compact` names the last main turn that the caller knows, and is refused when another has begun since. The reply to one that is accepted **is** the main turn's start fact, before any output for that turn. It includes `ConversationID` only once the first batch of actual input has established a resumable conversation. A `compact` on a fresh, empty session is accepted and then fails, with no invented conversation id. Acceptance is not completion; a rejected start is not a turn.

#### Framework integration

- **Process.** `agentsdk/internal/nativeadapter` is the framework's only integration with Paddock Harness. It starts, stops and reaps one `paddockd native` child per session under the session's user, with its working directory, environment and private home. There is none while nothing may run. The internal entry point delegates through `harnesses.RunNative` to `Serve` on the child's standard streams. No separate executable is installed. The adapter drives the worker only through the host's public process protocol. It can read and write the protocol's `core` values, but never calls `core.Open`, drives a `core.Session` or reads the private transcript. It asks `harness.ConversationFile` which file holds a conversation, to see that the file is there, and does not read it.
- **Platform policy.** The framework enforces authorization, sandbox and resource limits, model routing and metering. The adapter applies the platform's permission ceiling, injects the session's endpoint, credentials and headers, and handles Paddock-specific redaction (265 §4). The harness cannot broaden that grant. It has no gateway link or access to framework internals.
- **Events.** The start of a main turn is the start of the main thread, too, only when it establishes the conversation (section 4.1). The adapter reports exactly one start for each accepted turn, including a compaction with no conversation id, and then answers each message that the turn takes. It maps subsequent harness facts to 261 §6.3 without inventing model or tool facts. Each accepted turn gets one end. The daemon owns public identities, message acceptance, ordering in the event log and continuation decisions. A turn that the harness begins by itself takes no messages: a start that was on its way is refused, and the daemon gives its messages again.
- **Recovery.** The framework manages the lifetime of hosted state and supplies the session's private `Launch.Home`. Its event log is authoritative for public execution facts. The harness's local store preserves the private transcript, model-native blocks, paired calls and results, compaction and progress for resume, also on a standalone restart. Neither record reconstructs or overrides the other. The harness records a call before execution and never repeats it to recover a missing result; it preserves the uncertainty in context. Hosted recovery waits for the daemon's next input, including a continuation under 261 §4.5.
- **Resume errors.** Resuming a named conversation never silently starts empty. Only a conversation that is confirmed missing, or whose file is no JSON or holds another one, maps to `ErrConversationLost`. That there is no file shows at once, also without permission to run; what is wrong with the file shows when a worker opens it. What else the file says is not checked, since only the harness writes it. Cancellation, timeout and transient read failures propagate as errors and preserve the conversation id for retry. The daemon clears the id on `ErrConversationLost` (section 6.4).

#### Threads, tasks and steering

- **Turns and steering.** Each thread runs its own model and tool loop. Only `main` takes user messages, through ordinary steering (`Deliver`, 261 §3.4). If `main` is waiting on foreground `Bash`, Native moves that same command to a background task without interrupting or rerunning it. The call returns the task id. Each unstarted call in the same batch gets a result marked skipped, paired with its original call id. The model takes the new input immediately, without waiting for the command. During any other tool or a streaming model request the loop takes the input at its next step.
- **Shell tasks.** `Bash` with `run_in_background: true` starts a `shell` task directly. This and a command moved to the background by steering use the same task lifecycle. A task belongs to `main` and can outlive its turn. `TaskOutput` reads the task's state and output tail without waiting for completion. `TaskStop` cancels the task. Both take the `task_id` returned by `Bash`.
- **Child threads.** The facts list the subagent `general-purpose`. On `main`, `Agent` gives the child a `prompt` and optional `description`, with an independent context in the session's working directory. The call waits unless `run_in_background` is true. The child inherits the main model and effort unless overridden: selecting a different `model` without an `effort` leaves the effort unset. A successful run ends the child's turn and leaves the thread idle. `SendMessage` takes the `thread_id` returned by `Agent` and a `message`. It starts a new turn on that idle thread with the same context, tool restrictions and foreground or background mode. The turn's `via` names the continuing call (261 §6.3).
- **Child tools.** Children run foreground tools only. They cannot ask the user, search history, delegate, continue other threads or manage background work. With `read_only: true` the only tools are `Read`, `Grep`, `Glob` and `Skill`. This limits the tool set, not the session's permission mode.
- **Limits.** Commands and child runs in the background and completions that `main` has not received count together, up to 32. At the limit, `Bash` and `Agent` refuse to start more background work and say why. Foreground work goes on, and a message can still move a foreground `Bash` to the background. The session remembers 64 commands and 64 children. For a new one, it forgets the oldest that is not running, which can be an idle child.
- **Time limits.** A call of a file, search or MCP tool ends after ten minutes. Its result is an error saying that the action may already have taken effect. A shell command has the timeout of its call. `Agent` and `AskUser` have no limit.
- **Completion.** A background task or background child run reports back automatically, without model polling. Once `main` is idle, the harness begins a separate main-thread turn of origin `harness` by itself, also for a standalone caller. One turn can take several completions, with a trigger for each task or child thread and its outcome in `triggers` (261 §2.1). A user stop of background work does not itself trigger a turn. A notification turn cannot start more background work on its own. A user message can still move its foreground `Bash` to the background.
- **Stopping and recovery.** `StopTurn` cancels the main turn and its foreground work, including a foreground child, question or compaction, but leaves background work running. `StopThread` and `StopTask` stop only the named running child or task (261 §3.5). Children and tasks that a worker takes with it when it ends by itself end `stopped`. On restart, Native tells the model that a lost process's outcome is unknown. It neither invents a completion nor replays side effects. The session view follows 261 §10.5.5.

#### Context and model changes

- **Compaction.** An explicit compact starts its own turn. Native also compacts automatically as context approaches the selected model's usable window: the smaller positive value of `ContextWindow` and `MaxInputTokens`, or the only positive one. Without either limit it has no automatic threshold. All summary requests use that model and count against the turn's request limit. Only an explicit `context_too_long` from a summary request permits a bounded series of smaller summary requests. Splits fall between complete steps, never between a tool call and its result. If even one step cannot fit, compaction fails with `context_too_long`; Native does not fall back to the previous model. Only a complete summary replaces earlier context. Failure leaves the history and unprocessed inputs intact. `tokensBefore` is the last measured usage for the selected model when known; `tokensAfter` is null.
- **History.** On `main`, `History` searches the thread's user text, assistant text and tool output, including text no longer in context after compaction. It does not read other threads or sessions, credential settings or hidden reasoning. The host masks configured sensitive values in searchable text; the adapter identifies platform credentials to mask. Arbitrary secrets in user text or tool output can remain. All arguments are optional: `query` matches literal text without regard to case, `start` is a one-based index in the unfiltered history and `limit` bounds the number of results. Without `start`, it returns the most recent matches.
- **Model changes.** Native applies the model and effort at the next main-thread turn, without restarting the worker or waiting for background work to finish. A running turn keeps its settings. A child retains its own model and effort across runs, including a `SendMessage` after the main thread switches models. For the new model, Native keeps conversation text and paired tool calls and results and excludes private blocks belonging to another model. The host's `snapshot` has the input window and the automatic compaction threshold of the turn that runs, or else of the model selected for the next one, even while the worker still runs background work. It has no used-token count until there is a measurement for that model. The host computes these values without changing the running turn or making a model request. The adapter puts them into the context of the facts; it never computes context policy from model metadata.
- **Failed requests.** A model request that fails for the moment is sent again, up to five times: after a rate limit, when the service is unavailable, when the connection or the answer is cut off, and when the model has not begun to answer within 5 minutes. An exhausted quota, an unknown model or an answer with `X-Should-Retry: false` is final. The wait is the answer's `Retry-After` up to a minute, otherwise 1, 2, 4, 8 and 16 seconds. A stop ends it. Every attempt is a step of its own and counts against the turn's request limit, in children and in summaries too. The harness reports each failure that it retries, and the adapter reports it as `session.error.raised` with `retrying` and `attempt` (section 4.1).
- **Model messages.** Native preserves a Responses message's `phase` when present. One Responses output item is one block. Its `output_index` is the `blockIndex`, even when several content parts belong to it. `completed` is a response status, not a stop reason; Native does not invent a stop reason or a model-message stop from it.

#### Configuration and permissions

- **Hosted permission to run.** `Open` and `Set` look for explicit `bypass` first, then for a configured model. What is missing is a `*types.TurnError` in `Refused` (261 §4.2). The worker also needs the session's model forwarder. Also with an empty config, `Set` clears a missing model and its effort and withdraws an absent or unsupported permission in one step, before anything else. With either requirement missing, Native cannot start MCP, begin a turn for a completion, accept a steer, start a turn or compact: it has no worker, or one whose turn or background work still runs, which ends when that is over. Only a config with `bypass` grants the permission. Opening a session or probing the harness needs neither setting. The facts have an empty list of commands; a probe reads both built-in lists without starting a worker.
- **Hosted model and configuration.** The adapter configures the same Responses driver used standalone with the session's local model forwarder (395 §6), its bearer token and the `Paddock-Session` header. The driver sends all model requests, including compaction, to `/v1/responses` under that base URL. The adapter supplies effort levels and token limits from `ModelInfo` (811 §3.2). Native supports standard speed only and has no rule engine, small model, plugins or marketplaces. Unsupported changes are not reported as applied. Changes to the environment, MCP servers or skills need a new worker, which waits for running turns, child threads and tasks to finish (section 3.4).
- **Instructions and tools.** Native uses the session's system prompt, home and project `AGENTS.md`, skills and environment. Built-ins read, write, edit and search files and run Bash. On `main`, `AskUser` is a question like that of any harness (section 6.11). The daemon's `ToolServer` and configured MCP servers supply tools, not separate paths to the gateway.

---

## 5. The conformance suite

### 5.1 What it is

`agentsdk/internal/adaptertest` checks an adapter against 261 §6, harness by harness, with the same cases. An adapter's test calls:

```go
// Run runs every conformance case. Each puts the harness's end of its Scenario
// in place, has a Session run the harness, and checks the answers to the calls
// and all that was reported (adapter.Event) against the invariants.
func Run(t *testing.T, h Harness)

// Harness describes the harness under test.
type Harness struct {
	Capabilities types.Capabilities
	// Use puts the harness's end of a scenario in place, and returns how to
	// open the adapter on it and the settings that it starts with.
	Use func(t *testing.T, s Scenario) (Config, *corev1.Config)
	// Unsupported are the settings, by their paths, that the harness never
	// takes.
	Unsupported      []string
	UnsupportedModes []types.PermissionMode
	...
}

// Session runs a harness as the daemon does: it keeps the settings, opens the
// harness when none runs or when a setting waits for a new process, and keeps
// what every process reports. The adapters' own tests use it, too.
type Session struct { ... }

// Scenario names one script of a harness that a case plays, such as "turn" or
// "stop-ignored".
type Scenario string
```

For an external CLI, `Use` gives `fakeharness` a script recorded from the pinned CLI (`AGENTSDK_RECORD=1`). The same cases run against the pinned real CLIs when `AGENTSDK_E2E=1`, with credentials from `.harness-local/`. Native exercises the same contract with a scripted worker.

**Random lines.** A script has one order of lines, and a harness can send others. `adaptertest.Random` feeds an adapter lines that are well formed and come in no sensible order, with ids from a small set that repeat, start twice or belong to something that ended, mixed with the daemon's calls. The adapter must not crash, block, or have a turn, a thread or a task running once its process has ended; every message gets exactly one answer; and the events keep the invariants of section 5.3 but for those that only a made-up order breaks. The seeds are fixed.

### 5.2 Cases

When a harness lacks a capability, its case checks the negative instead: the matching events never arrive.

| Case                                | Checks                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| ----------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| turn                                | A turn takes two messages: the start of the main thread comes before the turn's start (origin `user`) and its end (`completed`); a finished message has the id of its pieces; `Work` then says that the main thread rests; a `Deliver` after the end is refused |
| text-facts                          | Each `assistant.text` keeps its native `phase` (261 §3.2). A CLI result is not a message. |
| model message facts                 | Streamed and completed blocks agree on known ids and indexes. Cover tool-only responses, reasons after the text, an interruption without a reason and identical text on distinct attempts. Codex reports no group. |
| run-records                         | Claude Code: a turn whose CLI runs end in two `result` lines reports two `session.run.ended`, one per line, each with the line's subtype, `is_error`, usage, cost, duration and `result` text; both come inside the open main-thread turn, before its end, and its summary is their sum. Codex, Pi and Native: no `session.run.ended` arrives                                                                                                                                                                                                                                                              |
| turn-rejected                       | The harness refuses the message: it is answered with the reason, and no turn is reported |
| partial-start                       | Where the harness can take some messages and refuse others: it takes the first of two and refuses the second; the first is answered as taken and the second with the reason, and the turn starts (origin `user`) and ends `completed` |
| compact                             | The message is taken; the turn starts (origin `user`) and ends `completed`, with one `session.context.compacted` (main thread, trigger `manual`) inside it |
| compact-empty                       | On a conversation with nothing to compact the turn ends `failed`, with an error type and the harness's error, and no compaction is reported |
| compact-stop                        | `StopTurn` during a compact turn ends it `stopped` |
| deliver, deliver-refused            | A message delivered into a running turn is taken by it, or answered with a `*RefusedError` where the harness refuses it |
| stop                                | `StopTurn` ends only the main turn, `stopped`; a background child thread and a task keep running in `Work`; `StopThread` and `StopTask` then end them `stopped`; a second `StopThread` or `StopTask` on the ended target, and one on an unknown id, return nil and report nothing                                                                                                                                                                                                                                                                                       |
| idle-child                          | A child thread whose run has completed rests in `Work`, and has no end; `StopThread` on it returns nil and ends nothing |
| stop-ignored                        | The harness ignores the stop; the turn still ends `stopped`, without a summary, and the process is gone. A message right after it gets its turn in the same conversation |
| exit-after-accept                   | The harness process exits after it took the messages and before it reported the turn's start: the turn starts and ends `failed` (`harness_failed`), with a message that says how the process ended and ends with the last lines of its stderr, and without a summary. A message right after it gets its turn in the same conversation |
| exit-mid-turn                       | The harness process writes part of a turn and a line to stderr, then exits with status 3: the error of the main turn's end, `failed` (`harness_failed`), says `ended: exit status 3` and ends with that line, there is no summary, and nothing follows on the main thread. A message after it gets its turn in the same conversation |
| reopen                              | A turn in a conversation that was there before: the harness reports no other one |
| resume-lost                         | `Open` with a conversation that is gone returns `ErrConversationLost` |
| open-fails                          | The harness goes on with a conversation, begins a turn or a task, writes a line to stderr and exits with status 3 before it is open: `Open` returns `harness_failed`, whose message says `ended: exit status 3` and ends with that line, and what the harness had begun got its end before that |
| untyped-error                       | A failed turn whose error carries no typed signal (its text names a status, a quota and an outage) ends `failed` (`harness_failed`) with the error that it raised last: the harness's message unchanged and no `httpStatus`, the case the daemon records once; each error that it raised is `harness_failed` with the message unchanged and no `httpStatus` |
| failed-quietly                      | The harness reports the error only at the turn's end: Claude Code a `result` with `is_error` and `errors` and no error line, Codex a `turn/completed` `failed` with `turn.error` and no `error` notification, Pi an `agent_settled` aborted without a stop. The turn's end, `failed` (`harness_failed`), carries the harness's text, or the adapter's account when the harness gave none, and the harness's summary if reported                                                                                                                                                                                     |
| config                              | The settings that the harness never takes are refused with `ErrUnsupported`, and no others are; its facts say that it has none of them. A permission mode, an effort level and a speed that the model offers are read back; one that it does not offer is refused, `Set` says what the harness has instead, and the one before stays in force. A `Set` of what the harness already has changes nothing, refuses nothing and waits for no new process, however often it comes. The environment has a variable set in the environment of the process that opened the adapter, as the daemon sets a secret's variable, and leaves out the variable that carries paddock's model credential. No turn runs, so no start of the main thread arrives, and `Work` says that it rests |
| question                            | A question of the harness arrives with its request id and its questions; `AnswerQuestion` returns nil and the turn goes on; a stop while it is pending ends the turn `stopped` and reports nothing more about the question |
| plan                                | A plan change arrives as an `assistant.plan` message holding the whole checklist, after the call that changed it; Pi and Native report none                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| commands                            | The facts list the scripted slash commands where the harness reports them |

### 5.3 Invariants

Checked over the whole event stream of every case:

- every event names a thread; no message, piece of a text, tool progress, question, child thread or task comes before the start of the main thread, unless the adapter was opened with a conversation;
- each thread has at most one open turn;
- messages, their pieces, progress, `session.model_message.stopped` and `session.run.ended` arrive only inside an open turn on their own thread, and the last only on the main thread;
- a `session.model_message.stopped` follows a block of the same group on that turn, has a nonempty reason and occurs at most once per group;
- no `session.run.ended` arrives from Codex, Pi or Native;
- nothing follows a thread's end but the reports of a task that it started, and a start that begins a second life of its id;
- the end of a child thread or a task is reported before `Work` stops saying that it runs;
- each turn has exactly one end on its thread; one that failed has an error of a 261 §4.2 type with a message that is not empty;
- a main-thread turn ends `stopped` only after `StopTurn`;
- a missing summary stays nil; a turn ended by process exit has no summary;
- nothing ends `interrupted`;
- no child threads, tasks or harness-origin turns appear without their capability;
- the pieces of a text and its finished message have one id and one kind; the pieces add up to the text of the message, and none comes after it;
- the content of a message is that of its kind, a value whose set the log lists is one of them, and a field that only the daemon can fill in is empty;
- the `raw` of a `session.harness.emitted` is a JSON object;
- each message that the harness was given gets one answer, and one that a turn took gets it inside that turn;
- nothing is reported after `Close` has returned.

Fakeharness gains what the new cases need: interleaved child-thread traffic after the parent turn ends, injectable errors per type, answers to steer and fold, scripted answers to config queries, and an exit with a scripted line on stderr.

---

## 6. Daemon orchestration

### 6.1 Processes and start reasons

One binary, `paddockd`, runs every process of paddock in the sandbox. Its subcommands:

| Command                         | What it does                                                                                                                                                                                                                                                               |
| ------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `paddockd`                      | The daemon. It takes a lock of its own, so a second daemon in the same sandbox exits at once                                                                                                                                                                               |
| `paddockd supervise [--wake=N]` | The supervisor. It is idempotent: when a supervisor already runs, it exits at once, and otherwise it starts one, which starts the daemon and the sandbox service. That one is the same command with `--inherits-lock`: it holds the lock that says that a supervisor runs. With `--wake=N` it also reads and writes the sandbox's wake number, for the wake that `PADDOCK_WAKE_ID` names (263 §6.4), and tells a daemon that already runs, with `SIGCONT`, that the sandbox was resumed (263 §6.2). Runs as root on a machine |
| `paddockd restart [--wake=N]`   | Asks the supervisor for a planned restart of the daemon (section 6.6), and starts a supervisor when none runs. `--wake=N` is the same as with `supervise`. Runs as root on a machine |
| `paddockd sandbox`              | The sandbox service: it serves the files API and the sandbox primitives (section 6.9; 261 §5.6). It takes no flags: it listens on `PADDOCK_SANDBOX_ADDR`                                                                                                                   |
| `paddockd native`               | Internal worker for one Paddock Harness session; the Native adapter runs it as the session user (section 4.5) |
| `paddockd version`              | Prints the version                                                                                                                                                                                                                                                         |

**Credentials.** The runtime writes the daemon's environment (`/etc/paddock/daemon.env`) and its own public keys (`/etc/paddock/runtime-keys`) at every wake. The daemon's environment holds the agent's ID, the gateway's address of the host set the sandbox wakes with (263 §6.2), and the variables the sandbox's provider adds, such as the address of the sandbox service or, on E2B, the CA variables that make Node.js and Python trust the egress proxy's certificates (395 §4.3). The daemon and the sandbox service load it at start, for each variable not already set. The sandbox service's exec and PTY commands inherit it. The daemon, once it has read its configuration, keeps in its own environment only `HOME`, `USER`, `LOGNAME`, `PATH`, `SHELL`, `LANG`, `LC_*`, `TZ` and `TMPDIR`, and the CA variables the provider adds (`NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, `SSL_CERT_FILE`), and drops every other variable, its own `PADDOCK_*` variables among them. The harnesses, the setup script and the commands the adapters run start from that environment; to it come the agent's secret variables and their `GIT_CONFIG_*` variables (265 §4), the `env` of the config (261 §7.3), and for a harness `PADDOCK_SESSION_ID`, the session's id, and the variables its adapter sets. An inbox function runs in the same environment as the agent's terminal (351 §5.1). A variable an image sets for itself reaches none of them; an agent that needs one sets it in `config.env` of its `paddock.yaml`. The gateway and model credentials, signed tokens of the runtime (265 §5.2), reach the sandbox's requests as the provider delivers each one, and `/etc/paddock/secrets.json` marks whether it was injected (395 §5.3). The daemon acts on those marks alone: for a credential not injected it reads `/etc/paddock/credentials/<audience>` at every call to the gateway or the model endpoint; for an injected one it sends a placeholder, which the provider replaces outside the sandbox. When the gateway refuses its credential with `UNAUTHENTICATED`, the daemon closes that connection and dials a new one. `paddockd sandbox` accepts a call only with a credential of audience `sandbox` for its own agent that verifies with one of the public keys and has not expired.

The supervisor starts the daemon and restarts it whenever it exits. It passes the daemon the reason it was started, which the daemon sends in `Hello.start` (263 §5.4). The gateway needs it because each reason has a different writer for an open turn's end (261 §4.4).

| Start reason | When the supervisor uses it                                                                                                                         |
| ------------ | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `FIRST_BOOT` | The supervisor's first start of the daemon, and the first-boot marker is missing: a new or recreated sandbox. The supervisor then writes the marker |
| `REBOOT`     | The supervisor's first start of the daemon, and the marker is present: the sandbox's processes restarted and its disk was kept                      |
| `CRASH`      | The daemon exited with any code other than the three below                                                                                          |
| `RESTART`    | The daemon exited with 76, the planned-restart code, after its ends were acknowledged (section 6.6)                                                 |
| `UPDATE`     | The daemon exited with 75, the update code, after installing a new release (section 6.10). The supervisor also passes the previous version          |
| As before    | The daemon exited with 77: it moves to a new release and no gateway has taken it yet (section 6.10). The previous version stays as it was too       |

After an update, the supervisor is the one of the version before until the sandbox's processes start again. So the reasons and the codes, and the variables that carry the reason and the previous version, `PADDOCK_START` and `PADDOCK_PREVIOUS_VERSION`, are the same in every version.

The marker is a file on the sandbox's disk. A sandbox that wakes from a memory snapshot resumes its supervisor and daemon as they were, and nothing restarts. The daemon cannot tell that it was paused, and its connection to the gateway did not outlive the pause. At the `SIGCONT` of `paddockd supervise --wake` it closes that connection, dials a new one without waiting for its backoff (263 §5.8), and says `Hello` with its own `instance_id`.

`paddockd restart` asks the supervisor for a planned restart; the supervisor passes the request to the daemon, which runs the planned exit (section 6.6).

When the supervisor itself is told to end, such as when the sandbox pauses, it sends `SIGTERM` to the daemon's process group and gives the daemon 5 seconds. Every program whose result the daemon reports runs in a process group of its own: a harness and each command an adapter runs for it, the setup script, git, `npm ci`, a function, and the process that bundles a function. In the daemon's group it would end at that signal, and the daemon would report it as failed before it ends itself.

After a crash of the daemon, and before it ends itself, the supervisor ends what the daemon left: every process under the supervisor but the sandbox service and what runs under that. It sends `SIGTERM`, at which a harness can still write down what it has taken, and after up to half a second `SIGKILL` to what is left. A message that a harness has not written down is in the `interrupted` notice (section 6.5).

**Users and directories.** In a sandbox on a machine (E2B, InstaBox and SSH, 395 §7), the runtime starts the supervisor as root (263 §6.2), and the supervisor and the daemon run as root. `paddockd supervise` and `paddockd restart` run as root there too, because they start or signal the supervisor and write `/var/lib/paddock`. The sandbox service, the harnesses and every command they run run as the account `user`, whose home is `/home/user` (265 §7.2):

- The supervisor starts the sandbox service as `user`. It gives the sandbox service and the daemon `user`'s `HOME`, `USER` and `LOGNAME`, so the harnesses, whose environment keeps these variables (section 6.1), see `user`'s home.
- The daemon opens every adapter with `Launch.User` set to `user` (section 2.1): the adapter starts the harness and every command it runs for it, such as a plugin install, as `user`, and writes and removes each file and directory for the harness, such as its settings, its skills and the session's home, with `user`'s file-system ids. The setup script (section 6.8) and the inbox functions (351 §14.2) run as `user` too. The daemon creates the workspace, the sessions directory and the memory directory, and writes the memory file of each session's home (section 6.11), with `user`'s file-system ids. Every one of these paths is in a directory `user` controls, so they are `user`'s, and a link there, such as one in a cloned repository, cannot make root write a file `user` could not write.
- paddock's directories belong to root, and only root can write them: `/opt/paddock` holds the binaries (`/opt/paddock/bin/<version>/paddockd`, and `/opt/paddock/bin/current`, which links to the installed version), `/var/lib/paddock` the logs, the locks, the wake number, the first-boot marker, the daemon's local socket and the accepted versions of the agent's directory (351 §14.2), and `/etc/paddock` the daemon's environment and the credential, which the sandbox service reads. Three things in them are `user`'s: the sandbox service's lock, which the supervisor creates for it, and the daemon's local socket, so the sandbox service can take the one and reach the other; and the repository that a commit in `~/.paddock` is pushed to.
- The daemon runs git in `~/.paddock`, and in the repository it pushes to, only as `user`, because a repository's settings, hooks and filters are code. It reads the accepted versions from its own repository.

A command the agent runs as `user` can therefore neither kill the supervisor or the daemon, nor change their files, nor change the version that harnesses and functions run from; it can kill the sandbox service, which the supervisor restarts. A supervisor or daemon that runs as root on a machine without a `user` account, or whose `user` is root, exits with an error rather than run the agent as root. The local runtime (265 §8.3) runs the daemon with its root in a directory of the developer's, and there every process runs as the user that started it.

### 6.2 The daemon's state

One lock guards all of the daemon's state. Whatever comes in, a frame of the link, an adapter's event, the result of a call or a timer, changes the state in one step under that lock, so no two of the rules below race. Nothing that may take long happens under the lock: a call to a harness, to git or to the gateway runs without it, and after the call the daemon looks at the state again.

An adapter may report while it holds a lock of its own (261 §6.2). So no method of an adapter is called under the daemon's lock, and the step that takes a report calls none and waits for nothing: it changes the state and puts the event into the link's queue in memory, which has room for it also while the gateway is away.

Every session has a goroutine of its own. It alone opens and closes the session's harness, gives it the config, starts turns and delivers into them, one thing after the other. One function says from the state what the session does next, and it is asked again whenever the state changes. A harness that is slow or does not answer therefore holds up its own session and no other. Beside that goroutine run only the calls that must not wait for it: the stops, the answers to questions, and what the harness is asked for, its facts and what runs in it.

The daemon keeps one record per session. It holds:

- the held messages, in log order, each with the id under which the harness has it, until the harness has answered;
- the start of a turn, until each of its messages has its answer, with the stops that came meanwhile (section 6.4);
- the open turn of each thread; the stop of the main one, for its end; and the child threads and tasks that run, each with a stop that names it;
- the pending questions, each with its question id in the log and the harness's request id;
- the ids of the texts that are being written, and of the calls that a later event can name;
- the harness that is open, when something went on in the session last, the config apply that is due, the refusals that the log has, and what the harness's files can hold of the config (section 6.8);
- the harness that was closed last: the next one asks it for its threads;
- the session's `SessionState` from the latest `Welcome`, or from the `SessionChanged` that opened it (263 §5.3).

The daemon as a whole is in one phase: connecting (before the first `Welcome` of this process), running, exiting (a planned restart ends the open turns, section 6.6), or done (it has ended them, and nothing that an adapter reports is taken any more).

**A `Welcome` after a resume.** The daemon keeps the highest `sandbox_resumes` it has seen in this process (263 §5.5). The first `Welcome` sets the baseline: a new process has no connections from a previous one. On an increase, before handling any other part of the `Welcome` or any later frame, the daemon gives the model forwarder (395 §6) a fresh connection pool and closes the old pool's idle connections. A request takes its endpoint and pool together, in one step. In-flight requests keep their pool until they finish, after which its idle connections are closed. No request is replayed, no harness is restarted, and no other connections are touched.

### 6.3 From adapter events to log events

What an adapter reports is the data of an event of the log, with the harness's own ids (261 §6.3). The daemon makes the event of it and sends it in an `Append` frame. It fills in what only it knows:

| The adapter reports | The daemon fills in |
| --- | --- |
| `session.thread.started` | Actor `system` for the main thread, `agent` for a child |
| `session.turn.started` | A new turn id. On the main thread: `continues` when the turn takes an `interrupted` notice (section 6.5). The start of a turn that the daemon asked for goes in one frame with the first `message.accepted` of the turn. Actor: the actor of that message's `message.queued`; for a harness-origin turn, actor `agent`. Cause: that `message.queued` event; for a harness-origin turn, the first trigger with a known thread or task end event supplies the cause, or null if none does |
| `message.accepted` | The open main-thread turn, the deliveries of the message's attachments, and the actor and the event of its `message.queued`. An answer that refuses the message writes nothing (section 6.4) |
| `session.turn.ended`, `completed` or `stopped` | Before it, in the same append, a `message.created` with the state `unfinished` for each text of the turn still being generated, with its message id, kind and text so far; before every other end of the turn too. `error`: what the turn's last `session.error.raised` said; for a completed turn, its last one with `retrying: false`, since a retry that succeeded is not the turn's error. For a stopped turn, the stop's actor and the stop's `message.accepted` as cause: on `main` the session's stop, on a child thread a stop that names it, or the session's for a foreground child. `summary` null when the adapter reports none |
| `session.turn.ended`, `failed` | Before it a `session.error.raised` with its error, actor `agent`, unless the turn's last one with `retrying: false` already says the same: the same type, original message and HTTP status (including presence), before redaction. The end's `reason` is that error's type, and its `error` says the same as that event. `summary` null when the adapter reports none |
| `message.created` | paddock's message id, and `replyTo` rewritten to paddock's turn and id (below); `state` is `complete`; the turn id of its thread's open turn |
| `session.model_message.stopped` | The same open turn on which the daemon saw a block with this `modelMessageId` (261 §9.5.21); actor `agent` |
| A piece of a text | No event but a live `Partial`: a `messageId` at the first piece, and the whole text so far (section 6.12) |
| Progress of a call | No event but a live `Progress`: the recent output of the call (section 6.12) |
| `session.thread.ended` | For a child ended `stopped` by a stop that names it, or a foreground child ended `stopped` by the session's stop, the stop's actor and cause |
| `session.question.asked` | The thread's open turn. The event's id becomes the question's id; the daemon keeps it with the harness's request id, which never reaches the log |
| `session.task.started`, `session.task.ended`, `session.error.raised`, `session.context.compacted`, `session.harness.changed`, `session.harness.emitted`, `session.run.ended` | The open turn of the event's thread, when there is one; for `session.run.ended`, always the open main-thread turn. For a task ended `stopped` by a stop that names it, the stop's actor and cause. Before a `session.error.raised` with `retrying: true`, in the same append, a `message.created` with the state `superseded` for each text of its thread still being generated, with its message id, kind and text so far |

Every event gets an id the daemon mints (`evt_` and a ULID), which is its idempotency key (263 §5.6), and `occurredAt` on the daemon's clock.

**Model message facts.** The daemon carries known `modelMessageId` and `blockIndex` from the pieces of a text to its `Partial` snapshots and to the same message's `message.created`, whatever its state. It tracks the groups seen on each open turn, also those of live text. An identical stop for the same group is a no-op. A malformed, orphaned, cross-turn or conflicting `session.model_message.stopped` goes through `session.harness.emitted` below as a raw diagnostic only. It neither records a model message stop nor changes any group's facts or creates a chat message.

**A failed end names its error.** The daemon writes the end of a failed turn in one place, which takes the error the turn failed with and writes or names it before the end: for an end that the adapter reports, and for a turn that cannot start (section 6.4). A failed end whose error has no message, or a type 261 §4.2 does not list, is a report the log cannot hold as is (below): it is written as `paddock.session.turn.ended`, and the turn fails with `harness_failed` and the message "The adapter reported the turn failed without saying why."

**Error text.** The daemon applies 265 §4.8 to all errors, including those kept as diagnostics. It appends a missing terminal error and the end that names it together.

**A report the log cannot hold as is** is never dropped. When it has no JSON form (a message without the content of its kind, a harness event that is no object, a number that is none), or it does not fit the session's state (the end of a turn on a thread with no open turn, the start of one on a thread whose turn is open), the daemon writes `session.harness.emitted` with `rawType` `paddock.` and the event's type (such as `paddock.session.turn.ended`), and `raw` holding `event`, the data of the log's event with the harness's own ids, its `threadId` and the `error` of a failed turn, and `error`, why it could not be held. It is written in the open turn of the event's thread, when there is one. The end of a turn whose summary has no JSON form is also written, without the summary. A start over an open turn starts no turn: the open turn goes on and ends with the thread's next end.

**Message ids.** Every id in the log is paddock's. The daemon mints a message id (`msg_` and a ULID) for every message the harness produces, streamed or not. A streamed message keeps the `messageId` the daemon minted at its first piece (261 §9.6.5); any other message gets a new id when it arrives. The daemon keeps, per session, a map from the harness's message ids to paddock's, and rewrites each `replyTo`, `spawnedBy` and `via` through it, so a tool result's `replyTo` names its call by the call's id in the log. A harness id the map does not hold, because no `message.created` for that call was written, becomes null.

### 6.4 Queued messages, `StartTurn`, `Deliver` and `Compact`

The gateway sends every queued message of an awake agent in a `SessionChanged` frame of its own, in log order per session: those already queued before `Welcome`, each new one after it (263 §5.5). The daemon keys them by message id and ignores one it already holds or has accepted.

For each message, in order:

1. **A `user.stop`** is executed (section 6.5) at once.
2. **Any other message** is held (261 §3.4), and then:
   - **A main-thread turn is open**, whatever its origin, and it is not a compact turn: the daemon calls `Deliver` with the oldest held message that is not a `user.compact` and does not wait for one, one at a time: the next one goes when the harness has answered. A message waits for a compact when it was held behind that compact as the turn started (below). When the harness has taken it, the daemon sends `message.accepted` with the open turn's thread and id. When the harness refuses it, as one without `DeliverIntoRunningTurn` always does, the message stays held, the refusal goes to the daemon's ops log only, and nothing more is delivered into that turn, so that the messages keep their order. A message that a harness did not take goes to it with another id the next time, because a harness may ignore an id it has seen. So does every message that the daemon finds in the queue when it starts: the daemon before it may have handed it over, and even had it answered while the link was down.
   - **No turn is open**: the daemon calls `StartTurn` with the held messages ahead of the first held `user.compact` and every held `system` notice, the notices first, then the others in log order (261 §3.4, §4.5). When the oldest held message is a `user.compact` and no notice is held, the daemon calls `Compact` with it instead (261 §3.6). A compact is thus a barrier between turns: the messages held behind it when a turn starts wait for the turn after the compaction, and are not delivered into the turn that starts. Messages queued after that turn started are delivered into it, even when they are behind a held compact. Held `system` notices are the exception to the barrier: they go into the next `StartTurn` even when they are behind a held compact. Each message keeps its own id.
   - **A start is on its way**: the message waits.

**A start** lasts from the call of `StartTurn` or `Compact` until the harness has answered each message that it was given, because these calls only write (261 §6.2). Meanwhile the session does nothing else: no message is delivered, and a config apply waits. The turn's `session.turn.started` and the first `message.accepted` go in one frame, before that turn's output. A message that the turn did not take stays held for a later one, and nothing more is delivered into the turn that refused it.

**When the daemon looks at a session again.** Whenever its state has changed: a message arrived, the harness reported something, a config apply completed, a `Welcome` came. A message that the harness refused, or that arrived during a start, is therefore taken by the next turn without waiting for another message.

**A turn that the harness begins itself** can begin while a start is on its way. When the harness takes the messages into it, their `message.accepted` names that turn. When it answers them with `ErrTurnRunning`, they stay held and are delivered into that turn like any other.

**Opening.** Before a turn the harness gets the session's settings (section 6.8). When none runs, the daemon opens one with them: `harnesses.Open` with the session's harness session id in `Options.Conversation` when it has one. When opening returns `ErrConversationLost`, the daemon opens the harness again without a conversation, and the turn starts a new one. It queues a `conversation_lost` notice (section 6.5), unless the session has had no turn yet, or the daemon saw that conversation begin and no turn of it complete: the harness may then never have written it. Any other error of the open is a turn that cannot start (below).

**The end of an idle process.** The process of a harness takes memory also while nobody writes to its session. So the daemon closes a harness when nothing has gone on in its session for 30 minutes: no turn, no child thread or task that runs, no held message, no stop on its way, and no setting that is being applied or waits for a new process. The next turn opens one on the same conversation. Nobody is told of either: the gateway keeps the live facts that it has, and the log gets nothing but what section 6.8 calls news and what the harness itself says when it starts, of its environment only what has changed since the process before it (261 §6.3). The 30 minutes go by the wall clock, so the time that the sandbox slept counts.

The message that wakes a sandbox can be for exactly this session, and is to find the process that the session had. When two heartbeats (263 §5.8) lie more than 2 minutes apart, the sandbox has slept, and the daemon closes no idle harness before the next `Welcome`, which has that message.

**A turn that cannot start.** When the daemon would start a turn with held messages and knows before it hands them to the harness that the turn cannot start, it starts the turn itself and ends it at once: one `Append` with `session.turn.started` and the first message's `message.accepted`, then that of each other message, then `session.error.raised` with a 261 §4.2 type and a message that says why, then `session.turn.ended (failed)` with that type as its `reason` and that error as its `error`, both actor `system`. The turn cannot start when:

- the harness cannot run with the settings: the `*types.TurnError` in `Refused` (section 3.5) is the error;
- the configured model, an applicable small model or Codex's actual default model is not among this harness's `provider_models` (263 §5.5): `model_unavailable`, naming the model;
- the daemon cannot verify that default: `harness_failed`;
- the harness refuses the session's model, or a small model although it can have one: `model_unavailable`, with the harness's reason;
- the harness refuses the session's effort, permission mode or `rules`, unless it has no such setting at all (`ErrUnsupported`): `harness_failed`, with the harness's reason, for the mode and the rules behind `config.permissionMode: ` or `config.rules: `;
- the session names a `cwd` that is not a directory in the sandbox, which the daemon checks, as the sandbox user, before it opens the harness: `harness_failed`, the error naming the directory as a sandbox path, a relative `cwd` under the workspace;
- opening the harness fails with any error but `ErrConversationLost`: `harness_failed`, with the open's error;
- the harness cannot be given the settings, and something that still runs in it keeps the daemon from opening another one: `harness_failed`, with the reason behind `could not prepare the harness: `.

When any of these steps failed because the harness process ended, the error is that of its end, with the last lines it printed (section 4.1), and nothing in front of it.

The turn takes the messages `StartTurn` would have taken (above), a continuation notice (section 6.5) among them. A notice about the sandbox waits for a turn that does start. The messages are accepted and never sent again (261 §4.5), and nothing is retried: the next message runs the same checks, and a session whose cause is gone, such as a `cwd` created meanwhile, starts its turn normally.

**A new version on trial (351 §9).** While the live version is not proven and there is a last good one, a session for which the live one changes something stays on the version that it has: the daemon starts no turn with held messages in it, a compaction included, and applies nothing of the live version to its harness. A change of the session's own settings applies as ever. Beside the sessions, one goroutine tries the version. One attempt:

1. opens a harness as for a turn of a session, on the version, with that session's settings, user, environment, working directory and model endpoint, but in a home of its own (`.trial`, beside the homes of the sessions), without a conversation and without the tool server; what keeps a turn from starting fails the attempt;
2. hands over one message, "Reply with one word, and use no tool.", and waits for the model's first text, reasoning or tool call;
3. closes the harness, which waits until its process and what that started are gone, and deletes the home.

A failed attempt sends `agent.commit.start_failed` with the version, the session whose settings it had, the attempt and the error. After the third, or three minutes, the last good version gets as many attempts and as much time, which write nothing. With a word on it the live version gets one attempt more for each harness, in one minute. When these fail too, the sessions go over to the last good version at once, and the daemon calls `ReportVersion` (263 §5.4) with the error of the last attempt. Nothing waits for the gateway to go back: its rollback arrives as a version that changes nothing for them. A word on the live version, in the trial or in a turn, is reported as well. A report goes out when the gateway has acknowledged everything the daemon stored before it, so the log has the failed attempts when the gateway acts on it. Without a word on either version nothing is reported, and the held messages go to the live version; when a turn on it ends without a sign of the model, the trial begins again.

- **Whose settings.** For each harness, the newest session that the version changes something for, and one with held messages before one without. The attempts go around the harnesses, and there are at least as many as harnesses.
- **When the time runs out**, the attempt's error has the type and the HTTP status of the last error the harness reported during the trial, a retry included, and ends with its message; without one it is `harness_failed`.
- **What proves nothing.** A turn that ends without a sign, and one that the harness begins by itself after it refused the version's model, effort, permission mode or `rules`.
- **What ends it.** Another live version, which gets a trial of its own; and a word on this one in a session. A trial is only in the daemon's memory: the next daemon begins it anew, and deletes the home that the one before it left.
- **It holds the sandbox** (section 6.9), and a self-update waits for it (section 6.10).

**A start of which the harness takes nothing.** When the harness refuses every message and no turn runs, the messages stay held and queued. That creates no turn, acceptance, end or continuation. Only a new queued message, a config change or a new `Welcome` triggers another start; one that arrived during this start already counts. A stop clears queued messages only with `cancelQueued: true`.

With the last answer the daemon executes the stops that came during the start (section 6.5). If the first message is then still held and nothing triggers another start, it records a non-retrying `session.error.raised` on `main`, actor `system`, `turnId: null`, saying why the turn did not start and that the input remains queued. A valid `*TurnError` supplies its type, message and optional HTTP status; otherwise the type is `harness_failed`.

Do not add this error when the harness already reported the same non-retrying error outside a turn on `main` during the start, or when the same message still waits with the same last reported cause. Compare as in section 6.3. A changed cause may be reported again. This never suppresses a report of the harness, including one that arrives later.

**A harness that ends before it begins the turn** (`ErrEnded`) refuses the messages, too, but that says nothing about them: they go once more to the next process. When that one ends in the same way, the turn cannot start: `harness_failed`, "the harness changed during turn preparation; retry".

### 6.5 Stop, continuation and system notices

**Stop.** A stop is a `user.stop` message (261 §3.5). The daemon executes a stop that names no target at once, also while the harness has a message that it has not answered: a harness takes a delivered message only between steps, so waiting for the answer would hold the stop until the running step ends. During a start, too, `StopTurn()` goes to the harness at once, which stops a turn whose start is still on its way (261 §6.2). What the stop writes then waits for the last answer of the start, and follows it in an `Append` of its own, because only then the turn is known that it stops. Executing the stop:

1. one `Append` with the stop's `message.accepted` (thread `main` and the open turn's id, or no turn when none is open), then a `message.cancelled (stopped)`, caused by the stop's accepted event, for what it cancels of the messages that were queued before it and are still held, other than one that the harness has not answered: every one when it cancels the queued messages (261 §3.5), and in any case an `interrupted` notice, which would make the agent go on with the turn;
2. `StopTurn()` when a main-thread turn is open, unless it was called for this stop during the start. The daemon does not wait for it: a harness that does not take the call holds up neither the daemon nor another session. The session starts its next turn once the call has returned;
3. the turn's end arrives from the adapter as `stopped`, written with the stop's actor and cause (section 6.3). A foreground child thread's end, when the harness reports it, is written the same way.

A message that the harness has not answered keeps the fate that the answer gives it. `StopTurn` takes back every message that still waits in the harness, or is on its way to it, before it asks the harness to interrupt, because an interrupted harness begins a turn of its own with what waits. The answer then comes promptly: a message that was taken is accepted by the turn the stop ends; one that was not (the adapter withdrew it, or the harness dropped it) stays held, or, when the stop cancels the queued messages, it is cancelled then, in its own `Append`, caused by the stop's accepted event. No message is both accepted and cancelled.

Background child threads and tasks keep running. Messages queued after the stop are not cancelled, also when the stop came during a start.

**A stop that names a thread or task.** It has nothing to do with the main thread, so the daemon executes it as soon as it arrives, also during a start. It takes no held message and cancels none, unless it cancels the queued messages (261 §3.5): then it waits for the end of a start, and its cancels follow the rules above.

1. A thread runs when the adapter has reported it started and not ended, and it has an open turn or has not had its first turn yet. A child thread between turns is idle and does not run. A task runs when the adapter has reported it started and not ended. A target that does not run, or a session whose adapter is not open, has nothing to stop: the daemon sends the stop's `message.accepted` with a null turn, on the target thread when it saw that thread, on the task's thread for a running task, and on `main` otherwise, and does nothing else.
2. Otherwise it sends one `Append` with the stop's `message.accepted` (the target thread and its open turn, or for a task the task's thread and a null turn), keeps the stop's actor and accepted event for the target, and calls `StopThread` or `StopTask` without waiting for it, as it calls `AnswerQuestion`.
3. When the adapter reports the end of the target, or of its turn, as `stopped`, that end is written with the stop's actor and cause (section 6.3). The target's end, and an end of its turn that is not `stopped`, drop what the daemon kept for the target.

| Case                                         | Result                                                                                 |
| -------------------------------------------- | -------------------------------------------------------------------------------------- |
| Target running                               | Accepted on its thread and turn; its end `stopped` with the stop's actor and cause     |
| Target idle                                  | Accepted on its thread with a null turn; no adapter call; no end                       |
| Target ended, unknown, or never existed      | Accepted with a null turn; no adapter call                                             |
| Harness without child threads or tasks       | The target is unknown, so as above                                                     |
| The adapter returns an error                 | Already accepted; the error goes to the ops log only; the target keeps running         |
| Daemon restart before the target's end       | The end, if any, is written with actor `agent`: what the daemon kept is in memory only |
| Harness process ends before the target's end | Its end `stopped` with the stop's actor and cause |

The queued stop keeps a sleeping sandbox awake like any queued message, so a stop of a child turn that waits on a question with the sandbox asleep wakes it and reaches the child.

**System notices.** The daemon queues the `system` messages below, each as a `message.queued` with actor `system`. The gateway queues the other three, `inbox_failed`, `version_start_failed` and `template_available` (351 §8, §9). The rules for when a notice about the runtime is due, and the facts it reads from `Welcome` (`MainTurn.continued`, `MainTurn.continues_reason`, `SandboxChange.noticed`), are in 263 §5.4, "System notices". In short:

| Reason              | Due when                                                                                                                                                                                                                                     |
| ------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `interrupted`       | A main-thread turn of origin `user` or `system` ended `interrupted` for any cause but `sandbox_lost`, it is not already continued, and it does not continue a turn that was interrupted by the same cause (at most once per cause, 261 §4.5) |
| `rolled_back`       | The session's next turn starts, and `Welcome` named an `agent.sandbox.rolled_back` the session has no notice for |
| `recreated`         | The session's next turn starts, and `Welcome` named an `agent.sandbox.recreated` the session has no notice for |
| `conversation_lost` | Opening the harness on the session's conversation returned `ErrConversationLost` (section 6.4) |
| `change_not_live`   | A turn ended normally, and `~/.paddock` has changes made during it that are not live. The daemon tells the state of the files from git, so a restart repeats no notice. When several sessions ran, the last one to stop gets it (351 §8)            |

The daemon sends the `interrupted` notice in the same `Append` as the end that it writes. For an end that the gateway wrote (263 §5.7.6), it sends the notice after `Welcome`, before it starts any turn. A notice about the sandbox goes to every session, each at its own time: the daemon queues it when it hands the harness the messages of the session's next turn, in front of them. It starts no turn by itself. A compaction leaves it to the turn after, and so does a turn that fails before that, such as one whose rules the harness refuses. Hours may lie between the change and that turn, in which other sessions work, so its text says only what holds then too.

The daemon composes each notice's text. It says what happened, when, and what the agent should check. The text of the one about the directory is in 351 §8; the others:

| Reason              | Text                                                                                                                                                                                                                                                                                                                                                |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `interrupted`       | "Your previous turn (started at 14:02 UTC) was interrupted by a daemon restart. The restart succeeded. Background subagent T2 and background shell S1 are no longer running. Check the current state before you continue." The cause is named in words. A planned restart names the child threads and tasks that run in the background when the daemon ends the turn. Every other notice names none, because the daemon that writes it did not run them. Claude Code's CLI itself tells the model, in front of the notice, which of them did not finish (section 4.2) |
| `rolled_back`       | "Your sandbox woke from an older snapshot before this turn. What happened between that snapshot and the wake is gone: file changes, and any turns this conversation had in that time, which the user may still see. Check the current state before you continue." |
| `recreated`         | "Your sandbox was recreated before this turn. The new one started with an empty workspace, and the earlier conversation history is gone." |
| `conversation_lost` | "The earlier conversation history of this session could not be restored and is gone. This is a new conversation."                                                                                                                                                                                                                                   |

**What the agent has not reacted to.** A harness says that it has taken a message before it has written it down, so a turn that is cut off can leave a message that the log has as accepted and the harness's conversation does not have. The `interrupted` notice therefore quotes what the turn took since the agent last said or did something in it, a file by its path: "This is what you were given last, in case it is missing above:" and the messages. What the agent says or does is a text, a reasoning, a tool call, a plan or a question; the result of a tool is not. A quotation that is too large for one event (263 §5.6) is cut, and says how large it was.

When the agent has said and done nothing in the turn, the notice begins with "Your previous turn (started at 14:02 UTC) was interrupted before you had answered, by a daemon crash. The daemon is running again." It then asks the agent to check the current state only when it names something that no longer runs. After a hang it always asks for that and does not say that there was no answer, because a harness goes on without its daemon.

**Continuation.** The continuation is the next `StartTurn` of the session: it takes the `interrupted` notice first, then any user messages queued since. Its `session.turn.started` has origin `system` when it carries only the notice, otherwise `user`; `continues` is set to the interrupted turn in both cases. A user message that arrives first does not start a separate turn: it goes into the continuation (261 §4.5).

### 6.6 A planned exit

A planned restart writes the end before the exit (261 §5.4 rule 2). First the daemon starts no further inbox event and waits for the functions that run, the `open` or `close` of a source among them, at most the longest a run may take (351 §16); an event it had not started stays queued at the gateway. Turns start and messages are taken as usual during this wait. Then come the steps of 263 §5.4, "Planned exit":

1. The daemon enters the exiting phase. It starts no turn and takes no queued message.
2. For each session with an open main-thread turn, it sends one `Append`: `session.turn.ended (interrupted, daemon_restart)`, actor `system`, summary null, and the continuation notice when due; or, when a stop was accepted for the turn, `session.turn.ended (stopped)` without a notice (section 6.7). From then on nothing more from that session's adapter is forwarded.
3. It waits until every stored frame is acknowledged and every report of a version (section 6.4) is answered, for at most 30 s. It then closes every adapter and exits with the planned-restart code. When the wait runs out, it exits as a crash, and the next daemon ends a turn whose end the gateway does not have as `interrupted (daemon_crash)`.

A self-update is not a planned exit of this kind (section 6.10).

### 6.7 A turn that was cut off

After a crash of the daemon, a reboot of the sandbox or a wake from an older snapshot, `Welcome` shows a main-thread turn open that no harness runs. The daemon ends each such turn before it starts another: 263 §5.4, "A turn that was cut off", says with which reason and cause. It does so as at a planned exit (section 6.6): with one `Append` that holds the end and, when due, the continuation notice.

- **A stop goes first.** When a stop was accepted for the turn (`MainTurn.stop`), or one that names no target waits in the queue, the turn ends `stopped`, with the stop's actor and the stop as its cause, and is not continued.
- **A cold boot only the daemon can see.** After a reboot the daemon starts with `REBOOT`, and `Welcome.reboot` names the `agent.sandbox.rebooted` event the runtime recorded for this boot. When it is unset, nothing recorded the boot: for example, the provider resumed the sandbox from its disk. The daemon then writes `agent.sandbox.rebooted (cold_boot)` itself, in an `Append`, and that event is the cause.
- **A harness from an older snapshot** still runs what it ran then, and the log has gone on without it. The daemon that woke with it closes it and writes nothing for its turn.
- **The daemon does not ask a harness** how a turn that was cut off ended.
- **The continuation** opens the harness on the session's conversation, as every turn does that finds none open (section 6.4). Its notice says what the agent has to know of the turn (section 6.5).
- Child threads and tasks that a crash or a reboot killed get no end event (261 §5.4 rule 4).

### 6.8 The config apply flow

Only this flow gives a harness settings (261 §6.1 principle 8). It runs for one session with an open harness:

- when the session goes over to another live version, with the cause of its `AgentLive`: at once, or at the end of its trial (section 6.4);
- after a `SessionChanged` with a `config_cause`, for that session, with this cause;
- before every turn and compaction, and when the last thing has ended that a setting waited for, with no cause.

A session without an open harness gets the settings with the harness that its next turn opens. A held message does not start its turn while an apply of its session runs (261 §7.3), and an apply waits for the end of a start (section 6.4). Applies of one session run one at a time; a change that arrives during an apply runs one more apply afterwards, with the latest config.

**Waiting for a version.** The daemon starts no turn, and opens no harness, before it runs a version of the agent's directory, nor while a newer one that `AgentLive` named is on its way. So a message sent after a commit went live meets that commit. A new version of the template holds the turns in the same way, so the tag that its notice names is in the working copy when the turn begins (351 §10). A version the daemon cannot use, such as one whose packs do not arrive, leaves the one before it running, and the daemon tries again. When there is none before it, the held messages stay queued, and each session that has one raises this error once: "The turn did not start. The input remains queued. Paddock cannot use the agent's live version: " and the reason.

**Steps** (261 §7.3):

1. **Desired.** Merge the config of the live version (from `AgentLive`), or of the one that section 6.4 names for a trial, with the session's own (from `SessionState.config`) by the rule of 261 §7.1. `AgentLive` carries skills without their files; the daemon takes those from the version's export (351 §14.2). `askUserTimeout` is left out: the gateway reads it, and no harness has it (261 §7.3).
2. **Give.** The harness gets all settings as one value, the values of the secrets in the MCP servers among them (section 6.11): with `Set` when one runs, with `Open` when one starts. The adapter changes what differs from what the harness has, leaves alone what the harness has from elsewhere, and confirms the result (section 3.5). Before a turn the harness has 30 s for this. An apply has no limit, because what it installs takes its time.
3. **A new process.** Some settings wait for one (section 3.4). When nothing runs in the harness, which `Idle` confirms, the daemon closes it and opens the next one with the settings at once, and the log is told once, of the result. While something runs, the log is told that the harness was given the settings, and the next process starts when the last of it has ended, without waiting for a message. A `Set` that fails, such as one that the harness does not answer, asks for a new process in the same way, and the log is told once a harness has the settings.
4. **Record.** Send `session.config.applied` with the commit of the version the session now runs, the desired Config whole, in `had` what the harness had where that was something else, and in `refused` why the harness did not take a setting (261 §7.4). `had` is what the adapter says; for a harness that starts, it is what the log's last such event says that the session had. A setting that is only taken away, such as the effort of a Codex session, or an applied model or permission mode that is no longer requested once the adapter confirms its removal, is in `had` and not in `config`. What was refused does not fold into `last_applied` (263 §5.4). `refused` can name a setting that the config does not have: an entry that the harness would not give up, or whose list could not be read. It names everything that still stands refused.

The event is written when a harness opens for a session that had none open, unless the one before it ended because the session was idle (section 6.4), and for every change of the config, also for a version that changes nothing for the session, with an empty `had`. Otherwise it is written only when there is news: something that the harness had otherwise, or a refusal that the log does not have, or that is gone.

A refused setting is not recorded as in effect. The next apply gives it to the harness again (261 A.3 bug 6), and so does the next process start, with a refused model too (A.3 bug 7).

**Before a turn.** Each `StartTurn` and `Compact` comes after the same steps, because the agent or a command can have changed a setting since the last turn, such as the permission mode or the rules: `Set` puts back what is not in force. Then the daemon looks at the session again. When the harness has ended meanwhile, or the config, the live version or the first held message is another one, it begins anew. Otherwise what the harness has just refused can keep the turn from starting (section 6.4). The facts that the daemon has from before never stand in for these steps.

**What the files can hold.** A process that starts takes out of the harness's files what only the config before had put there. So the daemon keeps, for the next `Open`, what the files can hold of ours: the settings that the last process started with, and on them the lists, the `env` and the `rules` that it was given since, without what it refused. The first harness that a daemon opens for a session goes by `last_applied`.

**New instructions.** A running harness has read its memory file (section 6.11) already. When the prompt or the instructions of the agent changed, the daemon starts the session's harness again on its conversation before the next turn, once no child thread or task of the session runs (an idle child thread does not count): every harness reads the file when it starts, also on a conversation it resumes. The same goes for an `env` that changes whether the harness puts the memory index in front of the model itself (`LoadsMemory`), which decides whether the memory file holds it. A version restarts only the sessions that need it for what it changed: a commit that touches one skill restarts none for the others' sake (351 §14.2).

**Setup.** The `environment.setup` script of the live version prepares a new sandbox. The daemon runs it once in each sandbox, with the first version it uses there: as `user`, in the workspace, with the agent's variables and secrets, for at most 15 minutes, and through `/bin/sh` when the file is not executable. It holds every `StartTurn` until the script has ended, then writes `agent.setup.completed` or `agent.setup.failed`, whose message ends with the last lines the script printed, without the secrets in them. A failure does not keep the agent from working. A commit that changes the script does not run it: the next sandbox does (351 §3.4). The result is in the daemon's own directory, `/var/lib/paddock/agent/setup.json`, so the script is not run again after a restart. One that was interrupted, because the daemon or the sandbox ended while it ran, runs again, three times at most.

### 6.9 Work, quiet and the hold

The gateway decides when the agent sleeps (263 §6.3). It reads queued messages, open turns, running child threads and tasks, and waiting or running inbox events from its own records, and asks the daemon, with a `Work` request, for what only the sandbox knows: what holds it.

```go
// work computes the reply to a Work request.
//
// hold is true while the sandbox service reports a hold (a file operation, a
// running exec or a live PTY), while a commit is on its way, while a version is
// on trial and while the setup script runs. holds names each hold, in this
// order: exec while an exec runs, pty while a client is attached to a PTY,
// activity during the hold period after the latest file operation or PTY input
// or output, commit while a push of the agent's directory is being decided or
// one that was kept can be sent, and while a version is on trial, setup while
// the setup script runs. It is empty when hold is false.
func (d *Daemon) work() (hold bool, holds []string)
```

The gateway also asks `Work` to serve the holds as a fact on the agent resource (261 §10.2).

The reply comes behind everything that the adapters have reported by then: each report is in a frame sent before it, and the gateway has appended it when it reads the reply (263 §6.3).

**What runs beside the main thread.** The adapter reports the end of everything whose start it reported. Because a harness can fail to say that something has ended, the daemon asks it every 10 seconds what runs in it (`Work`), for as long as anything runs beside the session's main thread, and once more after whatever the harness reports, since it can have begun something that it did not tell of. A child thread or a task that the harness leaves out of two answers in a row is gone: the daemon writes `session.thread.killed` or `session.task.killed` with the reason `not_running`. A single omission changes nothing: listed again, it starts over; and an answer that fails is none. What still runs in a harness when the daemon closes it gets the same end at once. When the harness reports an end of its own afterwards, that is written as well. What the harness says beyond that of its threads and of a running task's output goes to the gateway when it has changed (section 6.12).

**The hold.** Sandbox access reaches the sandbox through the sandbox service, `paddockd sandbox`, which the supervisor runs beside the daemon (263 §6.6). It serves the files API's operations and the three primitives, exec, PTY and file watch (261 §5.6), and writes no events. It tells the daemon, over the daemon's local socket, when a file operation starts, when an exec starts and ends, and when a PTY has a client attached or has input or output. The daemon holds while an exec runs or a client is attached to a PTY, and for the hold period after the latest file operation and the latest PTY input or output (263 §5.8). A file watch tells the daemon nothing: it neither wakes nor holds the sandbox. The sandbox service is its own process so that a PTY survives a daemon restart. Every provider serves sandbox access this way, the local provider included (395 §2).

**The secrets of an exec and a PTY.** They get the variable of every secret and the git credential helper, as every command in the sandbox does (265 §4.2). The sandbox service is not root and cannot read `/etc/paddock/secrets.json`. So the daemon answers every report with these variables, from the file as it is then, and the sandbox service reports an exec and the opening of a PTY before it starts the program. While the daemon is away, as at a restart, its last answer counts. As long as it has never answered, in the first seconds of a sandbox, no program starts: the call fails as `Unavailable` before its response headers, and the runtime makes it again within the file-wait limit (263 §6.6). Ten seconds after the first such call the daemon counts as one that does not run. So that somebody can then look for the reason in the sandbox, programs start without the secrets until the daemon answers, and the first line on stderr, or in the PTY, says that the daemon does not run, that the program has none of the agent's secrets, and that the files in `/var/lib/paddock/log` say why. The ten seconds do not count from the start of the sandbox service, because a fork starts it long before the daemon (509 §6). When the daemon cannot read the file, the call fails with the reason.

**A commit on its way holds too** (351 §3.1): while a push is being decided, and while one that was kept because the gateway could not be reached is due to be sent again. Between two tries it does not hold, so a push that keeps failing does not keep the sandbox awake for ever. One that is still kept when the sandbox sleeps goes out at the next wake.

**A version on trial holds as well** (section 6.4), at most seven minutes: a sleep would cut it off, and it would begin anew at the next wake.

**The setup script holds as well** (section 6.8), for the 15 minutes that it may run at most. A sandbox that starts to load the agent's inbox entries has nothing else to do, and a sleep would cut the script off.

**What the daemon looks at itself** when the gateway tells it to update (section 6.10): no open main-thread turn and no call in flight, no held message, no version of the agent's directory on its way and no report of one, no inbox function running, no hold, and no stored frame that is not acknowledged. What runs inside the harnesses the gateway has just asked it.

### 6.10 Self-update

The gateway names the current daemon release in `Welcome` and in `Refused` (263 §5.5). When its version differs from the running daemon's, the daemon moves to it, and the sandbox service with it; the deployment picks the release, so a rollback there moves both back too:

1. The daemon downloads it at once into its own directory beside the running version, without making it current, and names it in its heartbeats from then on (263 §5.4). A release that a daemon before it has downloaded is there already. The daemon keeps starting turns: messages are delivered and work runs as usual.
2. The gateway says when (263 §6.3), with no maximum wait (261 §5.4 rule 1): it sends `Update` once the agent is quiet, no turn is open, and the agent has had no activity for the update settle (263 §5.8). The settle covers the turn a harness starts by itself a moment after a child thread or task ends, to react to that end (origin `harness`): that end leaves the agent quiet for an instant, and an update then would kill the turn the harness is about to start, which is never continued (261 §4.5). An agent that is due to sleep sleeps, and its daemon updates after a later wake.
3. At `Update` the daemon looks for what the gateway could not know yet (section 6.9). When it finds something it stays, writes what it is to the ops log, and gets another `Update` later. Otherwise it makes the downloaded release current and ends in the same step, so no turn can start and nothing an adapter reports is lost between the check and the exit. What the gateway sent behind `Update` it does not take: a message or an inbox event waits in the log for the next daemon. It keeps the release that it replaces, from which it still runs, and deletes the older ones. It then closes its adapters and exits with the update code. The supervisor starts the new version with `UPDATE` and the previous version, and the gateway writes `agent.daemon.upgraded` at its `Hello`.

A failed download or a failed switch to the new release goes to the ops log. The daemon goes on running and tries again after a wait, which doubles from one try to the next (263 §5.8). Another release it tries at once.

**A daemon that the gateway refuses** (263 §5.5, "Refused") makes the release current as soon as it has it, and exits, whatever runs. No gateway takes what it reports, so all that its harnesses still do would be missing in the log, and nobody could stop them. The next daemon goes on as after a crash: it ends an open main-thread turn, as `interrupted (daemon_update)`, and continues it (section 6.7), and it starts anew the setup script (section 6.8), the inbox functions (263 §5.4, "Hello") and the trial of a version (section 6.4) that were cut off. The child threads and the tasks are over with `agent.daemon.upgraded` (261 §10.5.5).

When no gateway has taken the daemon since it started, the next one gives the reason for which that one was started (section 6.1), so `agent.daemon.upgraded` is written only for an update from a version that a gateway had taken. The supervisor starts it after a pause, as after a crash, because gateways that name different releases, as during a deployment, can send a daemon back and forth.

**The sandbox service.** The supervisor keeps the sandbox service running when the daemon exits, so that its PTYs survive (section 6.9). When the daemon exits for an update, the supervisor sends the sandbox service `SIGHUP`. The sandbox service then ends once no exec and no PTY's process has run for a second, and the supervisor starts it again from the current release. A PTY to which no client is attached does not hold the update, and thus survives it: the sandbox service stays on its release as long as the PTY's process runs. With the restart, the PTYs whose process has exited are forgotten, file watches see a gap and `resync`, and the file operations and calls in flight fail (264 §7.5, §7.6).

### 6.11 Sessions, questions and the tool server

**Opening.** The first `SessionChanged` of a session adds it with its harness, its own config and its system prompt. A harness opens when the session has a turn to run; nothing that is asked of the session opens one. It opens with the session's merged config (section 6.8). The system prompt goes to it through `Options.SystemPrompt`, and the session's harness session id, when it has one, through `Options.Conversation`; the system prompt is never in an event.

**Secrets in `env`.** The daemon sets the variable of every secret of the agent, plain and host-bound, in its own environment from `/etc/paddock/secrets.json` before each harness opens, the setup script runs or a function runs (265 §4.2), and each of them inherits it: the secret's `value` in that file, the real value when the secret is plain or one of its headers is not injected, and else the placeholder (395 §5.3). It also puts that value in place of the secret's placeholder in the MCP server entries before the harness opens, and, for each `basic` header not injected, configures a git credential helper that answers its user name and the value for its host (395 §5.3). The `env` of the adapter's facts has such a variable with that value. What the daemon reports of the facts (263 §5.4) keeps every variable and has null for the value of each variable named after a secret it hides (265 §4.6): every secret named in `/etc/paddock/secrets.json` since the daemon started. That file is the only source of the names: it holds every secret the agent has, whether or not `paddock.yaml` lists its name, so no other file can leave a name out. A secret the agent removed therefore stays hidden while a harness opened before the change still holds it. What `had` of `session.config.applied` says of such a variable is null too.

**MCP servers in events and answers.** Wherever the daemon reports the harness's MCP servers, in `session.harness.changed`, in `had` of `session.config.applied`, and in the live facts, every value of a server's `headers` and `env` is `[redacted]` and each handed-in secret's value in `url`, `args`, `command` and `error` is its placeholder (265 §4.7). The harness and the daemon's own comparisons use the real values.

**The memory file (351 §2.4).** Before each `harnesses.Open`, the daemon writes the session's memory file: the harness's `MemoryFile` in the session's home (`Launch.Home`), which the harness loads as the user's instructions, beside the workspace's: `$CLAUDE_CONFIG_DIR/CLAUDE.md` for Claude Code, `$CODEX_HOME/AGENTS.md` for Codex, `$PI_CODING_AGENT_DIR/AGENTS.md` for Pi and `AGENTS.md` in `Launch.Home` for Native. It holds, in this order:

1. the prompt of 351 §2.4;
2. the content of the live version's `instructions` file, from the version's export;
3. the index, `memory/MEMORY.md`, when it is a regular file that can be read with `user`'s ids and is not empty: under the heading `## ~/.paddock/memory/MEMORY.md`, its first 32,768 bytes, cut back to the last newline when longer, so that no line or UTF-8 character is split. It is left out for a harness that puts the index in front of the model itself (`LoadsMemory`): Claude Code, unless the session's `env` turns that off. Only such a harness is opened with the directory in `Launch.Memory`, so the model gets the index once, from the harness or from this file.

Nothing is written into the workspace. The daemon reads the index at each open, so each harness starts with it as it is then. It writes the file with `user`'s file-system ids (section 6.1); a file it cannot write fails the open as an `Open` error would. The file is paddock's: each open replaces it, so what a harness saves there as its own user-level memory, such as with Claude Code's `/memory`, does not persist.

**One memory for all sessions (351 §2.3).** The daemon creates the memory directory, `~/.paddock/memory`, owned by `user`, when it starts. Claude Code's own memory points there (section 4.2), Codex's own memory is off, and Pi and Native have none. The daemon opens every adapter with the agent's directory in `Launch.WritableDirs`, so permission mode `workspace` lets the harness write the memory and commit changes. On the local runtime, whose daemon has its root in a directory of the agent's (section 6.1), `~` is `<root>/home/user`, not the developer's own home.

**Deleting.** `SessionDeleted` closes the session's adapter at once (`Close`), whatever runs in it, drops the messages held for it, and sends nothing more for it. An open turn stays open in the deleted session's log.

**The tool server.** The daemon serves the agent's tools, `session_send` and `inbox_rerun` (351 §11), over MCP on a local HTTP endpoint, `/mcp/<session>`, one per session, each with a bearer token of its own that the daemon gives the session's harness for the server named `paddock`: Claude Code and Pi get it as the `Authorization` header in their MCP config file, Codex and Native through the process environment variable `PADDOCK_TOOL_TOKEN`, never on the command line. Codex names the variable in `bearer_token_env_var`. The Native adapter passes it and `PADDOCK_MODEL_TOKEN` only to its worker, excluding both from tool environments (265 §4.6). The daemon reports the header's value as `[redacted]` (265 §4.7). The tool server listens on `127.0.0.1:7781`, and in a local sandbox on another free port after every start of the daemon (395 §7.3). An adapter therefore gives its harness the address of this start, also where the harness has the last one in a file. All four harnesses connect to it as an HTTP MCP server and reconnect after a daemon restart; the Claude Code adapter asks for the reconnect with `mcp_reconnect`. There is no `paddockd mcp` process. The tool server also serves the model forwarder, `/models/<session>/`, for every harness (395 §6).

**Questions (261 §8.2).** The daemon writes a question of the harness as `session.question.asked` and keeps it pending. The answers arrive in `SessionState.answers`, of a `SessionChanged` or of a `Welcome` (263 §5.5). For a question it holds, the daemon calls `AnswerQuestion` with the harness's request id and forgets the question; an answer to a question it does not hold, because its turn ended or it was asked by an earlier process, is ignored and writes nothing. When the turn that asked ends, its pending questions are forgotten, with no event.

### 6.12 Live frames

- A piece of a text is added to the text so far. The daemon sends the whole text so far as a `Partial`, at most every 50 ms or once 4 KiB of new text has accumulated (263 §5.8).
- Recording a text as `superseded` or `unfinished` (261 §10.5.7) includes what was not yet sent as a `Partial`, cancels the pending `Partial` and forgets the harness's id of the text. A later piece with that id begins a text with a new `messageId`.
- The progress of a call is added to its output. The daemon sends the most recent 32 KiB as a `Progress`. The call's result ends its output: progress that comes after the result is dropped.
- Live frames are sent only while the link is connected and are dropped otherwise. The next frame repairs any gap, because each carries the whole snapshot (261 §9.6.5).
- A session's live facts (261 §10.3) are a `LiveReport` (263 §5.4). The daemon asks the session's harness for its `Facts` when it has opened, after each later config apply and at each turn's end, hides the secrets in them (section 6.11), and sends the report; after each `Welcome` it does so for every session with an open harness. A fact that could not be read stays as the harness said it last, and when none could be read, the report has none. An answer that comes after the harness was closed is dropped.
- What the harness says of its threads and tasks (`Work`) goes with each of these reports, and on its own when an answer of section 6.9 differs from what was told last, so what the gateway has of a running subagent or a task's output is at most 10 seconds old. It has the id of the session's last event that the daemon had stored when it asked, because a report can overtake events. An error of a workflow agent in it has no secrets (265 §4.8).
- Each context replaces the one before as a whole: an unreported list is null, a reported empty list is empty.
- The agent's harness facts (261 §10.2) are a `HarnessReport` (263 §5.4) per harness. The daemon's harness probe opens each harness with `Options.Probe`, outside any session, in the workspace and in the home `<sessions>/.probe-<harness>`, with the model endpoint built for no session and with the marketplaces, plugins and skills of the live version's config. It keeps in memory what that home can hold of them from the probe before, as for a session (section 6.8). Opening has no limit; then the probe reads the commands and the subagents of the facts within 10 seconds, and closes the harness. It runs at the first `Welcome`, on a new live version with other marketplaces, plugins or skills, when the setup script has run, and when the daemon goes idle after a main turn ran; one probe per harness at a time, with one queued rerun whose result replaces the running one's. A failed probe sends nothing and logs a warning. After each `Welcome` the daemon sends each harness's last report again. The probe is not work: `idleNow` and `Work` do not see it.

### 6.13 The agent's directory

351 §4 to §9 and §14 say what the daemon does with `~/.paddock`: the working copy and its hooks, the accepted versions and their exports, a push, the inbox functions and `status/`. Three rules tie it to the daemon's state (section 6.2):

- **A version reaches the daemon in one way, whoever committed it:** `AgentLive` names it. The daemon fetches the packs it lacks (`GetPacks`), exports the version, hands it to the functions, updates the working copy, and then starts the config apply of the sessions (section 6.8). It never runs a commit of its own before that. When git cannot read all that the version needs from the daemon's own repository, as on a disk that lost its power, the daemon removes the packs there and fetches every one again.
- **Nothing that blocks runs under the lock:** a push, git, `npm ci`, loading a function, its runs and the calls to the gateway run without it, and each hands its result over in a step.
- **`status/agent.json` and `status/sessions/` are a copy of the daemon's state.** After a step, at most once a second, the daemon builds their contents and writes the files that differ. The heartbeat is a step too, so the names and the hosts of the secrets, which no step reports, follow within 15 seconds. The functions write `status/inbox/` themselves.

When a session stops after a turn that ended normally, the daemon looks at the working copy for what is not live (351 §8), once for all sessions that stopped and not while a push is being decided. It compares with the newest version that the gateway has called live, in `AgentLive` or in its answer to a push, which may be newer than the one the daemon uses. An update waits until it has looked.

---

## 7. Testing

- **Framework.** The conformance suite (section 5) applies to all four adapters. Claude Code, Codex and Pi can run without Paddock Harness or its adapter. Exercise them against fakeharness and the pinned real CLIs (`AGENTSDK_E2E=1`).
- **Paddock Harness.** Exercise Core entirely in memory with a simulated model, tools and store. Separately, open the standalone host against a local Responses fixture with no framework or caller-written drivers. Exercise file and Bash tools, HTTP and stdio MCP, `AGENTS.md`, local skills, subagents, compaction and resume after restart.
- **Native adapter.** Exercise the real worker and its public protocol. Check the running user, credential and header injection, redaction, permission withdrawal, the settings that a turn needs, acknowledgment ordering, message and event mapping, stops, turns that the harness begins, usage attribution and hosted resume.
- **Adapter core.** Unit tests of each piece: the main thread's turn through every transition, including a stop in each state and a process death in each state; call correlation; questions; the settings that a harness never takes, their comparison with its facts, and the edits of its files; classification.
- **Daemon.** A scriptable fake adapter stands in for the harnesses. A fake gateway speaks the link protocol, checks every frame against the gateway's checks (263 §5.6) and replays `Welcome` on reconnect. Table tests drive the per-session state through every event: messages during each turn state, a stop in each state, a refused `Deliver`, a notice due for each reason and at most once per cause, a planned exit with and without acknowledgements, a turn that was cut off for each reason, with and without a continuation due, a stop before, while and after the daemon is away, a cold boot only the daemon sees, a harness that does not take a stop beside another session, a result that no frame can hold, a config apply with failures and with entries from elsewhere, a version that does not start, with a last good one that does, that fails as well, and with none, an `Update` while something runs that the gateway does not know of yet, deleting a session mid-turn.
- **Clocks.** Every timer (stop grace, ack wait, throttles, hold) reads an injected clock. No test depends on wall-clock tolerances.
- **Real CLIs.** The daemon runs with the pinned CLIs too (`*_realcli_test.go`, `PADDOCK_HARNESS_E2E=1`): the system prompt at start and resume, the permission modes, a live model change, the end of an idle process.

---

## Appendix A. Where each core-model item is handled

What 261 §12 and 261 Appendix A leave to this document.

| Item                                                                    | Handled in                                     |
| ----------------------------------------------------------------------- | ---------------------------------------------- |
| How each adapter delivers a message into a running turn                 | Sections 4.2 to 4.5 (`Deliver`), 6.4           |
| The "to wire" and "partial" items and the bugs of 261 Appendix A        | Section 4                                      |
| `StopThread` through `stop_task` and `turn/interrupt`                   | Sections 4.2, 4.3                              |
| Mapping the fork and rewind cut point to each harness                   | Section 4.1 (message ids)                      |
| The context of the facts, and `Work`                                    | Sections 4.2 to 4.5; 263 §5.4 and §5.5         |
| Config changes the agent makes inside a session                         | Sections 4.1, 6.8                              |
| How the daemon ends the harness process when the harness ignores a stop | Section 3.3                                    |
| How each config change is confirmed to have taken effect                | Section 3.5                                    |
| A.4: the `auto` mode and the renamed permission constants               | `types`; sections 4.2, 4.3                     |
| A.5: when each change takes effect                                      | Sections 3.4, 4.2 to 4.5                       |
| Questions per harness and `AnswerQuestion`                              | Sections 4.1 to 4.5, 6.11                      |
| `assistant.plan` from each harness's plan tools                         | Sections 4.1 to 4.3                            |
| The commands of the facts                                               | Sections 4.2 to 4.5                            |
| `Compact` and the compact turn per harness                              | Sections 3.2, 4.2 to 4.5, 6.4                  |
| `paddockd sandbox`, the sandbox service                                 | Sections 6.1, 6.9                              |
