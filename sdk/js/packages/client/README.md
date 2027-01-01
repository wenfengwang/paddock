# @paddockai/client

The paddock client SDK, for a browser or an app. It has the shape of `@paddockai/server` with the subset a client token can call: an agent handle and a session handle, and no projects. A front end makes one `PaddockClient` and uses it with any number of agents and sessions.

```ts
import { PaddockClient, PaddockError, newMessageId, type ClientToken, type TokenScope } from "@paddockai/client";

// Your backend mints the token with @paddockai/server and decides its grants.
async function token(scope: TokenScope): Promise<ClientToken> {
  const res = await fetch("/api/paddock-token", { method: "POST", body: JSON.stringify(scope) });
  if (res.status === 403) {
    throw new PaddockError({ status: 403, code: "forbidden", message: "Access denied", retryable: false });
  }
  if (!res.ok) throw new Error(`token: ${res.status}`);
  return (await res.json()) as ClientToken;
}

// baseUrl is the deployment's API origin, such as https://paddock.example.com, without /v1
const client = new PaddockClient({ baseUrl, token });

const session = client.session(sessionId);
const watch = session.watch();
await session.send({ text: "hello", messageId: newMessageId() });
for await (const update of watch) {
  // snapshot, thread, turn, item, task, marker, session, synced, connection, end
}
```

## Handles

| Handle              | Methods                                                                                                                                                                                                                                                                                |
| ------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `client.agent(a)`   | `get()`, `watch()`, `usage()`, `models()`, `harnesses()`, `sessions` (`create`, `list({ order })`, `watch({ since })`, `follow({ order })`), `session(id)`, `files` (`list`, `read`, `readStream`, `write`, `delete`, `watch`), `terminals` (`open`, `list`, `get`, `close`, `attach`) |
| `client.session(s)` | `get()`, `view()`, `update()`, `delete()`, `usage()`, `send()`, `stop()`, `compact()`, `answer()`, `history()`, `threads()`, `tasks()`, `getTurn()`, `getThread()`, `getTask()`, `readAttachment()`, `watch()`, `config`                                                               |

A handle is local: making one sends no request and gets no token. The client has no projects, commits, inbox, secrets, agent config, `exec`, token minting or raw events, and it cannot update or delete an agent or recreate its sandbox; those are `@paddockai/server`'s. To run a command from an app, open a terminal with it. The client serves an app's end users, who work with agents and sessions; a project is the operator's unit, so project-wide data (the sessions across agents, the project's model catalog, its usage) is read by the app's backend with `@paddockai/server`.

## Tokens

Before each call the SDK works out its scope: `{ sessionId }` for a call on `client.session(id)`; `{ agentIds }` for one on `client.agent(id)` or a session handle from it, `[id]`. It asks your `token(scope)` callback for a token. It keeps one token per scope, fetches it once for concurrent calls, refreshes it before its `expiresAt` by a quarter of its lifetime, at most 60 seconds, and fetches a new one and retries once after a `401`. A `403` (a grant the token lacks) is thrown as it is. Watches, file watches and terminal attaches reconnect with a new token when theirs expires.

## Sending and watching

`session.send({ text: text, messageId })` is the one way to send; steering is a send too. A send with the same message id is a retry that never makes a second message, so a front end shows its message at once under the id it minted, and replaces it with the input the watch pushes under the same id. `session.watch()` is what to show: it gives the current state, then each change, and goes on after a disconnect from where it stopped; a streaming item comes whole each time it grows.

Every type is forward compatible: each union has a branch for a kind this SDK does not know, typed `UnknownKind`, so a `switch` on `item.message.kind`, `item.type` or `marker.type` narrows each known case and keeps a `default`. At run time that branch's `kind` or `type` is the server's string; to check for one newer than this SDK, compare `item.type as string`.
