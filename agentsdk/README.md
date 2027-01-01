# agentsdk

The module `go.paddockai.dev/agentsdk` is Paddock Framework's harness adapter layer. It runs Claude Code, Codex, Pi, and Paddock Harness (`native`) as child processes and gives them one contract: turns started, steered, and stopped; the messages, threads, tasks, and questions each harness produces, as typed events; and the harness's own config (model, permission mode, MCP servers, plugins, skills, env) read and changed in place. The contract is [design/spec/261-core-model.md](../design/spec/261-core-model.md) section 6; how each adapter meets it is [design/spec/262-adapters-and-daemon.md](../design/spec/262-adapters-and-daemon.md) sections 2 to 4.

The daemon runs one adapter per session in the agent's sandbox. The Native adapter (`internal/nativeadapter`) starts a `paddockd native` worker as the session user. It configures model access, credentials, and permissions, handles platform-specific redaction, and maps the worker's reports to adapter events. It uses the public process protocol of [Paddock Harness](../harness/), not its execution engine or private transcript.

To run Paddock Harness on its own, use [`go.paddockai.dev/harness`](../harness/) directly. Its host provides the model driver, tools, and storage. To control sessions on a Paddock server, use a server SDK such as [`go.paddockai.dev/paddock`](../sdk/go/paddock/).

## Packages

| Package | Holds |
|---|---|
| `types` | What the adapter contract says beside the log's own types: kinds, states, errors, and capabilities |
| `proto/paddock/core/v1` | The Go types of `paddock.core.v1`, Paddock's events, messages, config, and live facts, generated from its proto contract |
| `adapter` | The `Adapter` interface: one process of a harness, the settings and messages that it takes, and the events that it reports |
| `harnesses` | `Open`, which starts a harness (`claude-code`, `codex`, `pi`, `native`) for one session, and each harness's capabilities |

`types` and `proto` are the packages other modules import; `adapter` and `harnesses` are the daemon's. The adapters themselves are internal.

## Opening an adapter

This example shows the daemon side of one Claude Code turn with no settings to override. The process inherits the launcher's environment.

```go
package daemon

import (
	"context"
	"errors"

	"go.paddockai.dev/agentsdk/adapter"
	"go.paddockai.dev/agentsdk/harnesses"
	corev1 "go.paddockai.dev/agentsdk/proto/paddock/core/v1"
	"go.paddockai.dev/agentsdk/types"
)

func run(ctx context.Context) error {
	ended := make(chan error, 2)
	a, _, err := harnesses.Open(ctx, harnesses.ClaudeCode, harnesses.Launch{
		WorkDir: "/workspace",
		Home:    "/sessions/ses_1/home",
	}, adapter.Options{Report: func(ev adapter.Event) {
		if ev.ThreadID != types.MainThreadID {
			return
		}
		switch data := ev.Data.(type) {
		case *corev1.MessageAcceptedData:
			if ev.Err != nil {
				ended <- ev.Err
			}
		case *corev1.SessionTurnEndedData:
			if data.Error != nil {
				ended <- errors.New(data.Error.Message)
			} else {
				ended <- nil
			}
		}
	}}, &corev1.Config{}, &corev1.Config{})
	if err != nil {
		return err
	}
	defer a.Close()
	text := &corev1.Message_Text{Text: &corev1.TextContent{Text: "Run the tests"}}
	msg := &corev1.Message{Id: "msg_1", Kind: string(types.KindUserText), Content: text}
	if err := a.StartTurn([]adapter.Message{{Message: msg}}); err != nil {
		return err
	}
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
```

An `Adapter` is one process of the harness, opened with all its settings. `Open` also says which of them the harness refuses, and runs without those. `Options.Conversation` goes on with an earlier conversation. `StartTurn`, `Compact`, and `Deliver` only write: each message has its answer in an event, `message.accepted` or the reason in `Err`. `Set` gives the harness other settings; when it says that something waits for a new process, close the adapter and open it again once nothing runs that this would end. `Report` may be called while the adapter holds its lock, so it must not call the adapter.

## Harness versions

Claude Code, Codex, and Pi are supported at the versions pinned in [harness-versions.json](../harness-versions.json). Their CLIs must be on the `PATH` of the process that opens the adapter. The daemon includes the Native worker, so there is no extra CLI to install.

The Go release publishes `go.paddockai.dev/agentsdk` and `go.paddockai.dev/harness` at the same version. The published `agentsdk` module requires that version of `harness`, not the local checkout. Neither module depends on the server module.

## Development

It is its own module: run `go mod tidy`, `go vet ./...`, and `go test ./...` here. The tests against the real harnesses run with `AGENTSDK_E2E=1` and the credential files `claude.env`, `codex.env` and `pi.env` in the repository's git-ignored `.harness-local/`, and with nothing of a harness or a vendor from the environment they are started in. An Anthropic key for another address than `api.anthropic.com` has it beside it, as `ANTHROPIC_BASE_URL`. Behavior changes go through [design/spec/](../design/spec/) first.

## License

Apache License 2.0; see [LICENSE](LICENSE).
