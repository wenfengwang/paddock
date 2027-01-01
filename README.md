# paddock

**Paddock Framework** runs always-on agents in their own sandboxes. Choose Claude Code, Codex, Pi, or [Paddock Harness](docs/harnesses/native.mdx) (**Experimental**) per session. Control agents from a Go or JavaScript backend and follow their work with the browser client SDK.

**[Paddock Harness](harness/)** also runs on its own. In Go, call `harness.Open` with a model, access to a Responses service, a working directory, and explicit `bypass` permission. It provides file and shell tools, MCP, skills, subagents, and local session recovery. No Paddock server, daemon, or custom drivers are required.

## What the framework provides

| | |
|---|---|
| **Endless sessions** | Send messages at any time to steer a running turn or queue work for the next one. Sessions sleep when idle, wake on the next message, recover from crashes without losing input, and carry turns that run for hours |
| **Agents that change themselves** | An agent is a directory of files under git: its instructions, skills, model and functions. The agent and your code change it with commits. A change that does not start is taken back, and one switch turns the agent's own changes off |
| **Webhooks and schedules** | A small function in that directory turns a request from outside, or a moment in time, into a message for the right session |
| **Server SDKs** | Go and JavaScript, to create agents and sessions and drive them from your backend |
| **Client SDK** | A browser SDK with React bindings: give it a session ID and token, get the session's live messages in your own UI |
| **CLI** | `curl -fsSL https://paddockai.dev/install \| sh`, then `paddock server start` to run the server locally: create templates and agents, send to sessions, and stream their events from your terminal |
| **Harnesses** | Unmodified Claude Code, Codex, and Pi at pinned versions, plus [Paddock Harness](docs/harnesses/native.mdx) (`native`, **Experimental**). The daemon runs each session in its own process; `native` needs no separate installation |
| **Typed history** | The same typed messages live, after reconnecting, and in history |

## Packages

| Language | Package |
|---|---|
| Go | `go.paddockai.dev/paddock` (server SDK), `go.paddockai.dev/agentsdk` (harness adapters), `go.paddockai.dev/harness` (Paddock Harness) |
| JavaScript | `@paddockai/server`, `@paddockai/client`, `@paddockai/primitives`, `@paddockai/react`, `@paddockai/react-dom` |

## Layout

| Path | Owns |
|---|---|
| [harness/](harness/) | Paddock Harness: the standalone Go host, its public process protocol, and the execution engine in [core/](harness/core/) |
| [agentsdk/](agentsdk/) | The framework's harness adapters, including the [Native adapter](agentsdk/README.md) for Paddock Harness |
| [sdk/](sdk/) | The server and client SDKs |
| [cmd/](cmd/), [internal/](internal/) | The services, the daemon, and the `paddock` CLI |
| [deploy/](deploy/) | The container images and the sandbox image |
| [api/](api/) | The wire contracts |
| [docs/](docs/) | The documentation at docs.paddockai.dev |
| [design/spec/](design/spec/) | The design specs |
| [examples/](examples/) | The quickstart and example agents |

See [AGENTS.md](AGENTS.md) for the repository's rules.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Outside contributions need a signed [CLA](CLA.md); report vulnerabilities as described in [SECURITY.md](SECURITY.md).

## License

Paddock is licensed in two parts ([LICENSE](LICENSE)):

- [Paddock Harness](harness/), the [SDKs](sdk/), the [adapters](agentsdk/), and the [examples](examples/) are licensed under the [Apache License 2.0](LICENSE.Apache-2.0).
- Everything else, including the server, the daemon `paddockd`, and the `paddock` CLI, is licensed under the [GNU AGPL v3](LICENSE.AGPL-3.0).

The Paddock name and logo are covered by the [trademark policy](TRADEMARK.md).
