# paddock API and SDKs (264)

## Contents

1. Purpose and scope
2. Conventions
3. Resources and routes
4. The session view, the watches and the raw events
5. Idempotency
6. Questions
7. Sandbox primitives
8. SDKs
9. CLI and templates
10. Docs and examples
11. Testing

Appendix A. The benchmark capabilities

---

## 1. Purpose and scope

### 1.1 What this document covers

paddock runs coding agents. Each **agent** owns one sandbox (a small virtual machine), one workspace and one event log. Its **sessions** are harness conversations (Claude Code, Codex, Pi or Paddock Harness, called Native in the API) that share that sandbox. Inside the sandbox, the daemon `paddockd` drives the harnesses. Outside it, three services keep the log, decide when the sandbox sleeps, and serve clients: the **api**, the **gateway** and the **runtime**.

A client is any program that puts a user interface or a backend in front of paddock agents: a web app, a CLI, a business system. This document defines everything such a client sees:

- the public HTTP API: its resources, routes, types and errors (sections 2 and 3);
- the session view, the agent watch and the HTTP form of the raw event log (section 4);
- how a write is made safe to retry (section 5);
- the API for the questions a harness asks a person (section 6);
- the sandbox primitives: exec, terminals and file watch (section 7);
- the SDKs: their shape, the client tokens they manage, and their types, generated from proto (section 8);
- the CLI and the template contract (section 9);
- the docs and the examples (section 10).

Six documents divide the work:

| Document                 | Owns                                                                                                                                                                                       |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| 261, the core model      | Semantics and contracts: messages, turns, threads, tasks, lifecycle, configuration, human in the loop, the events, the facts on resources, the session view's states                       |
| 262, adapters and daemon | The mechanism inside the sandbox: the adapters, the harness processes, the daemon, `paddockd sandbox`                                                                                      |
| 263, server and protocol | The daemon–gateway protocol, the three services and their tables, the log's storage, the sandbox lifecycle                                                                                 |
| 264, this document       | What clients see: the public API, its types and their single source, the session view's API, the HTTP form of the log, idempotency, the answer API, the sandbox primitives' API, SDKs, CLI |
| 265, security            | Token formats, signing keys, isolation, and how secrets reach the harness                                                                                                                  |
| 351, the agent directory | The directory that is an agent: `paddock.yaml`, commits and the live version, inbox entries and their events, and the routes over them                                                     |

"261", "262" and "263" below refer to [261-core-model.md](261-core-model.md), [262-adapters-and-daemon.md](262-adapters-and-daemon.md) and [263-server-and-protocol.md](263-server-and-protocol.md); "351", "371" and "395" to [351-agent-directory.md](351-agent-directory.md), [371-projects-and-auth-plugin.md](371-projects-and-auth-plugin.md) and [395-sandbox.md](395-sandbox.md).

### 1.2 The boundary

- **This document adds no semantics of the conversation.** Every state, event and fact a client sees is defined in 261, the session view's states and the rules for `killed` and `unknown` in 261 §10.5, and its mechanism in 262 or 263. This document names the routes that expose them, the shape in which the session view serves them, and the SDK code that reads them.
- **It owns the items 261 §12 leaves to it:** the API that serves the agent and session resources with their facts (section 3), the session view's reads and subscriptions (section 4), the answer API for questions and who may answer (section 6), and how long a retried send is recognized (section 5.5).
- **It names the paths; 263 says which service answers.** Sessions and their facts (but for their usage, which is the api's at every level, 529 §6.7), the session view, the agent watch, question answers, the log, the stream, and an agent's commits, the files of its directory and its inbox are the gateway's; everything else is the api's (263 §2.3). Each route table below says which.
- **Credentials are 265's.** This document says which tokens exist, what each may do and how a client gets one (section 3.9). Token formats, signing keys and secret storage are 265's.

### 1.3 Ground rules

What belongs in paddock and what is left to the app follows the principles in [the framework boundary](../framework-boundary.md); these rules apply them to the API.

1. **Generic.** The API serves any app that puts a user interface or a backend in front of paddock agents. Two coding-workspace apps, T3 Code and Orca, were studied as benchmark clients; nothing here is shaped to one of them. Appendix A maps every capability they need.
2. **One app workspace is one agent; one app thread is one session.** An agent can be created bare, with no template. Each session chooses its harness when it is created (261 §2.1). A session is the conversation: there is no separate conversation resource.
3. **Only what an app cannot do itself.** paddock provides a route only when an app could not build it on the others. Whatever an app can do with exec, the files API or its own storage (searching files, moving a file, keeping a queue of drafts) is left to the app, and so is every display choice: labels, how a tool call is shown, grouping, titles and layout (section 8.4). Section 1.4 lists what paddock keeps although an app could build it, and why.
4. **One source of truth.** The public contract is defined in proto: the 261 types in `paddock.core.v1`, and the requests, responses, resources and view objects of the HTTP API in `paddock.public.v1`. OpenAPI, JSON Schema and the Go and TypeScript types are generated from them (section 8.1). Their JSON is the log codec's JSON (263 §5.2).
5. **One SDK for every deployment.** The hosted service and a self-hosted deployment serve the same API, and the same SDKs talk to both. Who a credential belongs to and what it may do is the deployment's auth plugin's answer (371 §3).
6. **Defer what can be added later.** A route, field or parameter that can be added later without conflict is left out until a client needs it (261 §1.2). Appendix A says what is left out and why.

### 1.4 What paddock keeps although an app could build it

Each of these could be composed by an app from the rest of the API. Each is kept for the reason given, and none is a precedent for more of its kind.

| Kept                                                 | Why                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| ---------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `assistant.plan` (261 §3.2)                          | An app could rebuild a plan from tool calls, but then every app would have to know every harness's plan tools, against harness neutrality. The adapters normalize the plan once                                                                                                                                                                                                                                                        |
| Schedules (351 §5.4)                                 | An app with a backend could run its own cron and send. An agent whose developer runs no backend has nothing to run it, and an agent that changes itself has to be able to set the times it wakes at. Nothing beyond the entry is added: taking it out of `inbox` pauses it, and nothing runs it ahead of its time                                                                                                                      |
| Dismissing a question (`dismiss: true`; section 6.3) | An app could answer with empty answers. Dismissing records `by: dismissed`, which tells the agent's log that the person closed the request rather than answered it. It is a flag on the answer route, so the checks, the receipt and the `409` exist once                                                                                                                                                                              |
| The config route of an agent (section 3.8)           | An app could read `paddock.yaml`, change it and commit it. The route changes values without an app having to write YAML, keeps the comments in the file, is the same as a session's, and can clear the sessions' own values in the same transaction (`resetSessions`)                                                                                                                                                               |
| A client-chosen agent id (section 3.1)               | A convenience: an app could create the agent and then set what depends on its id in a second step. It is not a precedent for further client-chosen ids                                                                                                                                                                                                                                                                                 |
| The session view and the agent watch (section 4)     | An app could fold the log into turns, replies, child threads and background tasks, but most of what a correct fold needs is known only to paddock: which turn took a message, why a child thread killed by the system has no end event, why a replayed event carries an old time. paddock therefore serves the view, and apps do not fold the log. The view carries facts and their meaning only; every display choice stays the app's |
| Version reuse of a template create (section 3.2)     | The CLI could compare the bundle's digest with the latest version's itself; the server computes the digest anyway, so it compares                                                                                                                                                                                                                                                                                                      |

---

## 2. Conventions

### 2.1 Base URL

Every path below is under `/v1`, on a deployment's API or on a local `paddock server`. A client's base URL is the deployment's origin URL: a scheme and a host, optionally with a path prefix, never ending in `/v1`, such as `https://paddock.example.com` (675 §3.2). The SDKs and the CLI add `/v1` themselves, and refuse a base URL that ends in it. paddock has no default one, so every client is given it (section 8.4, section 9.4). There is no `/v2`.

A path is taken as it was sent. One with a segment that is empty, `.` or `..`, escaped or not, belongs to no route and is `404 not_found`. The API never answers with a redirect: a client follows it with the method that it came with, and `DELETE …/terminals/..` would delete the agent.

### 2.2 Authentication

Every request carries `Authorization: Bearer <credential>`. The credential is a client token (section 3.9) or a deployment credential: any other string, which the deployment's auth plugin checks and maps to an identity, or refuses with `401` (371 §3.3). A credential carries no project: every request names its project in the path, `/projects/{projectId}/…`, or reaches it through an agent or a session, whose project the server knows (371 §5.1). Whether the identity may perform the request is the plugin's answer, which the api asks on every request and does not cache (371 §3). A browser's WebSocket cannot set headers, so the terminal attach route also accepts the token in its subprotocol list (section 7.5).

### 2.3 JSON

Every body is written by the log codec (263 §5.2), the same codec that writes events:

- names are camelCase;
- an unset nullable field is `null`, never left out, unless its type marks it `?` (section 3.11);
- times are RFC 3339 in UTC with exactly milliseconds and a trailing `Z`, such as `2026-12-03T10:00:00.120Z`;
- enum values are strings;
- A message has the fields of its kind beside its `id`, `kind`, `replyTo` and `metadata` (261 §3.2).

A resource's own times (`createdAt`, `updatedAt` and the like) are one string from the server's clock. A time in the session view comes from an event and is a `Stamp` with two clocks (section 4.1).

**Compression.** Every route sends its JSON body gzip-compressed when the request's `Accept-Encoding` takes `gzip`, with `Content-Encoding: gzip` and `Vary: Accept-Encoding`; a body too small to gain is sent as it is. A stream of events (a watch, a raw stream, an exec, a file watch) is compressed too, frame by frame and flushed at each frame, so no frame waits. Browsers, Node.js and Go's HTTP client ask for gzip and decompress on their own.

Clients must accept fields, event types, message kinds, enum values and error codes they do not know (261 §9.1 rule 9). Every union in the subscription frames, a message, and every other object whose field says which of several shapes or roles it has (`Actor`, an MCP server), names that field `kind`; a field that classifies without discriminating is named for what it is. An event is discriminated by `type`, as the log writes it (261 §9.1), and so are a marker and an item that hold one.

### 2.4 Ids

paddock's ids are a prefix and a 26-character ULID: `prj_` projects, `agt_` agents, `ses_` sessions, `msg_` messages, `evt_` events, `tok_` tokens, `sbp_` sandbox provider instances, `req_` requests. A client may supply an agent id (section 3.1) and a message id (section 3.4); it must use this format. A question request's id is the `evt_` id of its `session.question.asked` (261 §8.2). Thread and task ids are the harness's, 1 to 255 bytes; turn ids are paddock's. Terminal ids are chosen by the client in a format of their own (section 7.5). The ids of the view's objects are in section 4.1. `modelMessageId` is a correlation key (261 §3.2.1), not a resource id. A commit's id is git's, 40 hexadecimal characters, of which a request may give the first 7 or more; an inbox entry is named by its name and an event of it by its number (351 §12.1).

### 2.5 Actors

Every event records who caused it (261 §9.3). A write's events take their actor from the request:

| Credential            | Actor                                                                                                                                                                                                                    |
| --------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Deployment credential | `{kind: "service", id: <identity id>, name: <identity name>}`, the identity the auth plugin returns (371 §3.2), unless the request's `Paddock-Author` header names an author: a `user` actor, `{kind: "user", id, name}`, for whom the backend acts |
| Client token          | The token's author, a `user` actor fixed when the token was created (section 3.9). A token's request that carries a `Paddock-Author` header is `400 invalid_request`                                                                  |

The author of a write travels in one request header, `Paddock-Author`, never in a body. Its value is one JSON object, `{"id": string, "name"?: string}`, with every character outside printable ASCII escaped as `\uXXXX`; `id` is 1 to 200 bytes and `name` at most 200 bytes. Every write accepts it, a `DELETE` and a `multipart/form-data` write included, and the api reads and checks it once, for the gateway's routes too, before the route runs: a value that is not such an object, or a header sent twice, is `400 invalid_request` with `details.field` `Paddock-Author`, and so is the header on a request with a client token, whose writes are always its own author's. A write without it records the credential's own actor. Whether a deployment credential's identity may write as the author it names is the auth plugin's answer: the api passes the author's id to the plugin as `Request.Author` (371 §3.2). Which credential a request used is checked and not recorded (261 §9.3).

An `Actor` is `{kind, id: string | null, name: string | null}`. A `user` or `service` actor always has its `id`. An `external` actor, an inbox entry, has the entry's name. A `system` actor, paddock itself, and an `agent` actor, the harness, have none: their `id` is `null`, but on a message that one session sends to another it is the sending session's (261 §9.3).

### 2.6 Pagination

Every list returns one shape:

```json
{ "data": [], "nextCursor": null }
```

A list takes `limit` (default 50, at most 200) and `cursor`, the `nextCursor` of the previous page. `nextCursor` is `null` on the last page. A cursor is opaque and is passed back only to the list that returned it: what another list's cursor gives is not defined. One that the list cannot read is `400 invalid_request` with `details.field` `cursor`. Two lists are always whole and take neither: a project's sandbox providers (395 §3.5), and an agent's terminals (section 7.5), whose answer has `data` alone. The event list uses the same shape and the same cursor, with its own starting points for the first page (section 4.5), and the session view pages by turn (section 4.2).

### 2.7 Errors

Every response has a `Request-Id` header. Every response outside 2xx has the body

```json
{
  "error": {
    "code": "conflict",
    "reason": "model_in_use",
    "message": "…",
    "retryable": false,
    "retryAfterMs": null,
    "details": { "agentId": "agt_01JEXAMPLE" }
  }
}
```

`code` is the error's category and `reason` the specific condition within it, `null` for a code that has none. A caller matches an error by its code, and by its reason only where the table below names that reason: those are the conditions some caller branches on, and they are part of the contract. Any other `reason` is diagnostic: it names the condition for a person reading a log, and it may change. `retryable` is true exactly for the errors the SDKs retry themselves (section 8.4), so a caller does not retry a retryable error again, with two exceptions: on the calls the SDKs send once (a token's create, an exec's run and an exec's stream) and once `maxRetries` is used up, a retryable error reaches the caller unretried or retried as often as allowed, and the caller may retry it; a retryable response may name how long to wait in `retryAfterMs`, and then carries the same wait in `Retry-After`; `retryAfterMs` is `null` when it names none. `details` holds only the fields named below, each on the errors that name it, and is `{}` otherwise.

| HTTP | `code`                  | `reason` in the contract                                                                                                                                                                                                         | `retryable`                 | When                                                                                                                                                                                                                                                             |
| ---- | ----------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 400  | `invalid_request`       | —                                                                                                                                                                                                                                | no                          | The body or a parameter is invalid; `details.field` names it, such as `config.hostKey` or `idleSleepSeconds`. Every route refuses a query parameter it does not have the same way. A create of an agent without a value for a secret its template lists also names it in `details.missing` (section 3.1). For a commit that fails a check, `message` is the text the agent would read, one line for each problem (351 §3.3) |
| 401  | `unauthenticated`       | —                                                                                                                                                                                                                                | no                          | No credential, a malformed or expired client token, or a deployment credential the auth plugin does not accept (371 §3.3)                                                                                                                                        |
| 403  | `forbidden`             | `sandbox_refused`                                                                                                                                                                                                                | no                          | The credential does not allow this (371 §3.5), or a client token lacks the grant the call needs (section 3.9). `sandbox_refused`: the deployment refused to start or wake the sandbox for a file operation, a message's attachments, an exec, a terminal or a sandbox recreate (371 §3.4 `sandboxes.run`); `message` is the deployment's reason, shown as it is, and a later request asks again |
| 404  | `not_found`             | —                                                                                                                                                                                                                                | no                          | No such resource, or one the credential may not read (371 §3.5)                                                                                                                                                                                                  |
| 409  | `conflict`              | `request_in_progress`, `agent_id_exists`, `name_exists`, `project_not_empty`, `model_in_use`, `sandbox_provider_in_use`, `sandbox_lost`, `not_empty`, `terminal_exists`, `question_not_pending`, `message_id_exists`, `attachment_changed`, `behind`, `revert` | only `request_in_progress` | The request conflicts with the state it met. `request_in_progress`: the key's first request has not finished (section 5.4), or a sandbox provider's configuration changed while an update checked it. `sandbox_lost`: the sandbox is lost; recreate it. `question_not_pending`: the question request was answered already, or its turn ended (section 6.4). `message_id_exists`: the message id is in the log for another request (section 5.5). `attachment_changed`: an attachment's file is no longer the content sent (section 3.4). `behind`: the commit's `parent` is no longer the live version. `revert`: a later commit changed the same place as the one to revert (351 §12.1). The others are named where their routes are |
| 413  | `payload_too_large`     | —                                                                                                                                                                                                                                | no                          | A size limit                                                                                                                                                                                                                                                     |
| 416  | `range_not_satisfiable` | —                                                                                                                                                                                                                                | no                          | A ranged file read outside the file                                                                                                                                                                                                                              |
| 422  | `unsupported`           | —                                                                                                                                                                                                                                | no                          | The machine the sandbox runs on cannot do this, such as a file watch on one that is not Linux                                                                                                                                                                                             |
| 429  | `rate_limited`          | —                                                                                                                                                                                                                                | yes                         | Too many requests; `Retry-After` says when to retry                                                                                                                                                                                                              |
| 500  | `internal`              | —                                                                                                                                                                                                                                | yes                         | A bug                                                                                                                                                                                                                                                            |
| 503  | `unavailable`           | `sleeping`, `wake_failed`, `sandbox`                                                                                                                                                                                                        | yes, except `sleeping` and `wake_failed` | The daemon is not connected; the auth plugin could not decide or failed (371 §3.6); a model provider could not be reached to verify its key, or a sandbox did not wake for an operation that wakes it (section 7.7). `sleeping`: the sandbox is not awake for an operation that does not wake it, and sending the same request again does not help. `wake_failed`: the last attempt to wake or resume the sandbox failed; `message` gives the error when it failed for good (a credential, an account, the configuration or an unpublished release), and "the sandbox did not wake" otherwise. A new request before `details.retryAt` gets the same answer at once; at or after that time it may start another attempt. The SDKs return the error without retrying, so only the caller can decide to make that request. `sandbox`: a commit changes an inbox function, which has to be loaded in the sandbox, and the sandbox did not come up in time; nothing changed (351 §12.1) |
| 507  | `insufficient_storage`  | —                                                                                                                                                                                                                                | no                          | The workspace has no space for a file write (section 3.6) or for a message's attachments (section 3.4)                                                                                                                                                           |

The diagnostic reasons the server sends are `missing`, `malformed` and `expired` on `401`; `idempotency_key_reused`, `not_lost` and `file_type` on `409`; and `disconnected`, `authorization`, `provider_unreachable`, `busy` and `forking` on `503`. `forking` is retryable: a forked agent's log is still being copied (509 §8). `busy` names a wait of one second in `retryAfterMs` and `Retry-After`.

The login URL's device-token poll (section 9.4) is the one route whose `400 invalid_request` has a `reason`: `authorization_pending`, `slow_down` or `expired_token`, none of them retryable as sent; the CLI polls on as section 9.4 says.

The other fields of `details`:

| Field      | On                                                                                                                                                  |
| ---------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `contents` | `409 conflict(project_not_empty)`: which kinds of things the project still holds, of `agents`, `templates`, `modelProviders` and `sandboxProviders` |
| `agentId`  | `409 conflict` with `sandbox_provider_in_use` or `model_in_use`: one agent that holds the resource                                                  |
| `template` | `409 conflict(model_in_use)`: one template version, `name@N`, that references the model                                                             |
| `missing`  | `400 invalid_request` on the create of an agent: the secrets its template lists that the request gives no value for                                 |
| `retryAt`  | `503 unavailable(wake_failed)`: earliest time the runtime may try again (RFC 3339), not a scheduled retry                                           |

### 2.8 Writes

A message write (a send, a stop, a compact, an answer and a session's create with a message) is made safe to retry by its message id (section 5.5) and takes no `Idempotency-Key`. Every other write (`POST`, `PUT`, `PATCH`, `DELETE`) accepts an `Idempotency-Key` header. The writes that store a receipt, listed in section 5.3, replay their stored result on a retry with the same key (section 5). The SDKs set one on every write that stores a receipt.

### 2.9 Limits and timings

The contract holds every range of a caller's input that this document refuses with `400 invalid_request`, with `details.field` naming the field, such as a list's `limit`, `turns`, `ttlSeconds`, `idleSleepSeconds`, an exec's `timeoutSeconds`, the number of attachments, a session's external id, an attachment's name, the `Idempotency-Key` format, and the formats of names, ids and paths. It also holds 261 §10.5.5's rule 6: two answers in a row.

Every other number in this document is a default of the implementation, given with its current value, which a release may change: a size or count limit, a timeout, an interval, a backoff and a retention. Of a limit, the contract is only that it exists and what a request past it gets: `413 payload_too_large` for a size, `429 rate_limited` for a count. No client depends on such a value, with two exceptions. The SDKs take a stream that is silent for 45 seconds for a lost connection (section 8.4), so its comments must come more often than that. And `@paddockai/react` bundles the two attachment size limits of a message (section 3.4) at the server defaults of the same release, so its composer refuses a send over them before it is made (365 §3.6.9); with a server of a release that has other limits, a send over the composer's but within the server's is refused by the composer, and one within the composer's but over the server's by the server.

### 2.10 CORS

A web app calls the API from its own origin, so the API answers CORS itself, on every deployment: the hosted API, a self-hosted gateway and api, and `paddock server` alike. It answers on every path under `/v1` but an inbox entry's address, whose answers are the entry's own (351 §6.4), for any origin, as 265 §6.3 explains, and needs no proxy in front of it to do so.

- Every response there carries `Access-Control-Allow-Origin: *` and `Access-Control-Expose-Headers: Request-Id, Retry-After, Idempotent-Replayed, Content-Range, Content-Disposition, Accept-Ranges`, the response headers this document defines, so a browser can read each of them: `Retry-After` is what the SDK's `retryAfterMs` reads (section 2.7).
- A preflight, an `OPTIONS` request, gets `204` with `Access-Control-Allow-Methods: GET, POST, PUT, PATCH, DELETE, OPTIONS` and `Access-Control-Allow-Headers: Authorization, Content-Type, Idempotency-Key, Paddock-Client, Range, Last-Event-ID`, the request headers a browser caller sends.
- There is no credentials mode and no list of allowed origins: no cookie authenticates a request, so `Access-Control-Allow-Credentials` is never sent.

### 2.11 Client identification

A request may carry a `Paddock-Client` header that names the program that sent it and its version, `NAME/VERSION`, so that an operator reading the logs can tell which SDK and which release made a request. The SDKs and the CLI send it on every HTTP request (section 8.4). The server only logs it: every service's request log records its first 256 bytes as `client`, empty when the header is absent. No answer depends on it, and no value of it is refused.

---

## 3. Resources and routes

### 3.1 Agents

An agent is a directory: its instructions, skills, config and inbox entries are files of a git repository of its own, which the agent and its developer change with commits (351). It is created from a template version, whose files its directory starts with, or bare (261 §2.1). The agent resource holds what is set beside the directory, its metadata, its sandbox provider, its idle sleep and whether it may change itself, with three facts (261 §10.2): the live version of its directory, the template version it has, and the state of its sandbox now.

| Operation                                                                                 | Method and path                                                         | Request              | Response                          |
| ----------------------------------------------------------------------------------------- | ----------------------------------------------------------------------- | -------------------- | --------------------------------- |
| Create an agent                                                                           | `POST /projects/{projectId}/agents`                                     | `CreateAgentRequest` | `Agent`                           |
| List the project's agents                                                                 | `GET /projects/{projectId}/agents`                                      | —                    | `AgentPage`                       |
| Get an agent                                                                              | `GET /agents/{agentId}`                                                 | —                    | `Agent`                           |
| Change its metadata, its sandbox provider, its idle sleep or whether it may change itself | `PATCH /agents/{agentId}`                                               | `UpdateAgentRequest` | `Agent`                           |
| Delete it                                                                                 | `DELETE /agents/{agentId}`                                              | —                    | 204                               |
| Watch it                                                                                  | `GET /agents/{agentId}/watch?since=`                                    | —                    | `text/event-stream` (section 4.4) |
| Read and change its config                                                                | `/agents/{agentId}/config` (section 3.8)                                |                      | `ConfigLayers`                    |
| Commit to its directory, read its commits and files, and read and rerun its inbox         | `/agents/{agentId}/commits…`, `/definition…` and `/inbox…` (351 §12.1)  |                      |                                   |
| Recreate a lost sandbox                                                                   | `POST /agents/{agentId}/sandbox/recreate`                               | —                    | 202                               |
| Fork it into a new agent                                                                  | `POST /agents/{agentId}/fork`                                           | `ForkRequest`        | `Agent`                           |
| Read its usage                                                                            | `GET /agents/{agentId}/usage?from=&to=&bucket=&group=`                  | —                    | `UsageRows` (529 §6.3)            |
| Read what a new session of each harness would offer                                       | `GET /agents/{agentId}/harnesses`                                       | —                    | `AgentHarnesses`                  |
| List its secrets                                                                          | `GET /agents/{agentId}/secrets`                                         | —                    | `SecretInfoPage`                  |
| Set or delete one of its secrets                                                          | `PUT` / `DELETE /agents/{agentId}/secrets/{name}`                       | `AgentSecretInput`   | `SecretInfo` / 204                |

The watch, the harnesses, the commits, the files of the directory and the inbox are served by the gateway; everything else by the api. Creating and listing agents name the project in the path; every other route finds the project from the agent (371 §5.1). The api keeps the agent registry; it reads the live version with its config, the metadata, and the agent's facts through the gateway's `GetAgentStates`, which reads the sandbox's state from the runtime and, while the sandbox is awake, its holds from the daemon's `Work` reply (263 §2.3, §4.2, §5.5). Only the routes that return one agent ask for the holds; the config routes do not. A list reads the page's states in one call, without asking the daemons: `sandbox.holds` is `null` in every item of a list.

- **Template or bare.** `template` is a template version, `name@N`, or a template name alone, `name`, which takes the template's latest version. The api resolves a name alone once, when it takes the agent's id, and keeps the version with the agent it makes, so a retry with the same `Idempotency-Key` gets the same version even after a newer upload (section 5). A name the project has no template of is `404 not_found`; an empty name is `400 invalid_request` with `details.field` `template`. The SDKs send `template` as given. The version's files are the first commit of the agent's directory, which is the agent's own from then on (351 §10, §12.3). Without `template` the agent is bare: it starts with the directory of 351 §2.2, and no template can be given to it later. The agent resource's `template` is `null` for a bare agent and else `{name, version, latest}`: the version the agent has, which is the newest one in the history of its live version, and the newest there is. Once the template is deleted, `latest` equals `version`: there is nothing newer.
- **The live version.** `commit` is the id of the version that runs (351 §4). It changes with every accepted commit, the agent's and the developer's alike, and the agent watch pushes each change.
- **Config at the create.** `config` is a commit of the developer on top of the first one (351 §12.3), and it takes what the config route takes (section 3.8): an entry given in full is added, and `{enabled}` alone turns an entry of the template on or off, so an agent can start with one of its template's MCP servers turned off. A name the template version does not have is `404 not_found` there, as on the config route.
- **Self-changes.** `selfEdit` says whether the agent's own commits take effect. It is `true` when the create leaves it out, only the developer sets it, and `PATCH /agents/{id}` changes it for the agent's next commit on. 351 §3.5 says what it covers.
- **Making an agent.** The api keeps what a create asks for with the agent until the agent is made. When the request that does it is cut, by a lost connection, a restart or a service that does not answer, the api finishes the agent itself: it looks every minute for the agents that are neither made nor deleted, and asks again under the same ids, so it makes one agent and records its events once. An agent that is refused then, by its template having been deleted meanwhile for example, is not made, and its id and its provider instance are free again. A fork's claim (509 §2) and a delete are finished the same way. An agent that is deleted while it is being made is deleted again once it is made, so nothing is left of it, and its create gets `404`.
- **Client-chosen id.** A client may supply `id`. An app that derives something from the id, such as a token whose value is an HMAC over it, can then compute it before the agent exists, with no placeholder and no second step. It is a convenience, not a precedent for further client-chosen ids (section 1.4). An id already used, by a live or a deleted agent, is `409 conflict(agent_id_exists)`. A create retried with the same `Idempotency-Key` returns the agent; while the first attempt is still running it is `409 conflict(request_in_progress)` (section 5).
- **Metadata** is a JSON object of the app's, which paddock stores and never interprets, set at creation and changed with `PATCH /agents/{id}` (`agent.metadata.updated`, 261 §9.4.19). The patch merges: a key set to `null` is removed. A key is 1 to 128 bytes, else `400 invalid_request` with `details.field` `metadata`. The whole object has a size limit, 16 KiB once encoded by default (section 2.9); a larger object is `413 payload_too_large`.
- **The sandbox is paddock's.** Each agent has exactly one sandbox, shared by all its sessions. paddock creates it when it is first needed, wakes it when there is work or a sandbox operation, puts it to sleep when it has been idle for its `idleSleepSeconds` (below), and destroys it with the agent (261 §5). No route wakes it, puts it to sleep or changes it; a client reads its state and recreates it once it is lost. The agent's top-level `sandboxProvider` and `idleSleepSeconds` are what is set for the agent; `provider` and `idleSleepSeconds` under `Agent.sandbox` are the values in effect. `Agent.sandbox` is read-only:
  - `state` is `sleeping` (paused, or waking), `awake` (running, or pausing, or rebooting) or `lost` (the backend answered that the sandbox does not exist) (261 §5.1). It is live in every read, lists included. A wake that fails leaves it `sleeping`. A temporary failure is retried with backoff; one that needs an external change waits for a new request (261 §5.2). When paddock stops trying to run the sandbox, it records an `agent.sandbox.failed` marker with its `reason` and its `message`, and the sandbox does not run until the next wake asked for: a start or a wake the deployment refuses (371 §3.4 `sandboxes.run`) is `refused`, with the deployment's reason, and leaves the state as it was; a hung daemon whose reboots ran out or whose restart needs an external change is `daemon_hung`, and puts the sandbox to sleep, with each session's open main-thread turn ended `interrupted (daemon_hung)` (261 §5.4 rule 11). Queued messages and inbox events stay queued either way, and a message, an answer, an inbox event, a commit that changes a function, a file operation, an exec or a terminal asks for a wake again.
  - `provider` is the instance the current sandbox lives on. It can differ from the agent's `sandboxProvider`, because a change of that takes effect only at the next sandbox create.
  - `holds` names what keeps the awake sandbox awake now: `exec` (a running exec), `pty` (an attached terminal), `activity` (the hold period after a file operation or a terminal's input or output), `commit` (a commit made in the sandbox that is on its way to the server, or a new version on trial, 351 §9) and `setup` (the running setup script). It is `null` while the sandbox is not awake, while the daemon is not connected or does not answer, and in every item of a list.
  - `idleSleepSeconds` is the effective idle time: the agent's own `idleSleepSeconds` when it has one, else the `idleSleepSeconds` of the instance the current sandbox lives on, project's or deployment's alike. The api computes it at each read, so it holds from the agent's create on, before any wake, and shows a change of the instance's at the next read (395 §3.7).

  A change of state is pushed by the agent watch as an `agent` frame with the new `Agent` and as the `agent.sandbox.*` marker of its event, which every session's view has too unless the sandbox only slept or woke (section 4.1).

- **Sandbox provider.** `sandboxProvider` names the provider instance the agent's sandbox is created on: an instance of the agent's project by its `sbp_` id, or one of the deployment's instances by its name (675 §5.3). A create without it gets the deployment's default instance, whose name the agent then holds; when the deployment has none, the create is `400 invalid_request` with `details.field` `sandboxProvider`. Another value is `400 invalid_request` with `details.field` `sandboxProvider`. `PATCH /agents/{id}` changes it, and the change takes effect at the agent's next sandbox create: its first, or the recreate of a lost one; it changes nothing of the current sandbox and records no marker. Its rules, the `409 conflict(sandbox_provider_in_use)` of an SSH instance another agent uses included, are 395 §3.5's.
- **Update.** `PATCH /agents/{id}` checks every field it gives before it changes anything, so a refused update changes nothing. The metadata, the idle sleep and `selfEdit` change together. A server error partway can leave them changed without the sandbox provider; a retry with the same `Idempotency-Key` changes the rest (section 5.3).
- **Idle sleep.** `idleSleepSeconds` is the agent's own idle time before its sandbox sleeps, `null` when it has none. It overrides the provider instance's `idleSleepSeconds` (395 §3.7), and has the same range: 300 to 86400, or `0` for never; another value is `400 invalid_request` with `details.field` `idleSleepSeconds`. It is set at the create and changed with `PATCH /agents/{id}`, where `null` removes it, so the instance's value applies again. A change applies to the current sandbox at once, and stays when the agent moves to another instance. A sandbox that only an inbox event woke sleeps sooner than that (351 §6.5).
- **Recreate** replaces a lost sandbox with an empty one on the agent's current `sandboxProvider` (`agent.sandbox.recreated`, 261 §5.2), and answers `202`. Once it is done, an `agent.sandbox.recreated` marker appears and `Agent.sandbox.provider` names that instance; the agent's directory comes from the server (351 §4), and each session's next turn starts a new harness conversation. It discards nothing that still exists, since the old sandbox is known to be gone. While the sandbox is not lost it is `409 conflict(not_lost)`. A recreate the deployment refuses (371 §3.4) creates nothing and is `403 forbidden(sandbox_refused)` with the deployment's reason. Only a deployment credential may recreate.
- **Fork** makes a new agent in the same project from this one, with a copy of its records, of its directory with the whole history, and of its `/home/user`, so that each of its sessions carries on the same harness conversation, on the provider instance the request names or this agent's. The call returns once the new agent is claimed; it then stops this agent's sandbox, keeping no memory, and copies. Until the log copy is in, writes to the new agent get `503 unavailable(forking)`. The new agent starts quiet and with no inbox entries, since two agents would otherwise handle the same events (351 §13), and its sandbox reads `sleeping` until the copy is in, then `awake`, or `lost` with the reason. 509 says what is copied, what is new and what fails; only a deployment credential with `agents.write` on this agent and on its project may fork.
- **Delete** writes the agent's last event, deletes its log, its sessions, its secrets and its directory, closes its inbox addresses (351 §13), ends every subscription of the agent and of its sessions with `end` and `reason: "deleted"`, and invalidates every client token of the agent at once. It does not wait for the agent's sandbox: paddock deletes that afterwards, in the background, so an agent whose provider instance cannot be reached is deleted all the same, and until its sandbox is deleted it is one of its instance's `orphans` (395 §3.10). Its usage is not deleted: it stays in the project's usage, while the agent's and its sessions' usage routes answer `404` like its other routes (529 §6.3). An agent id is never used again. From the moment a delete is accepted the agent is gone for every other request, which gets `404` (371 §3.5), also when the delete was cut and the api finishes it; a retry with the same `Idempotency-Key` replays the first result while its receipt lasts.

**Secrets.** `paddock.yaml` lists the names of the secrets the agent uses, with no value and no host (351 §2.2). What each secret is, its value and where it goes, is set on the agent, only by the developer: `{value, hosts?}`, the same shape whether `paddock.yaml` lists its name or not.

- **Setting.** `CreateAgentRequest.secrets` gives the agent's secrets by name, and `PUT /agents/{agentId}/secrets/{name}` sets one later. Every set gives the `value`; `hosts` is optional. Setting a name again replaces its value and its `hosts` as a whole: a set without `hosts` turns a host-bound secret back into a plain variable. `hosts` is either left out or a non-empty array; an empty array or `null` is `400 invalid_request`, so "not bound" has one spelling. A value is 1 byte to 16 KiB of UTF-8 without NUL, sealed at rest.
- **Listed names.** Creating an agent from a template takes a value for every name the template version lists, else it is `400 invalid_request` with `details.field` `secrets` and `details.missing` naming them: whoever creates the agent is the one who can set them, and learns of a missing one there rather than from a function that fails. Afterwards the directory is the agent's and the developer's to change, and a listed name may be without a value: a commit that lists one is accepted, and its output says that only the developer can set it (351 §3.2).
- **Deleting.** `DELETE /agents/{agentId}/secrets/{name}` removes the secret, whether its name is listed or not; a name the agent has no secret of is `404 not_found`.
- **How a secret reaches the sandbox** is the developer's choice, with its trade-off (265 §4.2–§4.5):
  - Without `hosts`, a secret is a plain environment variable: on every provider the sandbox has a variable of the secret's name holding the real value. The agent, the harness and every command in the sandbox can read it, and a command that prints it puts it in the log; paddock gives it no protection beyond a variable an app writes itself.
  - With `hosts`, the secret is bound to those hosts. Each `SecretHost` names a `host` and how the header is built: `header` (default `Authorization`), `auth` (`bearer`, `Bearer <value>`; `basic`, `Basic <base64 of username:value>`; or `raw`, the value as is; `bearer` by default for `Authorization`, else `raw`), and `username` for `basic`, which then requires it (`400` without). Every HTTPS request to a bound host gets the header, whatever its path and method. On E2B every bound header is added outside the sandbox by E2B's egress proxy: the sandbox's variable holds a placeholder and the real value never enters the sandbox. On InstaBox, SSH and the local runtime no header is added outside the sandbox: the variable holds the real value, the daemon's git credential helper gives a `basic` binding's username and value for `https://<host>`, and a program sends a `bearer` or `raw` header itself (395 §5.4). The docs recommend binding a secret to its hosts wherever possible.
  - A binding to a host of paddock's own credentials is `400` (395 §5.6). The limits of 265 §4.3 (hosts with rules, headers per host, header length, no CR or LF in a value) apply to host-bound secrets only, and are checked on every provider at the create and the set, because the agent may move to another instance later. A plain variable has none of them.
  - An MCP server entry may reference `${secrets.X}` in its `url`, `headers`, `args` and `env`. For a host-bound X it resolves as 265 §4.2 says: to the placeholder where the headers are added outside the sandbox, else to the real value. For a plain X it resolves to the real value.
- **Values are never returned.** `SecretInfo` is `{name, setAt, hosts}`, `hosts` `null` for a plain variable; no route returns a value, and `live.facts.env` shows every secret's variable with a `null` value. This only keeps the API from returning it: a plain variable, and a bound secret on a provider that adds no header outside the sandbox, are readable by programs in the sandbox.
- A set or a delete reaches an awake sandbox at once, and a sleeping one at its next wake (265 §4.3).

**Harnesses.** `GET /agents/{agentId}/harnesses` answers what a new session of each harness would offer on the agent, so that an app can fill its composer before any session exists: the slash commands for a `/` and the subagents for an `@`. Only the harness knows these lists: its built-ins, and the commands and subagents that plugins, skills and the home's or the workspace's files add. The daemon's harness probe reads them from each harness with the agent's config, in the agent's workspace and with no session's own config (261 §10.2). The route answers `{harnesses: [{harness, commands, subagents, checkedAt}]}`, one entry per harness in the order of 261 §2.2 (`claude-code`, `codex`, `pi`, `native`): the last probe's lists, with `checkedAt`, when the daemon read them. `checkedAt` `null` means the harness has not been probed yet, and both lists are `null`; with `checkedAt` set, a list `null` means the harness does not support that list, and an empty list that it supports the list and offers none. A failed probe sends nothing, so the entry keeps its last lists and `checkedAt`. The route never asks the daemon and never wakes the sandbox; any token that reaches the agent reads it. A session's own lists, with its own config and working directory, are its live facts' `commands` and `subagents` (section 3.3); neither is derived from the other.

### 3.2 Templates and models

A template is a directory with a `paddock.yaml`, published as numbered versions that never change. An agent made from one starts with a copy of its files (351 §10). Its contract is section 9.1.

| Operation                              | Method and path                                                    | Request                      | Response                |
| -------------------------------------- | ------------------------------------------------------------------ | ---------------------------- | ----------------------- |
| Create a version (upload a bundle)     | `POST /projects/{projectId}/templates/{name}/versions`             | multipart: bundle, `message` | `CreateVersionResponse` |
| List templates                         | `GET /projects/{projectId}/templates`                              | —                            | `TemplatePage`          |
| Get a template                         | `GET /projects/{projectId}/templates/{name}`                       | —                            | `Template`              |
| Delete a template and all its versions | `DELETE /projects/{projectId}/templates/{name}`                    | —                            | 204                     |
| List its versions                      | `GET /projects/{projectId}/templates/{name}/versions`              | —                            | `TemplateVersionPage`   |
| Get a version                          | `GET /projects/{projectId}/templates/{name}/versions/{version}`    | —                            | `TemplateVersion`       |
| List a version's files                 | `GET …/templates/{name}/versions/{version}/definition`             | —                            | `DefinitionFilePage`    |
| Read one of them                       | `GET …/templates/{name}/versions/{version}/definition/{path}`      | —                            | the file                |
| Delete a version                       | `DELETE /projects/{projectId}/templates/{name}/versions/{version}` | —                            | 204                     |
| The model catalog                      | `GET /projects/{projectId}/models`                                 | —                            | `ModelPage`             |
| An agent's model catalog               | `GET /agents/{agentId}/models`                                     | —                            | `ModelPage`             |

The model providers of a project:

| Operation                              | Method and path                                                    | Request                      | Response            |
| -------------------------------------- | ------------------------------------------------------------------ | ---------------------------- | ------------------- |
| List model providers                   | `GET /projects/{projectId}/model-providers`                        | —                            | `ModelProviderPage` |
| Create a model provider                | `POST /projects/{projectId}/model-providers`                       | `CreateModelProviderRequest` | `ModelProvider`     |
| Get a model provider                   | `GET /projects/{projectId}/model-providers/{name}`                 | —                            | `ModelProvider`     |
| Update a model provider                | `PATCH /projects/{projectId}/model-providers/{name}`               | `UpdateModelProviderRequest` | `ModelProvider`     |
| Delete a model provider                | `DELETE /projects/{projectId}/model-providers/{name}`              | —                            | 204                 |
| Test a model provider                  | `POST /projects/{projectId}/model-providers/{name}/test`           | `TestProviderRequest`        | `ProviderTest`      |

All are served by the api. The template routes take a deployment credential: `templates.read` to read, `templates.write` to create and delete (371 §3.4). The project's model catalog is read with `providers.read` and a deployment credential only; a client token is `403 forbidden` there (section 3.9). An agent's model catalog is its project's catalog, the same list: it is read with `agents.read` on the agent and a deployment credential, or with any client token that reaches the agent, whatever its grants. The model providers are under the project as well, `/projects/{projectId}/model-providers…` (371 §5.1), and so are the sandbox provider instances, `/projects/{projectId}/sandbox-providers…` (395 §3.5).

- **Create.** The request is the bundle, a gzip tar of the version's files (351 §10), and optionally `message`, in which the publisher says what changed, in at most 16 KiB: the agents made from an earlier version read it, and a longer one is `400 invalid_request` with `details.field` `message`. A version holds no secret value and no host binding, only the names of the secrets (section 9.1). `CreateVersionResponse` is `{version, created}`. A bundle whose digest equals the latest version's returns that version, unchanged, with `created: false`; why the server does this is in section 1.4. An upload goes through the checks of a commit that need no sandbox (351 §3.2), and must give a `name` and a `harness`. Every model it names, `config.model` and `config.small_model`, must be in the project's model catalog, else `400 invalid_request` with `details.field` naming it; every harness runs every model of the catalog (811 §3.1). An upload may be slow; the SDKs give one attempt a longer timeout, 10 minutes by default.
- **Read.** A version has the names and descriptions of the secrets its `paddock.yaml` lists, so an app can ask a user for their values before it creates an agent. Everything else about it is in its files, which are listed and read as the files of an agent's live version are (351 §12.1).
- **Delete.** `DELETE …/templates/{name}` deletes the template and every version of it; `DELETE …/versions/{version}` deletes one version, and deleting the last one left deletes the template. No agent stands in the way: each has its own copy, which stays as it is. A version number is never used again: the next upload of the name gets a number above every number the name has had. After a delete, the version reads `404`, and "latest" resolves to the newest version left.
- **The model catalog** lists the models of the project's model providers and of the deployment's model providers, which the deployment configures in its file and which serve every project with the model vendor keys the deployment holds (675 §5). Each `Model` names its provider by name, with its `scope`, `deployment` or `project`. A deployment provider's models keep their original ids with no alias, each id offered by one deployment provider only; a project provider's models are `provider/id`. Every harness runs every model of the catalog, translating where the model's provider speaks another API than the harness (675 §5.4, 811). It is the server's catalog, not the harness's; what a running harness offers is in the session's `live` facts. Both catalog routes include the vendor facts of 675 §5.4. An unknown fact is `null`; an empty array means the model is known to offer no such choices.
- **Model providers.** A model provider's name is its id: 1 to 32 of `[a-z0-9-]`, unique in its project and never changed; a second provider of the same name is `409 conflict(name_exists)`. The deployment's model providers are not among a project's model providers: they are read-only, have no route, and are changed only in the deployment's file (675 §5.1). A provider's `kind` is its vendor's API (675 §5.2), and `baseUrl` is optional for every kind: an `https` origin URL without query or fragment, not ending in `/v1`, nor in `/v1beta` for `gemini`, for another vendor of that API; left out, the provider uses the kind's official address and reads back `null`. A create checks the key first: with a list of the vendor's models, and with a one-token request to the test model where the list is not served at the provider's own base URL; a `gemini` provider's key is always checked with a one-token `generateContent` request, where Gemini answers a key it does not accept with `400` and the reason `API_KEY_INVALID`. A key the provider refuses is `400 invalid_request` with `details.field` `apiKey`, a test model it does not know, or that is needed and not named, `testModel`, a provider with its own base URL that cannot be verified there `baseUrl`, and another provider it cannot reach `503 unavailable(provider_unreachable)`. The check goes to the vendor as the model endpoint's calls do, directly and never to a private or link-local address (675 §5.2), and has 10 seconds. The `message` gives the vendor's status and its own words, or why there was no answer; it never holds the key or an address of the deployment's network. An update is a `PATCH` that replaces the fields it gives and keeps the others; none of them may be `null`. It checks only a key it gives or a different base URL. `POST …/model-providers/{name}/test` runs the same check on the stored key and answers `ProviderTest`: `models` holds the ids the vendor's list gave, `[]` when it lists none, and is `null` when the key was checked with the one-token request instead, as for a `gemini` provider or a provider whose own base URL serves no list, and when the check failed. A provider reads back as its `kind`, which says its API, and its models' ids; a config names a model as `provider/id`. Deleting a provider, or removing a model from its list, is `409 conflict(model_in_use)` while a template version or an agent's config references one of the models it removes, with one of them in `details`: `template` (`name@N`) or `agentId`. Deleted agents do not count, and neither does a session's own config: when only sessions reference the model, the delete or the removal succeeds, the sessions' configs are not changed, and each such session's next turn ends `failed` with reason `model_unavailable` and a `session.error.raised` item naming the model (section 4.1). No route returns a key, only its `keyPreview`. Reading needs `providers.read`, writing `providers.write`, with a deployment credential.
- **Provider status.** A project provider's `status` says whether its key worked when last seen, `ok` or `failing`; `lastError` is what the vendor answered, set only while `failing`; `statusChangedAt` is when `status` took its current value. They are kept in the provider's one stored row, which every api and model gateway replica reads and writes. Four writers set them:
  - a create stores `ok`, since a key the vendor refuses creates nothing;
  - an update that gives a key or a different base URL stores `ok` once its check passes; a failed check is an error and changes nothing, and an update of the models alone keeps all three fields;
  - a test, `POST …/model-providers/{name}/test`, stores `ok` when its check passes and otherwise `failing` with the reason in `lastError`, whatever the failure, an unreachable vendor included; a test model the vendor does not know writes nothing;
  - the model gateway, on the harness's real calls through the provider (675 §6.4), stores `failing`, with a `lastError` that includes the vendor's status code, when the vendor answers `401` or `403` while the provider is `ok`, and `ok` with no `lastError` when it answers `2xx` while the provider is `failing`. Every other answer, `429` and `5xx` included, and a timeout or network error change nothing. It decides from the provider as it read it for the call.

  `statusChangedAt` is set by a create and then moves only when a write changes `status`: it is when the key started failing, or started working again. Nothing re-checks a provider on a schedule. Routing ignores the status: a `failing` provider still serves every call. The deployment's model providers have none of these fields.

### 3.3 Sessions

A session is one harness conversation of an agent (261 §2.1), and the conversation itself: there is no separate conversation resource. It is created with its harness, which is fixed for its life, and may have a config of its own. The session resource holds the session's own data, its merged config and its summary; its content is the session view (section 4), and what its harness last reported it runs is its `live` facts.

| Operation                                           | Method and path                                    | Request                 | Response                          |
| --------------------------------------------------- | -------------------------------------------------- | ----------------------- | --------------------------------- |
| Create a session, with or without its first message | `POST /agents/{agentId}/sessions`                  | `CreateSessionRequest`  | `CreateSessionResult`             |
| List a project's sessions                           | `GET /projects/{projectId}/sessions?agent=&order=` | —                       | `SessionPage`                     |
| List an agent's sessions                            | `GET /agents/{agentId}/sessions?order=`            | —                       | `SessionPage`                     |
| Watch an agent's sessions                           | `GET /agents/{agentId}/sessions/watch?since=&limit=&order=` | —              | `text/event-stream` (section 4.4) |
| Get a session                                       | `GET /sessions/{sessionId}`                        | —                       | `Session`                         |
| Get a session with its view's current state         | `GET /sessions/{sessionId}/view?turns=`            | —                       | `SessionSnapshot`                 |
| Change its metadata                                 | `PATCH /sessions/{sessionId}`                      | `UpdateMetadataRequest` | `Session`                         |
| Read and change its own config                      | `/sessions/{sessionId}/config` (section 3.8)       |                         | `ConfigLayers`                    |
| Delete it                                           | `DELETE /sessions/{sessionId}`                     | —                       | 204                               |
| Read its usage                                      | `GET /sessions/{sessionId}/usage?from=&to=&bucket=&group=` | —               | `UsageRows` (529 §6.2)            |

All but the usage are served by the gateway, which builds the facts as 263 §4.2 and §5.7.9 describe; the usage is the api's (529 §6.7).

- **Create.** In the API, this route (`agt.sessions.create`) is the only way to create a session; a send never creates one. What is not part of the API creates one inside the gateway: a message of an inbox function, the agent's `session_send` tool and a notice, each to a name no session has yet (351 §5.2, §8, §11). A session is created with `harness`, `cwd`, `systemPrompt`, a `config` of its own, an `externalId`, `metadata` and a first `message`, all optional but one: `harness` is required when the `paddock.yaml` of the agent's live version names none, and creating a session without one is then `400 invalid_request`. A session that names none runs the live version's. For `native`, the merged config must include `model` and `permissionMode: "bypass"` to run a turn, not to create the session (261 §7.1). The standalone host and its process protocol (262 §4.5) are not part of the HTTP API or the client SDKs. The system prompt is set only here: no event carries it (261 §7.1), and the session resource does not return it.
  - **Without an external id**, the request creates a session. A `message` is queued in the same append as the session's creation, as its first message.
  - **With an external id no live session has**, the same, and the session has the external id.
  - **With an external id a live session has**, the request creates nothing and returns that session with `created: false`. A `message` is sent to it under the rules of a send (section 3.4): the same message id with the same content is a retry that does nothing and returns the first receipt, and the same id with other content is `409 conflict(message_id_exists)`. The request's other fields, `harness`, `cwd`, `systemPrompt`, `config` and `metadata`, are ignored when they differ from the session's, with no error, and the session is not changed; a client changes its metadata and config with their own routes.
  - **`cwd`** is relative to the workspace or absolute, with or without a first message or its attachments. A path containing NUL is `400 invalid_request` with `details.field` `cwd`. The create does not probe the directory or wake the sandbox to check it, since the directory may be created or removed later. A turn that starts while it is not a directory in the sandbox ends `failed` with reason `harness_failed` and an `error` naming the directory, and takes the messages it was started with; the next message tries again (262 §6.4).
  - **Atomic.** A new session and its first message take effect together or not at all: when the message is refused, for example because its id is a message of another session (`409 conflict(message_id_exists)`), no session is created.
  - **Result.** `CreateSessionResult` is `{session, created, messageId}`: `created` is `true` when this request created the session; `messageId` is the id of the `message`, which paddock has recorded, or `null` without one. Like a send's receipt, it confirms only that the message was taken (section 3.4).
  - **Retries.** A create with a `message` is a message write: it takes no `Idempotency-Key` and stores no receipt, and its message id makes it safe to retry without limit, across processes. The outcome is always one session and one message: a retry finds the message id in the log, with the session that message's append created or the session of the external id (section 5.5). A create without a message is any other write: it takes an `Idempotency-Key` and stores a receipt (section 5.3), so a retry with the same key replays its result. A create with an external id and no message can also be retried without limit, with one session, because the external id finds it.
  - Creating a session needs `agents.send` with a deployment credential, and the `sessions:manage` grant on a client token not narrowed to a session; the same grant covers a first message (section 3.9).
- **External id.** An external id is the app's own id of the session, such as a chat channel's, so an app maps its object to a session and keeps no session id. It is 1 to 500 bytes of UTF-8 with no control characters; any other is `400 invalid_request` with `details.field` `externalId`. It is unique among the agent's live sessions, and freed when its session is deleted. In the API only the create uses it. To the agent it is the session's name: a function, `session_send` and the files in `status/` call the session by it (351 §1).
- **After the create** every message goes through `POST /sessions/{sessionId}/messages` (section 3.4), the one way to send.
- **Get** returns the session resource, `Session`; `GET /sessions/{sessionId}/view` returns it with a consistent snapshot of its view, `SessionSnapshot` (section 4.2). A deleted session can still be read by id, with `deleted: true`.
- **The list** is the project's: one list of the live sessions of the project's agents, in one order with one cursor, each with its `summary` (section 4.1) and its `agentId`. Each `agent=<agentId>` parameter, repeated, narrows it to those agents, at most 100; more is `400 invalid_request` with `details.field` `agent`, and an agent outside the project or the credential's reach is `404 not_found`. Without `agent` it lists every agent of the project. `order` is the fact the list sorts on, newest first: `createdAt` (the default) or `lastActivityAt`, the summary's `lastActivityAt`; ties are broken by session id, and any other value is `400 invalid_request` with `details.field` `order`. Ordered by `lastActivityAt`, a session whose activity changes while a client pages may appear twice or be skipped. A list sorts only on facts paddock produces, and filters only by agent: metadata is the app's, stored and returned, and never a list parameter. Deleted sessions are not listed, nor the sessions of a deleted agent. Listing needs `agents.read`: on each agent named with `agent`, or, without `agent`, once on the project. The project's list takes a deployment credential even when filtered to one agent. A client token gets `403 forbidden` with a `message` naming `agents.read` and explaining that the token cannot reach a project, not that it needs another grant. It reads the sessions of the agents it covers through each agent's list. A page costs one index range however many agents the project has. paddock has no watch of a project's sessions: an app that follows them watches each agent's sessions (section 4.4) or reads the list again.
- **The agent's list** is the same list for one agent, which a client token can read: `GET /agents/{agentId}/sessions` takes `order`, `cursor` and `limit` as the project's list does. A client that shows the sessions and keeps them current reads no page: the agent's session watch begins with them (section 4.4). Listing needs `agents.read` on the agent; a client token narrowed to a session lists only that session.
- **Metadata** is a JSON object with the agent's limits (section 3.1). `PATCH /sessions/{id}` merges `{"metadata": {…}}`, a key set to `null` is removed, and appends `session.metadata.updated` with the keys that changed (261 §9.5.5). The metadata a session is created with is in its `session.lifecycle.created`. paddock stores metadata and gives no key a meaning.
- **Config.** A session's own config may set every Config field (261 §7.2, §7.4), `askUserTimeout` included; section 3.8 has the routes. `session.config.applied` reports individual attempts, not a guarantee that every change took effect. For each new main turn, including manual compaction, paddock checks the effective settings (261 §7.3). A missing route or a rejected model yields `model_unavailable`; an unverifiable Codex default, or failure to confirm a required effort, yields `harness_failed`. The failed turn takes the input without dispatching it, unless the agent's live version is on trial, which tries again and falls back to the last good version (351 §9). Send a new message after correcting the cause. A delivery into a running turn does not start a new turn.
- **`live`** is what the harness last reported it runs, `{facts, checkedAt}`: `facts` are those of 261 §10.3, `model`, `smallModel`, `effort`, `speed`, `permissionMode`, `rules`, `mcpServers`, `marketplaces`, `plugins`, `skills`, `env`, `context` (with its breakdown and memory files), `commands` and `subagents`, and `checkedAt` is when the daemon read them. The daemon reports them when they can change: when the harness starts, after each config apply and at each turn's end (263 §5.4). The server keeps the latest report and serves it in the session's snapshot, `SessionSnapshot.live` of `GET /sessions/{sessionId}/view` (section 4.2) and the watch's first frame, also while the sandbox sleeps or is lost; the daemon is never asked for these facts on a read; it is `null` only for a session that has never reported. A deleted session keeps the last facts it reported, with their `checkedAt`, as its other reads keep its view. Reading them never wakes the sandbox. A query that fails keeps its last answer from the running harness, and a field is `null` until its query first answers. The session watch pushes a `live` frame when they change (section 4.3); the facts are not part of the `Session` resource, so session lists and watches of sessions stay small; no route serves one session's facts alone, and `GET /agents/{agentId}/harnesses` serves the agent's own lists, which no session's facts change (section 3.1). `env` leaves out paddock's own credential variables and shows every secret's variable with a `null` value. `mcpServers` shows every header and env value of a server as `[redacted]` (265 §4.7). The harness's threads and tasks, and the counts of running child threads and tasks, are in the session view (section 4), not repeated here; no fact the harness reports is dropped.
- **Delete** appends `session.lifecycle.deleted`; the log stays. The harness is closed at once, and the session gets no new content. In its view, every turn, thread and task not ended is `killed` with reason `session_deleted`, a pending question becomes `closed`, and a queued input becomes `refused`; the session's watches end with `end` and `reason: "deleted"`. Its external id is freed. A send, a stop or a compact to a deleted session is `404`, as is any other write to it. Deleting needs `agents.send` with a deployment credential, as creating does, or the `sessions:manage` grant on a client token whose scope covers the session: a token of the session's agent, or one narrowed to the session (section 3.9).
- **Replays.** A create without a message, the config and metadata writes and the delete store a receipt, and its replay returns exactly the status and the body of the first response (section 5). A create with a message, the message writes of section 3.4 and the answer of section 3.5 are retried by their message id instead.

### 3.4 Messages, stops and compact

A message goes to the existing session the request names, or to the session its create makes (section 3.3). One request is one append: `session.lifecycle.created` for a create that creates a session, and `message.queued`. How the message reaches the session is 263's.

| Operation                                       | Method and path                                                     | Request          | Response         |
| ----------------------------------------------- | ------------------------------------------------------------------- | ---------------- | ---------------- |
| Send a message                                  | `POST /sessions/{sessionId}/messages`                               | `SendRequest`    | `SendReceipt`    |
| Stop the running turn, a child thread or a task | `POST /sessions/{sessionId}/stop`                                   | `StopRequest`    | `SendReceipt`    |
| Compact the session's context                   | `POST /sessions/{sessionId}/compact`                                | `ControlRequest` | `SendReceipt`    |
| Write a file for a message                      | `PUT /sessions/{sessionId}/messages/{messageId}/attachments/{name}` | the file's bytes | `WrittenAttachment` |
| Write one for the first message of a new session | `PUT /agents/{agentId}/messages/{messageId}/attachments/{name}`    | the file's bytes | `WrittenAttachment` |
| Read an attachment of an input                  | `GET /sessions/{sessionId}/messages/{messageId}/attachments/{name}` |                  | the file's bytes |

All are served by the gateway. The send, the stop and the compaction each need `agents.send` with a deployment credential, and the `sessions:send` or `sessions:manage` grant on a client token whose scope holds the session (section 3.9); a token narrowed to another session of the agent gets `403 forbidden`. Writing a file needs what its message needs: the same for a send, and what creating a session needs for a first message (section 3.3). Reading an attachment needs only read access to the session, as its bullet below says.

- **Send** sends a user message to an existing session; it never creates one, and steering is a send too. Native uses this same send to move a foreground Bash command to the background (262 §4.5); the caller selects no delivery mode. A new session's first message may come with its create (section 3.3), under the same rules.
- **Where a message goes** is paddock's rule, not the caller's choice (261 §3.4): into the main thread's running turn, whoever started it, unless that turn compacts; while the turn waits for a question's answer as well, since Claude Code and Codex take the message into the same turn and read it once the question is answered (261 §8.3). It is queued for the next turn when the running turn compacts (261 §3.6), when the harness refuses the steer or the turn ends before the message arrives (261 §3.3), and when no turn runs; a pending system continuation takes it instead of starting another (261 §4.5). The view records the outcome in `queuedDuringTurn` and `turnId` (section 4.1).
- **Client message id.** `message.messageId` may be supplied, as `msg_` and a ULID, or the SDK mints one. It becomes the id of the `message.queued` and of the `message.accepted` that follows, and of the input in the view, so an app reconciles its optimistic message by id. A message id is unique in the agent's log for its whole life: a send whose id is already in the log is a retry or a conflict (section 5.5). A send, a stop and a compact take no `Idempotency-Key`; their message id is what makes a retry safe.
- **Receipt.** `SendReceipt` is `{messageId, sessionId}`: paddock has recorded the message. What happens to it next (queued, taken by which turn, steered, cancelled, refused) is not in the receipt; the session watch pushes each change of the input (section 4.3).
- **A front end's send.** It opens the session's watch, then sends with a message id it minted, and may show the message at once under that id. The watch pushes the input with the same id at each change of state: `queued`, `accepted` (with the `turnId` that took it, which equals `queuedDuringTurn` when it went into the turn that was running), `cancelled` (by a stop) or `refused` (it will enter no turn); the front end replaces its optimistic copy with it. What it shows follows the watch. When a send fails or its outcome is unknown, it sends again with the same message id, which never makes a second message.
- **Stop** sends a `user.stop` message (261 §3.5) the same way, with an optional client id in `messageId`.
  - Without a `target`, it ends the main thread's running turn (`stopped`, with the foreground child threads in it). A harness that does not respond has its process ended after a grace period, and the turn's `stats` is then `null`. With no turn running, the stop still succeeds and ends no turn (261 §3.5).
  - With `target`, `{threadId}` or `{taskId}`, it stops only that child thread or task: the main thread's turn goes on. `threadId` `main` is `400 invalid_request`. A thread or task id is 1 to 255 bytes of UTF-8 without control characters. The gateway does not check that the target exists or runs, which is the harness's fact (261 §6.1): a stop of a target that is not running is accepted and does nothing else, so a retry, or a second stop, is harmless. The stop's `message.accepted` is on the target's thread; the target's end (`stopped`) carries the stop's actor and the stop's accepted event as cause. A harness that refuses the stop writes nothing, and the target stays `running` in the view; Claude Code refuses a stop of a workflow agent, which it stops only with its workflow (262 §4.2).
  - `cancelQueued` says whether the stop also cancels every message queued in the session when the stop is taken, each with `message.cancelled` (reason `stopped`) and the input `cancelled` in the view; a message queued after the stop is not affected. Left out, it is `true` for a stop without a `target` and `false` for a stop with one, the same as sending that value. So `{cancelQueued: false}` ends the running turn and lets the next turn take the queued messages, and `{target, cancelQueued: true}` stops the target and clears the queue. A retry of a stop compares the value it resolves to (section 5.5).
  - A sleeping sandbox is woken for a stop as for any queued message.
- **Compact** sends a `user.compact` message (261 §3.6) the same way, with an optional client id in `messageId`. Once the main thread is idle, it runs as its own turn, with origin `user`, that compacts the conversation's context, ahead of the user messages still queued behind it; queued system notices still go first into the next turn, and a message sent while another turn runs still goes into that turn. The compacting turn takes no other message. It holds a `session.context.compacted` item with trigger `manual`, and ends `failed` when the harness refuses, for example when there is nothing to compact.
- Every queued message wakes a sleeping sandbox, and so does a stop.
- **Attachments.** A send, and the first message of a create, may carry files. The client writes each file before the message, with a `PUT` whose body is the file's bytes and whose `Content-Type` is its media type (`application/octet-stream` when there is none), under the message id that the message will have: under the session for a send, and under the agent for the first message of a create, whose session is not there yet. The answer, `WrittenAttachment`, is `{name, mediaType, size, sha256}`. The message, sent with that `messageId`, holds the answers in its `attachments`, in the order in which the agent is to see the files. Stops and compactions take no files.
  - **Limits.** A message has at most 10 attachments and no two of one name; more, or a second one of a name, is `400 invalid_request` (field `attachments`), and a message with attachments and no `messageId` is `400 invalid_request` (field `messageId`). A file and the files of a message together have size limits, by default 20 MiB a file and 32 MiB together (section 2.9); beyond them the answer is `413 payload_too_large`, which a file whose `Content-Length` is over the limit gets before any of it is read. A name is 1 to 255 bytes of UTF-8, without `/` or NUL, not `.` or `..`; a media type is `type/subtype` with well-formed parameters, if any: the parameters are dropped and the type is lowercased, so `Text/Plain; charset=utf-8` is kept as `text/plain`. Both are taken as given otherwise, and anything else is `400 invalid_request` (field `name` or `Content-Type` of a file's write, and `attachments` of a message). The text may be empty when the message has attachments.
  - **Where they go.** The files are written to `/home/user/workspace/.paddock/attachments/<messageId>/<name>`, a directory only the message owns, so attachments of different messages never collide. Paddock writes nowhere else, writes no `.gitignore`, and never deletes the files: a cancel, a refusal or a session's delete leaves them, and so do files whose message was never sent. Once written they are workspace files like any other, which the agent's tools, the files API, a recreate or a rollback may change or remove.
  - **Writing.** A write wakes a sleeping sandbox and waits for it. The file takes its name once it is whole: a write that breaks off leaves nothing under the name, and what it leaves beside the message's directory when the sandbox service dies with it, a file `.<messageId>-…`, is removed by the next write for the message. Until the message is sent a file may be written again, which replaces it. From then on the files are the message's: a write of the same file (name, media type, size and SHA-256) is not carried out and gets the same answer, so a client that lost an answer may begin again with its first file, and any other file is `409 conflict(message_id_exists)`. The gateway looks for the message before it reads the body and again when it has all of it, so a slow write that ends after its message was sent replaces nothing. A lost sandbox is `409 conflict(sandbox_lost)`, a sandbox whose wake failed `503 unavailable` (reason `wake_failed`), a sandbox that does not wake in time `503 unavailable` (reason `provider_unreachable`), a full workspace `507 insufficient_storage`, a path on the way that is not a directory (such as `.paddock` being a file) `409 conflict(file_type)`, which a retry cannot fix, and only an unknown failure `500 internal`.
  - **Sending.** The message's `user.text` content holds each attachment's name, path, media type, size and SHA-256, never its bytes. The gateway takes these facts from the message as the client gives them, except the path, which follows from the message id and the name. It does not look for the files, so the message does not wait for the sandbox; a file that is not there as the message says is `unavailable` when it is delivered. The rules of a message id hold for the attachments too (section 5.5): the same ones in the same order are a retry, others are `409 conflict(message_id_exists)`.
  - **Delivery.** When a turn takes the message, in a new turn or a steer, the daemon hands each attachment to the harness (262 §4.1): natively when the adapter declares its media type and its size is within the adapter's limit, and the file is still there with the digest sent; by path otherwise; `unavailable` when the file is gone or changed. Every way ends the text the harness gets with an empty line and one `Attachment: <absolute path>` line per attachment, in order; the view's text stays the text sent. Several messages taken by one turn each follow these rules, except on Pi, which takes one prompt per turn: there the texts are joined and the native attachments of all the turn's messages follow the joined text (262 §4.1). Each attachment's delivery is a fact of the input in the view (section 4.1), set when a turn takes it.
  - **Read.** `GET /sessions/{sessionId}/messages/{messageId}/attachments/{name}` returns an attachment's bytes, ranged like a file read (section 3.6). Any credential that reads the session may read it, a client token with no grant included; a deployment credential needs `agents.read`. A message that is not the session's, a missing attachment or a file that is gone is `404`; a file whose content is no longer the content sent, or that is no longer a regular file, is `409 conflict` (reason `attachment_changed`). The gateway streams the file through its digest check and holds at most the range it serves. It wakes a sleeping sandbox like a file operation, and a lost one is `409 conflict(sandbox_lost)`.

### 3.5 Questions

A question request is pending from its `session.question.asked` until it is answered or its turn ends (261 §8.2). The pending requests are in the session's `summary.pendingQuestions`, and each is a `session.question.asked` item in the turn that asked it (section 4.1). Section 6 defines the answer.

| Operation                   | Method and path                                            | Request         | Response       |
| --------------------------- | ---------------------------------------------------------- | --------------- | -------------- |
| Answer or dismiss a request | `POST /sessions/{sessionId}/questions/{questionId}/answer` | `AnswerRequest` | `SendReceipt`  |

Served by the gateway. It returns a `SendReceipt` for the answer's `messageId`; the question's new state is on the session watch. A dismissal is the same route with `dismiss: true`.

### 3.6 Files

The files API reads and writes the agent's sandbox, the same files the agent works on. It is served by the api and carried out by the runtime through `paddockd sandbox` (263 §6.6). A file operation wakes a sleeping sandbox and holds it for the hold period (261 §5.1).

| Operation                         | Method and path                                    | Request / response      |
| --------------------------------- | -------------------------------------------------- | ----------------------- |
| List a directory                  | `GET /agents/{agentId}/files?path=&recursive=`     | `FileEntryPage`         |
| Read a file (ranged with `Range`) | `GET /agents/{agentId}/files/{path}`               | the bytes               |
| Write a file                      | `PUT /agents/{agentId}/files/{path}`               | the bytes → `FileEntry` |
| Delete a file or directory        | `DELETE /agents/{agentId}/files/{path}?recursive=` | 204                     |

A relative path is under the workspace; an absolute one names any place in the sandbox. Every path in an answer is absolute, here and in a file watch. On the local provider the sandbox is the agent's directory on the developer's machine (395 §7.3), and the commands that run there are processes of the machine that print the machine's paths (265 §8.3). There an absolute path is read one way everywhere it is accepted, in the files API, a file watch (section 7.6) and the `cwd` of a session (section 3.3), an exec (section 7.4) or a terminal (section 7.5): a path already inside the agent's directory, spelled by its real path as the commands print it or through a symlink in the path the server's `--home` was given, is used as it is, and any other is read inside it, so `/home/user/workspace` is that directory's `home/user/workspace`. No path leads outside the agent's directory, and the paths the files API and a file watch return are sandbox paths, such as `/home/user/workspace/app`. On every other provider the sandbox's `/` is the machine's, and an absolute path is the same path either way. A read and a write of a path that is a symbolic link act on the file it leads to; a delete removes the link. A list is in byte order of the entries' paths, and `paddockd sandbox` walks only as far as the page needs, so each page of a recursive list of a large tree costs one page. A path of the wrong type is `409 conflict(file_type)`, a full workspace `507 insufficient_storage`; a sandbox that does not wake and a lost one fail as section 7.7 says. Every operation that reaches the sandbox, the files API, attachments and the sandbox primitives, maps these runtime conditions to the same errors. A file watch is a sandbox primitive (section 7.6), at its own path, so a file of any name is read like any other. Moving and searching files are exec (`mv`, `rg`, `find`; section 7.4). A browser that shows a file in a `<video>` or `<img>` element reads it with `fetch` and the `Authorization` header and shows it from a blob URL.

### 3.7 Sandbox primitives

Section 7 defines them. Served by the api, carried out by the runtime and `paddockd sandbox`.

| Operation              | Method and path                                                   | Request / response                        |
| ---------------------- | ----------------------------------------------------------------- | ----------------------------------------- |
| Run a command          | `POST /agents/{agentId}/exec`                                     | `ExecRequest` → a stream                  |
| Open a terminal        | `PUT /agents/{agentId}/terminals/{terminalId}`                    | `OpenTerminalRequest` → `Terminal`        |
| List terminals         | `GET /agents/{agentId}/terminals`                                 | `TerminalList`, every terminal            |
| Get a terminal         | `GET /agents/{agentId}/terminals/{terminalId}`                    | `Terminal`                                |
| Attach to a terminal   | `GET /agents/{agentId}/terminals/{terminalId}/attach` (WebSocket) | frames (section 7.5)                      |
| Close a terminal       | `DELETE /agents/{agentId}/terminals/{terminalId}`                 | 204                                       |
| Watch for file changes | `GET /agents/{agentId}/file-watch?path=`                          | `text/event-stream` (section 7.6)         |

### 3.8 Config

An agent's config is the `config` of its live version's `paddock.yaml` (351 §2.2), and every session of the agent runs it. A session may have a config of its own, which covers the agent's for that session alone and is not in the agent's directory (261 §7.1). Both have the same routes:

| Operation | Method and path, under `/agents/{agentId}` or `/sessions/{sessionId}` | Request | Response |
| --- | --- | --- | --- |
| Read the config | `GET …/config` | — | `ConfigLayers` |
| Change it | `PATCH …/config` | `ConfigPatch` | `ConfigLayers` |

The agent's are served by the api, and the write takes `?resetSessions=`; a session's are served by the gateway.

- **A write on the agent is a commit** of the developer: it changes `paddock.yaml`, and for a skill the files under `skills/<name>/`, on top of the live version (351 §12.1). The checks of every commit apply, and one that fails is `400 invalid_request` with the text the agent would read. A write that changes nothing makes no commit.
- **A write on a session** changes only that session's own config and appends `session.config.updated`.
- **Merging.** A single-valued field and `rules` take the session's value when it has one, else the agent's. `env` merges by key: the session's key wins, and a key it sets to the empty string is cleared. The four lists, `mcpServers`, `plugins`, `skills` and `marketplaces`, merge by entry name. `Session.config` and `ConfigLayers.merged` are the merged, desired config; a session's `live` facts say what the harness actually runs, and win where the two differ (section 3.3).
- **Reading.** `ConfigLayers` holds the agent's config, the session's own (`null` on an agent's route) and both merged. A client tells from it whose an entry is: a session's own can be removed on the session's routes, and the agent's can only be turned off there. A skill has its files here. `Session.config` names each skill with its switch and without its files, `files: {}`: a session is in every list and is sent whole each time that it changes, and a skill may have megabytes.
- **`PATCH …/config`** takes a `ConfigPatch`: the Config fields, each optional. A field left out is unchanged, and a patch with no field is `400 invalid_request`. A field that is not a list and is set to `null` loses its value: on an agent, so that the harness's default applies, and on a session, so that the agent's value applies again; when there is none, the request succeeds and changes nothing. `rules` and `env` replace the whole value: `env` gives the complete set of keys, and a key that was there and the patch leaves out is removed. On an agent and a session alike, the name of a variable in `env` is up to 128 letters, digits and `_`, does not start with a digit and is none of paddock's own (351 §2.2), and its value is plain text of at most 16 KiB that refers to no secret (265 §4.2); any other variable is `400 invalid_request` with its path in `details.field`, such as `env.TOKEN`, and in a create `config.env.TOKEN`. `harness` and `systemPrompt` are not Config fields: a session's are fixed when it is created (261 §7.1), an agent's default harness is `harness` in `paddock.yaml`, and naming either here is `400 invalid_request`.
- **Entries.** The lists `mcpServers`, `plugins`, `skills` and `marketplaces` are changed by name: each is an object with an entry's name as the key, and an entry that is not named is unchanged. What stands under a name is one of three:
  - The entry without its name is added, or takes the place of the one of that name: an MCP server's `{kind: "stdio", command, args, env}` or `{kind: "http", url, headers}`, a plugin's `{source}`, a skill's `{files}`, a marketplace's `{source}`, each with an optional `enabled`, `true` when left out (a marketplace has none); `enabled` set to `null` is `400 invalid_request`. An MCP server's `args`, `env` and `headers` set to `null` mean none, as when left out; a plugin's `source` set to `null` is the harness's default source.
  - `null` removes the entry of that name; when there is none, nothing changes. On a session it removes only the session's own, full or enabled-only, and the agent's of the same name applies again: removing is not turning off.
  - `{enabled}` alone turns the entry on or off. On an agent it changes the entry's `enabled` in `paddock.yaml`. On a session it changes the session's own entry of that name, or, when only the agent has the name, adds an enabled-only one: this is how a client turns off, for one session, an MCP server or a plugin its agent has. When nothing has the name it is `404 not_found`. Only MCP servers, plugins and skills have the switch (261 §7.2).

  An entry that is not valid is `400 invalid_request` with its whole path in `details.field`, such as `mcpServers.github.url`, and in a create `config.mcpServers.github.url`.
- **Enabled-only entries.** A session's own config may hold, in the three lists with a switch, an entry that gives only `{name, enabled}` for a name the agent's config has. The definition stays the agent's, so a later change of it applies: when a commit changes the URL of an MCP server, the new URL applies and the switch stays the session's. A session's create may give them too, `{enabled}` under the name; a name the agent's config does not have is `404 not_found` there too. When the agent's config no longer has the name, an enabled-only entry acts on nothing: the merged config has no such name and the harness does not get it. The entry stays, and acts again once the agent's config has the name again; `ConfigLayers` lists it in `session` while `merged` lacks the name, so a client sees that it is orphaned and removes it with `null`.
- **One call, one change.** Each write is atomic, however many fields and entries it names. The view shows an agent's as one `agent.commit.accepted` marker, and a session's as one `session.config.updated` marker with the session's own config before and after, each whole (261 §9.5.3). Each affected session then records a `session.config.applied` marker with what it runs from then on, what its harness had, and what it refused (261 §9.5.4). A message that starts a new turn waits until a config change being applied has finished (261 §7.3).
- **`resetSessions`** is a parameter of the agent's writes only, `false` by default. Without it, a session that set the same field, or has an entry of the same name, keeps its own, so a value a person chose in a session is never replaced behind them. With the agent's `model` at A and one session's at B, `PATCH /agents/{id}/config` with `{"model": "C"}` leaves that session on B, and the sessions with no `model` of their own run C; with `resetSessions=true` the write also clears, in the same transaction, each session's own value of the same field, or its entry of the same name, enabled-only entries included, and that session runs C. Each session it changes gets a `session.config.updated`.
- **MCP.** A remote MCP server's URL is `https`, or `http` to a loopback host (section 9.1). A server that fails to start does not fail the config change: the failure is in `live.facts.mcpServers[].state` as `failed`, and in the view's `session.harness.changed` marker (261 §7.5). `live` shows every header and env value of a server as `[redacted]` (265 §4.7).

### 3.9 Tokens and projects

An app's backend holds the deployment credential. A browser or an app on a phone must not, so the backend gives it a short-lived **client token**, minted with the server SDK, for a set of agents of one project, or for one session. paddock has no users of the app, so only the app's backend can decide whether a person may reach an agent or a session and what they may do there; it decides when it mints the token.

A token is never scoped to a project. The client SDK serves an app's end users, and what they work with is agents and sessions. A project is paddock's and the operator's unit: it groups agents, templates, providers and keys. So the project's own data, the session list across its agents (section 3.3), its model catalog (section 3.2) and its usage (529 §6.4), is read by the app's backend with the server SDK and a deployment credential; a client token is `403 forbidden` on those routes.

| Credential            | Holder                       | Scope                                                                              | Created by                                                                                                                                   |
| --------------------- | ---------------------------- | ---------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------- |
| Deployment credential | A backend, the CLI           | What the deployment's auth plugin allows its identity, project by project (371 §3) | The deployment: the default plugin's one secret is generated with the deployment (371 §3.7); a deployment with its own plugin issues its own |
| Client token          | A browser, an app, a watcher | A set of agents of one project, or one session, with its grants                    | `POST /projects/{projectId}/tokens`                                                                                                          |

| Operation             | Method and path                 | Request                    | Response      |
| --------------------- | ------------------------------- | -------------------------- | ------------- |
| Create a client token | `POST /projects/{projectId}/tokens` | `CreateClientTokenRequest` | `ClientToken` |

Served by the api, with a deployment credential. A token has one of two scopes, set by the request's `agents` or `session`; the request gives exactly one of them, and a request with neither is `400 invalid_request` with `details.field` `agents`:

- **A set of agents**, with `agents`, 1 to 100 agents of the project; more is `400 invalid_request` with `details.field` `agents`, and an agent that is not a live agent of the project is `400 invalid_request` with `details.field` `agents`. Duplicates count once.
- **One session**, with `session`: the session and its agent, which paddock finds. A session that is not one of the project's is `400 invalid_request` with `details.field` `session`; a deleted session of the project is accepted. `session` with `agents` is `400 invalid_request` with `details.field` `agents`.

Creating a token asks the auth plugin, for each agent the token covers, for `agents.read` on that agent and, for each grant, the action below on that agent; for a token narrowed to a session, the agent is the session's. So a token never holds more than its minting identity may do (371 §3.4):

| Grant             | Allows                                                                                                                                                       | The identity's action |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ | --------------------- |
| `sessions:send`   | The conversation actions on a session: sends and the files written for them, stops of the turn, threads and tasks, compacts, answers and dismissals          | `agents.send`         |
| `sessions:manage` | Everything `sessions:send` allows; creating a session (not a token narrowed to a session), with or without a first message and its files; changing a session's metadata and its own config; deleting a session | `agents.send`         |
| `files:read`      | Listing and reading files, and file watches, anywhere in the sandbox. Not for a token narrowed to a session                                                  | `agents.files.read`   |
| `files:write`     | Writing and deleting files, anywhere in the sandbox. Not for a token narrowed to a session                                                                   | `agents.files.write`  |
| `terminal`        | Terminals and exec, which run the same commands in the sandbox. Not for a token narrowed to a session                                                       | `agents.sandbox`      |
| `usage:read`      | Reading usage: each covered agent's (not a token narrowed to a session) and each covered session's (529 §7)                                                  | `usage.read`          |

`grants` is a list of these; any other name is `400 invalid_request` with `details.field` `grants`. `files:read`, `files:write` and `terminal` are only for a token for agents, because the sandbox with its files is the agent's, not a session's: with `session`, each is `400 invalid_request` with `details.field` `grants`, and the message names the grant. `ttlSeconds` is 60 to 86400, 3600 by default. The route stores no receipt: a retry creates a second token, and both expire (section 5.3).

**What a token may do.** A token reaches the agents it covers, and one rule covers every combination of scope and grants: an agent it does not cover does not exist for the token, so every call on it is `404 not_found`; within its agents, a session outside a narrowed token's scope is `404 not_found` on a read, left out of a list or a watch, and `403 forbidden` on a write; and a call without its grant is `403 forbidden`. With no grant, every token may read each agent's resource with its sandbox's state and follow its agent watch; each covered agent's session list and session watch, where a narrowed token gets only its own session; within its scope, the session resources, their summaries, their live facts, their configs and their views; and each covered agent's model catalog (section 3.2) and harnesses (section 3.1). Each grant applies to every agent the token covers. Every other call needs its grant. A session's create and the sandbox, files included, are the agent's, so a token narrowed to a session gets `403` there. A token never reaches projects at all, their session list and watch, model catalog and usage included, nor templates, either kind of provider, secrets, the agent's config, its commits, the files of its directory, its inbox, its deletion, token creation or the raw events and stream (section 4.5): those take a deployment credential, and a token is `403 forbidden` there. A token reads the agent's config through the session's `ConfigLayers`, and writes only the session's own.

A `files:read` or `files:write` grant covers the whole sandbox. An app that must limit a browser to part of it serves those files through its own backend, which holds the deployment credential and applies its own policy; paddock does not check paths per token, which would mean guarding every path in the sandbox against symlinks that lead out of it.

A token has an **author**, `{id, name?}`, the person it acts for, given in the `author` field when it is created: its writes are recorded with the `user` actor of that author (section 2.5). The author of a token is only that field: a token's create with a `Paddock-Author` header is `400 invalid_request` with `details.field` `Paddock-Author`. A watcher of another agent holds a token with no grants: it can read and follow, and can neither send nor touch files.

**Lifetime.** A token is signed by paddock and checked by paddock (265 §5); it cannot be revoked by itself. It is valid until it expires, `401 unauthenticated(expired)` after, and stops reaching an agent at once when that agent is deleted, after which the agent's routes answer `404`; it keeps reaching its other agents. A token narrowed to a deleted session stays valid until it expires: it still reads the session and its view, with `deleted: true`, and its writes get `404`, as a deployment credential's writes to a deleted session do (section 3.3). An app keeps its tokens' lifetimes short and lets the SDK refresh them (section 8.3), which bounds how long a change of its own permissions takes to apply. A token outlives a revocation of the credential that minted it; the plugin cannot end it (371 §3.6). A watch or a terminal connection whose token expires is reconnected by the SDK with a new token, from where it was (sections 4.3, 7.5).

**Projects.** paddock knows projects, the identities its auth plugin returns, and client tokens, and nothing of users, organizations, tenants or sign-in (371 §1.1). A project is the unit of isolation: nothing in one project references anything in another, and an agent, a template or a provider belongs to the project it was created in for life (371 §2).

| Operation                    | Method and path                | Request  | Response        |
| ---------------------------- | ------------------------------ | -------- | --------------- |
| Create a project             | `POST /projects`               | `{name}` | `Project`       |
| List the identity's projects | `GET /projects`                | —        | `ProjectPage`   |
| Get a project                | `GET /projects/{projectId}`    | —        | `Project`       |
| Rename a project             | `PATCH /projects/{projectId}`  | `{name}` | `Project`       |
| Delete an empty project      | `DELETE /projects/{projectId}` | —        | 204             |
| Read its usage               | `GET /projects/{projectId}/usage?from=&to=&bucket=&group=&agent=` | — | `UsageRows` (529 §6.4) |

Served by the api, with a deployment credential; a client token is `403 forbidden` there, the usage included. Reading the usage needs `usage.read` (529 §7).

- **Names** are 1 to 200 characters; another length is `400 invalid_request` with `details.field` `name`. A rename changes only the name.
- **Which projects.** `GET /projects` lists the projects that exist among the auth plugin's `Projects(identity)` (371 §3.4), newest first, and needs no action of its own; `GET /projects/{projectId}` reads one of them. A project outside `Projects(identity)` is `403`; one inside it that does not exist is `404`. Create needs `projects.create`, rename `projects.update`, and delete `projects.delete`.
- **Receipts.** Create, rename and delete store a receipt (section 5), so a retry with the same `Idempotency-Key` while the receipt is kept (section 5.3) gets the same answer.
- **Only an empty project can be deleted.** A project is empty when it holds no agent that is not deleted (an agent counts as deleted once its delete succeeded), no template (and so no template version), no model provider and no sandbox provider instance. Anything else is `409 conflict(project_not_empty)`, with `details.contents` naming the kinds it still holds, of `agents`, `templates`, `modelProviders` and `sandboxProviders`. Secrets do not count by themselves: they belong to agents and go with them. A delete removes the project and its usage (529 §4), and nothing else in it; the caller deletes each of those first.
- **A deleted agent's sandbox.** After an agent is deleted its sandbox may still be on its instance, one of the instance's `orphans` (395 §3.10). It does not hold the instance's delete, which succeeds and leaves it where it is, nor the project's. On an SSH instance it keeps another agent off the machine until it is deleted, with a `409 conflict(sandbox_provider_in_use)` naming the deleted agent that is not stored (section 5.4).
- **Consistency.** A delete is linear with every other request: once it succeeded, every request under the project's path is `404`. A create in the project, of an agent, a template version, a model provider or a sandbox provider instance, either finishes before the delete, which then finds the project not empty, or fails after it with `404`.

### 3.10 What the API does not have

The routes of sections 3, 4 and 7 are the whole public API. In particular:

- No route sends to an agent rather than to a session, and no send creates a session: a session is created only by `POST /agents/{agentId}/sessions` (section 3.3).
- No route wakes a sandbox, puts it to sleep or changes it; the only sandbox operation is the recreate of a lost one (section 3.1).
- No route stops a thread or a task by its own path: a stop names its `target` (section 3.4).
- No route reads or writes a session's files: files are the agent's (section 3.6), and a client token for agents reaches them with its `files:read` or `files:write` grant.
- No route returns a secret's value, a model provider's key or a client token after its create (sections 3.1, 3.2, 3.9).
- No route returns a single model call or sandbox run: usage is served summed (529 §4).
- No route puts a new version of a template into an agent: the agent, or a commit of the developer, does (351 §10).
- No route runs a schedule ahead of its time (351 §12.1).

### 3.11 Types

The public types are proto messages in `paddock.public.v1` (`api/proto/paddock/public/v1/`), written in JSON by the log codec. Below they are written as that JSON, in TypeScript notation, which is also how the JS SDK exports them, under the same names (section 8.1): a field typed `T | null` is always present and `null` when unset, and a field marked `?` may be left out of a request and is left out of an answer while unset. No request body but a client token's carries an author: a write's author is the `Paddock-Author` header (section 2.5), which the SDK sends from `AuthorOption` (section 8.4). They use the 261 types of `paddock.core.v1` by name: `Config`, `Message`, `Actor`, `Event`, `LiveFacts`, `Question`, `QuestionAnswer`. A list of `T` is `TPage`, `{data: T[], nextCursor: Cursor | null}`, `EventPage` included (section 4.5). An enum-like string carries the `(paddock.values)` option that lists its values (section 8.1). A create's `config` is a `LayerConfigInput`: the config in the same shape the routes of section 3.8 write it, by name, so one config is written one way at the create and after it. The types of commits and of inbox entries and events are 351 §12.2's. The session view's types are in section 4.1.

```ts
// ---- Projects ----

interface Project {
  id: string;
  name: string;
  createdAt: string;
  updatedAt: string;
}

// ---- Agents ----

interface Agent {
  id: string; // agt_ and a ULID
  projectId: string;
  commit: string; // the live version of its directory (351 §4)
  selfEdit: boolean; // whether its own commits take effect
  template: TemplateRef | null; // null for a bare agent
  metadata: Metadata;
  sandboxProvider: string; // a project instance's "sbp_…" id or a deployment instance's name: the next sandbox create uses it
  idleSleepSeconds: number | null; // the agent's own; null: the instance's applies
  sandbox: AgentSandbox; // read-only (section 3.1)
  createdAt: string;
}
interface TemplateRef {
  name: string;
  version: number; // the version the agent has: the newest in the history of its live version
  latest: number; // the template's newest version
}
interface AgentSandbox {
  state: "sleeping" | "awake" | "lost";
  provider: string; // the instance the current sandbox lives on
  scope: "deployment" | "project"; // the scope of that instance
  holds: Array<"exec" | "pty" | "activity" | "commit" | "setup"> | null;
  idleSleepSeconds: number; // effective: the agent's own, else the current instance's
}
type Metadata = { [key: string]: unknown }; // the app's JSON (google.protobuf.Struct); stored, never interpreted
type Harness = "claude-code" | "codex" | "pi" | "native" | (string & {});
interface Author {
  id: string;
  name?: string;
} // the person a write is made for: a client token's author, or a deployment credential's Paddock-Author header (section 2.5)

interface CreateAgentRequest {
  id?: string; // agt_ and a ULID; minted when left out
  template?: string; // "name@N", or "name" for the latest version; left out: a bare agent
  metadata?: Metadata;
  config?: LayerConfigInput; // a commit on top of the template's files; {enabled} alone turns an entry of the template on or off
  secrets?: { [name: string]: AgentSecretInput }; // every name the template lists, and any other
  sandboxProvider?: string; // a project instance's "sbp_…" id or a deployment instance's name; left out: the deployment's default instance
  idleSleepSeconds?: number; // 300 to 86400, or 0 for never; left out: the instance's applies
  selfEdit?: boolean; // left out: true
}
interface UpdateAgentRequest {
  metadata?: Metadata; // merged by key; null removes a key
  sandboxProvider?: string;
  idleSleepSeconds?: number | null; // null removes the agent's own, so the instance's applies
  selfEdit?: boolean;
}

// ---- Secrets ----

interface AgentSecretInput {
  value: string;
  hosts?: SecretHost[];
} // hosts: left out, or non-empty; never null
interface SecretHost {
  host: string;
  header?: string; // default "Authorization"
  auth?: "bearer" | "basic" | "raw"; // default "bearer" for Authorization, else "raw"
  username?: string; // required with "basic"
}
interface SecretInfo {
  name: string;
  setAt: string;
  hosts: SecretHost[] | null; // null: a plain environment variable. The value is never returned
}

// ---- Config ----

interface ConfigLayers {
  agent: Config; // the config of the agent's live version
  session: LayerConfig | null; // the session's own; only on a session's routes
  merged: Config; // a session's: Session.config with the files of its skills; an agent's: equals agent
}
interface EnabledOnlyEntry {
  name: string;
  enabled: boolean;
} // only in a session's own config
interface LayerConfig extends Omit<Config, "mcpServers" | "plugins" | "skills"> {
  mcpServers: Array<MCPServerConfig | EnabledOnlyEntry>;
  plugins: Array<PluginConfig | EnabledOnlyEntry>;
  skills: Array<SkillConfig | EnabledOnlyEntry>;
}
interface ConfigPatch {
  // null removes a value or an entry; a list is changed by entry name, and {enabled} alone turns an entry on or off
  model?: string | null;
  smallModel?: string | null;
  effort?: Effort | null;
  speed?: Speed | null;
  permissionMode?: PermissionMode | null;
  rules?: Rules | null; // replaces the rules as a whole
  env?: { [key: string]: string } | null; // replaces the env as a whole
  askUserTimeout?: number | null; // seconds
  mcpServers?: { [name: string]: MCPServerInput | { enabled: boolean } | null };
  plugins?: { [name: string]: PluginInput | { enabled: boolean } | null };
  skills?: { [name: string]: SkillInput | { enabled: boolean } | null };
  marketplaces?: { [name: string]: MarketplaceInput | null };
}
type MCPServerInput =
  | {
      kind: "stdio";
      command: string;
      args?: string[] | null;
      env?: { [k: string]: string } | null;
      enabled?: boolean;
    }
  | { kind: "http"; url: string; headers?: { [k: string]: string } | null; enabled?: boolean };
interface PluginInput {
  source: string | null;
  enabled?: boolean;
}
interface SkillInput {
  files: { [path: string]: string };
  enabled?: boolean;
}
interface MarketplaceInput {
  source: string;
}
interface LayerConfigInput extends ConfigPatch {
  // a create's config: a field left out or null is not set, but env is never null; {enabled} alone is for an entry of
  // the template (an agent's create) or of the agent (a session's create), and an entry is never null
}

// ---- Sessions ----

interface Session {
  id: string; // ses_ and a ULID
  agentId: string;
  externalId: string | null; // the app's own id of the session, unique among the agent's live sessions
  harness: Harness; // fixed for the session's life
  cwd: string | null;
  metadata: Metadata;
  config: Config; // the desired config: the agent's and the session's own merged, each skill without its files (section 3.8)
  createdAt: string;
  deleted: boolean;
  summary: SessionSummary; // section 4.1
}
interface SessionLive {
  facts: LiveFacts; // the harness's answers to the live facts' queries (261 §10.3)
  checkedAt: string; // when the daemon read them
}
interface AgentHarnesses {
  harnesses: AgentHarness[]; // one per harness: claude-code, codex, pi, native
}
interface AgentHarness {
  harness: Harness;
  commands: Command[] | null; // null only before the first probe; every harness reports a list, possibly empty
  subagents: Subagent[] | null; // null: not probed yet, or the harness has no subagents
  checkedAt: string | null; // when the daemon's harness probe read the lists; null until the first probe
}
interface CreateSessionRequest {
  externalId?: string;
  harness?: Harness; // required when the live version's paddock.yaml names none
  cwd?: string; // the harness's working directory: relative to the workspace, or absolute; unset: the workspace
  systemPrompt?: string; // fixed for the session's life; carried by no event, never returned
  config?: LayerConfigInput; // the session's own config
  metadata?: Metadata;
  message?: SessionMessage; // the first message; to the existing session when the external id finds one
}
interface SessionMessage {
  messageId?: string; // msg_ and a ULID; minted when left out
  text: string;
  metadata?: Metadata;
  attachments?: WrittenAttachment[]; // the files written for the message, each as its write answered (section 3.4); needs messageId
}
interface WrittenAttachment {
  name: string;
  mediaType: string;
  size: number;
  sha256: string;
}
interface CreateSessionResult {
  session: Session;
  created: boolean; // false when the external id found a live session
  messageId: string | null; // the message's id when the request had one
}
interface UpdateMetadataRequest {
  metadata: Metadata;
} // merged by key; null removes

// ---- Sends ----

interface SendRequest {
  message: SessionMessage;
}
interface ControlRequest {
  messageId?: string;
} // a compact; a stop also takes target
interface StopRequest extends ControlRequest {
  target?: { threadId: string } | { taskId: string }; // left out: the main thread's running turn
  cancelQueued?: boolean; // left out: true without a target, false with one
}
interface SendReceipt {
  messageId: string;
  sessionId: string;
} // recorded; its fate is on the watch

// ---- Questions ----

type AnswerRequest = { messageId?: string } & ( // messageId: msg_ and a ULID; minted when left out
  | { answers: { [questionId: string]: QuestionAnswer } } // a question left out gets the empty answer
  | { dismiss: true }
);

// ---- Tokens ----

type Grant = "sessions:send" | "sessions:manage" | "files:read" | "files:write" | "terminal" | "usage:read";
interface CreateClientTokenRequest {
  agents?: string[]; // narrows the token to these agents of the project, at most 100
  session?: string | null; // narrows the token to one session of the project; not with agents
  author: Author; // the person the token acts for; its writes are recorded with this user actor
  grants: Grant[];
  ttlSeconds?: number | null; // 60 to 86400; default 3600
}
interface ClientToken {
  // its value is returned only here
  token: string; // pdk_at_ and a JWT
  id: string; // tok_ and a ULID
  projectId: string;
  agents: string[]; // the agents it is narrowed to; the session's agent for a token narrowed to a session
  session: string | null;
  grants: Grant[];
  author: Actor;
  expiresAt: string;
}

// ---- Templates ----

interface Template {
  // a template's latest version
  name: string;
  version: number;
  harness: Harness;
  model: string | null;
  description: string | null;
  digest: string;
  createdAt: string;
  message: string | null; // what the publisher said changed
}
interface TemplateVersion extends Template {
  secrets: Array<{ name: string; description: string | null }>; // the ones its paddock.yaml lists
}
interface CreateVersionResponse {
  version: TemplateVersion;
  created: boolean;
}

// ---- Models and model providers ----

interface Model {
  name: string;
  provider: string; // the model provider's name
  scope: "deployment" | "project"; // where the provider is configured: the deployment's file or the project
  contextWindow: number | null;
  maxInputTokens: number | null;
  maxOutputTokens: number | null;
  efforts: string[] | null;
  defaultEffort: string | null;
  speeds: string[] | null;
}
interface ModelProvider {
  name: string;
  kind: "anthropic" | "openai" | "gemini"; // the vendor's API: Anthropic Messages, OpenAI Responses, or the Gemini API
  baseUrl: string | null; // the provider's own origin URL; null for the kind's official address
  keyPreview: string; // the key's first 4 and last 4 characters
  models: Array<{ id: string }>; // a config names one as "<name>/<id>"
  status: "ok" | "failing"; // whether the key worked when last seen (section 3.2)
  lastError: string | null; // the vendor's answer, while failing
  statusChangedAt: string; // when status took its current value
  createdAt: string;
  updatedAt: string;
}
interface CreateModelProviderRequest {
  name: string;
  kind: ModelProvider["kind"];
  baseUrl?: string;
  apiKey: string;
  models: string[];
  testModel?: string;
}
interface UpdateModelProviderRequest {
  // PATCH: a field given replaces the stored one, a field left out keeps it; null is 400
  baseUrl?: string;
  apiKey?: string;
  models?: string[];
  testModel?: string;
}
interface TestProviderRequest {
  testModel?: string | null; // the model of the one-token request; left out, the first of the provider's models
}
interface ProviderTest {
  ok: boolean;
  models: string[] | null; // the ids the vendor lists, [] when it lists none; null when the key was checked without a list, or the check failed
  error: string | null;
}

// ---- Usage (529 §6) ----

interface UsageRows {
  rows: UsageRow[];
}
interface UsageRow {
  start: string | null; // the bucket's start; null without a bucket
  agent: string | null; // a field group does not name is null
  session: string | null; // also null for calls recorded with no session, and for sandbox time
  scope: "deployment" | "project" | null; // set exactly when provider is
  provider: string | null; // the model provider's name, or the sandbox provider instance: a project instance's sbp_ id or a deployment instance's name
  model: string | null; // the provider's raw model id, never rewritten; also null for sandbox time
  mode: string | null; // the service mode the calls asked for, such as "fast"; also null for the standard mode and for sandbox time
  usage: Usage;
  requests: number;
  errors: number;
  durationMs: number; // the requests' summed time
  seconds: number; // the sandbox time
  vcpuSeconds: number;
  gibSeconds: number;
}
interface UsageQuery {
  // the query parameters of the three usage routes
  from?: string;
  to?: string;
  bucket?: "hour" | "day"; // a day is a UTC day
  group?: UsageGroup[]; // with neither bucket nor group the answer is one row, the total
}
interface ProjectUsageQuery extends UsageQuery {
  agents?: string[]; // the repeatable agent=
}
type UsageGroup = "agent" | "session" | "provider" | "model" | "mode";

// ---- Files ----

interface FileEntry {
  path: string; // absolute
  type: "file" | "directory" | "symlink" | "other";
  size: number;
  modifiedAt: string;
  mode: string;
  target: string | null; // a symlink's target
  targetType: "file" | "directory" | "other" | null;
}
```

`Effort`, `Speed`, `PermissionMode`, `Rules`, `MCPServerConfig`, `PluginConfig`, `SkillConfig` and `MarketplaceConfig` are the Config types of 261 §6.5 and §7.2; no `*Spec` type is public. What the harness reports it runs has its own types, each named with `Live`: `LiveMCPServer`, `LivePlugin`, `LiveSkill`, `LiveMarketplace` and `LiveContext`, so a live object is never mistaken for a config entry. The sandbox provider instances' types are 395 §3.5's, and the sandbox primitives' types are in section 7. `paddock.core.v1` holds the 261 types the resources use: `LiveFacts` (261 §10.3), `Command` (261 §6.4), `Question`, `QuestionOption`, `QuestionAnswer` and `PlanContent` (261 §6.3). The types an inbox function and a source are written against (351 §5.1, §5.5) are in no public schema; `@paddockai/primitives` has them (section 8.5). `Agent`, `Session` and the session view carry the facts of 261 §10 as their own fields; the reports in which the daemon hands the gateway what a harness answers are in `paddock.link.v1`.

---

## 4. The session view, the watches and the raw events

A client shows a session from its **view**: paddock folds the session's events and the harness's live facts into threads, turns, items, tasks, a queue of inputs and markers, and serves them as objects. A client follows an agent and its sandbox with the **agent watch**, and an agent's sessions with the **agent's session watch**. Neither asks the client to fold the log. The raw log stays readable, by deployment credential only, for audit, export and debugging (sections 4.5, 4.6).

The view carries facts and their meaning, and no display choice: no labels, no rendering of tools, no visual grouping, no titles, no layout. It keeps every fact the harness reports. What each state means and when paddock sets it, `killed` and `unknown` included, is 261 §10.5.5's; this section gives the shape, the reads and the subscriptions.

### 4.1 The shape of the view

A session holds several lines of execution at once: the **main thread**, the only one that takes user messages; **child threads** the main thread spawns (a subagent, a workflow, an agent of a workflow); and **tasks**, work that belongs to no turn and runs in the background, such as Claude Code's background Bash or Monitor, or a Codex command still running after its turn. Each thread is a series of **turns**; a thread has at most one turn open at a time, and turns of different threads can run at once (261 §2.1). A turn holds **items**: inputs, assistant text, reasoning, tool calls with their results, plans, questions, errors, compactions, and references to child threads and tasks. An input, an error, a task start or a harness fact can also happen outside any turn: it is still an item, with `turnId` `null`. Notices of the sandbox, the daemon, the agent's directory, the config, the harness and the metadata are **markers**. An item and a marker hold the message or the event as the log has it (261 §3.2, §9), so neither has a second form of its own.

```ts
// Cursor marks a place to continue from: the next page of a list, the earlier turns of a
// thread's history, or where a watch resumes. A watch hands one out with each frame that changes
// what can be stored, and takes one back as `since` to continue after it; a page hands one out
// as `nextCursor`, and the same list or history takes it back as `cursor`. It is opaque: pass it
// back unchanged to the call that returned it, for the same list, thread, session or agent;
// never parse it, build it or compare it.
type Cursor = string;

// Position is where a thread, a turn, an item, a task, a marker or an input sits in its
// session's order. It is opaque but comparable: within one session, ordering positions as
// strings, byte by byte, gives the order to show them in. Never compare positions of different
// sessions, and never parse or build one.
type Position = string;

// Stamp is one moment, by two clocks.
interface Stamp {
  occurredAt: string | null; // when it happened, by the writer's clock; not ordered
  recordedAt: string | null; // when paddock recorded it; ordered as positions are
}

interface SessionSnapshot extends Session {
  // GET /sessions/{id}/view, and the snapshot of a watch: the main thread's newest page and the open work (section 4.2)
  threads: Thread[]; // the main thread, then the page's child threads and every open child thread, in the order they started; no turns
  turns: Turn[]; // the main thread's latest turns (at most `turns`, default 20, at most 50), oldest first, each whole
  nextCursor: Cursor | null; // the history cursor of the main thread's earlier turns; null when there are none
  tasks: Task[]; // the page's tasks and every open task, in the order they started
  queue: Item[]; // the inputs queued and not yet taken, in the order queued
  items: Item[]; // the main thread's items in no turn on this page, by position
  markers: Marker[]; // the markers of this page (section 4.2)
  cursor: Cursor; // the place this snapshot is of
  live: SessionLive | null; // the session's last reported live facts (section 3.3); null when it has never reported
}
interface TurnPage {
  turns: Turn[];
  items: Item[]; // the thread's items in no turn on this page, by position
  markers: Marker[];
  threads: Thread[]; // the child threads that started on this page, in that order; no turns; empty on a child thread's page
  tasks: Task[]; // the tasks that started on this page, in that order; empty on a child thread's page
  nextCursor: Cursor | null; // the page before this one; null when there is none
}

// The reason of a turn, a thread or a task is one field whose meaning its state gives
// (261 §10.5.5); the types are unions by state, so a check of state narrows reason.
type Thread = ThreadFields &
  (
    | { state: "running" | "idle" | "completed" | "failed" | "stopped"; reason: null }
    | { state: "killed"; reason: KilledReason }
    | { state: "unknown"; reason: UnknownReason }
  );
interface ThreadFields {
  id: string; // "main", or the harness's thread id
  generation: number; // from 1; one more each time the harness reuses an ended thread's id
  kind: "main" | "subagent" | "workflow" | "workflow_agent";
  parentThreadId: string | null;
  spawnedBy: { turnId: string; messageId: string } | null; // the tool call that spawned it
  agentType: string | null;
  description: string | null;
  prompt: string | null;
  background: boolean | null;
  harnessSessionId: string | null;
  startedAt: Stamp | null;
  endedAt: Stamp | null;
  openTurnId: string | null;
  model: string | null;
  usage: Usage | null;
  totalTokens: number | null;
  phases: Array<{ index: number; title: string }> | null;
  phase: number | null;
  result: string | null;
  error: string | null;
  plan: PlanItem[] | null; // the thread's latest plan (261 §3.2)
  position: Position;
}

type Turn = TurnHead & { items: Item[] }; // items by position
type TurnHead = TurnFields &
  (
    | { state: "running" | "completed" | "stopped"; reason: null }
    | { state: "failed"; reason: ErrorType } // the error type (261 §4.2)
    | { state: "interrupted"; reason: InterruptedReason } // the interruption's cause (261 §4.3)
    | { state: "killed"; reason: KilledReason }
    | { state: "unknown"; reason: UnknownReason }
  );
interface TurnFields {
  id: string;
  threadId: string;
  generation: number;
  index: number; // its number in its thread, from 1, across generations
  origin: "user" | "harness" | "system" | null; // null for a child thread's turn
  triggers: Array<{ kind: "thread" | "task"; id: string; outcome: "completed" | "failed" | "stopped" }> | null;
  harnessTurnId: string | null;
  error: { type: ErrorType; message: string; httpStatus: number | null } | null; // the error the turn ended on; always set on a failed turn
  stats: TurnStats | null; // what the harness reports of the turn at its end
  results: RunResult[]; // Claude Code's result lines, in order; empty for other harnesses
  modelMessageStops: { [modelMessageId: string]: string }; // known stop reasons only; {} when none
  stoppedBy: Actor | null;
  startedAt: Stamp;
  endedAt: Stamp | null;
  position: Position; // where the turn started
}
interface TurnStats {
  usage: Usage;
  costUsd: number | null;
  stopReason: string | null;
  roundTrips: number | null;
  durationMs: number | null;
  context: ContextUsage | null;
}
interface Usage {
  inputTokens: number;
  outputTokens: number;
  cacheReadTokens: number;
  cacheWriteTokens: number;
}
interface ContextUsage {
  usedTokens: number | null;
  windowTokens: number;
}
interface RunResult {
  // a Claude Code result line: the end record of one CLI run, not a message
  id: string; // its event's evt_ id
  at: Stamp;
  position: Position;
  data: SessionRunEndedData; // as Claude Code reports it (261 §9.5.18)
}

type Item = ItemFields &
  (
    | { message: Message } // an input as sent, or what the harness wrote (261 §3.2); a streaming one has its text so far
    | {
        type:
          | "session.question.asked"
          | "session.error.raised"
          | "session.context.compacted"
          | "session.task.started"
          | "session.thread.started"
          | "session.harness.emitted";
        data: EventData; // the data of its type (261 §9.5)
      }
  );
interface ItemFields {
  // a field marked ? is left out when it has nothing to say
  id: string; // stable (below)
  threadId: string;
  turnId: string | null; // null for an item in no turn: an input queued, cancelled, refused or taken outside a turn, and an error, a task or a harness fact outside a turn
  at: Stamp;
  position: Position;
  state:
    | "queued" | "accepted" | "cancelled" | "refused" // an input
    | "streaming" | "complete" | "superseded" | "unfinished" // a text or a reasoning; complete for an item that has no states
    | "running" | "done" | "error" // a tool call, which can be unfinished too
    | "pending" | "answered" | "dismissed" | "timed_out" | "closed"; // a question
  actor?: Actor; // of an input: who sent it
  queuedDuringTurn?: string; // of an input: the main thread's turn running when it was queued; steered into it when turnId names the same turn
  deliveries?: Array<"native" | "path" | "unavailable">; // of an input that a turn took: how each attachment reached the harness, in their order (section 3.4)
  progress?: string; // of a tool call: the latest live output, size-limited (32 KiB by default), while it runs
  result?: { message: Message; at: Stamp; modelMessageId?: string; blockIndex?: number }; // of a tool call: its assistant.tool_result
  spawnedThreadId?: string; // of a tool call: the child thread it spawned; of a session.thread.started: its thread
  continuedThreadId?: string; // of a tool call: the child thread it gave another turn
  answer?: { answers: { [questionId: string]: QuestionAnswer }; actor: Actor; at: Stamp }; // of a question
  modelMessageId?: string; // of a text, a reasoning or a tool call
  blockIndex?: number;
}

type Task = TaskFields &
  (
    | { state: "running" | "completed" | "failed" | "stopped"; reason: null }
    | { state: "killed"; reason: KilledReason }
    | { state: "unknown"; reason: UnknownReason }
  );
interface TaskFields {
  id: string;
  threadId: string;
  startedBy: { turnId: string } | null;
  kind: "shell" | "monitor" | "other";
  command: string | null;
  description: string | null;
  exitCode: number | null;
  output: { text: string; totalBytes: number; truncated: boolean } | null; // the tail
  startedAt: Stamp;
  endedAt: Stamp | null;
  position: Position;
}

interface Marker {
  id: string; // its event's evt_ id
  turnId: string | null; // the main thread's turn running when it happened; null on the agent watch
  at: Stamp;
  position: Position | null; // null only on the agent watch
  type:
    | "agent.sandbox.slept" | "agent.sandbox.woke" // only on the agent watch
    | "agent.sandbox.lost" | "agent.sandbox.recreated"
    | "agent.sandbox.rolled_back" | "agent.sandbox.rebooted" | "agent.sandbox.failed"
    | "agent.daemon.upgraded"
    | "agent.commit.accepted" | "agent.commit.rolled_back"
    | "agent.metadata.updated"
    | "session.config.updated" | "session.config.applied" | "session.harness.changed" | "session.metadata.updated";
  data: EventData; // the data of its type (261 §9.4, §9.5), without what only the log needs (below)
}

type KilledReason =
  | "daemon_restart"
  | "daemon_crash"
  | "daemon_update"
  | "daemon_hung"
  | "cold_boot"
  | "sandbox_lost"
  | "rolled_back"
  | "recreated"
  | "session_deleted"
  | "stopped"
  | "superseded"
  | "not_running";
type UnknownReason = "daemon_unreachable" | "sandbox_asleep";
type ErrorType = "model_unavailable" | "rate_limited" | "auth_failed" | "context_too_long" | "harness_failed"; // 261 §4.2
type InterruptedReason = "daemon_restart" | "daemon_crash" | "daemon_update" | "daemon_hung" | "cold_boot" | "sandbox_lost"; // 261 §4.3

interface SessionSummary {
  running: boolean; // the main thread has an open turn, unknown ones included
  lastTurn: (Pick<Turn, "state" | "reason"> & { id: string; startedAt: Stamp; endedAt: Stamp | null }) | null;
  queued: number; // the inputs queued
  pendingQuestions: PendingQuestion[]; // in the order asked
  background: BackgroundWork[]; // the child threads and tasks the session has started, in groups
  lastActivityAt: string; // the recordedAt of the session's latest session-level fact other than a metadata update
  turns: number; // the main thread's turns ended by session.turn.ended
  turnsDurationMs: number; // those turns' summed time, each from its start's recordedAt to its end's
}
interface BackgroundWork {
  kind: "subagent" | "workflow" | "workflow_agent" | "shell" | "monitor" | "other"; // Thread.kind or Task.kind
  direct: boolean; // a task, or a child thread whose parentThreadId is "main"
  running: number | null; // how many run now; null: unknown
  total: number; // how many there have been, whatever their state now
}
interface PendingQuestion {
  id: string; // the evt_ id of its session.question.asked
  threadId: string;
  turnId: string;
  questions: Question[];
}
```

**Items, by the kind of the message or the type of the event.**

| Item                                                    | State                                                    | Meaning |
| ------------------------------------------------------- | -------------------------------------------------------- | ------- |
| `user.text`, `user.stop`, `user.compact`, `system`      | `queued`, `accepted`, `cancelled`, `refused`             | A user's or a system input (below) |
| `assistant.text`                                        | `streaming`, `complete`, `superseded`, `unfinished`      | One text, including the last before Claude Code's result line. It keeps the native text facts (261 §3.2); the view never marks a text as the answer or a repeat |
| `assistant.reason`                                      | as a text's                                              | Reasoning, where the harness reports it |
| `assistant.tool_call`                                   | `running`, `done`, `error`, `unfinished`                 | One call and its result, as one item at the call's position: `result` holds the `assistant.tool_result` that replies to it, and `progress` its live output |
| `assistant.plan`                                        | `complete`                                               | A thread's whole plan; the latest is also `Thread.plan` |
| `session.question.asked`                                | `pending`, `answered`, `dismissed`, `timed_out`, `closed` | A question, with its `answer` once it has one; section 6 |
| `session.error.raised`                                  | `complete`                                               | A harness error, the error a turn failed with, or why a turn could not start (261 §4.1, §4.2); `retrying: true` when the harness retries by itself. The error a turn ended on is also `Turn.error`, which every failed turn has. Outside a turn `turnId` is `null`, including when a start accepted nothing and left the input queued (262 §6.4). Check the input state, not the error, for subsequent acceptance or cancellation |
| `session.context.compacted`                             | `complete`                                               | A manual compaction in its own turn; an automatic one in the turn running then |
| `session.task.started`                                  | `complete`                                               | A reference to the `Task`, where it started; `turnId` is the turn the harness says started it, `null` when it says none |
| `session.thread.started`                                | `complete`                                               | A reference to a child thread that no tool call spawned, such as an agent of a workflow |
| `session.harness.emitted`                               | `complete`                                               | A fact the harness reported that maps to no other item, with the harness's name of it, `rawType`, and the fact itself, `raw`. Outside a turn, `turnId` is `null` |

**Model messages.** The block fields are 261 §3.2.1's. A tool call's `result` takes them from the result's own `message.created`, not the call's. When an item has a `modelMessageId`, look up `turn.modelMessageStops[modelMessageId]` on the containing turn. The map holds the harness's stop reason for each `session.model_message.stopped` (261 §9.5.21), even for a message of only tool calls. It is never null. A missing key means **unknown**, not still generating. `Turn.generation` counts reuse of the thread id, not model messages.

`Turn.stats.stopReason` is part of the turn summary, not a fallback for a missing key. Claude Code's `result` line ends one CLI run and makes no item. `Turn.results` keeps one record per line, in order, even when several runs in a turn report identical text (262 §4.2). Codex, Pi and Native make none.

**Inputs.** Which turn an input belongs to is decided only by which turn took it. `queued`: queued and taken by no turn yet; in `SessionSnapshot.queue`, with `turnId` `null`. `accepted`: taken by the turn `turnId` names, and an item of it at the moment it was taken; a new turn's inputs are its first items, and a steered input sits in the middle of its turn. `cancelled`: cancelled by a stop, in no turn (`turnId` `null`), and placed where the stop cancelled it. `refused`: it will enter no turn because its session was deleted while it was queued; `turnId` `null`, placed where the session was deleted. A compact request is the first item of its own turn. A stop with no target, and a stop of a thread with an open turn, are items of the turn they stop; any other stop is an input with `turnId` `null` where it was taken. An input's id is its message id, and the watch pushes it whole at each change of state. Its `at` is when it was queued while it is `queued`, and when its state last changed after that. It was steered exactly when `turnId` equals `queuedDuringTurn`; a `queuedDuringTurn` with another `turnId` means a later turn took it, and the view does not say why. A new turn takes at once every queued input up to the first queued compact request, and every system notice, the notices first (261 §3.4).

**Items and markers.** What a fact is decides whether it is an item or a marker, never where it happened. Content (an input, an error, a task start, a harness fact) is always an item; outside a turn its `turnId` is `null`, its `position` places it, and a snapshot or a page carries it in `items`. A notice of the infrastructure or the configuration is always a marker: it has a place in the conversation, its `position`, but is no item. The agent-level markers are those of `agent.*` events; they are on the agent watch, with `turnId` and `position` `null`, and in the view of every session of the agent, with the same `id` but each session's own `turnId` and `position`. Only `agent.sandbox.slept` and `agent.sandbox.woke` are in no session's view (261 §10.5). The session-level markers are those of `session.*` events; they are only in their session's view. A version that was rolled back gives two markers, the commit that restores the files (`agent.commit.accepted`, by `paddock`) and why it was made (`agent.commit.rolled_back`). A marker's `id` is the id of its event, and its `data` that event's, without what only the log needs: an `agent.commit.accepted` has no `previous`, an `agent.commit.rolled_back` no `to` and no `sessionId`, and a skill in a config is named without its `files`, except in `to` of a `session.config.updated`. Background work is only ever a `Task` or a child `Thread`.

**States.** A turn, a thread and a task are `running` until an end event; `killed` when there is no end event but paddock knows it no longer runs; `unknown` when paddock cannot tell now. Each has one `reason`, whose meaning the state gives: a `KilledReason` when `killed`, an `UnknownReason` when `unknown` (`daemon_unreachable`: the sandbox is awake but nobody hears its daemon; `sandbox_asleep`: the sandbox sleeps), the `ErrorType` of a `failed` turn, the `InterruptedReason` of an `interrupted` one, and `null` otherwise. An end event that arrives after `killed` wins. A child thread whose turn ended without the thread ending is `idle`, and can be continued. A thread or a task is **open** while it is `running` or `unknown`: those are the states that change without an event of its own, by what happens to the sandbox and its daemon; an `idle` thread is not open. The view never reports `unknown` as `killed`, nor `null` as `false`; a field is `null` when the harness did not report it. A tool call is `unfinished` when its turn stopped running before its result came; a text or a reasoning item is `unfinished` when its turn stopped running before its final form came. The rules for each are 261 §10.5.5's.

**Freshness.** Reading and watching ask the harness nothing and wake nothing. States come from the log. What only the harness knows, a thread's `model`, `usage`, `totalTokens`, `phases`, `phase`, `result` and `error` and the `output` of a running task, comes from the daemon's reports: while the daemon is connected it is at most 10 seconds old, a watch pushes it as it changes (section 4.3), and while the sandbox sleeps the view shows the last report. A report covers only the work that had begun when it was made (261 §10.5.6), so a thread or a task that has just started shows none of these yet.

**Time and order.**

- **Order is `position`.** Every thread, turn, item, task and marker has one; comparing them within a session gives their order. `items`, `turns`, `threads`, `markers` and `queue` are sorted by it. A client shows objects in `position` order and does not sort them by time; the order frames arrive in is not the order to show (section 4.3).
- **`position` is the order paddock recorded the facts in**, which for an item is when it appeared: a tool call stays where the call appeared when its result comes later, an input sits where it was taken, and a turn where it started. The main thread's turns never overlap, so a turn a reconnecting daemon replays still sits among the main thread's turns by when it started, with its inputs inside it.
- **Every moment has two clocks.** `occurredAt` is the writer's clock when it happened, and is not ordered: a fact a daemon replays after a reconnect keeps its time (263 §5.6), which may be earlier than the item before it, or much earlier than its `recordedAt`. `recordedAt` is when paddock recorded it, consistent with `position` and never decreasing. A streaming item is not recorded yet: its `occurredAt` is its latest update and its `recordedAt` is `null`. A `killed` object's `endedAt` is the `Stamp` of the fact that proved it: under rule 6 the `Stamp` of the `killed` event; `running` and `unknown` objects have `endedAt` `null`. A client shows "when it happened" with `occurredAt`, and "when it became known" with `recordedAt`. A turn's start and end may come from different writers, so their difference is approximate; the harness's own duration is `stats.durationMs`.
- **Replay.** A turn that happened while a client was away appears with its own `position` and its own `occurredAt`, never stamped with the time it was caught up.
- **One streaming message is one item.** A message being generated and its final form are one object with one id, the final message's, from the first token to the end; when the final message arrives, the item becomes `complete`. The view never holds both.
- **Superseded.** When the harness reports an error and retries by itself (a `session.error.raised` with `retrying: true`), the text and reasoning it was generating in that thread, with no final form, will not complete: they become `superseded`, keeping the text generated so far. This is a fact of the harness's retry, not a display rule; the retry's output is new items.
- **Unfinished.** When a turn stops running and a text or reasoning item has neither its final form nor was superseded, it becomes `unfinished`, keeping the text generated so far, like a tool call with no result. It stays in the view. When the daemon ended the turn, it recorded the text before the turn's end, so every later reader sees it; when paddock ended or killed the turn without the daemon, the text was never recorded: a subscriber that held the item keeps it, and a later reader does not have it (261 §10.5.7).

**The summary.** `SessionSummary` is on the session resource, in lists, in snapshots, on the agent's session watch and on the session watch, and all of them come from the same facts. `running` and `pendingQuestions` mean what 261 §10.3 says; each pending question keeps its full content, so a client answers from a list. `background` counts the child threads and the tasks the session has started, in a group for each kind, and for the child threads for each `direct` too: whether the main thread spawned them itself (`parentThreadId` `"main"`). A group's `running` counts only its `running` ones, not the `idle` nor the `unknown`, and is the same fact as 261 §10.3's running counts: `null` while the daemon cannot be reached and something of the group is open, and a number otherwise. Its `total` counts them all, whatever their state now: it is how many there are, which the snapshot, holding only one page and the open work, does not show. A thread or a task counts once, when it first starts, also when the harness reuses its id; the gateway adds it as its start is folded, so reading it costs nothing. A group with a `total` of 0 is left out, so a session without background work has an empty list, and the groups come in a fixed order: the kinds as `BackgroundWork.kind` lists them, `direct: true` before `false`. What counts as "waiting" is the app's decision. `lastActivityAt` counts only the session's own facts: turns, items, inputs and session-level markers other than `session.metadata.updated`. Agent-level markers do not count, or every session of an agent would move together; a metadata update does not count either, because metadata is opaque app data, not something the session did. `turns` counts the main thread's turns that a `session.turn.ended` ended, whatever its outcome: completed, stopped, failed and interrupted turns count, and a turn ended twice counts once. A turn the view closes with no `session.turn.ended`, `killed` or superseded, does not count, nor does a turn of a child thread, nor the open turn. `turnsDurationMs` sums, over those turns, the time from the `recordedAt` of the turn's `session.turn.started` to that of its `session.turn.ended`. The gateway adds each turn as its end is folded, so reading them costs nothing, and a fork's copy starts with the source's totals.

**Ids.** Every id, once it appears, never changes, so a client may key its own records by it.

| Object                                            | Id                                                                                    |
| ------------------------------------------------- | ------------------------------------------------------------------------------------- |
| An item that holds a message                      | The message's id (`msg_`), its `message.id`; a streaming item has its final message's id from the start. A tool call's is the call's, and the result's own is `result.message.id` |
| An item that holds an event                       | The event's id (`evt_`); that of a `session.question.asked` is the question request's id |
| A record of `Turn.results`                        | Its event's id (`evt_`)                                                               |
| A marker                                          | Its event's id (`evt_`)                                                               |
| A turn                                            | paddock's turn id                                                                     |
| A thread, a task                                  | The harness's id, 1 to 255 bytes                                                      |

### 4.2 Reading and paging

| Operation                                   | Method and path                                              | Response          |
| ------------------------------------------- | ------------------------------------------------------------ | ----------------- |
| Get a session                               | `GET /sessions/{sessionId}`                                  | `Session`         |
| Get a session with its view's current state | `GET /sessions/{sessionId}/view?turns=`                      | `SessionSnapshot` |
| Read a thread's turns, a page at a time     | `GET /sessions/{sessionId}/history?threadId=&cursor=&limit=` | `TurnPage`        |
| List the session's child threads            | `GET /sessions/{sessionId}/threads?cursor=&limit=`           | `ThreadPage`      |
| List the session's tasks                    | `GET /sessions/{sessionId}/tasks?cursor=&limit=`             | `TaskPage`        |
| Get a turn                                  | `GET /sessions/{sessionId}/turns/{turnId}`                   | `Turn`            |
| Get a thread                                | `GET /sessions/{sessionId}/threads/{threadId}`               | `Thread`          |
| Get a task                                  | `GET /sessions/{sessionId}/tasks/{taskId}`                   | `Task`            |

All are served by the gateway. Reading needs `agents.read` with a deployment credential, and no grant with a client token whose scope holds the session; a token narrowed to another session gets `404`.

- **The session.** `GET /sessions/{sessionId}` returns the `Session` resource alone, its summary included, as the session list does. It asks nothing of the daemon.
- **The snapshot.** `GET /sessions/{sessionId}/view` returns the session resource with one consistent snapshot: the main thread's newest page, as `history` gives it with `limit` set to `turns` (1 to 50, default 20): its turns, each whole with every item, streaming items included, its items in no turn, its markers, its child threads and its tasks; and besides the page, the main thread and every open child thread and task (section 4.1), wherever it started, without turns; the queue; and the `nextCursor` of the main thread's earlier turns. The snapshot is of one `cursor`. What it holds is bounded by its page and the open work, not by how long the session is; a session's totals are in its summary's `background`.
- **History.** `GET …/history` pages by turn, at most `limit` turns a page (1 to 50, default 20), oldest first within the page, each turn whole. With no `cursor` it returns the thread's newest page; a client passes a page's `nextCursor`, or the snapshot's for the main thread, as `cursor` for the page before it. `threadId` defaults to `main`. A page never holds half a turn, and holds fewer turns than `limit` when they are large: it stops before an older turn that would take its turns past a size budget, 1 MiB by default, and always holds at least one. A page (and a snapshot) holds the thread's items in no turn whose `position` is not before its first turn and is before the first turn of the next newer page, up to now for the newest page; the oldest page also holds every such item before its first turn. A page of the main thread holds by the same rule the markers, the child threads (of any parent) and the tasks (of any thread), each by the `position` where it started, so every child thread and every task of the session is on exactly one page of the main thread; a child thread's page holds none of them. A child thread's turns page by thread: a client reads a child thread's newest page with `history?threadId=` when it shows it. A thread whose id the harness reused returns the turns of every generation.
- **Lists of child threads and tasks.** `GET …/threads` lists every child thread of the session and `GET …/tasks` every task, whatever their state, newest started first, in the list shape of section 2.6 (`limit` 1 to 200, default 50, and `cursor`); a thread comes without its turns. They are for a view of all the session's background work, such as a panel that scrolls through the finished ones; the open ones are in the snapshot, and the counts in the summary's `background`. They ask nothing of the daemon.
- **Turn, thread, task** return one object's current state by id. Their ids mean something only within their session, so they have no routes of their own. A client that meets the id of a turn, a thread or a task it does not hold, in an item such as a tool call's `spawnedThreadId` or a task reference, reads it by id.
- A deleted session can still be read, with `deleted: true`. Once the agent is deleted, every read is `404`.

### 4.3 Watching a session

`GET /sessions/{sessionId}/watch?since=&turns=` gives the session's current state, then each change, and goes on after a disconnect from where it stopped. It is what a client shows a session from. Served by the gateway, as a server-sent event stream: each frame's SSE `event` is its `kind`, its `data` the frame's JSON, and its SSE `id` its cursor when it has one, so `Last-Event-ID`, which a browser's `EventSource` sends on its own when it reconnects, resumes like `since`; when both are given, `Last-Event-ID` wins. The agent watch takes it the same way. A comment line is sent at an interval, 15 seconds by default.

```ts
type SessionWatchFrame =
  | { kind: "snapshot"; session: SessionSnapshot; cursor: Cursor }
  | { kind: "thread"; thread: Thread; cursor: Cursor | null }
  | { kind: "turn"; turn: TurnHead; cursor: Cursor | null } // TurnHead is a Turn without items
  | { kind: "item"; item: Item; cursor: Cursor | null } // null for a streaming item
  | { kind: "delta"; turnId: string; itemId: string; append: string; cursor: null }
  | { kind: "task"; task: Task; cursor: Cursor | null }
  | { kind: "marker"; marker: Marker; cursor: Cursor }
  | { kind: "session"; session: Session; cursor: Cursor | null }
  | { kind: "live"; live: SessionLive; cursor: null }
  | { kind: "synced"; cursor: Cursor }
  | { kind: "end"; reason: "deleted" | "token_expired" };
```

- **Whole objects.** Every frame carries its object's whole current state; a `turn` frame carries no items, which come in their own `item` frames. Receiving a frame twice is harmless: a client overwrites by id. The one exception is streaming text.
- **Model message stops.** A stop changes the `turn` frame's `modelMessageStops`, not an `item` frame. Replace the `TurnHead`, keeping the items. The watch does not resend blocks for a stop or change their ids, positions, states, times or tool links. The map and an item can reach a reader in either order. On resume after a text but before its stop, the turn update supplies the reason even if the text is not sent again.
- **The queue.** An input is pushed as an `item` frame at each change of its state, so the queue, the inputs whose state is `queued` in `position` order, follows from the `item` frames; the snapshot holds it as `queue`. No other frame carries it.
- **Streaming text, token by token.** When a text or a reasoning item starts, an `item` frame with `state: "streaming"` carries the text so far; then each new piece the harness reports is a `delta` frame whose `append` goes at the end of that item's `message.text`. The end is an `item` frame with `complete` and the whole text, or with `superseded` when a retry replaced it (section 4.1). A `delta` applies once, in the order it arrives, to the item as its latest `item` frame gave it. Each connection pushes an item whole before its first `delta`: when it starts, in the snapshot or in an `item` frame right after it (a child thread's streaming item is in no snapshot), and after a reconnect. Tool progress is pushed as a whole snapshot in `progress`. A frame whose `cursor` is `null` carries only live facts (generating content, the harness's live answers, task output) and moves no place a client stores.
- **Reads and watches are apart.** A snapshot, a history page or a turn read returns each streaming item with its text at the moment of the read; a read pushes nothing to any watch. A client never lets an older read overwrite a watched item or turn header, including its stop reasons.
- **The session resource.** When the session's metadata, its config (its own, or the agent's under it) or its summary changes, the watch pushes a `session` frame with the whole current `Session`, its summary included, so a client never holds stale metadata, config or summary. The summary reaches a client only this way. A `session` frame whose `cursor` is `null` carries only live facts, such as a `running` count in `background` that became `null` or a number again.
- **Live facts.** The snapshot carries the session's last reported live facts as `live` (section 3.3), and the watch pushes a `live` frame with the current value when the stored facts differ from the last value it pushed: a report that changes nothing pushes no frame, and changes stored close together may arrive as one frame with the latest value. A `live` frame moves no cursor. A watch resumed with `since` pushes the current value as a `live` frame before `synced` when the session has reported, since a change while the client was away is in no event.
- **Scope.** The watch pushes the `thread`, `turn` and `item` frames of every thread of the session, child threads included, and an `item` frame at each change of every input; a client keeps the threads it cares about. A client that gets an `item` of a turn it never loaded reads the turn with `GET …/turns/{turnId}`.
- **What no event says.** A change that comes from no event, from a report of the daemon or because nobody hears it (section 4.1, States and Freshness), is pushed only for a thread, a turn or a task the watch has given: one in its snapshot, an open one, or one it pushed a frame of. A watch pushes no frame of an object that is the same as the one it last gave of it. An object a client read but the watch never gave shows such changes when it is read again.
- **Without `since`**, the first frame is a `snapshot` (with `turns` main turns), then `synced`, then live changes.
- **With `since`**, the cursor is exclusive: the watch pushes what changed after it. For each thread, turn, item, task, marker and the session resource (its summary included) that changed after that place, it pushes the current state once, and the current state of every open thread, with its open turn, and of every open task, of which something may have changed that is in no event; then `synced`, then live changes. A thread that is not open and did not change is not pushed, so what a resume sends is bounded by what changed and the open work, not by how long the session is. The cursors of history pages stay valid across it: a client that kept a window of the main thread resumes it, and pages before it as before. A thread comes before its turns, a turn before its items, and a turn's last item before the `turn` frame that shows the turn ended; otherwise the order is that of the latest change. This answers "what happened while I was away": a client stores the latest `cursor` and continues from it after a restart, missing nothing, with no arithmetic of its own.
- **Cursor lifetime.** A cursor is valid while the session's log exists, that is until its agent is deleted. A cursor that is invalid or of another session is `400 invalid_request` with `details.field` `since`. When there is too much to catch up, the server may send a new `snapshot` instead; a client that gets a `snapshot` replaces all it holds of the session with it.
- **After a disconnect** a client reconnects with its latest cursor and gets `synced` again. Live content may be lost meanwhile: on reconnect, each item still streaming is pushed whole before its next `delta`; a turn that ended meanwhile shows it in its `turn` frame, and each of its items still `streaming` gets its outcome as an `item` frame (`superseded` or `unfinished`) before that. Only a text that was never recorded (section 4.1) gets none, so once a turn has ended a client takes what it still holds of it as `streaming` as `unfinished`, as `@paddockai/react` does.
- **End.** `end` with `deleted` when the session or its agent is deleted, and with `token_expired` when the client token expires; the client reconnects with a new token from its cursor. `token_expired` is a wire signal for the SDK, which consumes it and never passes it to the app (section 8.4); a raw HTTP client handles it itself.
- **Each watch is its own subscription**: several may be open on one session.

### 4.4 Watching an agent and its sessions

An app shows two kinds of live state beside a session's view: the agent, with its sandbox's state, and the list of sessions, with a "working" dot and a "needs you" badge per thread. The agent watch carries the agent alone. The agent's session watch carries the sessions of one agent, and is what a client token reads. Both are served by the gateway, as server-sent event streams framed as in section 4.3, and go on after a disconnect from where they stopped.

**The agent watch.** `GET /agents/{agentId}/watch?since=` gives the agent's current state, then each change of the agent and of its agent-level facts.

```ts
type AgentWatchFrame =
  | { kind: "snapshot"; agent: Agent; cursor: Cursor } // the agent alone
  | { kind: "agent"; agent: Agent; cursor: Cursor }
  | { kind: "marker"; marker: Marker; cursor: Cursor } // agent-level markers only
  | { kind: "synced"; cursor: Cursor }
  | { kind: "end"; reason: "deleted" | "token_expired" };
```

- **The snapshot is the agent alone**: its `Agent`, with its live version, its sandbox's state now, its metadata and its settings.
- **Then the changes.** A change of the agent itself (its live version, its sandbox's state, its metadata, its settings) is an `agent` frame with the whole `Agent`, so receiving one twice is harmless. An agent-level fact (a sandbox transition, a daemon upgrade, a commit, a change of its metadata) is a `marker` frame, with `turnId` and `position` `null`. Its sessions are not in this watch.
- **Without `since`**, the first frame is the `snapshot`, then `synced`, then live changes.
- **With `since`**, the cursor is exclusive: each agent-level marker after it once, one `agent` frame with the agent as it is now, then `synced`, then live changes. A client stores the latest `cursor` and continues from it after a restart.
- **Cursor lifetime.** A cursor is valid while the agent exists. An invalid cursor, or one of another agent, is `400 invalid_request` with `details.field` `since`. When there is too much to catch up, the server may send a new `snapshot` instead; a client then replaces its agent.
- Reconnecting, `end` and several watches are as in section 4.3. Reading needs `agents.read` with a deployment credential, and no grant with a client token.

**The agent's session watch.** `GET /agents/{agentId}/sessions/watch?since=&limit=&order=` gives one agent's sessions, then each change of them.

```ts
type SessionsWatchFrame =
  | { kind: "session"; session: Session; cursor: Cursor } // a session the watch begins with, or one created or changed, whole
  | { kind: "sessionDeleted"; sessionId: string; agentId: string; cursor: Cursor }
  | { kind: "synced"; cursor: Cursor; hasMore?: boolean } // hasMore: without since, whether the agent has older sessions
  | { kind: "end"; reason: "token_expired" | "deleted" };
```

- **The changes.** A session created or changed (any field of its `Session`, its summary included, and its merged `config` when the agent's changes) is a `session` frame with its whole current `Session`, which carries its `agentId`. A session deleted, by itself or with its agent, is a `sessionDeleted` frame. Receiving a frame twice is harmless: a client overwrites by id, and drops a session on `sessionDeleted`.
- **The cursor.** A cursor is a place in the agent's log: the watch has pushed every session change up to it, and a session that changed several times is pushed once, whole. A change of the agent that alters every session's resource, such as its config, pushes every live session; one that alters what is open, such as a sleep, a wake or a daemon that cannot be reached, pushes the sessions with something open. A change that moves no stored state, such as a daemon that cannot be reached, comes with the cursor of the place before it, so a stored cursor may trail it and a watch resumed from that cursor may push a session the client already holds.
- **Without `since`** the watch begins with the sessions that the agent has: the newest first, by `order`, which is `createdAt` (the default) or `lastActivityAt` as in the list, and `limit` of them, or all when `limit` is left out. Each is a `session` frame. Then comes `synced`, whose `hasMore` says whether the agent has older ones, and then every change since the watch began, also one of a session that was sent before `synced`. `limit=0` begins with no session: `synced`, then live changes; a `limit` below 0 is `400 invalid_request` with `details.field` `limit`. A client that wants older sessions opens the watch again with a larger `limit`.
- **A beginning that is cut** begins again: a frame before the first `synced` carries the cursor of the watch's start, and a watch with that cursor as `since` sends its beginning again, by the `limit` and `order` of its own request. A client that collects the sessions drops those it had from the first try, since one of them may be gone.
- **With `since`**, the cursor is exclusive: one frame for each session that changed after it, or that has something open, in the order of its latest change, deleted ones included, then `synced`, then live changes. `limit` and `order` change nothing there.
- **Cursor lifetime.** `since` takes a cursor of the same agent's session watch. A cursor is valid while the agent exists. An invalid cursor, or one of another agent, is `400 invalid_request` with `details.field` `since`.
- Reading needs `agents.read` on the agent with a deployment credential, and no grant with a client token that reaches the agent; a client token narrowed to a session sees only that session, and the watch ends with `token_expired` when the token expires, as in section 4.3. When the agent is deleted, the watch sends a `sessionDeleted` frame for each of its sessions, then `end` with `deleted`, as the agent watch does.

### 4.5 The raw event log

The raw log is read with a deployment credential only: a client token is `403 forbidden` on these routes. A browser or an app reads a session through its view, an agent through its watch, and an agent's sessions through the agent's session watch.

The log is per agent (261 §9.1 rule 1). Each stored event has a `seq`, its position in the agent's log, with no gaps.

| Operation               | Method and path                                                      | Response    |
| ----------------------- | -------------------------------------------------------------------- | ----------- |
| Read the agent's events | `GET /agents/{agentId}/events?session=&types=&after=&before=&cursor=&limit=` | `EventPage` |
| Read a session's events | `GET /sessions/{sessionId}/events?types=&after=&before=&cursor=&limit=`      | `EventPage` |

Each event is in 261's envelope (261 §9.3). Served by the gateway. A session's route is the agent's route with `session` set to that session.

| Parameter | Meaning                                                                                                                   |
| --------- | ------------------------------------------------------------------------------------------------------------------------- |
| `session` | Only that session's view of the log: its events, and the agent-level events appended after its creation (261 §9.1 rule 1) |
| `types`   | Only these event types, comma-separated                                                                                   |
| `after`   | Read forward: the events with a seq above it. Default `0`                                                                 |
| `before`  | Read backward: the `limit` events just below it. `before=head` ends at the newest event                                   |
| `cursor`  | The `nextCursor` of a page of the same log, `session` and `types`: the next page in that page's direction                 |
| `limit`   | Default 100, at most 1000                                                                                                 |

A page is always in ascending seq order, in both directions. `after` and `before` place the first page; `cursor` takes the place of both for every page after it, and given with either it is `400 invalid_request` with `details.field` `cursor`. A `types` value with a control character is `400 invalid_request` with `details.field` `types`. `nextCursor` continues in the page's direction: forward, after the last event; backward, before the first. It is `null` when a forward read reached the head or a backward read reached the start of the view. It is opaque, like every list's (section 2.6): a client resumes a stream from a seq, not from a cursor. Every page is a gap-free prefix of what matches (263 §8.1). `before=head&limit=1` gives the newest event and so the head's seq. A stored `message.created` holds the whole message, except a tool's result too large for the daemon's link, which is cut and says how large it was (263 §5.6); the live `message.progress` is cut too (261 §9.6.6).

### 4.6 The raw stream

`GET /agents/{agentId}/stream?session=&types=&after=` and `GET /sessions/{sessionId}/stream?types=&after=` are server-sent event streams over the same filters, with a deployment credential only. Served by the gateway. Each replays the stored events after `after`, or after the `Last-Event-ID` header, which wins, and then continues live.

| SSE `event` | `id` | `data`                                                                                                                 |
| ----------- | ---- | ---------------------------------------------------------------------------------------------------------------------- |
| `event`     | seq  | One stored event, in 261's envelope                                                                                    |
| `live`      | —    | One live-only event, `message.partial` or `message.progress`, in the envelope without `id` and `seq` (261 §9.1 rule 7) |
| `synced`    | —    | `{seq}`: the replay has reached the head; what follows is live. Sent once per connection                               |
| `end`       | —    | `{reason}`: the stream ends; `reason` is `deleted`, the agent or the session is gone                                   |

A comment line is sent at an interval, 15 seconds by default.

- **Live frames are snapshots.** A `message.partial` carries the whole text so far and replaces the previous one with the same message id; a `message.progress` carries the latest output of its call (261 §9.6.5, §9.6.6). A client that reads slowly may miss some and loses nothing: the next frame, or the stored event, takes their place. After `synced`, a new connection gets the latest frame of every message still in progress (263 §3.5). A frame never comes before a stored event that precedes it, and never after the event that ends it, such as the message's `message.created` or its turn's `session.turn.ended`.
- **Filters.** `types` filters stored events and live frames alike. A session's stream gets only that session's live frames.
- **Resuming.** A reader keeps the seq of the last stored event it applied, and reconnects after any disconnect with `after` set to it; the log is never truncated, so the replay misses nothing.

---

## 5. Idempotency

### 5.1 Why

A client that loses the response to a write cannot tell whether the write happened. A coding-workspace app retries such a write and must get the original result back, not a second session or a second message. The test is: retry the create of a new thread's session, with its first message, after a lost response, and find one session, one queued message, and that message delivered to the harness once.

paddock's internal writes are already safe to retry: every writer mints its event ids before the first attempt, and the log takes an event once (263 §2.2, §3.4). This section gives the public API the same property.

### 5.2 The key

Every write but a message write accepts an `Idempotency-Key` header: 1 to 255 printable ASCII characters, chosen by the client. A client mints one key per operation and sends it on every retry of that operation. The SDKs do so on every such write, so a retry through an SDK is always safe. A write without a key is carried out once per request. A message write, a send, a stop, a compact, an answer or a session's create with a message, takes no key: its message id makes it safe to retry (section 5.5).

The SDK automatically retries every write except tokens.create, exec and a file written from a stream that it cannot rewind; when retrying across processes, pass the same messageId for message writes and the same idempotencyKey for other writes.

### 5.3 Receipts

A **receipt** is the stored result of a write: its fingerprint, its HTTP status, its response body and when it was made.

- **Fingerprint.** A SHA-256 over the operation, the request as it was read (path, query and body) and the requester's actor. The same key with the same fingerprint is the same request.
- **Scope.** A key is scoped to the agent for a write under an agent or one of its sessions, to the project in the path for a write under `/projects/{projectId}`, and to the deployment for a project's create, where a key that another requester has used is `409 conflict(idempotency_key_reused)`, since the fingerprint has the requester.
- **Gateway writes** store their receipt in `gw_receipts`: a session's create without a message, its metadata, its config and its delete; an agent's commits; and the reruns of its inbox events.
- **api writes** store their receipt in `api_receipts`: a project's create, rename and delete; an agent's create, fork, update and delete, its config writes, its sandbox recreate and its secrets' set and delete; a template version's create, and a template's and a version's delete; and a model provider's and a sandbox provider's create, update, test and delete.
- **The write and its receipt are one transaction**, with the events that the write appends (263 §3.3), so what a write did and that it was done are one fact. A second request with the key that comes meanwhile waits for the first and gets its answer.
- **A write that asks another service**, or a vendor whether a key works, or that makes a commit, does so with no transaction open. Before it asks, it commits what it has done so far with a receipt that has no answer yet but holds the seed from which every id of the write is made, the agent's and those of the events. While it waits it holds the key, by a lease that it renews, 60 seconds long. A second request with the key gets `409 conflict(request_in_progress)`. When the process that ran the write is gone and the lease is over, a retry runs the write again with the same ids, by which every step knows that it was done already (263 §2.2), and a request that lost its key this way answers `503 unavailable(disconnected)`.
- **A write goes on when its caller goes away**, for at most ten minutes, and its answer is kept for the retry.
- **Sandbox routes store no receipt.** A file write replaces the whole file, opening a terminal is idempotent by its client-chosen id, and an exec runs once per request: a client that must not run a command twice checks the command's effect first.
- **Message writes store no receipt**: a send, a stop, a compact, an answer and a session's create with a message are recognized as a retry by their message id, with no time limit (section 5.5). Nor does the write of a file for a message, which is carried out again until the message is sent (section 3.4).
- **Token creation stores no receipt**, because replaying it would mean storing a token. A retry creates a second token; both expire. The SDKs send it once and never retry it.
- **Two deletes store no receipt**: a file's and a terminal's close. A retry of one whose first attempt removed the thing gets `404`, which the SDKs treat as success when the first attempt had no answer.

### 5.4 Conflict rules

| A request whose key …                            | Gets                                                                                                                                              |
| ------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------- |
| has no receipt                                   | carried out; its result is stored                                                                                                                 |
| has a finished receipt with the same fingerprint | the stored status and body, with the header `Idempotent-Replayed: true`; nothing is done again                                                    |
| belongs to a request with another fingerprint    | `409 conflict(idempotency_key_reused)`; nothing is done                                                                                           |
| belongs to a request that still runs             | that request's answer, once it has one; `409 conflict(request_in_progress)` with `Retry-After: 1` while it asks another service or makes a commit |

Every 2xx is stored, and every 4xx except `401`, `403`, the retryable `429` and `409 conflict(request_in_progress)`, and the `409 conflict(sandbox_provider_in_use)` of a deleted agent's sandbox still on an SSH machine (section 3.9), so a retry of a refused request is refused the same way and a retry of a retryable or passing one is carried out again. A refusal takes back what the write had done in its transaction and is stored in its place. The refusal of a body that did not arrive whole or is too long is not stored, since nobody can tell which request it was, so the key is free for the whole one. A 5xx is not stored: nothing of a failed transaction committed, and a write that was asking another service gives up the key at once, so a retry goes on with the same ids without waiting for the lease.

A receipt is kept for a retention period, 24 hours by default (section 2.9), then deleted by a sweep; an agent's receipts are deleted with its log (263 §3.6). Past it the same key is a new request.

### 5.5 The message id

A message id is unique in its agent's log for the log's whole life (261 §3.2), and it is what makes a message write safe to retry. When a send's, a stop's or a compact's message id is already in the log, the gateway compares the request with the `message.queued` that has that id:

- the same session, kind, content, metadata and actor: a retry. The gateway answers with a receipt rebuilt from the log and queues nothing;
- anything else: `409 conflict(message_id_exists)`, and nothing is written.

The same check covers the first message of a session's create (section 3.3), where a create without an external id must also find the session that message's append created. An answer's message id is recorded in its `session.question.answered`, and an answer whose message id is already in the log is compared with that event the same way: the same session, question, dismissal or answers, and actor is a retry, which writes nothing and answers the same receipt, even once the request is no longer pending; anything else is `409 conflict(message_id_exists)`. The gateway finds an id through a projection table, `gw_message_ids`, which maps each incoming message id and each answer's message id of an agent to its event and is written in the transaction that appends it.

### 5.6 The first message, retried

An app opens a thread. Its backend creates the session with its first message, with the thread's id as the session's external id and a client message id `M`:

```http
POST /v1/agents/agt_01JEXAMPLE/sessions

{"externalId": "thread_7f3", "harness": "claude-code", "cwd": "/home/user/work/app",
 "message": {"messageId": "msg_01JEXAMPLEM", "text": "Fix the login bug"}}
```

One append writes `session.lifecycle.created` and `message.queued`. The response `{session: {id: S, …}, created: true, messageId: M}` is lost. The backend retries with the same body, from the same process or another, at once or a day later: the external id `thread_7f3` finds `S`, which the response names with `created: false`, and the message id `M` is found in the log, so nothing is queued again. There is one session and one message, and the harness gets the message once, because an accepted message is never sent again (261 §3.3).

---

## 6. Questions

### 6.1 What they are

Claude Code and Codex can ask the user a question in the middle of a turn and wait for the answer; Pi and Native ask through built-in tools (261 §8.2). paddock carries the question to a person and the answer back. The daemon writes `session.question.asked`; the request is then pending, listed in the session's `summary.pendingQuestions`, and a `session.question.asked` item in the turn that asked it, from the main thread or a child thread. A question request holds one or more questions, answered together. Each question has an id, an optional header, a prompt, options, and flags for several choices and for a typed answer (261 §6.3).

These are questions only. A harness's permission requests are never put to a person, and approvals are not part of the question API: an app that wants a person's approval of an action uses the requests of 261 §8.1.

### 6.2 Seeing a pending request

A client learns of a request two ways, both from the same facts:

- the session's `summary.pendingQuestions`: `{id, threadId, turnId, questions}` per request, in the order asked, on the session resource, in lists and on the agent's session watch, so a client shows and answers a request from a list;
- the request's item in the view, pushed by the session watch when the request is asked and at each change of its state: `pending`, then `answered`, `dismissed`, `timed_out` (by the timeout, with the `system` actor), or `closed` (its turn ended first, or the session was deleted, and no answer is written).

Nothing about a request lives only in a connection, so a second browser, or a client that reconnects, sees exactly what the first one did.

### 6.3 Answering and dismissing

One route does both: `POST /sessions/{sessionId}/questions/{questionId}/answer`.

**Answer.** The body is `{messageId, answers: {<question id>: {optionIds, text}}}`; `messageId` is `msg_` and a ULID, minted when left out. The gateway checks the answers against the request:

- every key is a question of the request;
- every option id is one of that question's options;
- several option ids only when the question allows several;
- `text` only when the question allows a typed answer.

A question left out gets the empty answer, no option and no text. An invalid answer is `400 invalid_request` and writes nothing. A valid one appends `session.question.answered` with `by: user` and the answers, one per question.

**Dismiss.** The body is `{messageId, dismiss: true}`. It answers every question with the empty answer, no option and no text, and appends `session.question.answered` with `by: dismissed`. A user interface sends it when the person closes the request without answering. `dismiss: true` with any `answers` is `400 invalid_request`.

Either way the route returns a `SendReceipt`, `{messageId, sessionId}`: paddock has recorded the answer. The request's item with its new state is pushed by the session watch (section 4.3). The checks, the retry by message id (section 5.5) and the `409` of section 6.4 are the same. Its actor is the requester (section 2.5). The gateway then wakes a sleeping sandbox and hands the answers to the daemon, which passes them to the harness; the turn goes on (263 §5.7.10).

### 6.4 One answer

A request is answered once. The gateway checks, while it holds the agent's log, that the question is open and has no answer, and appends the answer (263 §3.3, §3.7). When it is not, the route answers `409 conflict(question_not_pending)` and writes nothing, unless the answer repeats the message id that answered it (section 5.5). That is the case when:

- the request was answered, by anyone, dismissed, or timed out;
- its turn ended first: a stop, an interruption or any other end of the turn ends the request, and no event is written for it (261 §8.2).

Appends of one agent are serialized (263 §3.3), so of two clients answering at once exactly one wins. A question id that is not a `session.question.asked` of the session is `404 not_found`.

Answers arrive only through this route, never as a message. A business system that answers from a webhook calls the answer route from its backend.

### 6.5 Who may answer

A deployment credential whose identity is allowed `agents.send`, or a client token with the `sessions:send` or `sessions:manage` grant whose scope holds the session. A token narrowed to another session of the agent gets `403 forbidden`, and writes nothing. A token's answer is recorded with its author as actor; a deployment credential's with its identity's `service` actor, or with the author its `Paddock-Author` header names.

### 6.6 The timeout

Each request waits at most the session's `askUserTimeout`, in seconds: the value of the merged config, or 24 hours by default when neither the agent nor the session sets it (261 §7.2, section 2.9). A client changes it as any Config field (section 3.8). When it expires, the gateway appends `session.question.answered` with `by: timeout`, actor `system`, the empty answer for every question, and wakes the sandbox (263 §5.7.10). A client sees it as any other answer.

### 6.7 The sandbox while a person thinks

A person may take hours. While the only open thing in a session is a pending request, the session is not work, and the sandbox may sleep (261 §5.1). Reading the session then gives `summary.running: true`, and the request in `summary.pendingQuestions` and as a `pending` item of its `running` turn; `live` keeps the facts the harness last reported. The answer wakes the sandbox. If the sandbox instead cold-booted, or woke from an older snapshot, the turn was interrupted, `interrupted (cold_boot)`, and the request is `closed` and gone from `pendingQuestions`; the turn is continued at most once (261 §5.2, §5.4 rule 14).

---

## 7. Sandbox primitives

### 7.1 What they are for

An app built around an agent shows the agent's workspace: an editor, a diff, a terminal, Git. These must read and run in the same sandbox the agent works in, or the file the editor shows is not the file the agent just changed. One app workspace is one agent, so they run in the agent's sandbox. paddock provides three primitives beside the files API (261 §5.6), and the app builds Git, terminal tabs and checkpoints on them:

| Primitive  | What it does                                                         |
| ---------- | -------------------------------------------------------------------- |
| Exec       | Runs a command at a cwd; returns or streams its output and exit code |
| Terminal   | A PTY that outlives the clients attached to it, with scrollback      |
| File watch | Streams the changes to the files under a path                        |

They act on the agent, not on a session: all the sessions of an agent share its sandbox and workspace. They write no events and appear in no session's view. Exec and an attached terminal hold the sandbox awake; a file watch does not (261 §5.1).

**Ports.** paddock has no port proxy and no port route. A server the app starts in the sandbox is reached through the address the provider gives its port (E2B gives each port a URL of its own), outside paddock's API.

### 7.2 Why paddock serves them

An app could reach the sandbox through its provider's own SDK. paddock serves the primitives itself instead, because:

- the provider's key must not reach the app: it controls every sandbox of the provider;
- paddock must know about every use, to wake the sandbox for it and to keep it awake while it is used;
- there are several providers (E2B, InstaBox, SSH, the local provider), and an app must not depend on which one runs its agent. Every provider serves the primitives and the files API through `paddockd sandbox`, so each offers the same (395 §2).

### 7.3 Where they run

A process of its own in the sandbox, `paddockd sandbox`, serves the primitives and the files API's operations. The supervisor starts and restarts it beside the daemon (262 §6.1). It is apart from the daemon for three reasons:

- **The link carries the log.** The daemon's one stream to the gateway carries stored frames, acks and requests (263 §5.3). Terminal bytes on it would queue behind appends, and appends behind them.
- **Terminals outlive daemon restarts.** A daemon crash or a planned restart would end every terminal if the daemon held them.
- **Files already bypass the daemon** (263 §6.6).

The path of a request:

```text
client ──HTTP──► api ──gRPC──► runtime ──provider──► paddockd sandbox ──► processes
                (credential,   (wake)                     │
                 grants)                                  └── local socket ──► paddockd: activity, for the hold
```

1. The **api** serves the route, checks the credential and its grants, and calls the runtime's sandbox RPCs (263 §2.3), streaming for exec, terminals and watch.
2. The **runtime** wakes a sleeping sandbox when the operation wakes (section 7.7), keeps it from sleeping until the daemon holds, and reaches `paddockd sandbox` over a connection its provider opens (263 §6.6, 395 §4.4). How that route is authenticated is 265's (265 §5.5).
3. **`paddockd sandbox`** carries the operation out as the sandbox user, the user the harnesses run as, and reports activity to the daemon over its local socket (262 §6.9).
4. The **daemon** counts the activity as a hold in its `Work` reply; the gateway's sleep decision reads it (263 §6.3).

### 7.4 Exec

The sandbox types are proto messages in `paddock.public.v1`, beside those of section 3.11.

```proto
// ExecRequest runs one command in the agent's sandbox.
message ExecRequest {
  // Command is the program and its arguments. It is not run by a shell;
  // use ["bash", "-lc", "…"] for one.
  repeated string command = 1 [(paddock.required) = true];
  // Cwd is the working directory: relative to the workspace, or absolute.
  // Unset: the workspace.
  optional string cwd = 2;
  // Env is added to the sandbox user's login environment.
  map<string, string> env = 3;
  // Stdin is written to the command's standard input, which is then
  // closed. Unset: an empty input.
  optional string stdin = 4;
  // TimeoutSeconds ends the command with SIGKILL. Unset: 60. At most 3600.
  optional int32 timeout_seconds = 5;
}
```

The answer is a stream of the frames `stdout {data}` and `stderr {data}` as output arrives, and last `exit {exitCode, signal, durationMs}`: the exit code, or `null` and the signal that ended the command, such as `SIGKILL` on timeout. When the runtime fails after the stream began, such as when the sandbox is lost or the daemon is gone, the stream ends instead with `error {status, error}`: the HTTP status and the `Error` the same failure answers as a response (section 2.7). The SDKs throw it as that response's error, with the same status. A stream with no output still carries a comment every 15 seconds; when nothing comes for 45, the connection has gone, and the SDKs close it and end the stream with a connection error that says so. Closing the connection kills the command with all that it started. The SDKs' `exec.run` reads the stream to its end and returns an `ExecResult`: the exit, `stdout` and `stderr`, each cut at 1 MiB, and `truncated`, whether one of them was cut. Output is text: bytes that are not UTF-8 are replaced, so binary output goes through a file.

An exec ends with its command. What the command left running in the background goes on, but its output is read for one more second at most and then closed, so a program that is to go on, such as a dev server, writes its output to a file.

Exec runs once per request; the SDKs send it once and never retry it. Exec is what an app builds on: `git status --porcelain=v2` and `git diff` for a diff view, `rg` and `find` for search, `mv` to move a file, hidden refs for checkpoints, `kill` for a process on a port.

### 7.5 Terminals

```proto
// OpenTerminalRequest opens a terminal in the agent's sandbox.
message OpenTerminalRequest {
  // Command is the program and its arguments. Empty: the sandbox user's
  // login shell.
  repeated string command = 1;
  // Cwd is the working directory. Unset: the workspace.
  optional string cwd = 2;
  // Env is added to the login environment.
  map<string, string> env = 3;
  // Cols and Rows are the terminal's size. Unset: 80 by 24.
  optional int32 cols = 4;
  optional int32 rows = 5;
}

// Terminal is one terminal.
message Terminal {
  // Id is chosen by the client: 1 to 64 of [A-Za-z0-9_-].
  string id = 1;
  repeated string command = 2;
  string cwd = 3;
  int32 cols = 4;
  int32 rows = 5;
  // State is running, or exited once its process ended.
  string state = 6 [(paddock.values) = "running|exited"];
  // ExitCode is the process's exit code once it exited. Null otherwise.
  optional int32 exit_code = 7;
  // Attached is true while at least one client is attached.
  bool attached = 8;
  string created_at = 9;
  // Foreground is the process in the terminal's foreground when it is not
  // the terminal's own process, such as a command its shell runs. Null
  // while the terminal's process itself is in the foreground, and once it
  // exited.
  optional TerminalProcess foreground = 10;
}

// TerminalProcess is the leader of a terminal's foreground process group.
message TerminalProcess {
  // Pid is its process id in the sandbox, which is also the group's id.
  int32 pid = 1;
  // Name is the kernel's name for the process, at most 15 bytes, such as
  // sleep or vim. Empty once the leader exited while its group runs on.
  string name = 2;
}
```

- **List** returns every terminal of the agent in one `TerminalList {data}`; with a limit on the terminals of an agent (section 7.9) it has no pages.
- **Open** is a `PUT` with the client's id, `[A-Za-z0-9_-]{1,64}`, so a terminal tab and its terminal share one identity. Opening an id that exists with the same request returns it; with a different request it is `409 conflict(terminal_exists)`.
- **Attach** is a WebSocket with the subprotocol `paddock.terminal.v1`. A browser, which cannot set `Authorization` on a WebSocket, also offers its token as a second subprotocol, `bearer.<token>`; the server accepts only `paddock.terminal.v1`. The server first sends the scrollback, the latest output up to a size limit (section 7.9), so a reattaching client redraws the screen, then live output. Output and input are binary frames. `resize {cols, rows}` from the client and `exit {exitCode}` from the server are JSON text frames. Several clients may attach at once: each gets the output, and their input interleaves. The server refuses an attach it cannot serve, for a missing or expired token, a token without the terminal grant or an unknown terminal, with that HTTP error before the upgrade; a browser sees only a WebSocket that closed without opening, so the SDKs use the terminal's `GET` to diagnose a refusal. A `401` there gets a new client token; `503 unavailable(sleeping)` permits another attach because attaching can wake the sandbox. A `503 unavailable(wake_failed)` received at the handshake or on the diagnostic read ends the attach with that error, as does a `403` or `404`. After a disconnect, the SDKs attach again, with a new client token when the old one expired, and so get the scrollback again (section 8.4).
- **Foreground.** `paddockd sandbox` reads the terminal's foreground process group on every get and list, so a client that polls `GET` sees whether a command runs in a shell, and which, without waking or holding the sandbox (section 7.7).
- **Lifetime.** A terminal lives until its process exits, and what that one left in the background goes on without the terminal, or until a client closes it, which kills its process with all that it started. It survives every client disconnecting, a daemon restart and a daemon self-update, and a sleep only where the provider's pause keeps the sandbox's memory (395 §5.4); where it does not, the wake is a cold boot. A reboot, a cold boot, a rollback, a loss or a recreate ends it with every other process; its id is then unknown (`404`). After a self-update, `paddockd sandbox` moves to the new release once no terminal's process and no exec runs (262 §6.10); a terminal whose process has exited is then unknown too. No event records any of this.

### 7.6 File watch

`GET /agents/{agentId}/file-watch?path=` is a server-sent event stream:

| SSE `event` | `data`                                                                                                                   |
| ----------- | ------------------------------------------------------------------------------------------------------------------------ |
| `resync`    | `{}`: read again what you show. Always the first frame, and after any gap                                                |
| `change`    | `{path, change, to}`: `change` is `created`, `modified`, `deleted` or `moved`; `to` is set only for `moved`, else `null` |

The SDKs yield each frame with its SSE event as `kind`: `{kind: "resync"}` or `{kind: "change", path, change, to}` (`FileWatchEvent`). Changes are coalesced per path over a short window, 100 ms by default. A gap (the watch overflowed, `paddockd sandbox` restarted, the sandbox slept and woke, or was rolled back) is always followed by `resync`, so a client never trusts a stale tree. A watch neither wakes the sandbox nor holds it: on a sleeping sandbox the stream stays open and silent, and resumes with `resync` when the sandbox wakes. The stream of a client token ends when the token expires; the SDKs open it again with a new one.

A watch covers the whole tree or fails. When the machine has no inotify watch left for a directory of it (`fs.inotify.max_user_watches`), the watch is refused with `429 rate_limited`, or ends if it runs already, and `message` names the directory.

### 7.7 Wake and hold

The operations that wake a sleeping sandbox also wait for an unfinished resume of an `awake` one (263 §6.1). If the resume needs an external change, they return `wake_failed` during the backoff and request a retry after it. For example, after restoring an unpublished daemon release, listing a directory retries the resume without sending a message or starting a new wake.

| Operation                           | Wakes a sleeping sandbox                                                | Holds it awake                                                                   |
| ----------------------------------- | ----------------------------------------------------------------------- | -------------------------------------------------------------------------------- |
| Exec                                | yes                                                                     | while it runs                                                                    |
| Open, attach to or close a terminal | yes                                                                     | while a client is attached, and the hold period after its latest input or output |
| List or get terminals               | no: `503 unavailable(sleeping)` while not awake, which is not retryable | no                                                                               |
| File watch                          | no                                                                      | no                                                                               |
| Every file operation                | yes                                                                     | the hold period after it (263 §6.6)                                              |

A lost sandbox refuses every operation with `409 conflict(sandbox_lost)`. An operation that needs the sandbox and finds that the last attempt to wake or resume it failed returns `503 unavailable(wake_failed)` with `message` and `details.retryAt` (section 2.7). The SDKs do not retry it automatically. A wake still running when the wait ends is `503 unavailable(provider_unreachable)`; an awake sandbox that cannot be reached, such as one whose daemon drops during an exec, is `503 unavailable(disconnected)`. Those two errors are retryable. `sleeping` is only the answer of an operation that does not wake the sandbox. The hold period is 263's (263 §5.8).

### 7.8 Authentication

A deployment credential may use the primitives the auth plugin allows its identity: `agents.sandbox` for exec and terminals, `agents.files.read` for a watch (371 §3.4). A client token needs the `terminal` grant for terminals and for exec, and the `files:read` grant for a watch; no token narrowed to a session holds either (section 3.9).

### 7.9 Limits

An exec's `timeoutSeconds` is 1 to 3600, else `400 invalid_request`, and 60 when unset. The other limits are defaults of the implementation (section 2.9):

| Limit                            | Default          |
| -------------------------------- | ---------------- |
| Execs running at once, per agent | 16               |
| Terminals per agent              | 32               |
| Terminal scrollback              | 1 MiB            |
| Clients attached to one terminal | 8                |
| File watches per agent           | 16               |

A request past a limit is `429 rate_limited` for a count, and `413 payload_too_large` for a size.

### 7.10 What the agent sees

Nothing directly. An app's `git commit` through exec changes the workspace as a file write does: the agent sees the result the next time it looks, and no event tells it (261 §5.6). An app that wants the agent to know sends it a message.

---

## 8. SDKs

There is one SDK for the hosted service and for a self-hosted deployment; both speak the same API. The JS SDK has a server package, for a backend that holds the deployment credential, and a client package, for a browser or an app that holds client tokens. The Go SDK is a server SDK, with the server package's interfaces. There is no Python SDK. The SDKs give data and subscriptions; the React bindings on the client package, `@paddockai/react` and `@paddockai/react-dom`, are defined in [365-react.md](365-react.md).

### 8.1 Types generated from proto

Each SDK's types are generated from the proto packages `paddock.core.v1` and `paddock.public.v1`, the session view's objects and the watches' wire frames (`SessionWatchFrame`, `AgentWatchFrame`, `SessionsWatchFrame`) included, so no SDK copies the contract by hand. The SDK's own types, which have no route of their own and are not in proto, are section 8.4's: the handles' options, the subscriptions and the frames they yield, the connections, the result of a collected exec, the errors and the lists. Beside the options of the JSON shape, described below, three proto options carry what proto alone cannot say:

- `(paddock.values)`, a field option listing an enum-like string's values, such as `"bypass|auto|workspace"`, so the generators emit string unions and typed constants;
- `google.api.http` on the methods of the public services, giving each operation's method and path;
- `(paddock.route)` on those methods, the route's contract beyond its method and path, as flags: `by_message_id`, a message write that takes no `Idempotency-Key` and is retried by its message id (section 5.5), as is a write whose body may have a message when it has one; `no_receipt`, a write that stores no receipt, so a retry with the same `Idempotency-Key` is carried out again (section 5); `action`, what the auth plugin is asked for a deployment credential, on the project, agent or session that the path names (371 §3.4); `grant`, the grant with which a client token may call the route, `*` for any token that reaches the agent, and none when only a deployment credential may; `nullable_response`, a route whose answer may be `null`; `optional_body`, a write whose body may be left out; `max_body`, the most bytes of a route's JSON body when that is not 1 MiB (section 2.9); `once`, a write that a retry would carry out twice, so the SDKs send it once; `long`, a route whose answer may take minutes, so the SDKs give each attempt at least 10; and `sdk`, the name of the route's method on the SDKs' handles, such as `agent.secrets.set`.

```text
api/proto (paddock.core.v1, paddock.public.v1)
  │  protoc-gen-paddock (tools/, Go)
  ├──► api/openapi/paddock.v1.yaml, api/schema/v1/*.json  (the API reference reads these)
  ├──► sdk/go/paddock/types_gen.go                         (Go structs, JSON tags, pointers for nullable fields)
  ├──► sdk/go/paddock/methods_gen.go                       (the handles of the Go SDK, with a method for each route that has an sdk name)
  ├──► sdk/js/packages/wire/src/gen/methods.ts, server.ts  (the same for the JS SDKs: what a client token may call, and the server package's rest)
  │
  └── openapi-typescript ──► sdk/js/packages/wire/src/gen/openapi.ts  (the types, by their names in the contract)
```

Our generator, `protoc-gen-paddock`, writes OpenAPI and JSON Schema that follow the log codec, which proto's own tools cannot: `null` for an unset optional field, strings for enums and times, the content of a message beside its `id` and `kind`, and the unions discriminated by `kind` and by an event's `type`. TypeScript comes from the OpenAPI document through `openapi-typescript`.

- **Unions.** A union that holds what its `kind` names is a proto message with a `kind` field and one `oneof` whose cases are named after the kinds; the `oneof`'s name is its JSON key, such as `SandboxProvider.config`. `Message` is such a union too, but the fields of its case stand in the JSON beside its own. A union that holds an event's data is a proto message with a `type` and a `data`, such as `Event`, `Marker`, and `Item`, which has a `message` instead when it is one. A union whose members carry their own fields beside `kind`, such as `SessionWatchFrame`, `AgentWatchFrame` and `SessionsWatchFrame`, is a proto message with one `oneof` whose cases are messages, each with a `kind` field of one value; its JSON is the set case's object alone. `MCPServerInput` is such a union, with the cases `StdioMCPServerInput` and `HttpMCPServerInput`. Every union the API returns has a fallback member for a `kind` or a `type` the SDK does not know; a union only sent, such as `CreateSandboxProviderRequest`, has none: TypeScript a member whose `kind` or `type` has the type `UnknownKind` (`UnknownItem`, `UnknownMarker`, `UnknownMessage`, `UnknownEvent` and the others), a string type apart from every known one, so that a `switch` narrows each known case and keeps a `default`; at run time it holds the server's string as it came, and code that checks for one newer than its SDK compares `item.type as string`. The fallback member carries every field that all members share, so a client keeps an item or a marker it does not know in its place by `id` and `position`. In TypeScript an item with a `message` has no `type`, and one with a `type` no `message`, so `if (item.message)` narrows it. In Go, a message is a struct with its `Kind` and the fields of every kind, and each says on which kinds it is set. An event, an item, a marker and a `kind` union with a data `oneof`, such as `SandboxProvider`, keep the data's raw JSON, and a `Decode()` (`DecodeData()`, `DecodeConfig()`) returns the typed member, or the unknown one (`UnknownData` for an event's data, the raw JSON for a `kind` union); a union whose JSON is the case's object alone is a struct with one pointer field per case, of which exactly one is set. Such a union and a message have an `Unknown json.RawMessage`, which holds one of a `kind` the SDK does not know and is written back byte for byte.
- **Required fields.** Every field of a response is in its JSON, `null` when unset, but for one marked `(paddock.omit_unset)`. A request's field is required when it has no presence in proto, that is, it is not `optional`, not a message, not a list and not a map; so is the case of a union's `oneof`, and so is a field marked `(paddock.required)`. The mark is for a request field that proto gives presence but the request may not leave out: a list such as `CreateModelProviderRequest.models`, a map such as `SkillInput.files`, a message such as `SendRequest.message`, and an `optional` field whose `null` is a value of its own, such as `PluginInput.source`, which is required and nullable. Every other field of a request may be left out. The generated types say the same as section 3.11, so a request without a required field does not compile in TypeScript.
- **The JSON shape lives in proto.** What JSON writes differently from proto's own mapping is an option in `api/proto/paddock/options.proto`, which the codec and the generator both read from the descriptors: `(paddock.omit_unset)` on a field whose key is left out while unset, `(paddock.union_tag)` on a union discriminated by a field other than its cases' names, `(paddock.untagged)` on a union written as its case's object alone, `(paddock.scalar)` on a message written as its one field's value, `(paddock.kinds)` on each case of a message's content, naming the kinds it carries, or on a field that holds a message, naming the kinds it can hold, and `(paddock.by_state)` on a field whose type its message's `state` gives, such as `Turn.reason`, from which TypeScript gets a union by `state` and Go the methods of section 8.6.
- **The opaque strings.** `Cursor` and `Position` are proto messages with one string field `value`, written as that string, and the only cursor types every SDK exports, each documented as section 4.1 says: what it is for, that it is opaque, and that only `Position` is compared, and only within one session.
- **One golden test for every language.** Every JSON example in 261, and every fixture in `api/fixtures`, view objects and watch frames included, decodes and encodes back byte for byte in Go and TypeScript, as the codec's golden test does for the server (263 §10).
- **Methods.** A route with an `sdk` name is a method at that place of the tree of handles (section 8.2): `agent.secrets.set` is JavaScript's `paddock.agent(id).secrets.set` and Go's `client.Agent(id).Secrets.Set`. The generator writes the method whole, its path, query, body, options, retry and timeout by the route's flags, and its documentation from the route's comment in proto. The SDK writes by hand what a route does not say, such as bodies that are bytes, streams, the terminal's WebSocket and the lists of a config.
- **CI** regenerates every output and fails on a difference.

### 8.2 The shape: handles on the resource tree

The SDK follows the resource tree. What lives in a project is reached from a project handle, what lives in an agent from an agent handle, and what lives in a session from a session handle; no namespace sits flat at the top and names its resource with an id argument.

```ts
import { Paddock } from "@paddockai/server";

const paddock = new Paddock({
  credential?: string | (() => string | Promise<string>), // default: PADDOCK_CREDENTIAL
  renew?: (stale: string) => void | Promise<void>,        // section 8.4
  baseUrl?: string,                                       // default: PADDOCK_BASE_URL; the constructor throws with neither
  maxRetries?: number,                                    // default 2
  timeoutMs?: number,                                     // per attempt; default 60_000
  fetch?: typeof fetch,
  WebSocket?: WebSocketConstructor,
});

paddock.projects                 // create, list
paddock.project(projectId)       // a project handle
  .get() .update() .delete()
  .templates                     // createVersion, list, get, listVersions, getVersion, listFiles, readFile, delete, deleteVersion
  .models                        // list
  .modelProviders                // create, list, get, update, delete, test
  .sandboxProviders              // create, list, get, update, delete
  .agents                        // create, list
  .sessions                      // list: the project's sessions across its agents
  .tokens                        // create
  .usage()                       // the project's usage (529 §6.4)
paddock.agent(agentId)           // an agent handle
  .get() .update() .delete() .watch() .fork() .recreateSandbox() .usage() .models() .harnesses()
  .commits                       // create, revert, list, get
  .definition                    // list, read
  .inbox                         // list, events, rerun
  .secrets                       // list, set, delete
  .config                        // get, update; mcpServers, plugins, skills, marketplaces
  .files                         // list, read, readStream, write, delete, watch
  .exec                          // run, stream
  .terminals                     // open, list, get, close, attach
  .sessions                      // create (with an external id and a first message), list, watch, follow: the agent's sessions
  .events                        // list, stream
paddock.session(sessionId)       // a session handle
  .get() .view() .update() .delete() .usage()
  .send() .stop() .compact() .answer()
  .history() .threads() .tasks() .getTurn() .getThread() .getTask() .readAttachment() .watch()
  .config                        // get, update; mcpServers, plugins, skills, marketplaces
  .events                        // list, stream
```

Each method maps to one route of sections 3 and 4, or to a stream or a WebSocket of sections 4 and 7: `agt.update` to `PATCH /agents/{id}`, `agt.config.mcpServers.setEnabled(name, enabled)` to `PATCH /agents/{id}/config` with `{mcpServers: {[name]: {enabled}}}`, `ses.send({text, messageId})` to `POST /sessions/{id}/messages`, `ses.stop({target})` to `POST /sessions/{id}/stop`, `ses.events.list()` to `GET /sessions/{id}/events`, and so on.

**Handles.**

- `paddock.project(id)`, `paddock.agent(id)` and `paddock.session(id)`, and the client's `client.agent(id)` and `client.session(id)`, are local: making one sends no request and checks neither that the resource exists nor that the caller may reach it. The first call on a handle gets the server's answer, such as `404` for a resource that does not exist or that the caller may not read. Handles are made and dropped freely, with no cache.
- A handle holds no resource data. A read returns plain data with no methods, as of that read; a client that needs the state kept fresh watches it.
- Agent and session ids are unique across a deployment and never reused, and the server finds a resource's project and agent from its id (371 §5.1). So `paddock.agent(agentId)` and `paddock.session(sessionId)` are entered directly, without a project or an agent handle first.
- `paddock.projects` holds only what has no project yet: `create` and `list`. Reading, renaming and deleting a project are `prj.get()`, `prj.update()` and `prj.delete()` on its handle, as an agent's and a session's are on theirs.
- A project handle carries every operation on what a project names by name or by its own id (templates, model providers, sandbox provider instances, models), the create and list of agents, the list of sessions across its agents, and client tokens: a key may reach several projects, so these requests name one, and template and model provider names are unique only within a project.
- Templates and model providers are addressed by name, sandbox provider instances by their `sbp_` id. A template's name is part of `name@N` and a model provider's of every model id a config writes, `provider/id`, so those names never change. An instance also has a name, unique in its project, but only for people to tell instances apart: it may change, and the routes and an agent's `sandboxProvider` take the id (395 §3.5).
- A session is created on `agt.sessions` and listed on `agt.sessions`, for that agent, or on `prj.sessions`, across the agents asked for; every operation on a known session is on its handle, and `ses.send()` is the one way to send.
- A turn, a thread and a task have ids that mean something only within their session, so they have no handles: `ses.getTurn`, `ses.getThread` and `ses.getTask` read them.

**Methods worth a note.**

- `agt.commits.create({ message, files, parent? })` commits files to the agent's directory and `agt.commits.revert(commit, { message?, parent? })` takes back what a commit changed; both return the `AgentCommit`. `files` maps a path to its content, and `null` deletes the file, while an empty string leaves an empty one. `agt.commits.list()` is a `List<AgentCommit>`, newest first, and `agt.commits.get(commit)` returns an `AgentCommitDetail` with the diff. A commit that fails a check throws a `PaddockError` whose `message` is the text the agent would read, line breaks included (351 §3.3). A commit that changes a function returns once the sandbox has loaded it (351 §12.1), so `create` and `revert` have the longer timeout per attempt of an upload.
- `agt.definition.list()` is a `List<DefinitionFile>` of the live version's files, by path, and `agt.definition.read(path)` returns the bytes of one, a `Uint8Array`. `prj.templates.listFiles(name, version)` and `prj.templates.readFile(name, version, path)` are the same for a template version. The path of a read is checked as every file path is (section 8.4).
- `agt.inbox.list()` is a `List<InboxEntry>`, `agt.inbox.events(name, { status? })` a `List<InboxEvent>`, newest first, and `agt.inbox.rerun(name, { event? })` runs an entry's failed events again, or the one event named, and returns those it queued.
- `prj.agents.create` sends `template` as given, `name@N` or `name`: the api resolves a name alone (section 3.1), and no SDK resolves one itself. An upload of `createVersion` gets a longer timeout per attempt, 10 minutes by default.
- `agt.sessions.create({ externalId?, harness?, cwd?, systemPrompt?, config?, metadata?, message? })` returns `CreateSessionResult` (section 3.3). `message` is a `SessionMessage`, `{ messageId?, text, metadata?, attachments? }`, the one shape a send takes too, and the SDK mints `messageId` when it is left out.
- `ses.stop()` without a `target` also cancels every message queued in the session at that moment; with a `target` it cancels none. `cancelQueued` chooses either way explicitly (section 3.4).
- `ses.send(message)`, with the `SessionMessage` `{ messageId?, text, metadata?, attachments? }`, `ses.stop({ target?, cancelQueued?, messageId? })`, `ses.compact({ messageId? })` and `ses.answer(questionId, { messageId?, answers } | { messageId?, dismiss: true })` return `SendReceipt`; the SDK mints each `messageId` left out, once per call. A send first writes each attachment under that id, with a request of its own (section 3.4), and then sends the message that names the answers; `agt.sessions.create` does the same under the agent. What happens next, the input's fate or the question's new state, is on `ses.watch()`.
- `messageIdFrom(seed)` derives a `msg_` id from an app's seed, such as its own message id, deterministically, so a resend after a restart hits the same message with no id format of the app's own; `newMessageId()` and `newAgentId()` mint fresh ones. The derivation is part of the contract, the same in every SDK, so a front end and a backend in different languages derive the same id for the same seed:
  1. Take the SHA-256 of the UTF-8 bytes of `paddock.message-id.v1`, one zero byte, and the UTF-8 bytes of the seed.
  2. Read its first 16 bytes as a 128-bit big-endian number, and write it as 26 characters of lower-case Crockford base32 (`0123456789abcdefghjkmnpqrstvwxyz`), most significant first, the first character carrying the top 3 bits, as every paddock id's suffix is written.
  3. Prefix `msg_`.

  The seed is a string of 1 to 1024 Unicode characters (code points) with a UTF-8 encoding; an empty, longer or ill-formed one, such as one with a lone surrogate, throws `PaddockError` `400 invalid_request(field=seed)` without a request. The id's ULID time part is then arbitrary, and paddock reads no time from a message id. A message id is unique in the agent's log (section 5.5), so an app whose seeds may repeat across its sessions puts the session in the seed. `messageIdFrom("thread_7f3/msg_1")` is `msg_1x1x86t6ynhsz0v5nd661z6c89`. The shared test vectors are in `api/fixtures/message-ids.json`.

- `agt.files.readStream(path)` returns a `ReadableStream` and `agt.files.write(path, data)` accepts one, so neither holds a whole file in memory; a write gets the longer timeout per attempt of a `createVersion`; `agt.terminals.attach(id)` returns a connection to read output from and write input and resizes to.
- `agt.files.read` and `ses.readAttachment` return only the bytes the response declared: a body whose length differs from its `Content-Range`, or, for a `200` without `Content-Encoding`, from its `Content-Length`, is a `PaddockConnectionError` and is retried as one; a `206` without a valid `Content-Range` is `PaddockError` `internal`. The per-attempt timeout ends when the response's headers arrive, so a large body is not cut short by it.
- `ses.get()` returns the `Session`, `ses.view({ turns? })` the `SessionSnapshot`, its `live` the session's live facts or `null`, and `ses.history({ threadId?, cursor?, limit? })` a `List<Turn, TurnPage>`: awaited, its first page; iterated with `for await`, every turn of every page, from the newest page to the oldest; `.pages()` page by page; `.all()` every turn in one array, in the order `for await` gives them. `turns` is a parameter of `view` and `watch` alone. `ses.threads({ cursor?, limit? })` and `ses.tasks({ cursor?, limit? })` are the lists of section 4.2, a `List<Thread>` and a `List<Task>`, newest first.
- `agt.config` and `ses.config` have the same methods: `get()`, `update(patch)`, and on `mcpServers`, `plugins` and `skills` `set(name, spec)`, `remove(name)` and `setEnabled(name, enabled)`, on `marketplaces` `set` and `remove`. Each returns `ConfigLayers`. The agent's writes take `resetSessions` in their options, `false` by default; the session's take none (section 3.8).
- `prj.sessions.list({ agents?, order? })` returns a `List<Session>`; `agents` names 1 to 100 agents, and an empty array is refused before sending, `400 invalid_request` with `details.field` `agents`, so an empty set never widens to every agent of the project. `order` is `"createdAt"` (the default) or `"lastActivityAt"` (section 3.3). `agt.sessions.list({ order? })` returns the same for one agent.
- `agt.sessions.follow({ order?, limit? })` is the agent's session list kept current, a subscription (section 8.4) whose updates are `SessionList`, `{kind: "list", sessions, hasMore}`, and the `connection` and `end` of every watch: the newest sessions of the agent, 50 unless `limit` says otherwise, as one list in the list's order, then the whole list again after each change of it. It is the agent's session watch, put together: a changed session takes its place in the list, a new one joins it, a deleted one leaves, and one that is older than the last of a list with `hasMore` stays out. For older sessions an app follows again with a larger `limit`. A disconnect changes nothing in the list but the time until the next one; what the server refuses for good is thrown.
- `agt.watch({ since? })`, `ses.watch({ since?, turns? })` and `agt.sessions.watch({ since?, limit?, order? })` return a subscription (section 8.4). `agt.events.list` and `agt.events.stream`, and the same on `ses.events`, read the raw log, in the server SDK only.

**The client.** `PaddockClient` has the same shape with the subset a client token can call. It serves an app's end users, who work with agents and sessions, so it knows no project: a project is the operator's unit, and its own data (the session list across agents, the model catalog, the usage) is read by the app's backend with the server SDK (section 3.9). A front end makes one client and uses it with any number of agents and sessions. The client has no list of sessions across agents: an app that shows several agents' sessions in one list merges the agents' lists itself, or lists them in its backend with `prj.sessions.list({ agents })`.

```ts
import { PaddockClient } from "@paddockai/client";

const client = new PaddockClient({
  baseUrl: string,                                      // required
  token: (scope: TokenScope) => Promise<ClientToken>,   // section 8.3
  maxRetries?: number,
  timeoutMs?: number,
  fetch?: typeof fetch,
  WebSocket?: WebSocketConstructor,
});
type TokenScope = { sessionId: string } | { agentIds: string[] };

client.agent(agentId)            // .get() .watch() .usage() .models() .harnesses() .sessions (create, list, watch, follow) .session(id) .files .terminals
client.session(sessionId)        // .get() .view() .update() .delete() .usage() .send() .stop() .compact() .answer()
                                 // .history() .threads() .tasks() .getTurn() .getThread() .getTask() .readAttachment() .watch() .config
```

| Handle              | Methods                                                                                                      | Token scope | Grant                                |
| ------------------- | ------------------------------------------------------------------------------------------------------------ | ----------- | ------------------------------------ |
| `client.agent(a)`   | `get()`, `watch()`, `models()`, `harnesses()`                                                                | agent       | none                                 |
|                     | `sessions.create()`, with or without a first message                                                         | agent       | `sessions:manage`                    |
|                     | `sessions.list()`, `sessions.watch()`, `sessions.follow()`                                                   | agent       | none                                 |
|                     | `files.list()`, `files.read()`, `files.readStream()`, `files.watch()`                                        | agent       | `files:read`                         |
|                     | `files.write()`, `files.delete()`                                                                            | agent       | `files:write`                        |
|                     | `terminals.open()`, `list()`, `get()`, `close()`, `attach()`                                                 | agent       | `terminal`                           |
|                     | `usage()`, not on a token narrowed to a session                                                              | agent       | `usage:read`                         |
| `client.session(s)` | `get()`, `view()`, `history()`, `threads()`, `tasks()`, `getTurn()`, `getThread()`, `getTask()`, `readAttachment()`, `watch()`, `config.get()` | session     | none                                 |
|                     | `send()`, `stop()`, `compact()`, `answer()`                                                                  | session     | `sessions:send` or `sessions:manage` |
|                     | `update()`, `delete()`, `config.update()`, and the entry methods of `config`                                 | session     | `sessions:manage`                    |
|                     | `usage()`                                                                                                    | session     | `usage:read`                         |

The client has no `projects` and no `project()`; `client.agent(a).session(s)` is a session handle with the agent scope, for an app that holds a token of the agent rather than one per session; its agent handle has no `exec` (a client runs commands in a terminal), no `update`, `delete`, `fork`, `recreateSandbox`, `commits`, `definition`, `inbox`, `secrets`, `config`, `tokens` or `events`; its session handle has no `events` (section 3.9).

### 8.3 Client tokens

A client never holds the deployment credential. It gets client tokens from the app's backend, which mints them with the server SDK, `paddock.project(projectId).tokens.create({ agents, author, grants, ttlSeconds? })` or `.tokens.create({ session, author, grants, ttlSeconds? })`, after its own check of who the person is and what they may do. The client's `token(scope)` callback asks the backend for one; it receives a scope, never grants: which grants a token carries is the backend's decision alone, and the SDK neither asks for grants nor checks them.

The backend's route is the app's own code; paddock ships no ready-made handler. A Next.js route handler:

```ts
// app/api/paddock-token/route.ts, the app's backend, which holds the deployment credential
const paddock = new Paddock(); // reads PADDOCK_CREDENTIAL
const project = paddock.project(process.env.PADDOCK_PROJECT!);

export async function POST(req: Request) {
  const user = await requireUser(req); // the app's own sign-in
  const scope = (await req.json()) as TokenScope;
  const author = { id: user.id, name: user.name };
  const token = await project.tokens.create(
    "sessionId" in scope
      ? { session: scope.sessionId, grants: ["sessions:send"], author }
      : { agents: scope.agentIds, grants: ["sessions:manage"], author },
  );
  const mine = await agentsOf(user); // the app's own policy
  if (!token.agents.every((id) => mine.includes(id))) return new Response("forbidden", { status: 403 });
  return Response.json(token);
}
```

Three points keep the route safe: a session-scope request gets a token narrowed to that session (`session` passed), and paddock finds its agent, so the route reads nothing first; the token leaves the route only when every agent in its `agents`, which has all it covers for either scope, is one the user may use, since paddock mints a token for any agent and any session of the project; and the token carries only the grants the client needs, here `sessions:manage` for an agents scope and `sessions:send` for a session scope, with `files:read`, `terminal` and the like added to the agents scope only for a client that uses them. When users share an agent but may not read each other's sessions, the app has to keep whose session it is and mint tokens of a user's own sessions only, because a token for the agent reads them all.

```ts
// The browser
async function token(scope: TokenScope): Promise<ClientToken> {
  const res = await fetch("/api/paddock-token", { method: "POST", body: JSON.stringify(scope) });
  if (res.status === 403) {
    throw new PaddockError({ status: 403, code: "forbidden", message: "Access denied", retryable: false });
  }
  if (!res.ok) throw new Error(`token: ${res.status}`);
  return (await res.json()) as ClientToken;
}
const client = new PaddockClient({ baseUrl, token });
const session = client.session(sessionId);
const watch = session.watch();
await session.send({ text: "hello", messageId: newMessageId() });
```

- **Scopes.** Before each call the SDK works out its scope, one of two. A call on `client.session(id)` (reading the session and its view, the conversation actions, its config and metadata) has the session scope `{sessionId}`. A call on `client.agent(id)` (reading the agent with its sandbox's state, its watch, its model catalog, its usage, listing and watching its sessions, creating sessions, files, terminals), and on a session handle from it, `client.agent(id).session(s)`, has the agents scope `{agentIds: [id]}`. The session scope carries no agent id: a handle sends no request, so the SDK does not know the session's agent, and the backend does not need it, because a token minted with `session` finds it. For an agents scope the backend may also mint a token narrowed to one session of an agent, which then follows section 3.9's rule.
- **Cache.** The SDK keeps one token per scope, keyed by the session id or the sorted agent ids, and fetches it once for concurrent calls of the same scope. It refreshes a token before its `expiresAt` by a quarter of the token's lifetime, measured from when it arrives, and at most 60 seconds, so the shortest token, 60 seconds, is used for 45.
- **Failures.** A token ends two ways for an agent: it expires, `401 unauthenticated(expired)`, or the agent is deleted, after which that agent's routes are `404`. Only on `401` does the SDK drop the cached token, fetch a new one and retry once; a second `401` is thrown as `PaddockError`. A `404` is thrown at once. A `403`, a token without the grant the call needs, is thrown as it is, with no new token and no retry.
- **Connections.** A watch and a terminal connection whose token expires reconnect with a new token from where they were, unseen by the app.
- **The callback fails.** A call throws the callback's error as it is. In a watch, a file watch or a terminal connection, the callback can refuse the scope by throwing a `PaddockError` with `retryable: false`. Whether on the first token or a refresh, the iterator throws that same error and ends. After any other callback failure it goes to `reconnecting` and retries with backoff, and a watch's `connection` updates have the callback's error (section 8.4). A callback error is not a response from the watch endpoint: even a `401` from the callback does not trigger a refresh.

### 8.4 What every SDK provides

- **Credentials.** The server SDK reads its credential, a string or a function, for every attempt and every stream connection, so a replaced credential applies at once. The JS server package also takes `renew(stale)`: on a `401` it is called once per request and per stream connection with the refused credential, then the credential is read again and the call retried once; `PADDOCK_CREDENTIAL` and `PADDOCK_BASE_URL` are the defaults. A base URL is required by every SDK: the JS server package's `new Paddock()` and Go's `NewClient` fail when neither the option nor `PADDOCK_BASE_URL` gives one, and the client package's `new PaddockClient()` fails without its `baseUrl` option. It reads no file: the credentials files belong to the CLI (section 9.4). It needs no project: each project-scoped call is on a project handle.
- **Options.** Every method takes `RequestOptions` last, `{signal?, timeoutMs?}`; a message write (`send`, `stop`, `compact`, `answer` and `agt.sessions.create` with a message) takes `MessageOptions`, which adds `retryForMs`, and every other write, `agt.sessions.create` without a message included, takes `WriteOptions`, which adds `idempotencyKey`; a token's create, an exec and a terminal's open and close take `RequestOptions` alone. The message itself, its attachments and metadata included, is never in the options. In the server SDK the options of both kinds of write also take `AuthorOption`'s `author`, `{id, name?}`, which records the write as made for a person: the SDK sends it as the `Paddock-Author` header of the write (section 2.5), never in the body. The client SDK has no `author`: a client token's writes are its own author's.
- **Errors.** Every response outside 2xx is thrown as `PaddockError {status, code, reason, details, requestId, retryAfterMs, retryable}`, with the body of section 2.7. A network failure is `PaddockConnectionError`, and a timed-out attempt `PaddockTimeoutError`, a subclass of it. Each has a static `.is(e)` that works across copies of the package. A caller's input error the SDK finds itself, such as a path with a `..`, or an attachment whose data it cannot read, is a `PaddockError` too, with `requestId` `null`, and is thrown before anything is sent. But for a timeout, which also covers the wait for the credential, only a request that went out can fail as a `PaddockConnectionError`: what fails before is such an input error, or the error of the client's `token` callback, thrown as it is (section 8.3).
- **Retries.** The SDK retries every error whose `retryable` is true and no other, and connection errors and timed-out attempts. A response that carries no error body of this API, such as a proxy's, has no `retryable` of its own: the SDK counts it retryable when its status is 5xx and not otherwise, `408` and `429` included. It follows `Retry-After`, else a jittered backoff, from 0.5 to 8 seconds by default, at most `maxRetries` times. In the JS SDKs a message write with `retryForMs` is retried by the same rules until that time is over instead, however often that is: the message id makes it safe. The time covers the whole call: reading and writing the attachments, getting or renewing the credential, every attempt and every wait. No attempt starts after it, by the wall clock, since the timers of a suspended app run late. The call then ends, with the error of the last attempt, or with a `PaddockTimeoutError` when none has ended; the message may have been recorded all the same.
- **Safe writes.** The SDK automatically retries every write except tokens.create, exec and a file written from a stream that it cannot rewind; when retrying across processes, pass the same messageId for message writes and the same idempotencyKey for other writes. A message write carries its `messageId`, minted once per call when left out, and no `Idempotency-Key`; it is safe to retry without limit (section 5.5), and so are the writes of its attachments. A session's create with a message is a message write; without one it is any other write (section 3.3). Every other write that stores a receipt gets an `Idempotency-Key` the SDK mints once per call, or the caller's `idempotencyKey`, which also makes a retry across processes hit the same receipt; a retry replays the first result (section 5). A file write, which replaces the file, and a terminal's open, by its id, are idempotent without a receipt. The deletes without a receipt (a file, a terminal's close) are retried, and a retry's `404` after a first attempt with no answer counts as success. A token's create, an exec's run and an exec's stream are sent once and never retried.
- **Lists.** Awaiting a list gives only its first page, `{data, nextCursor}`, not every item. A list returns `List<T>`: iterated with `for await`, it is every item of every page; `.pages()` iterates page by page; `.all()` reads every page and returns every item in one array. A thread's history is a `List<Turn, TurnPage>` the same way, its page a `TurnPage` (section 4.2).
- **Subscriptions.** `ses.watch()`, `agt.watch()`, and `agt.sessions.watch()` return a `SessionSubscription`, an `AgentSubscription` and a `SessionsSubscription`, async iterables of `ViewUpdate`, `AgentUpdate` and `SessionsUpdate`, with `cursor` (the latest cursor received), `state` (`connecting`, `open`, `reconnecting` or `ended`), `close()` and `reconnect()`. The SDK owns the connection. After a disconnect, and when no data comes for an idle timeout, 45 seconds by default, while it opens a connection or on an open one, it goes to `reconnecting`, reconnects with backoff, from 0.5 to 30 seconds by default (reset once a connection is stable) and no sooner than a `Retry-After` asks within those 30, from its latest cursor, and the server sends `synced` again. It maps the wire frames of sections 4.3 and 4.4 to these unions (the session watch's `session` frame included): every frame but `end` as it is, and frames of its own, `{kind: "connection", state, retryInMs, error}`, to report the connection. `error` is why the last attempt to connect failed, as it was thrown, a `token` callback's own error included, from the first attempt that fails until a connection opens again, and otherwise `null`: a connection that ends after it brought something is not a failed attempt, and one that ends before is. A session watch applies each `delta` itself, once and in order, to the item as the snapshot or its latest `item` frame on the same connection gave it, and yields the item whole at once, as an `item` update with `cursor` `null`; it never yields a `delta`. The daemon alone paces growing text (263 §5.8), so the SDK holds nothing back. On the server's `end` with `token_expired` it reconnects with a new token; with `deleted` it ends with `{kind: "end", reason: "deleted"}`; `close()` or the `signal` ends it with `reason: "closed"`. An error that cannot be retried (a `401` after a new token, a `403`, a `404`) is thrown from the iterator. `reconnect()` drops the current connection at once and opens a new one from the latest cursor with no backoff wait, reporting `{kind: "connection", state: "reconnecting", retryInMs: 0}` first; called during a backoff wait it ends the wait; on an ended subscription it does nothing. It is for an app that knows its connection went stale before the idle timeout can tell, such as a mobile app coming back to the foreground or a network change; the SDK does not watch the platform's lifecycle itself. Each call is its own subscription.
- **Terminals, file watches and the raw event stream** reconnect by the same rules: the same waits, a new credential after one `401`, another try after a credential that could not be read. Only a terminal's open connection may be silent for any time, since its shell may have nothing to say. A terminal yields `{kind: "connection", state: "reconnecting"}`, attaches again, yields `{kind: "connection", state: "open"}` and gets its scrollback again, so an app clears the screen at that open and the replay redraws it; a file watch gets `resync` again, and the event stream goes on after the last event it gave. A terminal yields `{kind: "connection", state: "open"}` at its first open too, before the scrollback. Its `write` and `resize` work from the moment `attach` returns: input and the latest resize given before the first open, also while a refused first attach is attempted again, are kept and sent at that open, the resize first (the JavaScript SDK keeps up to 1 MiB of such input and refuses more with `invalid_request`; Go's `Attach` returns only once the connection is open); input and resizes while a dropped connection reconnects are dropped, since they were meant for a screen the person no longer sees.
- **Paths.** A file path is UTF-8 without NUL, at most 4096 bytes, with no `..`, no empty segment and no trailing slash; relative paths are under `/home/user/workspace`. The API refuses any other with `400 invalid_request(field=path)`. A `..` the SDK refuses itself, with the same error and before sending: an HTTP client or a server on the way may resolve it, and the request would name another file. So it does with an id or a name that is empty, `.` or `..`, by its own field: `DELETE …/terminals/..` would reach the agent. The JS SDKs also refuse a path or an id that has a lone surrogate, which no URL can carry. A segment that is empty or `.` the SDKs leave out of the path of a file's route, which has none (section 2.1).
- **Identification.** Every HTTP request carries `Paddock-Client` (section 2.11): `js-server/VERSION` from `@paddockai/server`, `js-client/VERSION` from `@paddockai/client` and `go/VERSION` from the Go SDK, with the package's own release version. The Go SDK exports its version as `Version`, and `Options.Client` replaces the whole value; the CLI sets it to `cli/VERSION`, with the CLI's version. A JS terminal's WebSocket carries no such header.
- **Forward compatibility.** Every SDK accepts unknown fields, item kinds, marker kinds, frame kinds, enum values and error codes (section 2.3).

The SDK's own types, the same in the server and the client package where both have the method, are these; the Go SDK has the same with Go names:

```ts
interface RequestOptions {
  signal?: AbortSignal;
  timeoutMs?: number;
}
interface MessageOptions extends RequestOptions {
  retryForMs?: number; // how long the call may go on trying, instead of maxRetries
} // send, stop, compact, answer and agt.sessions.create with a message
interface WriteOptions extends RequestOptions {
  idempotencyKey?: string; // minted by the SDK when left out; used only by a write that stores a receipt
} // every other write, but for tokens.create, exec and a terminal's open and close
interface AuthorOption {
  author?: Author;
} // server SDK only: added to MessageOptions and WriteOptions
interface ListParams {
  limit?: number;
  cursor?: Cursor;
}
interface Page<T> {
  data: T[];
  nextCursor: Cursor | null;
}
interface List<T, P extends { nextCursor: Cursor | null } = Page<T>> extends PromiseLike<P>, AsyncIterable<T> {
  pages(): AsyncIterable<P>;
  all(): Promise<T[]>;
}

interface PaddockError extends Error {
  status: number;
  code: string;
  reason: string | null;
  details: ErrorDetails;
  requestId: string | null; // null for an input error the SDK finds before sending
  retryAfterMs: number | null;
  retryable: boolean;
}
interface ErrorDetails {
  field?: string;
  missing?: string[];
  contents?: Array<"agents" | "templates" | "modelProviders" | "sandboxProviders">;
  agentId?: string;
  template?: string;
  retryAt?: string;
}

// agt.config is ConfigHandle<AgentConfigWriteOptions>; ses.config is ConfigHandle<WriteOptions>.
interface ConfigHandle<O extends WriteOptions> {
  get(o?: RequestOptions): Promise<ConfigLayers>;
  update(patch: ConfigPatch, o?: O): Promise<ConfigLayers>;
  mcpServers: ToggleableConfigEntries<MCPServerInput, O>;
  plugins: ToggleableConfigEntries<PluginInput, O>;
  skills: ToggleableConfigEntries<SkillInput, O>;
  marketplaces: ConfigEntries<MarketplaceInput, O>;
}
interface ConfigEntries<S, O> {
  set(name: string, spec: S, o?: O): Promise<ConfigLayers>;
  remove(name: string, o?: O): Promise<ConfigLayers>;
}
interface ToggleableConfigEntries<S, O> extends ConfigEntries<S, O> {
  setEnabled(name: string, enabled: boolean, o?: O): Promise<ConfigLayers>;
}
interface AgentConfigWriteOptions extends WriteOptions {
  resetSessions?: boolean; // default false (section 3.8)
}

interface WatchOptions {
  since?: Cursor;
  turns?: number;
  signal?: AbortSignal;
}
interface AgentWatchOptions {
  since?: Cursor;
  signal?: AbortSignal;
}
type ConnectionUpdate = {
  kind: "connection";
  state: "connecting" | "open" | "reconnecting";
  retryInMs: number | null;
  error: Error | null; // why the last attempt to connect failed, until a connection opens again
};
type ViewUpdate =
  | Exclude<SessionWatchFrame, { kind: "end" | "delta" }>
  | ConnectionUpdate
  | { kind: "end"; reason: "deleted" | "closed" };
type AgentUpdate =
  Exclude<AgentWatchFrame, { kind: "end" }> | ConnectionUpdate | { kind: "end"; reason: "deleted" | "closed" };
interface SessionSubscription extends AsyncIterable<ViewUpdate> {
  readonly cursor: Cursor | null; // the cursor of the latest update that carried one
  readonly state: "connecting" | "open" | "reconnecting" | "ended";
  close(): void;
  reconnect(): void; // drops the connection now and resumes from cursor, with no backoff wait
}
interface AgentSubscription extends AsyncIterable<AgentUpdate> {
  readonly cursor: Cursor | null;
  readonly state: "connecting" | "open" | "reconnecting" | "ended";
  close(): void;
  reconnect(): void; // drops the connection now and resumes from cursor, with no backoff wait
}
type SessionsUpdate =
  | Exclude<SessionsWatchFrame, { kind: "end" }>
  | ConnectionUpdate
  | { kind: "end"; reason: "deleted" | "closed" };
interface SessionsSubscription extends AsyncIterable<SessionsUpdate> {
  readonly cursor: Cursor | null;
  readonly state: "connecting" | "open" | "reconnecting" | "ended";
  close(): void;
  reconnect(): void; // drops the connection now and resumes from cursor, with no backoff wait
}
interface SessionList {
  readonly kind: "list";
  readonly sessions: readonly Session[];
  readonly hasMore: boolean; // whether the agent has older sessions than these
}

interface FileContent {
  data: Uint8Array;
  size: number;
  range: { start: number; end: number } | null;
}
type FileWatchEvent =
  | { kind: "resync" }
  | { kind: "change"; path: string; change: "created" | "modified" | "deleted" | "moved"; to: string | null };
interface FileWatch extends AsyncIterable<FileWatchEvent> {
  close(): void;
}

type ExecEvent =
  | { kind: "stdout"; data: string }
  | { kind: "stderr"; data: string }
  | { kind: "exit"; exitCode: number | null; signal: string | null; durationMs: number };
interface ExecStream extends AsyncIterable<ExecEvent> {
  close(): void; // kills the command
}

type TerminalMessage =
  | { kind: "output"; data: Uint8Array }
  | { kind: "exit"; exitCode: number | null }
  | { kind: "connection"; state: "open" | "reconnecting" };
interface TerminalConnection extends AsyncIterable<TerminalMessage> {
  write(data: Uint8Array | string): void;
  resize(cols: number, rows: number): void;
  close(): void;
}
```

`ViewUpdate`, `AgentUpdate` and `SessionsUpdate` are what an app sees; `SessionWatchFrame`, `AgentWatchFrame` and `SessionsWatchFrame` are what the wire carries, and no SDK exports them as the subscriptions' types. The wire's `end` with `token_expired` never reaches the app. `files.read` returns `FileContent`, with `range` set for a ranged read. `exec.run` returns `ExecResult` and `exec.stream` an `ExecStream`. `terminals.attach` returns a `TerminalConnection`, which yields the output as `output`, and `connection` at each open and while it reconnects; each `connection` `open` comes right before the scrollback replays.

What the SDKs leave to the app is every display choice: how an item or a tool call is drawn, which items are grouped or hidden (a repeated message included), titles, labels, timers and layout. The view gives the facts these are built from: a running turn's `startedAt` for its stopwatch, a thread's `plan` for its plan, `summary.pendingQuestions` for a question card, `summary.running` and `summary.background` for a sidebar's dots.

### 8.5 The packages

- **`@paddockai/wire`** is internal and not published. It holds the generated types, the transport, the retries and the list and subscription machinery, and `@paddockai/client` and `@paddockai/server` each bundle their own copy of it. An app therefore never installs or pins it, and checks an error with `PaddockError.is(e)` or by its `code`, not with `instanceof` across packages.
- **`@paddockai/server`**: `Paddock`, the whole tree of section 8.2, for a backend with the deployment credential.
- **`@paddockai/client`**: `PaddockClient`, the client subset of section 8.2, with the token cache of section 8.3, for browsers and apps.
- **`@paddockai/react`**: `PaddockProvider`, `SessionScope` and the data hooks over the client, with one store per session and per agent; no DOM, so it runs on React Native as it is. **`@paddockai/react-dom`**: the Web-only interaction hooks, with `@paddockai/react` and `react` as peers, at the same version. Both are defined in [365-react.md](365-react.md).
- **`@paddockai/primitives`**: what the functions in an agent's directory are written with (351 §5). `@paddockai/primitives/sources` has `schedule` and the types of a function, `Handler`, `Agent` and `Tick`, and of a source, `Source`; and `@paddockai/primitives/testing` has a fake `agent` that collects what a function sends, for a function's tests. paddock provides the package to every function, so an agent's `package.json` does not name it.

**The platform.** The JS SDKs run in current browsers, Node.js 22 and later, and React Native on Hermes with Expo SDK 58 and later, and, but for the server package's `createVersion`, which also needs `Blob`, `FormData` and `Response`, rely on two things only. One is the objects the `fetch` and the `WebSocket` they use return: a response's `ok`, `status`, `headers.get`, `text()`, `arrayBuffer()` and `body`, and a socket's events. The other is a declared set of globals that holds on every one of those platforms: `fetch` and `WebSocket` when the options give none, `AbortController`, `setTimeout` and `clearTimeout`, `TextEncoder`, `TextDecoder` with `stream`, `crypto.getRandomValues`, which a React Native app installs since Hermes has none, and `FileReader`, only to read a `Blob` that has no `arrayBuffer()`, as React Native's has none. Everything else they do themselves: an `Idempotency-Key` is a version 4 UUID from `crypto.getRandomValues`, and query strings and the base URL's check need no `URL` or `URLSearchParams`. They never wrap an object the `fetch` returned in a platform constructor: a whole read takes the response's own `arrayBuffer()`, and a stream (`files.readStream`, `exec.stream`, the watches) is the response's own `body`, which the call's `signal` still cancels while it is read. A response with no `body` stream, from a `fetch` that cannot stream such as React Native's own, is `400 invalid_request` with `details.field` `fetch`. An attachment's data, a `Uint8Array` or a `Blob`, is sent the same on every platform; anything else is `400 invalid_request` with `details.field` `attachments`, naming the attachment, before anything is sent.

The JS SDKs export a class as a value only when an app constructs it: `Paddock`, `PaddockClient` and the errors. The handles, the collections, `List` and `Exec` take the internal transport, so an app gets them from `Paddock` or `PaddockClient`, and the SDKs export them as types. Both packages export every type of the contract by its name, and none of the names that `openapi-typescript` adds (`paths`, `components`, `operations`, `webhooks`, `$defs`, `Parameter*`, `Header*`).

No SDK posts to an inbox address, which is for the entry's sender (351 §5.6). No SDK has calls for credentials or identities (371 §6.1). A harness is the open type `Harness`: `claude-code`, `codex`, `pi`, `native`, or a harness added later.

### 8.6 Go

- **Go, `go.paddockai.dev/paddock`**: the server SDK's tree with Go names, `client.Project(id).Agents.Create`, `client.Agent(id).Sessions.Create`, `client.Session(id).Send`, `client.Session(id).Watch`, over the pieces of section 8.4. Go's idioms stand in for a few of them. Every call takes a `context.Context` first, which is the `signal` and the deadline; a timed-out attempt is a `*ConnectionError` for which `errors.Is(err, context.DeadlineExceeded)` holds, so Go has no type of its own for it. A write takes the write options as trailing `WithIdempotencyKey(key)` and `WithAuthor(Author{ID, Name})`, which sends the `Paddock-Author` header; a message write (`Send`, `Stop`, `Compact` and `Answer`) takes only `MessageOption`s, which `WithAuthor` is and `WithIdempotencyKey` is not; `Sessions.Create` takes write options, and refuses `WithIdempotencyKey` when its request has a message; no request type but a client token's has an `author` field. A send takes the message whole, `Send(ctx, SessionMessage{MessageID, Text, Metadata, Attachments})`, the same `SessionMessage` that `CreateSessionRequest.Message` is, and `Answer` returns the `SendReceipt`, and its attachments are `AttachmentInput{Name, MediaType, Data []byte}`. A list is `ListPage` for one page and `List` for an `iter.Seq2` over every item, and `Collect(seq)` reads every page of such a list into one slice, or returns its first error; a thread's history is the same, `HistoryPage` returning a `TurnPage` and `History` an `iter.Seq2` over every `Turn`, with `HistoryOptions{ThreadID, ListOptions}`, and so are a session's child threads and tasks, `ThreadsPage` and `Threads`, `TasksPage` and `Tasks`, with `ListOptions`. `Get` returns the `Session` and `View(ctx, ViewOptions{Turns})` the `SessionSnapshot`. `Watch` returns an `iter.Seq2` of `ViewUpdate` or `AgentUpdate`, a session watch putting each `delta` onto its item and yielding the item whole as in JS, each with a `Kind` of the type `UpdateKind`: a frame of the wire union, with one pointer field per kind but none for the wire's `end` and `delta`, or a `connection` update, whose `Connection{State, RetryIn, Err}` has the reason of the last failed attempt in `Err`, or the last, `end`, with `EndReason` `deleted` or `closed` (the context ended it). The update's `Cursor()` is the cursor to store and continue from, as `sub.cursor` is in JS: the last non-null frame cursor the watch received, or the `Since` it started from before any, on every update including `connection` and `end`. A watch has no handle to call `reconnect()` on, so its options (`WatchOptions`, `AgentWatchOptions`, `AgentSessionWatchOptions`) take `Reconnect <-chan struct{}`: each value received is a `reconnect()`, and closing the channel stops the watch from listening to it without a reconnect. An agent's commits are `client.Agent(id).Commits`: `Create(ctx, CreateCommitRequest{Message, Files, Parent})`, whose `Files` is a `map[string]*string` in which `nil` deletes the file, `Revert(ctx, commit)`, which is `Create` with only `Revert` set, `ListPage` and `List`, and `Get`. `client.Agent(id).Definition` has `ListPage` and `List`, and `Read`, which returns a `[]byte`; for a template version these are `Templates.ListFilesPage`, `ListFiles` and `ReadFile`. `client.Agent(id).Inbox` has `ListPage` and `List`, `EventsPage` and `Events` with `InboxEventListOptions{Status, ListOptions}`, and `Rerun(ctx, name, RerunInboxRequest{Event})`, which returns the queued `[]InboxEvent`. The agent's config writes keep the sessions' own values; `ResetSessions()` returns the agent's config with the same methods, whose writes send `resetSessions=true`. A terminal's `Attach` returns a connection whose `Next` yields `output`, `exit` and `connection` messages; the scrollback after `connection` `open` redraws the screen. A file read returns `FileContent{Data, Size, Range}`, and `ReadOptions{Range}` takes `ByteRange(start, end)`, `ByteRangeFrom(start)` or `LastBytes(n)`. `MessageIDFrom(seed)` derives the same id as the JS SDK, checked against the shared vectors in `api/fixtures/message-ids.json`. A project's sessions are `client.Project(id).Sessions`: `ListPage` and `List` with `SessionListOptions{ListOptions, Agents, Order}`, which refuse a non-nil empty `Agents` before sending. An agent's sessions are `client.Agent(id).Sessions`: `ListPage` and `List` with `AgentSessionListOptions{ListOptions, Order}`, `Watch` with `AgentSessionWatchOptions{Since, Limit, Order, Reconnect}`, an `iter.Seq2` of `SessionsUpdate`, whose `Limit` is a `*int`, so that none (`0`) and all (`nil`) differ, and `Follow` with `AgentSessionFollowOptions{Limit, Order}`, an `iter.Seq2` of `SessionList{Sessions, HasMore}`, which a `nil` `Limit` begins with the newest 50; it gives lists alone, and `Watch` tells what the connection does; the watch ends with `EndReason` `deleted` when the agent is deleted. An agent's model catalog is `client.Agent(id).Models`, with the project's `ListPage` and `List`. Client tokens are `client.Project(id).Tokens.Create`, whose request names `Agents` or `Session`.

It ports the JS server package's interfaces and semantics one to one; it has no client package. Where TypeScript narrows `reason` by `state` (section 4.1), Go keeps `Reason` a `*string` on `Turn`, `TurnHead`, `Thread`, `Task` and `SessionLastTurn`, and gives each of them `KilledReason() (KilledReason, bool)` and `UnknownReason() (UnknownReason, bool)`, and `Turn`, `TurnHead` and `SessionLastTurn` also `ErrorType() (ErrorType, bool)` and `InterruptedReason() (InterruptedReason, bool)`, which return the typed reason only when the state is `killed`, `unknown`, `failed` or `interrupted`.

---

## 9. CLI and templates

### 9.1 `paddock.yaml`

`paddock.yaml` lists everything that is on in an agent's directory, and in a template's, which has the same form (351 §2.2, §10). 351 §2.2 says what each field is; this section gives the form of those that hold more than a name or a path.

- **Fields.** A template has to give `name` and `harness`, and any definition with an inbox entry a `harness`; no other top-level field is required. Inside a list entry or a block, the fields that define it are required: every entry's `name`, an MCP server's `kind` and its `command` or `url`, a skill's `path`, and a marketplace's `source`. Every other field may be left out, which is the same as `null`, `[]` or `{}`, so a field added later is optional and no file has to change for it. An unknown field is refused.
- **`config`** holds the agent's Config (261 §7.1, §7.2): every Config field, `askUserTimeout` included, under its proto field name (`model`, `small_model`, `effort`, `speed`, `permission_mode`, `rules`, `env`, `mcp_servers`, `plugins`, `marketplaces`, `skills`, `ask_user_timeout`), with the values of 261 §6.5: `effort` is `low`, `medium`, `high`, `xhigh` or `max`, `speed` is `standard` or `fast`, `permission_mode` is `bypass`, `auto` or `workspace`, and an MCP server has its `kind`. MCP servers, plugins and skills carry the `enabled` flag of 261 §7.1, `true` when left out. A skill names a directory, which holds its `SKILL.md`, in `path` instead of `files`. A field the session's harness cannot carry, such as `small_model` on a Codex session or `speed: fast` on a Pi session, is not refused here; it fails for that session only (261 §7.5). CI checks the schema's `config` against `paddock.core.v1.Config` field by field, so the two cannot drift.
- **`harness`** is the default harness of the agent's sessions (261 §2.1), `claude-code`, `codex`, `pi` or `native`. A session may name another; every image supports all four.
- **`secrets`** is a list of entries, each a `name` with an optional `description`. It holds no value and no host: what each secret is, its value and its optional `hosts`, is set on the agent (section 3.1). An MCP server entry may reference any secret with `${secrets.X}`, which resolves as section 3.1 says.
- **Remote MCP URLs.** One check holds wherever a config is written: a remote MCP server's URL is `https`, or `http` to a loopback host (`localhost`, `127.0.0.1`, `::1`), so a backend on the same machine can serve MCP to a local `paddock server`. A URL that still holds a `${…}` reference is checked when the daemon resolves it; a URL that fails there is a failed change in `session.config.applied` (261 §7.5).

### 9.2 Making and publishing a template

- **`paddock init`** writes a template's directory in the form of 351 §2, with one webhook function and one schedule, whose code is the README's (351 §2.5). `paddock.yaml` lists every file it writes, so that publishing leaves nothing out. `--minimal` writes only `paddock.yaml` and `AGENTS.md`. It never overwrites a file.
- **`paddock templates create`** sends the files that make up a version (351 §10) and prints which files of the directory it left out. It runs the checks of section 3.2 that need no server first, so a mistake is found before anything is sent. A function is bundled there to see that it loads, and is not type-checked. `--message` says what changed, for the agents made from an earlier version.

### 9.3 Templates and secrets

A `templates create` whose bundle equals the latest version's returns that version (section 3.2), and the CLI prints that it is unchanged. A version holds no secret value, so `templates create` takes none.

On `agents create`, the CLI takes each secret's value from `--secret NAME=VALUE`, or from `--secret-from-env NAME[=VAR]`, which reads the environment variable `VAR` (`NAME` by default) and so keeps the value out of the command line; each is a plain environment variable unless `--secret-host NAME=HOST[:HEADER[:AUTH[:USERNAME]]]`, repeatable, binds it to hosts (`SecretHost`). `agents secrets set AGENT NAME` reads its value from standard input, and `--host HOST[:HEADER[:AUTH[:USERNAME]]]` binds it the same way. A project's model provider takes its key from the environment variable `--api-key-env VAR` names or from standard input with `--api-key-stdin` (`model-providers create` and `update`), never from the command line; a sandbox provider's secret fields are part of its configuration, `--config JSON|@FILE` (`sandbox-providers create` and `update`). The CLI reads no secrets file.

### 9.4 Credentials of the CLI

The CLI keeps two sets of credentials apart:

| Directory                   | Holds                                                                       | Written by                                   |
| --------------------------- | --------------------------------------------------------------------------- | -------------------------------------------- |
| `~/.config/paddock/client/` | The base URL, credential and default project of the server the CLI talks to | `paddock auth login`, `paddock projects use` |
| `~/.config/paddock/server/` | The base URL, the local server's secret and its project                     | `paddock server start`                       |

Every command uses the client credentials, unless `--local` is given, which uses the server credentials. Starting a local server therefore never replaces a cloud login. `$XDG_CONFIG_HOME` replaces `~/.config` when it is set.

**The project.** A command whose route is under `/projects/{projectId}` uses the first of `--project`, `PADDOCK_PROJECT` and the credentials' default project, and fails with a message naming `paddock projects use` and `--project` when there is none. A command under an agent or a session takes no project (371 §6.2). A credential carries no project, so the default project is the CLI's own choice. `PADDOCK_CREDENTIAL` overrides the client file's credential.

**`paddock auth login`** logs in to a deployment that serves a login URL, not to paddock: paddock has no users and no login route. The deployment signs the person in and issues a credential its auth plugin accepts; what it reaches is the plugin's answer (371 §3). Login picks no project. The CLI runs a device authorization (RFC 8628) against the login URL, given with `--url` or `PADDOCK_LOGIN_URL` and required: the CLI knows no deployment's login URL. It saves the credential with the API's base URL, both from the deployment's response, so the login URL is the only URL the person gives. The login URL is a generic contract, which any deployment may serve, and not part of the API: its reasons below are its own, outside section 2.7's list. A deployment without a login URL, such as one that runs the default plugin, gives the CLI its credential in `PADDOCK_CREDENTIAL` and its base URL in `PADDOCK_BASE_URL`.

| Route                           | Request        | Response                                                                                                                                                                              |
| ------------------------------- | -------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `POST {login URL}/device/code`  | `{hostname}`   | `{deviceCode, userCode, verificationUri, verificationUriComplete, expiresIn, interval}`                                                                                               |
| `POST {login URL}/device/token` | `{deviceCode}` | once approved, `{credential, baseUrl}`, the credential and the API base URL it is used against; before, `400` with an error body of section 2.7's shape, `code` `invalid_request` and `reason` `authorization_pending`, `slow_down` or `expired_token` |

The CLI opens `verificationUriComplete` (only `https`, or `http` on loopback), polls every `interval` seconds and 5 seconds more after `slow_down`, stops at `expiresIn` or `expired_token`, and checks the credential with `GET /projects` before it replaces the credentials file. When the credential reaches exactly one project, that project becomes the default; otherwise the CLI prints the projects and leaves the default unset until `paddock projects use`. A user of a local `paddock server` does not log in: `--local` uses the server's own secret and project.

### 9.5 The commands

The CLI follows the API:

| Command                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | Route                                  |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------- |
| `paddock auth login --url <login-url> [--no-browser]`, `auth status`, `auth logout`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    | a deployment's login URL (section 9.4) |
| `paddock projects list\|get\|create\|rename\|delete`, `projects use <projectId>`; `projects delete` of a project that is not empty prints the kinds it holds                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | section 3.9                            |
| `paddock templates create <dir> [--message <text>]`, `templates list\|get`, `templates delete <name>[@N]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              | section 3.2                            |
| `paddock agents create [--template <name>[@N] \| --url <url>] [--id agt_…] [--metadata k=v] [--sandbox-provider <sbp_…\|name>] [--idle-sleep <n>] [--self-edit true\|false] [--secret NAME=VALUE] [--secret-from-env NAME[=VAR]] [--secret-host NAME=HOST[:HEADER[:AUTH[:USERNAME]]]]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | `POST /projects/{projectId}/agents`    |
| `paddock agents update <agent> [--sandbox-provider <sbp_…\|name>] [--idle-sleep <n\|none>] [--self-edit true\|false]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  | `PATCH /agents/{agentId}`              |
| `paddock agents get\|list\|delete`, `agents watch <agent> [--since <cursor>]`, `agents metadata set k=v`, `agents recreate-sandbox`, `agents fork <agent> [--sandbox-provider <sbp_…\|name>]`, `agents secrets list\|set\|delete`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | section 3.1                            |
| `paddock config get`, `config set <field>=<value>…`, `config unset <field>…`, `config mcp\|plugin\|skill set <name> <json>\|remove <name>\|enable <name>\|disable <name>`, `config marketplace set <name> <source>\|remove <name>`, each with `--agent <agent>` or `--session <session>`, and `--reset-sessions` on agent writes                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | section 3.8                            |
| `paddock sessions create <agent> [--harness] [--cwd] [--system-prompt] [--config <file>] [--external-id] [--metadata k=v] [--message <text>] [--message-id <msg_…>] [--attach <file>[=<type>]]…`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       | `POST /agents/{id}/sessions`           |
| `paddock sessions get <session>`, `sessions snapshot <session> [--turns <n>]`, `sessions list [--agent <agent>]… [--order createdAt\|lastActivityAt]` (its METADATA column is the session's metadata as stored, as JSON), `sessions delete\|live` (`live` prints the snapshot's `live`), `sessions metadata set k=v`, `sessions watch <session>\|--agent <agent> [--since <cursor>]` (with `--agent`, the agent's session watch), `sessions history <session> [--thread <id>] [--cursor <cursor>] [--limit <n>]`, `sessions send <session> <text> [--attach <file>[=<type>]]… [--message-id <msg_…>]`, `sessions attachment <session> <message> <name> [--output <file>]`, `sessions stop <session> [--thread <id>\|--task <id>] [--cancel-queued=<bool>] [--message-id <msg_…>]`, `sessions compact <session> [--message-id <msg_…>]` | sections 3.3, 3.4                      |
| `paddock events list [<agent>] [--session] [--types] [--before] [--after] [--limit]`, `events stream [<agent>] [--session] [--types] [--after]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | sections 4.5, 4.6                      |
| `paddock questions answer <session> <question> --answers <answers> [--message-id <msg_…>]`, `questions dismiss <session> <question> [--message-id <msg_…>]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | section 3.5                            |
| `paddock exec <agent> -- <command>`, `paddock terminal <agent> [<id>]` (attaches this terminal), `paddock files watch <agent> [<path>]`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | section 3.7                            |
| `paddock tokens create (--agent <agent>… \| --session <session>) --author <id>[:<name>] [--grant <grant>]…`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | section 3.9                            |
| `paddock usage --session <session>`, `usage --agent <agent> [--from] [--to]`, `usage [--from] [--to] [--bucket hour\|day] [--group <field>]…`; a session's usage prints as Claude Code's `/usage` does (529 §6.6)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | 529 §6                                 |

`--json` means one thing on every command: print the result as JSON. `--project` names the project of a command whose route is under `/projects/{projectId}` (section 9.4). `agents create --template` sends the template as given, `name@N` or `name`, and the api resolves a name alone to the latest version (section 3.1). `agents create --url` takes a template's directory on GitHub, `https://github.com/OWNER/REPO[/tree/REF[/DIR]]`, where `REF` is a branch without a slash, a tag or a commit: the CLI fetches it with `git`, which also gives it the user's access to a private repository, publishes it as `templates create` does, with the URL as the version's message, and creates the agent from that version. The server knows nothing of the URL. Without `--template` or `--url`, `agents create` makes a bare agent. `--idle-sleep none` sends `null`, so the instance's value applies again; `--self-edit false` turns the agent's changes to itself off (351 §3.5). `templates get` prints a version, its secrets and its files, with `--json` as `{version, files}`. `config get` prints the merged config and whose each field and entry is, the agent's or the session's own. `events list` and `events stream` read an agent's log, or one session's with `--session` and no agent. `sessions get` prints the session, `sessions snapshot` the snapshot of section 4.2, and `sessions watch` and `agents watch` the updates of the subscriptions, readably or, with `--json`, one JSON object per line, each frame with its cursor for a later `--since`. `--message-id` names a message, so that running a send, a create, an answer, a stop or a compact again writes no second message. `--attach` names the file and takes its media type from `=<type>`, or else from the file's extension by a fixed table (`.png`, `.jpg`/`.jpeg`, `.gif`, `.webp`, `.svg`, `.pdf`, `.txt`/`.log`, `.md`, `.csv`, `.html`/`.htm`, `.json`, `.xml`, `.yaml`/`.yml`, `.zip`, `.gz`, `.tar`), else `application/octet-stream`. The CLI manages a project's model providers and sandbox provider instances with the commands of 675 §5.6. It has no commands for an agent's commits and inbox, the model catalog, or a file's list, read, write and delete: the SDKs and the API have them, and the CLI can add them later without changing any other command. `--id` lets a script compute what depends on the id first. Every command maps to a route of sections 3, 4 and 7.

---

## 10. Docs and examples

### 10.1 Docs

- The API reference is generated from `api/openapi/paddock.v1.yaml`.
- Guides: an agent's directory (what is in it, changing it from code, its history, turning self-changes off); the inbox (a webhook, a schedule, signatures, a function that fails); building a workspace app on paddock (one workspace is one agent, one thread is one session, showing a session from its watch, a sidebar from the agent's session watch, idempotent creates and sends, client tokens); questions; sandbox primitives, with a Git view and a terminal as examples; how to choose between a plain and a host-bound secret.
- Pattern pages: a watcher agent with a token with no grants; how an agent curates its memory; goals and artifacts as files.
- UI pages, such as signing in, rendering your own sessions with `@paddockai/react` and the styling of the registry's components, document UI code outside the API contract and live with that code.
- `docs/examples/overview.mdx` lists the examples.

### 10.2 Examples

The examples use the SDKs with no casts and no shims.

- **hello** is the smallest template. **quickstart** uses the server SDK: it creates an agent and a session with its first message, and follows the session's watch.

---

## 11. Testing

- **Contract.** CI regenerates every output from proto and fails on a difference. The golden test decodes and encodes every JSON example of 261, and every fixture in `api/fixtures`, view objects and watch frames included, byte for byte, in Go and TypeScript.
- **Routes.** In process against `paddock server`'s stack, each route of sections 3 and 4 with a deployment credential, with a client token of each grant and scope, and refused without the grant (`403`), with a token narrowed to another session (`404` on reads, `403` on the conversation writes of sections 3.4 and 6.5), and on the routes that take a deployment credential only (`403`); a credential the plugin refuses is `401 unauthenticated` with no `reason`, and a plugin error is `503 unavailable(authorization)` with nothing written; every error of section 2.7 that the route can return, with its `reason` and `retryable`.
- **Projects and deletes.** A project with an agent, a template, a model provider or a sandbox provider instance is `409 conflict(project_not_empty)` naming each kind, and is deleted once empty; a create racing a delete either makes the delete `409` or fails `404`. Deleting a template leaves the agents made from it as they are, and a deleted version's number is not used again. A model provider whose model a template version or an agent's config references is `409 conflict(model_in_use)`; one referenced only by a session's own config is deleted, and that session's next turn ends `failed` with reason `model_unavailable` and a `session.error.raised` item naming the model.
- **Sessions and sends.** A create with an external id a live session has returns it with `created: false`, sends its message once, and ignores its other fields; a create whose message is refused creates no session; the create of section 5.6 retried, at once and a day later, gives one session and one queued message. A send, a stop, a compact and an answer repeated with the same message id write nothing and answer the same receipt, and ignore an `Idempotency-Key`; an answer's state change is seen on the watch.
- **Idempotency.** For every write with a receipt: a retry with the same key replays the stored response with `Idempotent-Replayed`, exactly the first status and body; the same key with another body is `409 conflict(idempotency_key_reused)`; a concurrent retry of an api write gets `409 conflict(request_in_progress)`, and a retry after a lapsed lease finishes it with the same ids; a write that was cut before its answer was kept gives a retry the same answer, and does nothing twice; an agent's create on an SSH instance refused with the `409 conflict(sandbox_provider_in_use)` of a deleted agent's sandbox is not stored, and a retry with the same key once that sandbox is gone is carried out again and succeeds instead of replaying the `409`; a retry right after a `5xx` of an api write goes on with the same ids and does not get `409 conflict(request_in_progress)`; a reused message id with another body is `409 conflict(message_id_exists)`. Every receipt test reads an injected clock.
- **Config.** Each write on an agent is one commit and one `agent.commit.accepted` marker, and each write on a session one `session.config.updated` marker; a write that changes nothing makes no commit; a session's `setEnabled` writes an enabled-only entry for a name only the agent has, follows the agent's later definition, and has no effect once the agent drops the name; `remove` lets the agent's entry apply again; an agent write keeps the sessions' own values and entries, and `resetSessions` clears them; a create's `config` takes each list by name and refuses an array.
- **Commits and the inbox.** Each route of 351 §12.1 with each of its errors; the rest of 351 is tested as its section 20 says.
- **Idle sleep.** An agent's `idleSleepSeconds` set at the create and by an update overrides its instance's, in `Agent.sandbox.idleSleepSeconds` and in when the sandbox sleeps; `null` brings back the instance's; a value outside 300 to 86400 other than `0` is `400`.
- **Secrets.** Creating an agent without a value for a name its template lists is `400` with `details.missing`; a secret whose name is listed can be deleted; a plain secret is a variable with the real value on every provider; a host-bound one is a placeholder on E2B; no route and no `live.facts.env` shows a value.
- **Questions.** An answer appends `by: user` and is passed to the harness; a dismissal (`dismiss: true`) answers with the empty answers and appends `by: dismissed`; `dismiss: true` with answers is `400`; two concurrent answers give one `200` and one `409 conflict(question_not_pending)`; an answer after the turn ended is `409` and writes nothing; an invalid answer is `400`; a timeout answer appears as a `timed_out` item; a pending request on a sleeping sandbox is listed and its answer wakes it.
- **The view.** Recorded logs of each harness fold to the expected snapshots: steered and queued inputs with `queuedDuringTurn` and the `turnId` that took them, a cancelled and a refused input as items in no turn, an error, a task start and a harness fact outside a turn as items in no turn, a streaming message that becomes `complete` with the same id, a retry that supersedes it, Claude Code's result lines in `Turn.results`, child threads continued and reused, tasks that outlive their turn; history pages hold whole turns, their items in no turn and their markers; positions order everything.
- **Watches.** A session watch and an agent watch from no cursor and from a cursor miss and repeat nothing; `delta` frames rebuild the text exactly across a reconnect; an invalid cursor is `400`; `end` on a deleted session or agent; a narrowed token sees only its session on the agent's session watch.
- **Facts.** The snapshot's `live` holds the last reported facts with `checkedAt` while the sandbox sleeps and after a gateway restart, and is `null` only for a session that has never reported; a fact that cannot be read keeps its last value and changes no other field; a report older than the stored one is ignored; a change pushes at most one `live` frame, with the latest value, a watch's snapshot carries the latest, and a resumed watch gets it before `synced`; no read and no watch of a session, or of an agent's sessions, asks the daemon anything or wakes a sandbox.
- **Raw stream.** Replay then live; `Last-Event-ID` resume; `synced` once; a session's filter on stored events and live frames; a client token is `403`.
- **Sandbox primitives.** Exec collected and streamed, its timeout, its kill on disconnect; a terminal reattached with its scrollback, surviving a daemon restart, and a sleep on a provider whose pause keeps memory, gone after a reboot and after a sleep on one whose pause does not; a watch's `resync` after each kind of gap, and silence on a sleeping sandbox; each operation's wake and hold, through the runtime's fake providers (263 §10).
- **SDKs.** `messageIdFrom` gives the same id for the same seed in every language, checked against shared test vectors (ASCII and non-ASCII seeds, and the example of section 8.2); handles send nothing until called; the client fetches one token per scope, refreshes it before it expires, retries once on `401`, and throws `403` and `404` as they are; watches and terminals reconnect with a new token from where they were; every stream, a file watch and the raw event stream included, goes on after a credential that could not be read once and after an opening or a connection that is silent for the idle timeout, waits as long as `Retry-After` asks, and is not cut while its reader works; every write with a receipt is retried with its `Idempotency-Key`, and a delete's `404` after an unanswered attempt is success; a token's create and an exec are never retried. The same cases run in every language that has the piece. The JS client, the server SDK's `exec.stream` and `@paddockai/react` also run against `paddock server` in React Native's and Expo's own JavaScript (whatwg-fetch's `Response` and `Headers`, React Native's `Blob`, `FileReader`, `FormData`, `WebSocket` and `AbortController`, Expo's `URL`, streams and `expo/fetch`), compiled to Hermes bytecode, for whole, ranged and streamed reads, attachments of both kinds, watches and terminals; and the built client runs with only the globals of section 8.5 and a `fetch` whose response is a plain object.
- **Examples.** Each example's template passes the checks of `templates create`, and hello runs through the CLI against a `paddock server` (`scripts/server-smoke.sh`).
- **React Native devices.** A release publishes nothing until a build of the same commit has run in an Expo app on an Android emulator and on an iOS simulator against `paddock server`, through `expo/fetch`, and passed: an agent and a session created, sends with attachments of both kinds, a watch and its resume from its cursor after its connection is cut, whole, ranged and streamed reads of files and attachments, file writes, `exec.run` and `exec.stream`, and a local, a connection and a server error, each checked byte for byte.

---

## Appendix A. The benchmark capabilities

The capabilities a coding-workspace app needs, from the T3 Code and Orca benchmark. "Out" means not in this API, with the reason.

| #   | Capability                                                                 | Where                                                                                                                                                                                                                                                                                                                                                                 |
| --- | -------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 1   | Create an agent, from a template or bare; delete it                        | §3.1                                                                                                                                                                                                                                                                                                                                                                  |
| 2   | Create a session with model, permission mode, system prompt, cwd, metadata | §3.3                                                                                                                                                                                                                                                                                                                                                                  |
| 3   | Create or get a session by the app's id                                    | §3.3 (`externalId`: a create with one a live session has returns it)                                                                                                                                                                                                                                                                                                       |
| 4   | Create a session and queue its first message atomically                    | §3.3 (`message`); §5.6                                                                                                                                                                                                                                                                                                                                                |
| 5   | Delete a session                                                           | §3.3                                                                                                                                                                                                                                                                                                                                                                  |
| 6   | Update session metadata                                                    | §3.3                                                                                                                                                                                                                                                                                                                                                                  |
| 7   | List sessions with their facts                                             | §3.3 (`summary`, `order`); `live` per session; the agent's session watch (§4.4)                                                                                                                                                                                                                                                                                |
| 8   | Recreate a lost sandbox                                                    | §3.1                                                                                                                                                                                                                                                                                                                                                                  |
| 9   | Sleep a workspace on request                                               | Out: the sandbox sleeps only when quiet (261 §5.2); an explicit sleep is a new transition, which can be added later                                                                                                                                                                                                                                                   |
| 10  | Several harnesses in one workspace; switching a thread's harness           | A harness per session (261 §2.1). Switching a session's harness is out: a conversation cannot move between harnesses                                                                                                                                                                                                                                                  |
| 11  | Send text and get paddock's message id                                     | §3.4                                                                                                                                                                                                                                                                                                                                                                  |
| 12  | A safe retry of every write: a message id or an idempotency key            | §5                                                                                                                                                                                                                                                                                                                                                                    |
| 13  | A client message id on the input                                           | §3.4; §4.1 (the input's item has the message id); §5.5                                                                                                                                                                                                                                                                                                                |
| 14  | Steer: a send during a turn goes into it                                   | §3.4 (261 §3.4); `queuedDuringTurn` and `turnId` (§4.1)                                                                                                                                                                                                                                                                                                                                     |
| 15  | Queue for the next turn without steering                                   | Out: the app holds the message until the turn ends (261 §3.4)                                                                                                                                                                                                                                                                                                         |
| 16  | Edit, reorder or withdraw a queued message                                 | Out: a queue the user edits is the app's; paddock's queued messages do not change                                                                                                                                                                                                                                                                                     |
| 17  | Stop the running turn                                                      | §3.4                                                                                                                                                                                                                                                                                                                                                                  |
| 18  | Stop a background task or subagent                                         | §3.4 (`target`)                                                                                                                                                                                                                                                                                                                                                       |
| 19  | Attachments in a message                                                   | §3.4 (attachments); §4.1 (the message's `attachments` and its item's `deliveries`)                                                                                                                                                                                                                                                                                                           |
| 20  | Slash commands                                                             | The catalog is `live.facts.commands` (§3.3). Compacting has its own route (§3.4). Running any other command is sending its text, which is harness-specific: Claude Code runs its commands from text                                                                                                                                                                   |
| 21  | Thread goals                                                               | Out: one harness's feature; unmapped harness facts arrive as `session.harness.emitted` items (§4.1)                                                                                                                                                                                                                                                                  |
| 22  | Continuation after an interruption                                         | 261 §4.5; the system notice the continuing turn takes (§4.1)                                                                                                                                                                                                                                                                                                                                     |
| 23  | Set the session's model and permission mode                                | §3.8 (`PATCH /sessions/{id}/config`)                                                                                                                                                                                                                                                                                                                                  |
| 24  | Read the desired config and its applied result                             | `config` and `ConfigLayers` (§3.8); the `session.config.applied` marker (§4.1)                                                                                                                                                                                                                                                                                          |
| 25  | Read the live model, permission mode, context, MCP, skills, plugins, env   | `live` (§3.3)                                                                                                                                                                                                                                                                                                                                                         |
| 26  | Reasoning effort, fast mode                                                | §3.8 (`effort`, `speed` in `PATCH …/config`), §3.3 (`live`). Out: plan mode and a model per message; each can be added later                                                                                                                                                                                                                                              |
| 27  | Model catalog                                                              | §3.2 (`GET …/models`)                                                                                                                                                                                                                                                                                                                                                 |
| 28  | Slash command and skill catalog                                            | `live.facts.commands`, `live.facts.skills`                                                                                                                                                                                                                                                                                                                            |
| 29  | The running harness's capabilities                                         | Out: the daemon uses them internally (261 §10.4); a client sees their effect in the log and in `live`                                                                                                                                                                                                                                                                 |
| 30  | Permission modes that ask a person                                         | Out: no mode asks a person (261 §8)                                                                                                                                                                                                                                                                                                                                   |
| 31  | Account usage; rate-limit reset time                                       | Out, with no framework change: usage windows and their reset times exist only for subscription logins, and paddock's harnesses always use API keys. With an API key, Claude Code reports `rate_limits: null`, Codex's `account/rateLimits/read` requires ChatGPT authentication, and Pi has no usage API. Per-turn usage and cost are in each turn's `stats` (§4.1)   |
| 32  | MCP sign-in; MCP tool calls from the client                                | Out                                                                                                                                                                                                                                                                                                                                                                   |
| 33  | Read a session's history by turn, newest first                             | §4.2                                                                                                                                                                                                                                                                                                                                                                  |
| 34  | Read history backward                                                      | §4.2 (`cursor`); the raw log, §4.5                                                                                                                                                                                                                                                                                                                                    |
| 35  | Subscribe from a place: replay, then live, with live content               | §4.3 (`since`, `delta`)                                                                                                                                                                                                                                                                                                                                               |
| 36  | The head of the log                                                        | §4.3 (the snapshot's `cursor`); the raw log, §4.5 (`before=head&limit=1`)                                                                                                                                                                                                                                                                                             |
| 37  | Live partial text and tool progress                                        | §4.3 (`streaming` items, `delta`, `progress`)                                                                                                                                                                                                                                                                                                                         |
| 38  | Facts kept fresh                                                           | §4.3, §4.4: pushed by the watches                                                                                                                                                                                                                                                                                                                                     |
| 39  | Following every session of a workspace                                     | §4.4                                                                                                                                                                                                                                                                                                                                                                  |
| 40  | The full content of a large item                                           | §4.2 (`getTurn`)                                                                                                                                                                                                                                                                                                                                                      |
| 41  | Typed decoding of every view object and event, tolerant of unknown ones    | §8.1                                                                                                                                                                                                                                                                                                                                                                  |
| 42  | A per-turn file diff                                                       | Out as an event; the app computes it with exec and Git (§7.4)                                                                                                                                                                                                                                                                                                         |
| 43  | A question whose answer goes back into the same turn                       | §6                                                                                                                                                                                                                                                                                                                                                                    |
| 44  | A request whose answer is a new message                                    | 261 §8.1 (non-blocking; not in the SDKs)                                                                                                                                                                                                                                                                                                          |
| 45  | Typed approvals                                                            | Out: an approval is a request of 261 §8.1                                                                                                                                                                                                                                                                                                         |
| 46  | Pending questions visible after a reattach                                 | §6.2 (`summary.pendingQuestions`, the request's item)                                                                                                                                                                                                                                                                                                                |
| 47  | Exactly one answer among concurrent clients                                | §6.4                                                                                                                                                                                                                                                                                                                                                                  |
| 48  | Harness-native permission prompts                                          | Out: 261 §8                                                                                                                                                                                                                                                                                                                                                           |
| 49  | Files: list, read, write, move, delete                                     | §3.6; moving is exec                                                                                                                                                                                                                                                                                                                                                  |
| 50  | Files: stat, ranged read, conditional write, upload                        | §3.6: ranged read and upload; a file's entry is in its directory's list. Conditional write is out and can be added later                                                                                                                                                                                                                                              |
| 51  | File watch                                                                 | §7.6                                                                                                                                                                                                                                                                                                                                                                  |
| 52  | Exec                                                                       | §7.4                                                                                                                                                                                                                                                                                                                                                                  |
| 53  | PTY with reattach and scrollback                                           | §7.5 (terminals)                                                                                                                                                                                                                                                                                                                                                      |
| 54  | Ports: list, kill, preview URL                                             | Listing and killing are exec. A preview is out: there is no port proxy, and a port is reached through the provider (§7.1)                                                                                                                                                                                                                                             |
| 55  | Exec and a terminal as a hold                                              | §7.7                                                                                                                                                                                                                                                                                                                                                                  |
| 56  | A worktree per thread                                                      | The session's `cwd` (§3.3); worktrees are created with exec                                                                                                                                                                                                                                                                                                           |
| 57  | Checkpoints, rewind, fork                                                  | Agent fork: 509; session fork, rewind, checkpoints out: 261 §11                                                                                                                                                                                                                                                                                                                                                          |
