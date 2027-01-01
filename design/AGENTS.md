# design/ — Design Documents

`design/spec/` holds paddock's designs: the contracts and architecture the code implements. They are the only source of design truth; when code and a spec disagree, one of them is wrong and the change that fixes it updates both. Repository-wide rules stay in [the root instructions](../AGENTS.md).

## Where to Look

| Need | Start here |
| --- | --- |
| The data model: agents, sessions, the event log and its facts | [spec/261-core-model.md](spec/261-core-model.md) |
| The harness adapters and the Paddock Daemon | [spec/262-adapters-and-daemon.md](spec/262-adapters-and-daemon.md) |
| The three services, their internal protocol, and the sandbox lifecycle | [spec/263-server-and-protocol.md](spec/263-server-and-protocol.md) |
| The public HTTP API, the SDKs and the CLI | [spec/264-api-and-sdk.md](spec/264-api-and-sdk.md) |
| Credentials, tokens and isolation | [spec/265-security.md](spec/265-security.md) |
| An agent's own directory: commits, webhooks and schedules, templates | [spec/351-agent-directory.md](spec/351-agent-directory.md) |
| The React layer and the conversation UI | [spec/365-react.md](spec/365-react.md) |
| Projects and the auth plugin | [spec/371-projects-and-auth-plugin.md](spec/371-projects-and-auth-plugin.md) |
| Sandbox providers | [spec/395-sandbox.md](spec/395-sandbox.md) |
| The deployment configuration file, deployment providers and the model endpoint | [spec/675-deployment-config.md](spec/675-deployment-config.md) |
| Any harness on any vendor's models: passthrough, translation and its guarantees | [spec/811-cross-protocol-models.md](spec/811-cross-protocol-models.md) |

Read 261 first; every other spec builds on its model. A spec names another by its number and section, such as "264 section 3.8" or "264 §3.8", never with a `#`, which GitHub links to an issue.

## Writing Rules

- English only, in Markdown, one file per spec under `spec/`, named `NNN-slug.md`. The number is only the spec's name: it stands for no issue or pull request, never changes, and no two specs share one. A new spec takes the next number after the highest one in use.
- Write the final state: current behavior and durable rationale. No dates, revision history, decision logs, review narration, or status the code can answer.
- When a decision changes, rewrite every affected part of every affected spec in the same change, in place. A reader must not be able to tell a section was reworked, and nothing says what a design replaces or used to be.
- Give each fact one home. Link to the owning spec, by section, instead of copying its rules.
- Separate the contract from the implementation: write the inputs a caller is rejected for and the guarantees it may rely on; tuning values are implementation defaults.
- Name no internal codebase or product other than paddock's own; external products and standards may be cited.
