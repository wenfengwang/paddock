# @paddockai/server

The paddock server SDK, for a backend that holds the deployment credential. It follows the resource tree: what lives in a project is reached from `paddock.project(id)`, what lives in an agent from `paddock.agent(id)`, what lives in a session from `paddock.session(id)`.

```ts
import { Paddock } from "@paddockai/server";

const paddock = new Paddock(); // PADDOCK_CREDENTIAL and PADDOCK_BASE_URL by default

const agt = paddock.agent(agentId);
const { session } = await agt.sessions.create({ externalId: "channel-42", message: { text: "hello" } });
const ses = paddock.session(session.id);
await ses.send({ text: "and one more thing" });
for await (const update of ses.watch()) {
  // the session's current state, then each change
}
```

## The tree

```text
paddock.projects                 create, list
paddock.project(projectId)       get, usage, update, delete
  .templates .models .modelProviders .sandboxProviders
  .agents                        create, list
  .sessions                      list: the project's sessions across its agents
  .tokens                        create: client tokens for browsers and apps
paddock.agent(agentId)           get, watch, usage, models, harnesses, update, delete, fork,
                                 recreateSandbox
  .commits                       create, revert, list, get: the versions of the agent's directory
  .definition                    read: a file of the live version
  .inbox                         list, events, rerun: the inbox entries and their events
  .secrets
  .config
  .files
  .exec
  .terminals
  .sessions                      create (with a key and a first message), list, watch, follow
  .events                        list, stream: the raw event log
paddock.session(sessionId)       get, view, update, delete, usage, send, stop, compact, answer,
                                 history, threads, tasks, getTurn, getThread, getTask,
                                 readAttachment, watch
  .config
  .events                        list, stream: the session's raw events
```

Handles are local: making one sends no request. A read returns plain data as of that read; `watch` keeps it fresh.

## Changing an agent

An agent is a directory: its instructions, skills, config and inbox functions are files, and a commit changes them. The agent commits to it too, unless you turn that off with `update({ selfEdit: false })`.

```ts
await agt.commits.create({
  message: "Answer in Spanish",
  files: { "AGENTS.md": "Answer in Spanish.\n", "inbox/old.ts": null }, // null deletes a file
});
for await (const commit of agt.commits.list()) console.log(commit.id, commit.author.kind, commit.message);
await agt.commits.revert("d133041");
```

A commit that fails a check throws a `PaddockError` whose `message` says what is wrong and in which file, and changes nothing.

## Client tokens

A browser or an app never holds the deployment credential. Your backend checks who the person is and what they may do, and mints a token with `paddock.project(id).tokens.create({ agents, author, grants, ttlSeconds? })` for a set of agents, or `{ session, author, grants, ttlSeconds? }` for one session; one of `agents` and `session` is required. A token never covers a whole project: project-wide data, the sessions across agents, the model catalog and the usage, stays with your backend and this SDK. The client SDK, `@paddockai/client`, asks your backend for a token per scope. A token's create stores no receipt, so the SDK sends it once and never retries it.

## Retries

The SDK retries every write except `tokens.create` and `exec`; when retrying across processes, pass the same `messageId` for message writes and the same `idempotencyKey` for other writes. A send, a stop, a compact, an answer and a session create with a message carry a message id, minted once per call when left out, and no `Idempotency-Key`: a repeat writes nothing and returns the same result. A session create without a message takes `idempotencyKey` like any other write. Every other write that stores a receipt carries an `Idempotency-Key`, minted once per call or given in `idempotencyKey`, so a retry replays the first result. A file write and a terminal open are idempotent; a file delete and a terminal close count a retry's `404` as done. A token create and an exec are sent once and never retried.
