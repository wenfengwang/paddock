# Paddock Harness process protocol

`harness.Serve(ctx, in, out, configure)` runs one conversation over a pair of streams. The controller writes commands to `in` and continuously reads frames from `out`. No other service or particular executable is required. In Go, use `encoding/json` with `harness.Command` and `harness.Frame`. `Frame.Event` is a `*core.Event`; its `Data` is a concrete value, not a pointer or a map.

Use a private connection to a trusted controller. `open` can select a model endpoint, working directory and tools, including executable commands. A program embedding the host can check or override these settings before use:

```go
func run(ctx context.Context, token string) error {
    return harness.Serve(ctx, os.Stdin, os.Stdout, func(cfg *harness.Config) error {
        if cfg.BaseURL != "https://model.example.org" {
            return errors.New("unexpected model endpoint")
        }
        cfg.Token = token
        return nil
    })
}
```

`configure` is optional. It runs only on `open`, before calling `Open`. The model token, each MCP server's token, the host tool environment and the redaction function are process-local: command JSON neither supplies nor exports them. Inject them in `configure`, not in command text, headers or arguments. `Serve` does not read or change global credentials. Treat both streams as sensitive: prompts, images, tool arguments and results can contain private data.

## Framing and lifetime

Each line is one UTF-8 JSON object followed by LF. Send a nonempty string `id` unique among outstanding requests and an `op`. Every reply copies `id`. Unsolicited events have no `id`. One frame can be both an event and a reply, as described below. Fields use lower camel case. Omitted flags are false, omitted strings are empty and absent or null lists have no entries. Times are RFC 3339 strings with optional fractional seconds; `duration` is an integer number of nanoseconds. Binary data is base64.

Keep the input open while work is running. EOF cancels the session, including in-flight requests and background work; it does **not** wait for a final turn result. Close the input after reading the last desired frame. Canceling `ctx` also shuts down the session. The caller owns the streams and must unblock any outstanding I/O when shutting down. Invalid JSON, missing command IDs and stream errors terminate the protocol. Command failures are replies, not transport errors.

## Opening and resuming

Start with `open` and a `config` object. An example command and reply:

```jsonl
{"id":"1","op":"open","config":{"model":"my-model","baseUrl":"https://model.example.org","dir":"/work","permissionMode":"bypass"}}
{"id":"1","snapshot":{"conversationId":"","model":"my-model","effort":"","context":{"windowTokens":0,"thresholdTokens":null,"usedTokens":null,"compacting":false},"threads":[],"tasks":null}}
```

- `model`, `baseUrl`, `dir` and explicit `permissionMode: "bypass"` are required. The model service must support streaming Responses at `/v1/responses` under `baseUrl`.
- `home` selects the session storage directory (default: `.paddock-harness` under the user's home). Set `resumeId` to a previously returned `conversationId` to resume from the same storage. A named conversation never silently opens as a new one.
- `instructions`, `effort`, `headers` (string map) and `models` are optional. `models` maps model IDs to `contextWindow`, `maxInputTokens`, `maxOutputTokens` and an `efforts` list. Supply the supported efforts before selecting one.
- `servers` is a list of MCP servers, each with a `name` and `kind`: `http` takes `url` and optional `headers`; `stdio` takes `command` and optional `args` and `env` (a string map for that server). `skills` supplies `name`, `description` and `files` (relative path to base64 content). `skillDirs` lists directories containing `SKILL.md`.

`open` returns an idle session's `snapshot`, loaded instruction file paths in `files`, and MCP `servers` with `name`, `kind`, `state` (`loaded` or `failed`) and optional `tools` or `error`. A snapshot contains the conversation ID, the model, effort and `context` of the main turn that runs or else of the next one, child `threads` and background `tasks`. Context includes the input window, automatic compaction threshold, most recent measured usage and whether compaction is running. Unknown measurements are null.

## Controlling a live session

| `op` | Command fields besides `id` and `op` | Success reply |
| --- | --- | --- |
| `set` | Optional `model`, `effort` | Both apply from the next main turn on. Without `effort` it is unset; without `model` no main turn starts. |
| `start` | `turnId`, nonempty `messages` | Main `turnStarted` |
| `compact` | `turnId` | Main `turnStarted` for an explicit summary |
| `deliver` | Active `turnId`, exactly one entry in `messages` | Input recorded for the running main turn |
| `answer` | Active `turnId`, `requestId`, `answers` | Answer accepted |
| `stop` | Active `turnId` | Cancellation requested for the main turn and its foreground work |
| `stop_task` | `taskId` | Stop the named background command if running |
| `stop_thread` | `threadId` | Stop the named child if running |
| `snapshot` | None | Current `snapshot`, including output tails of running tasks |

A successful control reply with no result fields is just `{"id":"..."}`. The host chooses the ID of each turn. On `start` and `compact`, `turnId` is that of the last main turn whose `turnStarted` you have read; omit it before the first one. If the host has started another turn since, for background results, it refuses the command; the event of that turn can arrive before or after the refusal.

A message has `text`, optional `id` (identifies a pending input across retries), `role` (`user` by default, or `developer`) and `images` (each with `mediaType` and base64 `data`). `answer.requestId` is the `callId` of `questionAsked`. Its `answers` map is keyed by question ID; each answer can contain `optionIds` and `text`.

```jsonl
{"id":"2","op":"start","messages":[{"id":"m1","text":"Look at this directory."}]}
{"id":"2","event":{"threadId":"main","turnId":"t1","type":"turnStarted","data":{"conversationId":"conversation-1","context":{"windowTokens":0,"thresholdTokens":null,"usedTokens":null,"compacting":false},"triggers":null,"via":"","child":null}}}
{"event":{"threadId":"main","turnId":"t1","type":"modelDelta","data":{"step":1,"index":0,"text":"I found","reasoning":false}}}
```

For **every** accepted `start` or `compact`, the single reply is the `turnStarted` event of its main turn with the request `id`. It precedes output for that turn. There is no extra acknowledgment or duplicate start event. The first accepted input creates the conversation: save `event.data.conversationId` from that very frame. A `compact` before any input can be accepted with an empty conversation ID and then fail because there is nothing to summarize. Acceptance does not mean completion. A rejected command creates no turn.

Events already queued for other work can arrive before a reply. Neither child starts nor other events acknowledge a command. Read until the matching `id` and process intervening events in order.

## Events

`event` carries `threadId` (`main` or a child ID), `turnId` when in a turn, a `type` discriminator and a `data` object. The following are the native execution facts, corresponding to the value types in [core/events.go](core/events.go).

| `type` | `data` |
| --- | --- |
| `turnStarted` | `conversationId`, `context`, `triggers` (each `kind`, `id`, `outcome`) on a turn for background results; child runs include `child` and the continuing call ID `via` when applicable |
| `turnEnded` | `outcome` (`completed`, `failed`, `stopped`), optional `err`, `context`, `usage`, `stopReason`, `roundTrips`, `duration`, `pending`; child runs include `child` |
| `modelDelta` | Live fragment: `step`, `index`, `text`, `reasoning` |
| `modelRetrying` | A request failed for the moment: its `step`, the `attempt` from 1 and the `err` with `kind`, `message` and `httpStatus`, null if unknown. The fragments of that step are void. The request is sent again as a new step, up to five times. |
| `modelOutput` | Committed `step`, `output` items and `stopReason` if reported. Items include `index`, `role`, `text`, `reasoning`, `phase` and any tool `call` (`id`, `name`, JSON `arguments`). Private model replay data is never sent. |
| `toolFinished` | `name`, `callId`, `output`, `isError` |
| `questionAsked` | `callId`, `questions` with `id`, `prompt`, optional `header`, `options` (`id`, `label`, optional `description`), `multiSelect`, `freeText` |
| `compactionStarted` | `context` during the attempt |
| `compacted` | `manual`, new `context`, `tokensBefore` when measured |
| `taskChanged` | Updated `task` and `pending`; can occur outside a turn |

Snapshots and events use the same records:

- A child thread has `id`, `prompt`, `description`, `model`, `effort`, `background`, `readOnly`, the spawning call ID `spawnedBy`, `state`, `turnId`, `startedAt`, `endedAt` and `usage`. A successful child run leaves an idle thread available for another turn.
- A task has `id`, `command`, `state`, `startedAt`, `endedAt`, `exitCode` and `output`. When available, `output` contains the `text` tail, `totalBytes` and a `truncated` flag.
- `usage` reports disjoint `inputTokens`, `outputTokens`, `cacheReadTokens` and `cacheWriteTokens`.

When background work finishes and the main thread is idle, the host starts a main turn by itself. Its `turnStarted` has no request `id` and lists the results in `triggers`; one turn takes all that have arrived. `pending: true` on `turnEnded` or `taskChanged` means that this turn comes next. Results that a restart left unread reach the model with the next input instead. `stop` leaves background work running.

## Errors

Failed commands return `id` and a nonempty `error`. `lost: true` means the requested conversation is missing, or its file is no JSON or holds another one. `refused: true` means the operation was rejected (for example, the turn is stale). Neither flag is set for other failures, such as a temporary read error; do not discard the conversation ID on such an error.

```jsonl
{"id":"3","error":"operation refused","refused":true}
```

After acceptance, a failure is a `turnEnded` event, not a second reply. `data.err` for an ordinary error contains `message`. For a model error it also contains `kind` and, if known, `httpStatus`, for example `{"kind":"rate_limited","message":"Try later","httpStatus":429}`. Go decodes these as `error` and `*core.ModelError`, respectively.
