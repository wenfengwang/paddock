# Paddock Harness (Experimental)

Paddock Harness runs long-lived agents. It manages model context, runs tools and subagents, and saves the conversation so work can continue after a restart. Embed it in Go using a Responses-compatible model service. The module uses only the Go standard library and provides its own model driver, tools and storage.

## Run one turn

Set `MODEL` to the model ID and `BASE_URL` to the service root. The driver appends `/v1/responses`. Set `MODEL_TOKEN` if the service requires a bearer token.

**Use a trusted workspace and an appropriately isolated process.** `bypass` explicitly permits tools, including Bash and configured MCP servers, to run without confirmation. `Dir` sets the working directory, not a security boundary. `Open` rejects a missing or unsupported permission mode before starting any tools or MCP servers.

```go
package main

import (
    "context"
    "fmt"
    "os"

    "go.paddockai.dev/harness"
    "go.paddockai.dev/harness/core"
)

func main() {
    s, err := harness.Open(context.Background(), harness.Config{
        Model: os.Getenv("MODEL"), BaseURL: os.Getenv("BASE_URL"),
        Token: os.Getenv("MODEL_TOKEN"), ResumeID: os.Getenv("RESUME_ID"),
        Dir: ".", PermissionMode: "bypass",
    })
    if err != nil { panic(err) }
    defer s.Close()

    _, err = s.Start("", []core.Message{{Text: "Describe this directory."}})
    if err != nil { panic(err) }
    for e := range s.Events() {
        if e.ThreadID != core.MainThreadID { continue }
        switch v := e.Data.(type) {
        case core.TurnStarted:
            fmt.Fprintln(os.Stderr, "Conversation ID:", v.ConversationID)
        case core.ModelOutput:
            for _, item := range v.Output {
                if item.Role == "assistant" && !item.Reasoning { fmt.Print(item.Text) }
            }
        case core.QuestionAsked:
            if err := s.Answer(e.TurnID, v.CallID, nil); err != nil { panic(err) }
        case core.TurnEnded:
            if v.Err != nil { panic(v.Err) }
            return
        }
    }
}
```

Leave `RESUME_ID` unset for the first run. To continue after restarting, set it to the printed conversation ID and send a new message in `Start`.

`Start` reports acceptance. Keep the context alive and consume `Events` until the main turn ends. The example declines questions and closes after one turn. The host exposes all [`core.Session`](core/service.go) methods. Long-running callers can deliver messages, answer questions and stop work. `Close` stops work and disconnects MCP servers.

The session chooses the ID of each turn. When background work finishes while the main thread is idle, it starts a turn by itself for the results, whose `core.TurnStarted` lists them in `Triggers`. Pass `Start` and `Compact` the ID of the last main turn that you know, or `""` before the first one. They return the new ID, or an error matching `core.ErrRefused` if another turn has started since.

## Configure a session

- **Resume.** Save the `ConversationID` from `core.TurnStarted` on the main thread or from `s.Snapshot()`. After closing the session, pass it as `ResumeID` with the same `Home` to `Open`. The local store defaults to `~/.paddock-harness`. A conversation that is missing, or whose file is no JSON or holds another one, returns an error matching `core.ErrConversationLost` rather than starting over. `harness.ConversationFile` names the file that holds a conversation. Every save replaces that file as a whole, so a hard link to it keeps the conversation as it stood.
- **Instructions and skills.** `Instructions` sets the initial prompt. The host includes `AGENTS.md` from `Home` and then `Dir` if present; `s.Files()` lists their paths. Each entry in `SkillDirs` names one directory containing `SKILL.md`, not a directory to search for skills. Relative entries resolve under `Dir`. Its base name is the skill name, and regular files are available by relative path through `Skill`. `Skills` also accepts in-memory `core.Skill` values. No other skills are discovered.
- **Models.** `Models` supplies optional limits and supported effort levels. `s.Set` selects the model and effort of the next main turn; one that runs keeps its own. A nonempty effort must be listed for that model.
- **Failed requests.** After a rate limit, a service that is unavailable or a connection that is cut off, the host sends the request again up to five times. `core.ModelRetrying` reports each failure and voids the deltas of its step.
- **Tools.** `Servers` takes HTTP or stdio `mcp.Server` entries. `Open` rejects duplicate server names or duplicate skill names before discovery. `s.Servers()` reports discovery results. A call of a file, search or MCP tool ends after ten minutes.
- **Environment.** Bash and stdio servers get only `PATH`, `HOME`, `USER`, `LANG`, `LC_ALL` and `TMPDIR` from the process by default. `Env` replaces this list, including when explicitly empty. `Home` does not override the tools' `HOME`. Keep credentials out of the tool environment.

For a separate process, use [`Serve` and the public protocol](PROTOCOL.md). To replace the built-in drivers, use [`core`](core/) directly.
