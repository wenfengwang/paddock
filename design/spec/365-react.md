# paddock's React layer and conversation UI (365)

## Contents

0. Background and goals
1. Packages and boundaries
2. Developer experience
3. `@paddockai/react`
4. `@paddockai/react-dom`
5. The registry
6. React Native
7. Screens and layers
8. What this layer relies on in the SDK

Appendix A. Industry practice

**Reading conventions.**

- A reference such as `264 §4.3` is to [264-api-and-sdk.md](264-api-and-sdk.md). The SDK types this document uses (`Session`, `SessionSummary`, `CreateSessionRequest`, `Thread`, `Turn`, `Item` and its members, `MessageItem`, `SessionQuestionAskedItem`, `AttachmentInput`, `Task`, `Marker`, `Agent`, `PaddockError`, `UsageRows`, `UsageQuery`) and methods (`ses.watch()`, `ses.send()`, `ses.stop()`, `ses.answer()`, `ses.readAttachment()`, `agt.watch()`, `agt.sessions.create()`, `agt.sessions.list()`, `agt.sessions.watch()`) are 264's, unchanged.
- `ses` is `client.session(sessionId)`, `agt` is `client.agent(agentId)`, and `client` is the one `PaddockClient` of a browser or an app (264 §8.2).
- A **fact** is a field of the session view, such as `state` or `reason`. **Wording** is text for people, such as "ran 3 commands" or "took 2 minutes".

---

## 0. Background and goals

paddock runs agents. An agent owns a sandbox with a harness in it (261 §2.1); each conversation between a user and the agent is a session. paddock serves the session view: threads, turns, items, tasks, the input queue and markers, folded by the server; `ses.watch()` gives a snapshot and then each change (264 §4). Apps do not fold events.

Above the view, every app still writes the same front-end code: apply the watch's frames to local state, order turns and markers into a timeline by `position`, show a message optimistically and resend it safely after a network failure, create a session with a key without creating two, re-render only one item while text streams, handle Enter and input methods in the composer, keep the timeline scrolled, and keep the drafts of question forms. Written by each app, this layer gets rules that contradict each other and the same bugs in each app. This design puts that layer in paddock's front-end libraries.

### 0.1 Who it is for

| Developer | Wants                                                                                 | Gets                                                                                                                                                                                                                                                                    |
| --------- | ------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A         | A working conversation UI in a few lines                                              | The registry of styled components copied into the app with `npx shadcn@latest add` (section 5), and its entry item `@paddockai/starter`, a running conversation page. Experimental and outside the framework: its components, wording and styles may change at any time |
| B         | Their own design system, with the state and the hard interactions done by the library | `@paddockai/react`'s data hooks (section 3) and `@paddockai/react-dom`'s behaviour hooks (section 4), with the app's own components                                                                                                                                     |
| D         | The SDK only                                                                          | `@paddockai/client` (264), which this design does not change                                                                                                                                                                                                            |

paddock ships no React Native package: no RN components, no RN interaction hooks and no RN registry. A React Native app is a B app: it uses `@paddockai/react`, whose Provider and data hooks run on React Native as they are, and draws everything with its own RN components; it does not install `@paddockai/react-dom` or the registry (section 6).

paddock ships no UI as an npm component package: neither headless components nor styled ones (sections 4.1 and 5.1).

### 0.2 What it does not do

- **No AI SDK `ChatTransport` adapter, and no adapter to another chat library's message model.** The view has threads, turns, tasks, markers and steering, which a `UIMessage`-like model has no place for; an adapter would drop facts.
- **No folding on the client.** The store applies frames by id (3.2) and derives no fact the view does not have.
- **No wording in hooks.** The data hooks and the behaviour hooks give facts and interactions only; tool labels, step descriptions, state groupings and the formats of durations and token counts live in the registry's components, as app-level logic (1.3, 5.1).
- **No headless components and no packaged styled components.** The hard interactions are two behaviour hooks in `@paddockai/react-dom` (section 4); styled components exist only as registry source (section 5).
- **No management hooks.** Creating, changing and deleting projects, templates, secrets and agent config is done by the app's backend with the server SDK.
- **No persistence.** Composer drafts, attachments, question drafts and pending sends live in the Provider's memory (3.1): they survive switching sessions and are lost on reload or when the Provider unmounts. No view snapshot is cached and there is no cross-process send queue. An app that needs these builds them (1.3).
- **No list virtualization.** A timeline renders the loaded turns (the library pages), and each item is a component with its own subscription (3.6.4). An app that virtualizes hands `useTimeline().entries` to its own virtual list (3.6.2), which then owns sticking to the bottom and the reading position instead of `useStickToBottom`.
- **No React Native package** (section 6).
- **Docs for AI coding agents** (llms.txt, skills, AGENTS.md, examples) belong to the docs site, not here.

**Left out, addable later without conflict.** Each of these would be new API, changing nothing this document defines:

- Workspace hooks and components: `useFiles`, `useFile`, `useTerminal`, and the registry's `file-browser`, `file-preview`, `terminal`, `side-panel`, `background-panel`, `working-indicator` and `status-pill`. Apps use `agt.files` and `agt.terminals` through `usePaddock()`.
- A public store: a `@paddockai/react/store` subpath and a framework-free store class. The store is internal; the compatibility promise covers the Provider, `SessionScope` and the hooks (5.7).
- Foreground handling on React Native (resubscribing at once when the app returns to the foreground). RN apps rely on the SDK's reconnect (3.2.5).
- A controlled `useComposer` (the app holding `value` / `onValueChange`).
- A page size for `useSessions`.

### 0.3 The basis in industry practice

Chat and agent UI libraries split into four layers: state (a store), hooks, headless components and styled components. We studied assistant-ui, the Vercel AI SDK and shadcn's AI components, Radix and Base UI, LangGraph's `useStream`, OpenAI ChatKit, CopilotKit and Clerk Core 3 (Appendix A). The conclusions:

- One shared store per conversation; components read only what they need through fine-grained hooks; streaming re-renders only the item that changes.
- Custom UIs are built on hooks, not on a headless component suite; the few browser interactions that are hard to get right are behaviour hooks that return props.
- Styled components are source copied into the app (a shadcn registry), not a locked package.
- React Native gets hooks only; the app draws the UI.

Where this design differs from those libraries, the reason is paddock's view: the server folds it; several child threads run at once; the server decides between steering and queueing; the timeline has markers; tasks stop on their own and outlive turns; a question can have several sub-questions.

---

## 1. Packages and boundaries

### 1.1 The packages

| Package                | Holds                                                                                                                                                                                            | Runs on              | Depends on                                                                                                                                                       |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `@paddockai/client`    | `PaddockClient`, handles, subscriptions (264)                                                                                                                                                    | anywhere             | nothing                                                                                                                                                          |
| `@paddockai/server`    | the server SDK (264); the app's token route mints client tokens with it (2.1)                                                                                                                    | servers              | nothing                                                                                                                                                          |
| `@paddockai/react`     | `PaddockProvider`, `SessionScope` and the data hooks (section 3); inside, one store per session, per agent and per session list, applying the frames of `ses.watch()` and `agt.watch()` and the lists of `agt.sessions.follow()`                           | Web and React Native | peers: `react` (18 or later) and `@paddockai/client`                                                                                                             |
| `@paddockai/react-dom` | the browser behaviour hooks `useStickToBottom` and `useComposerInput` (section 4), reading state through the context and hooks `@paddockai/react` exports                                        | Web only             | peers: `react` (18 or later) and `@paddockai/react` at the same version                                                                                          |
| registry               | shadcn-style styled component source; the app registers the namespace `@paddockai` once in `components.json` and copies items with `npx shadcn@latest add @paddockai/<item>`; not an npm package | Web only             | `@paddockai/react`, `@paddockai/react-dom`, Tailwind 4, shadcn's standard design variables and base components, and a few per-component dependencies (section 5) |

### 1.2 Dependency rules

- **One store.** `@paddockai/react` has `@paddockai/client` as a peer. `@paddockai/react-dom` has `@paddockai/react` and `react` as peers, never as plain dependencies, so an app has one copy of `@paddockai/react` and one Provider context and store; `@paddockai/react-dom`'s hooks read that same state through `@paddockai/react`'s exports.
- **Released together.** `@paddockai/react` and `@paddockai/react-dom` are published together at one version; `@paddockai/react-dom`'s peer range asks for the same version of `@paddockai/react`, so a mismatch is reported at install.
- **`@paddockai/react` has no DOM.** It imports neither `react-dom` nor `react-native` and compiles with no DOM types; it uses no `window`, `document`, `requestAnimationFrame`, `ResizeObserver`, `structuredClone` or `TextDecoderStream`, and times only with `setTimeout`. It therefore needs no polyfill on React Native (Hermes) (section 6).
- **The DOM is only in `@paddockai/react-dom`.** It uses browser DOM APIs, but imports neither `react-dom` nor any CSS, icon or markdown library; it renders no element and produces no text (4.2). `@paddockai/react` never imports it; React Native apps install neither it nor the registry.
- **The registry is source.** Once copied it belongs to the app: no iframe, no shadow DOM, every line editable. paddock publishes no npm package of styled components (5.1).

### 1.3 What stays in the app

| What                                                                                                    | Why                                                                                                                                                   |
| ------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------- |
| In the token endpoint, the decision whether this user may use this agent                                | paddock has no notion of the app's users; only the app's backend can decide. The app writes the route itself (2.1)                                    |
| Wording and i18n: tool labels, step descriptions, state text and groupings, duration and number formats | Display decisions. B apps write their own; A apps use the registry's (5.1, 5.4)                                                                       |
| Titles, archiving and pinning of conversations                                                          | Expressed with the session's `metadata` and `externalId` (264 §3.3)                                                                                   |
| Management: projects, templates, secrets, agent config, deleting sessions                               | Done on the app's backend with the server SDK; a client token cannot do most of it (264 §8.3)                                                         |
| Draft persistence, a cross-process send queue, a view cache                                             | Storage differs by platform (localStorage, expo-file-system, SQLite). An app connects `useComposer`'s `text` and `setText` to its own storage (3.6.9) |
| Data for slash commands and @ mentions                                                                  | The app decides their sources                                                                                                                         |
| The app's own screens, such as a diff, Git or pull requests                                             | Not part of the view                                                                                                                                  |

---

## 2. Developer experience

### 2.1 The backend: minting client tokens

Browsers and apps never hold the deployment credential. The front end's `PaddockClient` calls `token(scope)` per scope, and the app's backend mints the token with the server SDK (264 §8.3). The app writes that route itself; paddock ships no ready-made handler. This is a Next.js App Router route; the starter copies it into the app as `app/api/paddock-token/route.ts`, after which it belongs to the app (5.5). It reads the `TokenScope` from the body: a session scope's token is minted with `session`, whose agent paddock finds, so the route reads nothing first; an agents scope's with `agents`. Then it compares the token's `agents` with the agents this user may use, answers `403` when one is not among them, and otherwise returns the token as JSON. `requireUser` and `agentsOf` are the app's, wired to its own sign-in:

```ts
// app/api/paddock-token/route.ts
import { Paddock } from "@paddockai/server";
import type { TokenScope } from "@paddockai/client";
import { requireUser, agentsOf } from "@/server/auth";

const paddock = new Paddock(); // reads PADDOCK_CREDENTIAL
const project = paddock.project(process.env.PADDOCK_PROJECT!);

export async function POST(req: Request) {
  const user = await requireUser(req);
  const scope = (await req.json()) as TokenScope;
  const author = { id: user.id, name: user.name };
  const token = await project.tokens.create(
    "sessionId" in scope
      ? { session: scope.sessionId, grants: ["sessions:send"], author }
      : { agents: scope.agentIds, grants: ["sessions:manage"], author },
  );
  const mine = await agentsOf(user);
  if (!token.agents.every((id) => mine.includes(id))) {
    return new Response("forbidden", { status: 403 });
  }
  return Response.json(token);
}
```

Three points keep the route safe:

- A session-scope request gets a token narrowed to that session (pass `session`), never one valid for a whole agent.
- The token leaves the route only when every agent in its `agents` is one the user may use. Paddock mints a token for any agent and any session of the project, and `agents` has every agent the token covers, a session's agent too, so one check serves both scopes. When users share an agent but may not read each other's sessions, the app has to keep whose session it is and mint tokens of a user's own sessions only, because a token for the agent reads them all. A token never covers a whole project: the client serves the app's end users, and project-wide data (the sessions across agents, the model catalog, the usage) is the backend's to read with the server SDK.
- The client gets only the grants it needs. The route above gives `sessions:manage` for an agents scope and `sessions:send` for a session scope, exactly what these hooks need (table below). An app adds grants such as `files:read` or `terminal` to the agents scope, and only when it calls files or terminals through `usePaddock()` outside the hooks.

| Hook and action                                                                                                                    | Token scope | Grant             |
| ---------------------------------------------------------------------------------------------------------------------------------- | ----------- | ----------------- |
| Reading with `useSession`, `useTimeline`, `useTurn`, `useItem`, `useMarker`, `useThread`, `useThreads`, `useTasks`, `useTask`, `useThreadList`, `useTaskList`, `useQuestionForm` | session     | none              |
| `useSession().stop()` and `compact()`; `useComposer()` sends, with attachments; `useQuestionForm`'s `submit()` and `dismiss()`     | session     | `sessions:send`   |
| `useComposer({ agentId })`: create a session with its first message, with attachments                                              | agents      | `sessions:manage` |
| `useAgent`                                                                                                                         | agents      | none              |
| `useSessions(agentId)`                                                                                                             | agents      | none              |
| Reading an input's attachment (`usePaddock()` and `ses.readAttachment`)                                                            | session     | none              |
| Changing a session's metadata or config through `usePaddock()`                                                                     | session     | `sessions:manage` |

`sessions:manage` includes everything `sessions:send` allows (264 §3.9).

### 2.2 A: the starter

An app with Tailwind 4 and shadcn set up (`npx shadcn@latest init`) registers the namespace once:

```json
{
  "registries": {
    "@paddockai": "https://paddockai.dev/r/{name}.json"
  }
}
```

and installs the entry item:

```bash
npx shadcn@latest add @paddockai/starter
```

This copies a whole conversation page, the token route, the Provider, the wording file and every conversation component into the app (5.5), adds the shadcn base components they use, and installs `@paddockai/client`, `@paddockai/server`, `@paddockai/react`, `@paddockai/react-dom` and `streamdown`. After filling `PADDOCK_CREDENTIAL` and `PADDOCK_AGENT_ID` in `.env`, `/agent/new` starts a conversation. The page only lays out a `SessionList` and a `SessionView`; with no session, `SessionView` shows a new-conversation composer whose first message creates the session with `useComposer({ agentId, onSessionCreated })`, and `onSessionCreated` moves the address to the new session.

### 2.3 B: an app's own design system

```tsx
"use client";
import { PaddockClient, PaddockError, type ClientToken, type TokenScope } from "@paddockai/client";
import {
  PaddockProvider,
  SessionScope,
  useComposer,
  useItem,
  useSession,
  useThread,
  useTimeline,
  useTurn,
  type Entry,
} from "@paddockai/react";
import { useComposerInput, useStickToBottom } from "@paddockai/react-dom";

async function token(scope: TokenScope): Promise<ClientToken> {
  const res = await fetch("/api/paddock-token", { method: "POST", body: JSON.stringify(scope) });
  if (res.status === 403) {
    throw new PaddockError({ status: 403, code: "forbidden", message: "Access denied", retryable: false });
  }
  if (!res.ok) throw new Error(`token: ${res.status}`);
  return (await res.json()) as ClientToken;
}

const client = new PaddockClient({ baseUrl, token });

export function App(props: { agentId: string; sessionId: string | null; navigate(sessionId: string): void }) {
  return (
    <PaddockProvider client={client}>
      {props.sessionId ? (
        <SessionScope sessionId={props.sessionId}>
          <Chat />
        </SessionScope>
      ) : (
        <NewChat agentId={props.agentId} onSessionCreated={props.navigate} />
      )}
    </PaddockProvider>
  );
}

function NewChat(props: { agentId: string; onSessionCreated(id: string): void }) {
  const composer = useComposer(props);
  const input = useComposerInput(composer);
  return <textarea {...input.inputProps} aria-label="Message" />;
}

function Chat() {
  return (
    <>
      <Header />
      <Messages />
      <Composer />
    </>
  );
}

function Header() {
  const { connection, stop } = useSession();
  const { canStop } = useThread("main");
  return (
    <header>
      {connection !== "live" && <p>{connection}</p>}
      <button disabled={!canStop} onClick={() => stop()}>
        Stop
      </button>
    </header>
  );
}

function Messages() {
  const { entries } = useTimeline();
  return (
    <>
      {entries.map((e) => (e.kind === "turn" ? <TurnView key={e.id} turnId={e.id} /> : <Row key={e.id} entry={e} />))}
    </>
  );
}

function Composer() {
  const composer = useComposer();
  const input = useComposerInput(composer);
  return <textarea {...input.inputProps} aria-label="Message" />;
}

function TurnView({ turnId }: { turnId: string }) {
  const { turn, entries } = useTurn(turnId);
  return (
    <div aria-busy={turn?.state === "running"}>
      {entries.map((e) => (
        <Row key={e.id} entry={e} />
      ))}
    </div>
  );
}

function Row({ entry }: { entry: Entry }) {
  const item = useItem(entry.id);
  const message = item?.message;
  if (message?.kind === "assistant.text") return <p aria-busy={item?.state === "streaming"}>{message.text}</p>;
  if (message?.kind === "user.text") return <p>{message.text}</p>;
  return null;
}
```

Every element is the app's; the library does the subscription and reconnects, frame application, `position` order, markers inside the turn they happened in, queued and pending messages at the end of the main timeline, lazy child threads, re-rendering one item per streamed token, optimistic sends and retries, attachment limits, when stop applies (`canStop`) and question drafts; and in `@paddockai/react-dom`, scrolling, "load earlier" with a kept reading position, Enter, input methods and pasted files.

The header, the message list and the composer are separate components, so the message list is not re-rendered by run-state changes: it reads `useTimeline()`, and the stop button reads `useThread("main").canStop` (3.6.6).

Pending questions are answered in one place, above the composer, in the order of `session.summary.pendingQuestions`; a question item in the timeline shows a summary (3.6.8). A child thread is shown once, under the tool call that spawned it; a tool call that continues it shows a link to it (3.6.6).

### 2.4 React Native

The same hooks; the app draws with its own components. An inverted `FlatList` keeps new content at the bottom; `useTimeline().loadMore` goes on `onEndReached`; `useComposer`'s `text`, `setText`, `send` and `canSend` go on a `TextInput` and a button; a connection dropped while the app was in the background is restored by the SDK's reconnect (3.2.5).

### 2.5 D: the SDK only

An app without this library follows 264 §3.4's send and watch convention; section 3.2's frame rules are what it must get right itself.

---

## 3. `@paddockai/react`

### 3.1 Provider and SessionScope

```ts
interface PaddockProviderProps {
  client: PaddockClient;
  children: React.ReactNode;
}
interface SessionScopeProps {
  sessionId: string;
  children: React.ReactNode;
}
```

- **One Provider holds all state.** It has a table of session stores by session id, a table of agent stores by agent id, and a table of session list stores by their agent and order (3.2, 3.3). However many components and hooks use one session, it has one store and one `ses.watch()`; an agent likewise has one `agt.watch()`, and a session list one `agt.sessions.follow()`.
- **The draft table.** The Provider also keeps, by session id, each session's composer text, pending attachments, question drafts and pending sends (3.4). It is not cleared when a session's store closes: text half-written in conversation A, a switch to B and back, finds A's text, attachments, question choices and failed sends where they were. It is lost only when the Provider unmounts, such as on a page reload (0.2).
- **The client is fixed for the Provider's lifetime.** Given another client object, the Provider closes every store and reopens them with the new client; the draft table stays. An app creates the client at module level or with `useState`, never during render.
- **`SessionScope` picks the session.** A conversation UI sits inside `<SessionScope sessionId>`, and its session hooks take no session id: `useSession()`, `useTimeline()`, `useTurn(turnId)`, `useItem(itemId)`, `useMarker(markerId)`, `useThread(threadId)`, `useThreads()`, `useTasks()`, `useTask(taskId)`, `useThreadList()`, `useTaskList()`, `useQuestionForm(questionId)`, `useComposer()`, and `@paddockai/react-dom`'s `useStickToBottom(ref)`. Calling one outside a `SessionScope` throws an `Error`, a programming error. Scopes nest, and a hook uses the nearest; a page showing several sessions has one scope per session. When `sessionId` changes, the hooks inside read the new session at once.
- **The agent defaults to the session's.** `useAgent()` without an `agentId` takes the agent of the nearest scope's session; until that session is loaded, `connection`, `retryInMs`, `error` and `reconnect()` are the session's. Outside a scope and without an `agentId` it throws an `Error`. `useSessions` always names its agent (3.6.11). The new-conversation `useComposer({ agentId })` always names its agent (3.6.9).
- **Server rendering.** On the server, hooks return the empty `connection: "connecting"` state and never open a subscription during render; subscriptions open after mount. Components that use this library are marked `"use client"`.
- **No Suspense.** Hooks never suspend (throw a promise); loading is explicit (`connection`, `loading`).

`usePaddock()` returns the Provider's `client`, for the calls the hooks do not cover (3.6.12). Calling any hook outside a Provider throws an `Error`, a programming error.

### 3.2 The session store

#### 3.2.1 What it is

Each session has an internal store: it opens `ses.watch()`, applies every frame to immutable state, and hands that state to the hooks through React's `useSyncExternalStore`. Every session hook is a selector over it. The store is not public API: apps read it only through hooks (0.2).

Its state holds the `session`; threads, turn headers, items, tasks and markers by id; one table of rows, which says for each turn, item and marker where it stands: on its thread's timeline, in its turn or in the input queue, and at which position; what has been read of each thread's timeline and of each child list (the loaded window, the paging cursor, loading state); and, from the Provider's draft table, the session's pending sends and drafts.

**Entries.** Timelines and turns have one row shape, whose `id` is the React key:

```ts
type Entry = { kind: "turn" | "item" | "marker" | "pending"; id: string };
```

- `turn`: a turn, read with `useTurn(id)`.
- `item`: an item, read with `useItem(id)`, including an item in no turn (3.2.3).
- `marker`: a marker, read with `useMarker(id)`.
- `pending`: a send the server has not confirmed; `id` is its message id and its data is in `useComposer().pending` (3.4). Only at the end of the main thread's timeline.

**Immutable, with stable references.** The state does not change between two changes. A change replaces only the objects that changed and the collections holding them; every turn, item, thread, task and marker that did not change keeps its reference, so a hook compares its result with `Object.is` and re-renders only when what it read changed.

**Open and close.** A store opens its subscription when its first user arrives, and closes it a short delay after its last user leaves; a user arriving within the delay keeps it open, so React StrictMode's double mount and a route change that unmounts and remounts the same session do not close and reopen it. A closed store keeps its view state and its subscription's latest cursor, so switching back to a recent session shows it at once and catches up from where it stopped (3.2.2). The Provider keeps the state of the 8 session stores closed last; a store closed before them drops its view state and opens again from a snapshot. The draft table keeps its entries either way (3.1).

#### 3.2.2 Applying frames

A store starts from a snapshot (`ses.watch()`), and the SDK reconnects inside the same subscription (264 §8.4). A store that opens again with the state it kept when it closed (3.2.1) watches with `since` set to its kept cursor: it shows the kept state at once, with `connection` `reconnecting`, and applies what changed while it was closed (264 §4.3). If the server answers with a snapshot instead, the store replaces its state with it, as for any snapshot; if the watch endpoint refuses the cursor (`400`), the store drops its state and opens again from a snapshot. A refusal from the app's token callback (264 §8.3), even a `400`, ends the watch with `connection` set to `error` and the kept state intact.

| Frame               | The store                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `snapshot`          | Replaces all server state with it: the `session`, the threads and tasks it holds (its page's and the open ones, 264 §4.2), the main thread's turns and their items, the queue, the items in no turn and markers. The main timeline's paging cursor is the snapshot's `nextCursor`, loaded. Every child timeline and both child lists (3.6.7) go back to unloaded, and those still in use load again; a thread or a task in use that the snapshot does not hold is read again (3.2.4). Pending sends and drafts stay; a pending send the snapshot already holds is confirmed (3.4) |
| `thread`            | Overwrites by `id`. A thread first seen that started after everything the store has seen has a loaded timeline with no earlier page: all of its turns arrive as frames. Any other thread first seen, such as an old thread continued, has an unloaded timeline, which loads when used (3.2.4) |
| `turn`              | Overwrites the turn header (no items) by `id`. When it says that the turn has ended, an item of the turn that the store still holds as `streaming` becomes `unfinished` (264 §4.3). Whether it is on its thread's timeline is 3.2.4's rule                                                                                                                                                                                                                                                                                                                                                   |
| `item`              | Overwrites the item by `id` and places it by `position` among the item references of the turn `item.turnId` names. An item whose `turnId` is `null` is kept in the item table and in no turn: a queued input's place in the timeline comes from the queue, any other's from its `position` on its thread's timeline (3.2.3). An input enters the queue, in `position` order, while its state is `queued`, and leaves it at any other state. A streaming item comes whole as it grows (3.2.5). A pending send with this id is confirmed |
| `task`              | Overwrites by `id`; tasks are ordered by `position`                                                                                                                                                                                                                                                                                                                                                                                                     |
| `marker`            | Overwrites by `id` and places it by 3.2.3                                                                                                                                                                                                                                                                                                                                                                                                               |
| `session`           | Replaces `session`. The watch pushes it whenever the session's metadata or config changes (264 §4.3), so `useSession().session` is always current                                                                                                                                                                                                                                                                                                       |
| `live`              | Replaces the live facts, which `useLive` reads (3.6.13). The watch pushes it when the harness reports facts that differ (264 §4.3); the snapshot holds the current value as its `live`                                                                                                                                                                                                                                                                  |
| `synced`            | `connection` becomes `live`                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `connection`        | Reconnecting after the snapshot, `connection` becomes `reconnecting` and `retryInMs` the frame's delay to the next attempt; the data stays. The frame's `error` becomes the hook's (3.5)                                                                                                                                                                                                                                                                |
| `end` (`deleted`)   | `connection` becomes `deleted`; the state stays, for showing a deleted conversation                                                                                                                                                                                                                                                                                                                                                                     |
| the iterator throws | `connection` becomes `error` and `error` the thrown `PaddockError` (a `401` after a new token, a `403`, a `404`). `useSession().reconnect()` reopens the subscription, with a new snapshot                                                                                                                                                                                                                                                                  |

**Unknown types.** Clients accept items and markers of a type they do not know (264 §8.1); their fallback members carry every field that all items or all markers share. The store keeps an unknown item or marker that has an `id` and a `position`, orders and places it like any other, and the app's fallback branch shows it; one without them cannot be placed and is dropped.

**Order.** Every ordering compares `position` strings, lexicographically (264 §4.1), never times. A `null` `position` sorts last.

#### 3.2.3 Placing markers and the items in no turn

A marker is a notice of the sandbox, the daemon, the agent's version, the config, the harness or the metadata; each says only "something happened here". An input, an error, a task start or a harness fact is always an item, also when it happened outside any turn; then its `turnId` is `null` (264 §4.1).

- **A marker** is `{ kind: "marker", id }`, read with `useMarker(id)`.
- **An item in no turn** is `{ kind: "item", id }`, read with `useItem(id)` like any item. A queued input is not placed by its `position`: it is in the queue (3.2.4).
- **Place.** A marker whose `turnId` names a known turn goes among that turn's items by `position` (`useTurn`); otherwise it is a row of the main thread's timeline. An item in no turn is a row of its thread's timeline (3.2.4).

#### 3.2.4 Timelines and paging

Each thread has a timeline. The main thread's is built from the snapshot; a child thread's loads only while a component uses it (while `useThread(threadId)` is mounted), with the latest page of `ses.history({ threadId })`.

**The window.** A loaded timeline has a window start: the `position` of the first turn of its earliest loaded page; with no earlier page, it has no start. Its rows are:

- every known turn of the thread whose `position` is not before the window start;
- every known item of the thread in no turn (not queued) not before the window start;
- for the main thread, also every known marker not before the window start that belongs to no known turn (`turnId` `null`, or a turn not in the store);

merged by `position`. A marker of a known turn is not on the timeline; it is among that turn's items (`useTurn`).

**The end of the main timeline.** After the rows merged by `position`, the main timeline has, in order:

1. the queued inputs (recorded by the server, taken by no turn yet), in queue order, each `{ kind: "item", id }`;
2. the pending sends (3.4), in send order, each `{ kind: "pending", id }`.

So a user's message moves within one list through its life: at the end as `pending` when sent, a queued `item` in the same place once the server records it, and among the items of the turn that takes it. An app renders one list. An app that draws queued messages above the composer takes the inputs with `state: "queued"` from the end of the timeline.

**Frames before the window.** A turn resent after a daemon reconnect, or a state change of an old turn, may arrive with a `position` before the window start. The store keeps its header and items, but it is not on the timeline until paging up reaches it.

**Paging.** `loadMore()` reads the first page of `ses.history({ threadId, cursor })` with the timeline's paging cursor, and takes the page's `nextCursor` as the next one. The page is applied only if no new snapshot came during the request and the paging cursor still equals the `cursor` it was read with; otherwise it is dropped, so two concurrent pages or a page across a new snapshot leave no gap. Each thread has at most one page request at a time; a second call returns the same promise.

**Threads and tasks of a page.** A page of the main thread brings the child threads and tasks that started on it (264 §4.2); the store keeps them as it keeps the page's turns. A thread or a task the store does not hold, met in an item or asked for by `useThread` or `useTask`, is read by id (`ses.getThread`, `ses.getTask`), once for each snapshot; one asked for before the first snapshot is read when it has come.

**Pages and frames.** A history page, a child thread's first page, a page of a child list (3.6.7) and a turn, thread or task read fill in only the objects the store does not have; turn headers, items, threads and tasks already in the store stay. The subscription is open all along: every later change of an object the store holds comes as a frame, and a frame is never older than such a read; an object the store does not hold is overwritten by its next frame.

#### 3.2.5 Streaming text

The store watches with `ses.watch()`, which applies the `delta` frames itself and yields each streaming item whole each time it grows (264 §8.4); the store gets no `delta`. An item from a history page, a child thread's first page or a turn read has the text of the moment of the read; the store shows it until the watch's next `item` update of it replaces it whole, and a read never replaces an item the store holds from the watch (3.2.4). The text of a child thread opened while it streams therefore never repeats and never shrinks.

**Disconnects.** The SDK reconnects inside the same subscription. The store shows the state the `connection` frames give; it does not reconnect on its own, and it never infers a turn's state from the connection: while disconnected, a running turn stays `running` as the view says until a frame changes it. On a phone the system suspends the network of a background app; back in the foreground the SDK finds the connection dead and reconnects, and this library does nothing of its own about foreground and background (0.2).

#### 3.2.6 Notifications

- **Changes soon.** After every update, subscribers are notified shortly; the updates of one batch make one notification. An update that only grows a streaming item's text notifies the item's readers and leaves the timeline's structure as it was.
- **Streaming paced.** Streaming text grows at the daemon's pace, about every 50 ms, not per token (263 §5.8). Timing uses only `setTimeout`, never `requestAnimationFrame`.
- **The snapshot at once.** A snapshot is a whole, consistent state, so the store notifies as soon as it is applied, before `synced`: the conversation shows while `connection` is still `connecting`, and the corrections that come before `synced`, such as a state the harness's answer changes, follow as frames.
- **A catch-up in one step.** After a snapshot, and from a reconnect or a resume until `synced`, the store keeps the frames and applies them together, with one notification: at `synced`, or when the connection breaks before it. Hundreds of catch-up frames after a disconnect cause no hundreds of renders, and no component shows an intermediate state of a catch-up, not even one that mounts or renders in the middle of it. What the app does meanwhile, such as a stop that is refused or a page it reads, shows at once.
- Outside a catch-up, merging affects only when subscribers hear of a change, never the state: what a hook reads at a notification has every frame that arrived applied. The merge intervals are the implementation's defaults, not API.

### 3.3 The agent store and the session list store

Each agent has an internal store that opens `agt.watch()`, used by `useAgent`.

| Frame                                   | The store                                                                                     |
| --------------------------------------- | --------------------------------------------------------------------------------------------- |
| `snapshot`, `agent`                     | Replaces `agent`                                                                              |
| `marker`                                | Not kept; agent-level markers are in every session's view, and the session store handles them |
| `synced`, `connection`, `end`, an error | As in the session store, with the same `connection` values                                    |

Each session list, one agent and one order, has an internal store on `client.agent(agentId).sessions.follow({ order })` (264 §8.2), shared by every `useSessions` with those parameters. It gives the agent's newest sessions as one list, then the whole list again after each change, over one subscription of the agent's session watch (264 §4.4), and the store shows the latest list. Its `connection` and `end` updates and its error give the same `connection` values as in the session store.

**More of a list.** A list begins with 50 sessions. `loadMore()` follows again with 50 more than it shows, in place of the subscription it had; the list stays on the screen, unchanged, until the longer one is there. The order is the server's: `order: "createdAt"` by `createdAt`, newest first; `"lastActivityAt"` by `summary.lastActivityAt`, newest first. A change of the activity time moves the session in the list. A session older than the last one of a list with more is not in it; it comes with `loadMore()`.

### 3.4 Optimistic sends

When the user sends, the message must show at once. But the receipt of `ses.send()` confirms only that it was taken (264 §3.4); where the message goes (queued, which turn takes it, steered, cancelled by a stop) comes only from the watch. A request may be refused outright, or its outcome may be unknown: the network dropped, the request reached the server and then timed out, the server answered 5xx; the message may or may not be recorded.

The client mints the message id, the server deduplicates by id so a resend with the same id never makes a second message (264 §3.4), and the input the watch pushes carries the same id, which confirms the message is recorded. A pending send has two states: `sending` (being sent or awaiting confirmation) and `failed` (no confirmation and no further automatic attempts). A failure of one attempt does not prove that an earlier attempt with an unknown outcome was not recorded. Once the watch confirms the id, it is an ordinary input of the timeline and no longer pending.

```ts
interface PendingInput {
  messageId: string;
  text: string;
  attachments: readonly { name: string; mediaType: string; size: number }[];
  metadata: Readonly<Record<string, unknown>> | null;
  state: "sending" | "failed";
  error: PaddockError | PaddockConnectionError | Error | null;
}
```

- `send({ metadata })` mints the id with `newMessageId()`, adds the pending send as `sending` at once, then calls `ses.send({ messageId, text, metadata, attachments })`. The pending send keeps the message's `metadata`, `null` when `send()` was given none, so an optimistic row shows what the input item will show. A send is bound to the session of the moment it was called: when the user then switches sessions, its result and error still belong to the first one. Pending sends live in the Provider's draft table (3.1) and outlive the store.
- **Unknown outcomes are resent.** The library makes one call, with `retryForMs` of 30 seconds, and the SDK tries it again by its own rules (264 §8.4), with the same id, text, metadata and attachments: after a `PaddockConnectionError` (timeouts included) and after every error whose `retryable` is true, such as `503 unavailable` and `409 conflict(request_in_progress)`. The message stays `sending` meanwhile, and the library watches for the id.
- **A receipt.** A successful receipt before the deadline means the server recorded the message: the library resends no more, and the send never becomes `failed`; it stays `sending` until the watch confirms it.
- **Confirmation.** When the id appears anywhere in the store (an input of an `item` frame, the queue, a snapshot, a history page), the pending send is removed at once and the server's input takes its place. A send with a receipt is also confirmed when the store is `live` on a connection opened after the receipt: the view then holds the message, though perhaps on a page not loaded yet, as when a long conversation went on while the client was away.
- **Failing.** A clear refusal (such as `400`, `403`, `413`, `422`, `507`) stops further attempts and sets `failed` at once, as does an input error or an error getting the token before the request goes out. This includes `503 unavailable(wake_failed)` on a send with attachments: the failed attempt did not queue the message (264 §3.4). The error keeps `details.retryAt`; the library does not schedule a retry for that time.
- **Deadline.** If there is still no receipt or watch confirmation 30 seconds after `send()`, the send becomes `failed`. Its error is the last attempt's, or a `PaddockTimeoutError` when none has ended. The limit covers reading and writing attachments, getting or renewing a token, all attempts and all waits. It cancels the outstanding request on the client. No attempt may start at or after the deadline, even if timers run late. Ending this send does not cancel another call waiting for the same token.
- **`retry(messageId)`** applies to a `failed` send: it sends again with the same id, text, metadata and attachments, back to `sending`, resent by the same rules, with a new 30-second limit. Since the id never changes, a retry never makes a second message.
- **`discard(messageId)`** applies to a `failed` send: it removes it locally.
- **The watch decides.** A `failed` or discarded send whose id the watch later shows was recorded after all: it appears in the conversation by the confirmation rule, like any other sent message.
- Ending a send on the client cannot recall a message that reached the server. A stop (`ses.stop()`) cancels queued inputs on the server; it does not stop the composer's pending sends.

### 3.5 Actions, writes and errors

- The common actions are hooks: `useComposer` sends (and with `{ agentId }` creates a session with its first message), `useSession` stops and compacts, `useQuestionForm` answers and dismisses.
- **One stop.** `useSession().stop(target?)` has the shape of `ses.stop({ target })` (264 §3.4): without `target` it ends the main thread's running turn and cancels the inputs queued at that moment; `{ threadId }` stops a child thread and `{ taskId }` a task. `{ threadId: "main" }` is the same as no target (the API answers a stop targeting `main` with `400`; the hook hides the difference). Whether something can be stopped comes from the hook that reads it: `useThread(threadId).canStop` for a thread, the main thread included, and `useTask().canStop` for a task.
- Every other write goes through `usePaddock()` to the SDK.
- **Results come back through the watch.** After any write, the library edits no cache, reads nothing again and invalidates nothing: what the write changed arrives from `ses.watch()` or `agt.watch()`. A resolved action promise means only that the request was taken.
- **The server decides steering or queueing.** `useComposer` has no mode. Where a message goes is 264 §3.4's rule, and the result is in the view: an input's `turnId` equals its `queuedDuringTurn` when the message went into the turn running when it was queued; `queuedDuringTurn` not `null` with another `turnId` means a later turn took it.
- **No cancelling one queued input.** The SDK has no such operation; `stop()` cancels every input queued at that moment.

**Errors, one rule.**

- **Hook actions never reject.** Every action a hook returns (`stop`, `compact`, `submit`, `dismiss`, `loadMore`, `retry`, …) returns a promise that always resolves; a failure goes into the hook's `error` field. Apps write no `catch` and get no unhandled rejection. An app that wants to `await` and `try` one call uses the SDK through `usePaddock()`.
- **Every hook that reads or writes the network has an `error` field.** It holds the latest failure as thrown, and is cleared when the next request of the same kind starts: a `PaddockError` for an answer outside 2xx or an input the SDK refused before sending, a `PaddockConnectionError` only for a request that went out with no answer, and otherwise the error as it was thrown, such as the `token` callback's own. The library never turns one kind into another. Apps decide on `status`, `code` and `reason`, never on message text. Hooks that only read the store (`useTurn`, `useItem`, `useMarker`, `useTasks`) send no request, cannot fail, and have no `error`; `useTask` sends one only to read a task the store does not hold, and a failed read leaves its `task` `undefined`.
- **Why there is no connection.** In `useSession`, `useAgent` and `useSessions`, `error` is why the last attempt to connect failed, from the first attempt that fails until the connection is back, and `connection` says whether that is final: `error` has ended, and `connecting` and `reconnecting` go on by themselves. A connection that breaks and is back at the first attempt sets no `error`, since nothing failed that a person could act on. An app shows it as a failure when it is final or while there is nothing to show yet; with data on the screen it stays quiet or says that it is reconnecting.
- A send's error is also in its `PendingInput.error` (3.4), since each send has its own retry and discard.

### 3.6 Hooks

Session hooks take their session from the nearest `SessionScope` (3.1); their arguments are only the ids of what they read. Option objects compare by value, not by reference: an options object made anew at each render causes no resubscription and no render loop.

A hook's result is a new object only when one of its values changed. Each hook's "re-renders" line says when a component using it renders again.

**The library's enums are fixed.** The enums this library defines in hook results (the five `connection` values, the two `PendingInput.state` values, the four `Entry.kind` values, the three `attachmentProblem` values) gain and lose no value, so an app may `switch` over them exhaustively. Enums from the view (`Turn.state`, `Item.kind`, `Marker.kind`, …) may gain values (264 §8.1), and an app keeps a fallback branch for them.

#### 3.6.1 useSession

```ts
type Connection = "connecting" | "live" | "reconnecting" | "deleted" | "error";

function useSession(): {
  connection: Connection;
  retryInMs: number | null;
  session: Session | null;
  error: PaddockError | PaddockConnectionError | Error | null;
  reconnect(): void;
  stop(target?: { threadId: string } | { taskId: string }): Promise<void>;
  compact(): Promise<void>;
};
```

- `connection`: `connecting` before the first snapshot; `live` once `synced` with the connection open; `reconnecting` while the connection is restored with the data kept, `retryInMs` being the delay to the next attempt (otherwise `null`); `deleted` when the session or its agent was deleted, with the data kept for display; `error` when the subscription ended with an error that does not go away on retry.
- `session` is the current `Session`, with `summary`, `metadata` and `config` (3.2.2). The pending questions are `session.summary.pendingQuestions`, including those of child threads whose timeline is not loaded (264 §4.1).
- `reconnect()` restores the subscription now. In `connecting`, `live` or `reconnecting` it is the subscription's `reconnect()` (264 §8.4): the connection is dropped and opened again from the latest cursor with no backoff wait, the data kept, `connection` passing through `reconnecting` back to `live`. In `error` it reopens the subscription, with a new snapshot. In `deleted` it does nothing. An app calls it when it knows the connection went stale, such as a React Native app on `AppState` becoming `active`; the library does not follow the platform's lifecycle itself.
- `stop(target?)` is 3.5's; whether it applies is `useThread(threadId).canStop` (3.6.6) or `useTask(taskId).canStop` (3.6.7). It may always be called: a target not running takes the request and does nothing (264 §3.4). `compact()` calls `ses.compact()`.
- **Re-renders** when `connection`, `retryInMs`, `session` (with its `summary`) or `error` change.
- **Errors.** `error` is why there is no connection (3.5); with none to report, it is the latest failure of `stop` or `compact`. A harness that refuses a stop leaves the turn `running`, as the watch says.

#### 3.6.2 useTimeline

```ts
function useTimeline(): {
  entries: readonly Entry[];
  loading: boolean;
  hasMore: boolean;
  loadMore(): Promise<void>;
  loadingMore: boolean;
  error: PaddockError | PaddockConnectionError | Error | null;
};
```

- The main thread's timeline: turns, items in no turn and markers of no known turn, merged by `position` (3.2.3, 3.2.4), then the queued inputs and the pending sends (3.2.4). `loading` is true before the snapshot. `hasMore` says there are earlier turns, and `loadMore()` loads the previous page (3.2.4). A child thread's timeline is `useThread(threadId)`'s (3.6.6).
- **Re-renders** only when the set or order of rows, or the loading and paging state, change. A turn's state, new items in a turn and streamed text do not re-render it: rows carry only ids.
- When to use `useTimeline()` and when `useThread("main")` is in 3.6.6.
- **Errors.** A failed page sets `error`; calling `loadMore()` again retries. A failed first load is the subscription's failure, in `useSession().connection` and `error`.

#### 3.6.3 useTurn

```ts
function useTurn(turnId: string): {
  turn: TurnHead | undefined; // the turn without its items (264 §4.3)
  entries: readonly Entry[];
};
```

- `turn` is the turn header as the view gives it (`state`, `reason`, `stats`, `results`, `startedAt`, …). `entries` are the turn's items and the markers whose `turnId` is this turn (`kind` `item` or `marker`), merged by `position`: a steered input sits in the middle of the turn, and a config change during the turn sits where it happened. `turn` is `undefined` when the turn is not in the store.
- **Re-renders** when the header changes or an item is added or removed. Item content (streamed text included) does not re-render it. A model message stop updates `turn.modelMessageStops` through `useTurn`, not the blocks through `useItem` (264 §4.3).

#### 3.6.4 useItem

```ts
function useItem(itemId: string): Item | undefined;
```

- The item's current state, an item in no turn included (3.2.3). Streaming text grows about every 50 ms (3.2.5).
- **Re-renders** only when this item changes, merged while it streams (3.2.6). A token re-renders only the component showing that item.

#### 3.6.5 useMarker

```ts
function useMarker(markerId: string): Marker | undefined;
```

The marker as the view gives it. **Re-renders** when it changes.

#### 3.6.6 useThread

```ts
function useThread(threadId: string): {
  thread: Thread | undefined;
  canStop: boolean;
  entries: readonly Entry[];
  loading: boolean;
  hasMore: boolean;
  loadMore(): Promise<void>;
  loadingMore: boolean;
  error: PaddockError | PaddockConnectionError | Error | null;
};
```

- A thread and its timeline: everything one child thread's display needs. A child timeline loads when its first user mounts (3.2.4), and `loading` is true until the first page arrives; a thread the store does not hold is read by id (3.2.4), and `thread` is `undefined` until it arrives. For `"main"`, `entries` are `useTimeline().entries`.
- `canStop` for the main thread is `summary.running || summary.queued > 0`: with no running turn but queued inputs, a stop still cancels them; `summary.running` includes a turn in state `unknown`. For a child thread it is `thread.state` being `running` or `unknown`. A stop for a turn or thread in an unknown state wakes a sleeping sandbox (264 §3.4), which is meaningful. The stop is `useSession().stop()` for the main thread and `useSession().stop({ threadId })` for a child thread (3.5).
- **A child thread is shown once.** A tool call spawns it (its item's `spawnedThreadId`); later tool calls may continue it (`continuedThreadId`), with new turns on the same thread (264 §4.1). All of the thread's turns are on its own timeline, so an app renders it under the tool call that spawned it (`useThread(spawnedThreadId)`); a tool call that continues it shows a link to it and does not render the timeline again. A thread spawned by a workflow, with no tool call that spawned it, appears as a `session.thread.started` item, which has its `spawnedThreadId`, and is rendered there.
- **Re-renders** when the thread, the set of its timeline's rows, the loading and paging state, and, for `main`, `canStop` change.
- **`useTimeline()` or `useThread("main")`.** Both give the main thread's rows from the same store; they differ in what re-renders the component. The main thread's `canStop` follows `summary.running` and `summary.queued`, so it changes each time a turn starts or ends or an input is queued. The message list is the heaviest component of a chat screen: it renders a long timeline and keeps the bottom in view while text streams. So the message list reads `useTimeline()`, which those changes do not re-render, and `useThread(threadId)` is for what needs the thread itself: the thread's record, `canStop` and the stop button (`useThread("main")` for the main thread), and a child thread's display, since `useTimeline()` reads only the main thread. 2.3 shows a chat screen with both.
- **Errors.** A failed load or page sets `error`; calling `loadMore()` again retries, and so does remounting after a failed first load.

#### 3.6.7 useThreads, useTasks, useTask, useThreadList, useTaskList

```ts
function useThreads(): readonly Thread[];
function useTasks(filter?: { threadId: string } | { allThreads: true }): readonly Task[];
function useTask(taskId: string): { task: Task | undefined; canStop: boolean };
interface ChildList<T> {
  items: readonly T[];
  loading: boolean;
  hasMore: boolean;
  loadMore(): Promise<void>;
  loadingMore: boolean;
  error: PaddockError | PaddockConnectionError | null;
}
function useThreadList(): ChildList<Thread>;
function useTaskList(): ChildList<Task>;
```

- `useThreads` returns the child threads the session store holds, in ascending `position` order: subagents, workflows and workflow agents at any depth, never `main`. The snapshot includes every open child thread (`running` or `unknown`, 264 §4.2), even one that predates both the loaded timeline and the loaded thread list. Idle and finished threads known from the snapshot, frames or reads are included too, not necessarily the whole history. The hook follows the store through reconnects and replacement snapshots (3.2.2), without opening another watch or requesting a list, history or individual thread.
- `useTasks` returns the tasks the store holds, by `position`: the open ones, those of the main thread's loaded pages, and those a list or a read brought (3.2.4). The thread filter is explicit: no filter is `{ threadId: "main" }`, the main thread's tasks, as every hook's omitted thread is `main`. `{ allThreads: true }` returns the held tasks of every thread. Tasks whose `startedBy` is `null` are included; on the timeline they appear as task references (3.2.3). `useTask` reads a task the store does not hold by id; `useTask().canStop` is `task.state` being `running` or `unknown`; the stop is `useSession().stop({ taskId })` (3.5).
- **Every child thread and task, page by page.** `useThreadList` and `useTaskList` page through the session's lists (264 §4.2, `ses.threads()` and `ses.tasks()`), for a view of all its background work, finished work included, such as a panel the user scrolls. The first page loads when the first user mounts, and `loadMore()` reads the next. `items` are newest first: every child thread (or task) the store holds that started no earlier than the last one of the loaded pages, so one the watch brings, newer than all of them, joins at the top, and each is kept current by the watch like any other. The totals, without loading any page, are those of the summary's `background` (264 §4.1). A new snapshot sets both lists back to unloaded, and those in use load again.
- **Re-renders**: `useThreads` when the set of child threads or a thread it returns changes; `useTasks` when a task it returns changes, the `output` of a running task included; `useTask` when its task changes; `useThreadList` and `useTaskList` when their items, loading or paging change.

#### 3.6.8 useQuestionForm

A question from the agent can have several sub-questions, each single choice, multiple choice, or with a free-text field. It is an item in the timeline (in the turn that asked it) and also in `summary.pendingQuestions`, which includes questions of child threads not yet loaded. Answerable in both places, the user would see two identical forms; answerable only in the timeline, questions of collapsed child threads could not be answered.

**The recommended practice.** Pending questions are answered in one place, above the composer, one form each, in the order of `useSession().session.summary.pendingQuestions`; a question item in the timeline shows a summary (where to answer while pending, the answer once answered). The registry's `question-card` does this (5.3).

```ts
function useQuestionForm(questionId: string): {
  questions: readonly Question[];
  state: SessionQuestionAskedItem["state"] | undefined;
  draft: Readonly<Record<string, QuestionAnswer>>;
  toggleOption(subQuestionId: string, optionId: string): void;
  setText(subQuestionId: string, text: string): void;
  canSubmit: boolean;
  submit(): Promise<void>;
  dismiss(): Promise<void>;
  submitting: boolean;
  error: PaddockError | PaddockConnectionError | Error | null;
};
```

- `questionId` is the id of the question's item (264 §4.1). The item itself, with its `answer` once answered, is `useItem(questionId)`, `undefined` while its thread is not loaded.
- **State comes from facts only.** With the item in the store, `questions` and `state` come from it. Without the item but with the question in `summary.pendingQuestions`, `questions` come from there and `state` is `pending` (a fact the summary gives); answering works as usual. With neither, the library does not know the question's state: `state` is `undefined` and `questions` empty; the hook invents no state.
- **The draft is in the Provider's draft table,** by session and `questionId` (3.1): collapsing, unmounting and remounting the card, or switching sessions and back, loses no draft.
- **The draft is always valid.** `toggleOption` clears an option already chosen and otherwise chooses it: on a single-choice sub-question it replaces the choice, on a `multiSelect` one it adds to it. So a person who picked an option and then answers in text alone clears the option. `setText` applies only to a `freeText` sub-question; every other call is ignored.
- The server takes an unanswered sub-question as the empty answer (264 §3.5); whether every sub-question must be answered is the app's or the registry's choice, read from `draft`, and the hook does not stop a submit for it.
- `canSubmit` is true exactly when `state` is `pending` and no request is in flight. `submit()` calls `ses.answer(questionId, { answers: draft })` when `canSubmit`, and otherwise does nothing; `dismiss()` calls `ses.answer(questionId, { dismiss: true })` under the same condition. The SDK gives each call its message id and retries it safely; the receipt only says the answer was recorded, and the question's new state comes from the watch. A success clears the draft.
- **Re-renders** when the item, this question in the pending list, the draft or the submit state change.
- **Errors.** A failed request sets `error` (3.5). On `409 conflict(question_not_pending)` the hook does not mark the question closed locally: its real state (answered by someone else, timed out, or its turn ended) comes from the watch, and the UI follows that.

#### 3.6.9 useComposer

A composer appears in two places: in a session's conversation, and in a new conversation with no session yet, whose first message must also create the session, while the user may press send twice, retry after a failure, or switch agents during the create. Each of these can go wrong: a create without a key retries into `409 conflict(message_id_exists)` forever; a second send during the create makes a second session; a send after a failure makes a second session and drops the first message; a discard or an agent switch with the outcome unknown leaves a session nobody knows about. These rules are 3.4's: a resend with the same id never duplicates, unknown outcomes are resent inside the library, and only `sending` and `failed` show. So both places use one hook, and an app writes one composer.

```ts
function useComposer(newSession?: {
  agentId: string;
  session?: Omit<CreateSessionRequest, "message">;
  onSessionCreated(sessionId: string): void;
}): {
  text: string;
  setText(text: string): void;
  attachments: readonly AttachmentInput[];
  addAttachments(files: ReadonlyArray<File | AttachmentInput>): void;
  removeAttachment(index: number): void;
  attachmentProblem: "too_many" | "file_too_large" | "total_too_large" | null;
  canSend: boolean;
  send(options?: { metadata?: Record<string, unknown> }): void;
  pending: readonly PendingInput[];
  retry(messageId: string): void;
  discard(messageId: string): void;
  error: PaddockError | PaddockConnectionError | Error | null;
};
```

- **Two places.** Without an argument it is the composer of the nearest `SessionScope`'s session. With `{ agentId, onSessionCreated }` it is the composer of a new conversation on that agent, independent of any `SessionScope`, whose first send creates the session ("New conversation" below).
- **Text and attachments.** A session's text and attachments live in the Provider's draft table (3.1), kept across components, unmounts and session switches; a new conversation's live in the hook.
- **Attachments.** A message may carry attachments (264 §3.4). `addAttachments` takes `File`s or `AttachmentInput`s and appends them in order, each as an `AttachmentInput` whose `mediaType` is always set: a `File` becomes `{ name, data: the File, mediaType: its type }`, and an `AttachmentInput` without a `mediaType` takes its `Blob`'s type; either falls back to `application/octet-stream`. So the app reads one shape; on React Native, which has no `File`, it gives `AttachmentInput`s. `removeAttachment(index)` removes one. `attachmentProblem` checks the contract's count and the server's default sizes of the same release (264 §2.9): more than 10 is `too_many`, one over 20 MiB is `file_too_large`, more than 32 MiB together is `total_too_large`, else `null`. The limits are checked before sending, so a message bound to be refused (`400`, `413`) never becomes a pending send. The server checks the remaining rules on names and media types; a send that breaks them is `failed` (3.4).
- **Sending.** `send()` trims the text, sends it with the attachments by 3.4, and clears the text and attachments at once. `send({ metadata })` also sends the message's `metadata` (264 §3.4), app data such as a reply-to or references that the timeline shows from the item's `message.metadata`; it belongs to that one send, so the draft holds no metadata. `canSend` is true exactly when the trimmed text is not empty or there are attachments (with attachments the text may be empty, 264 §3.4), `attachmentProblem` is `null`, and `connection` is not `deleted`. A send is possible while reconnecting: it is its own HTTP request. A send with attachments wakes a sleeping sandbox and waits for it before its receipt (264 §3.4); meanwhile the message is `sending`.
- **New conversation.** The first `send()` mints the message id with `newMessageId()` and calls `agt.sessions.create({ ...session, externalId, message: { messageId, text, metadata, attachments } })`: the session and its first message are made in one request, after those that write the attachments. `session` passes the SDK's create parameters through as they are (`harness`, `cwd`, `systemPrompt`, `config`, `metadata`, `externalId`; 264 §3.3); `externalId` defaults to the message's id. A create with an external id whose message has a message id can be retried without limit and always ends with one session and one message (264 §3.3). The first message is a `PendingInput` like any other, by 3.4's rules: with the outcome unknown it stays `sending` and the create is repeated after a backoff with the same key, message id, text, metadata and attachments; on a clear refusal, or with no outcome 30 seconds after `send()`, it is `failed`.
- **One session per new conversation.** While the first message is `sending` or `failed`, `canSend` is false: pressing send twice, or sending another message after a failure, makes no second session. `retry(messageId)` creates again with the same external id and never makes a second session. `discard(messageId)` drops the first message locally, back to an empty new conversation; if the discarded create had in fact succeeded, that session appears in the project's session list as usual (`useSessions`, from the watch).
- **The session exists.** On success the hook puts the first message, as a `sending` pending send, into the new session's drafts (until the new session's watch confirms it), calls `onSessionCreated(sessionId)`, and goes back to an empty new conversation. It does not turn into the new session's composer: the app navigates or re-renders in `onSessionCreated` and shows the session with `<SessionScope sessionId>` and a `useComposer()` with no argument, where the first message is already at the end of the timeline.
- **Switching agents.** When `agentId` changes, the hook goes back to an empty new conversation and ignores the outcome of the request in flight on the old agent, success or failure: it does not call `onSessionCreated`, so a session of the old agent never reaches the new agent's UI. If the old request succeeded, that session appears in the project's session list as usual. An app that wants no such session blocks the agent switch while the first message is `sending` (the registry's `composer` does), and since unknown outcomes are resent while `sending`, the block lasts until the outcome is known. Unmounting likewise ignores the outcome of the request in flight.
- **No mode.** A send is the same whether or not the session runs; its result is 3.5's. Whether it runs is in `useSession()` (`session.summary.running`), and when stop applies in `useThread("main").canStop`.
- `pending`, `retry` and `discard` are 3.4's. Each pending send is also `{ kind: "pending", id: messageId }` at the end of the main timeline.
- **Re-renders** when the text, attachments, `pending` or `error` change, and when the connection state `canSend` reads changes. Other timeline changes do not re-render it.
- **Errors.** Send and create errors are in their `PendingInput.error`; `error` is the error of the latest send to become `failed`, cleared when that send is retried, discarded or confirmed.

#### 3.6.10 useAgent

```ts
function useAgent(agentId?: string): {
  connection: Connection;
  retryInMs: number | null;
  agent: Agent | null;
  error: PaddockError | PaddockConnectionError | Error | null;
  reconnect(): void;
};
```

- Without `agentId`, the agent of the nearest `SessionScope`'s session (3.1). The current agent of `agt.watch()`, with its live version (`commit`), `selfEdit`, `template` and `agent.sandbox` (state, holds, `idleSleepSeconds`), as given. `connection`, `retryInMs` and `reconnect()` mean what they mean in `useSession`; `deleted` means the agent was deleted.
- **Re-renders** when the agent or the connection change.
- **Errors.** `error` is why there is no connection (3.5).

#### 3.6.11 useSessions

```ts
function useSessions(agentId: string, params?: {
  order?: "createdAt" | "lastActivityAt";
}): {
  connection: Connection;
  retryInMs: number | null;
  sessions: readonly Session[];
  loading: boolean;
  hasMore: boolean;
  loadMore(): Promise<void>;
  loadingMore: boolean;
  error: PaddockError | PaddockConnectionError | Error | null;
  reconnect(): void;
};
```

- The agent's sessions, in one list kept current: `client.agent(agentId).sessions.follow({ order })` (3.3). A token narrowed to a session lists only that session. `order` defaults to `"createdAt"`, as in the SDK. The list has no filter: a session's `metadata` is the app's, and an app that groups or hides sessions by it does so on the list it gets. `loading` is true until the list is there. `connection` and `retryInMs` mean what they mean in `useSession`, the list in the snapshot's place; `deleted` means the agent was deleted. Each `Session` has its `agentId` and its `summary`, enough to show whether it runs, its pending questions and its latest activity. Every `useSessions` with the same agent and the same `order` shares one store and one subscription. There is no list across agents: an app that shows several agents' sessions in one list merges several `useSessions` itself, or lists them in its backend with the server SDK's `prj.sessions.list({ agents })`.
- **Re-renders** when the list, its loading and paging state or the connection change.
- **Errors.** `error` is why there is no connection (3.5). What the server refuses for good ends the list, which stays on the screen; `loadMore()` and `reconnect()` read it again. `loadMore()` never rejects.
- `reconnect()` is the list's `reconnect()` (264 §8.4): a following list drops its connection and resumes from the latest cursor with no backoff wait, the list kept; a stopped list is read again.

#### 3.6.12 usePaddock

```ts
function usePaddock(): PaddockClient;
```

Every read and write the hooks do not cover goes to the SDK through it, such as changing the session's config or reading an input's attachment for a thumbnail:

```tsx
const client = usePaddock();
const { session } = useSession();
const setModel = (model: string) => client.session(session!.id).config.update({ model });
const thumbnail = (messageId: string, name: string) => client.session(session!.id).readAttachment(messageId, name);
```

Results come back through the watch: after a config change `ses.watch()` pushes the new `Session` and `useSession().session.config` follows (3.2.2), with no invalidation. `readAttachment` wakes a sleeping sandbox (264 §3.4); an app that does not want history thumbnails to wake it keeps its own copy when sending.

#### 3.6.13 useLive

```ts
function useLive(sessionId: string): SessionLive | null;
```

- The live facts the session's harness last reported, `{ facts, checkedAt }` (264 §3.3): its commands, skills, model, MCP servers, context and the rest, with when the daemon read them. `null` until the session has reported.
- It reads the session's store, the same one `useSession` reads, with no stream, request or polling of its own: the snapshot's `live`, then each `live` frame (3.2.2). The value stays while the sandbox sleeps. It takes the session id rather than the nearest `SessionScope`'s, so a composer or header outside the scope reads it too; inside a scope it shares that scope's store.
- `useLive` is the one way to read the live facts in React: `useSession` does not carry them, and the `live` of `ses.view()` through `usePaddock` is for a read outside a component.
- **Re-renders** when the session's live facts change.

#### 3.6.14 useSessionUsage, useAgentUsage

```ts
type UsageResult = {
  usage: UsageRows | null;
  loading: boolean;
  error: PaddockError | PaddockConnectionError | Error | null;
  refresh(): void;
};
function useSessionUsage(sessionId: string, query?: UsageQuery): UsageResult;
function useAgentUsage(agentId: string, query?: UsageQuery): UsageResult;
```

- What paddock measured of the model calls and the sandbox time (529 §6): `ses.usage(query)` and `agt.usage(query)`. A project's usage is not a hook: the client has no project, and the app's backend reads it with the server SDK, `prj.usage(query)` (529 §6.4). Each reads when it mounts and when its arguments change, a query by its values, so one written inline reads once; `usage` keeps the last answer while a new read runs, and `loading` is true until the first answer arrives. `refresh()` reads again.
- **`useSessionUsage` follows the session.** It reads again each time the session's store applies the end of one of the session's turns (3.2.2), once for each turn, so a usage panel follows the conversation with no polling of the app's. Like `useLive`, it reads the session's store and shares the store of a `SessionScope` it is inside. `useAgentUsage` reads only when it mounts, when its arguments change and on `refresh()`.
- **Re-renders** when the answer, `loading` or `error` change.
- **Errors.** A failed read sets `error` and keeps the last `usage`; the next read that succeeds clears it. A token without `usage:read` is `403 forbidden` there (264 §3.9).

#### 3.6.15 The hooks at a glance

| Hook                                | Reads                                                                                           | Re-renders on                                                                    |
| ----------------------------------- | ----------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------- |
| `useSession`                        | session store                                                                                   | connection, session (with summary), error                                        |
| `useTimeline`                       | session store                                                                                   | the main timeline's rows, loading and paging                                     |
| `useTurn`                           | session store                                                                                   | turn header, its rows                                                            |
| `useItem`                           | session store                                                                                   | this item (merged while streaming)                                               |
| `useMarker`                         | session store                                                                                   | this marker                                                                      |
| `useThread`                         | session store                                                                                   | this thread, its timeline's rows, loading and paging, and, for `main`, `canStop` |
| `useThreads`                        | session store                                                                                   | the child threads it returns                                                     |
| `useTasks` / `useTask`              | session store                                                                                   | the tasks it returns / this task                                                 |
| `useThreadList` / `useTaskList`     | session store and `ses.threads()` / `ses.tasks()`                                               | the list's items, loading and paging                                             |
| `useQuestionForm`                   | session store and draft table                                                                   | the question item, this pending question, the draft, the submit state            |
| `useComposer`                       | session store and draft table (a new conversation, only its own state until the session exists) | text, attachments, pending sends, error                                          |
| `useLive`                           | session store                                                                                   | the live facts                                                                   |
| `useAgent`                          | agent store                                                                                     | agent, connection                                                                |
| `useSessions`                       | session list store                                                                              | the list, loading and paging, connection                                         |
| `useSessionUsage`                   | session store and `ses.usage()`                                                                 | the answer, loading, error                                                       |
| `useAgentUsage`                     | `agt.usage()`                                                                                   | the answer, loading, error                                                       |
| `usePaddock`                        | nothing                                                                                         | never                                                                            |

### 3.7 Hooks give facts only

Hooks give the view's facts as they are: `Thread.state`, `Turn.state`, `Task.state`, their `reason`, both clocks of a `Stamp`, a tool call's `tool` and `rawName`, a text's `phase`, `Turn.modelMessageStops`, `Turn.results`, an input's `deliveries`. The library never:

- takes `unknown` for `killed`, or `null` for `false`;
- infers from the connection whether a turn runs;
- merges, hides or reorders the view's items, such as hiding `superseded` text or folding retry errors;
- invents a state it does not know (such as calling a question that is no longer pending, with no known outcome, `closed`, 3.6.8);
- produces text for people.

Grouping states into what users understand, which facts go into "details" by default, and which clock "duration" counts from are display decisions, made in the registry or the app (5.4).

---

## 4. `@paddockai/react-dom`

### 4.1 Why two behaviour hooks

With section 3's facts, most of a B app's UI just draws facts: a turn is a container, stop is a button with `disabled={!canStop}`, a failed send has "Retry" and "Discard" buttons, a question's options are the design system's radio group and checkboxes. Those take a few lines with the app's components, and a library component around them would not make them simpler. Only two browser interactions are hard to get right:

- **Sticking to the bottom.** Follow the bottom while text streams; stop when the user scrolls up; keep what the user is reading still when earlier content loads.
- **Enter in the composer.** Enter sends and Shift+Enter breaks the line; Enter during input-method composition never sends; one tap on a button on iPhone focuses the field and opens the keyboard; pasted or dropped files become attachments.

Each is a hook in the separate package `@paddockai/react-dom`. A hook renders no element: it returns props (handlers, a `ref`, ARIA attributes) that the app spreads onto its own elements or its design system's components.

paddock has no headless components (a `Turn.Root`, `Thread.Root` suite with structure and state but no styles). Building a suite for a few hard interactions is the path Clerk Elements and CopilotKit's headless entry took: Clerk deprecated Elements in Core 3 in favour of hooks, and CopilotKit's headless entry still bundles the whole UI (CopilotKit/CopilotKit#7882).

**Why a separate package.** React itself is `react` and `react-dom`: `react` describes components and state on any platform, `react-dom` puts them into the browser's DOM, and React Native has its own renderer instead. `@paddockai/react` and `@paddockai/react-dom` split the same way: `@paddockai/react` holds only the Provider and data hooks and touches no DOM, so React Native uses it as it is; `@paddockai/react-dom` uses scrolling, `ResizeObserver`, keyboard and clipboard events, Web only. React Native apps never install it, and the Web-only code and its DOM types never enter `@paddockai/react`. There is still one store: `@paddockai/react-dom` has `@paddockai/react` as a peer and reads the app's one Provider; both packages are released at one version, and the peer range asks for it (1.2).

### 4.2 Conventions

- **Props, not elements.** The app spreads the returned props (`{...props}`) onto an element. A design system's component must pass them, `ref` included, to its DOM element; shadcn's and Base UI's components do.
- **Composing handlers.** An app that needs its own handler of the same name on the same element calls the returned one first inside its own; a returned handler that called `event.preventDefault()` has handled the event.
- **No text, no styles.** A hook gives no visible text and no default `aria-label`; the app gives accessible names. It imports no CSS. State for styling comes from return values (such as `following`) or standard ARIA attributes.
- **Server rendering.** On the server a hook returns its initial values and touches no DOM; listeners are added after mount.
- **Web only.** Neither hook has a React Native counterpart: RN's lists, `TextInput` and input methods are the platform's (section 6).

### 4.3 useStickToBottom

```ts
function useStickToBottom(
  scrollRef: React.RefObject<HTMLElement | null>,
  options?: { threadId?: string }, // default "main"
): {
  contentRef: React.RefCallback<HTMLElement>;
  viewportProps: { tabIndex: 0; role: "log"; "aria-relevant": "additions" };
  following: boolean;
  scrollToBottom(): void;
  loadMoreProps: {
    type: "button";
    hidden: boolean;
    disabled: boolean;
    "aria-busy": boolean;
    onClick(event: React.MouseEvent<HTMLElement>): void;
  };
};
```

The hook is used inside the nearest `SessionScope` (3.1) and reads the timeline of `threadId` (`useTimeline()` for the main thread, `useThread(threadId)` for a child). `scrollRef` is the scroll container; `contentRef` goes on the element inside it that wraps all the rows, whose direct children are the rows; `viewportProps` go on the scroll container; `loadMoreProps` go on the "load earlier" button. "Near the bottom" and "near the top" are fixed distances of the implementation.

- **Start.** Once the timeline first has content, it scrolls to the bottom and follows (`following` is true).
- **Following.** While following, any growth of the content (a new turn or item, streamed text, an expanded child thread) scrolls to the bottom after layout. Growth is observed with a `ResizeObserver` on the content element, so growth from `delta`s is followed too.
- **Leaving.** On the focused scroll container, while it can scroll, PageUp, Home, Ctrl+Home, Shift+Space, and on macOS and iOS Cmd+ArrowUp and Option+ArrowUp, stop following as soon as they are pressed; with any other Ctrl, Meta or Alt modifier held they do not. A wheel, a touch drag or ArrowUp stops following once the view leaves the bottom area. Scrolling the program causes (growth, restoring the position after a load) does not change following.
- **Resuming.** Scrolling back near the bottom, End, `scrollToBottom()`, or a send with `useComposer().send()` in the same session resumes following and scrolls to the bottom.
- **Loading up.** Near the top, while the thread's timeline `hasMore`, it calls that timeline's `loadMore()`; one request at a time (3.2.4).
- **The "load earlier" button.** Keyboard and screen-reader users need an equivalent, so the hook gives a button's props: `hidden` is `!hasMore`, `disabled` and `aria-busy` are `loadingMore`, and a click calls the same `loadMore()`. A load from the button keeps the reading position like an automatic one. The button's text is the app's.
- **Keeping the reading position.** Before an earlier page is inserted at the top, the hook records the offset of the first visible row (a direct child of the content element) from the top of the container, and restores it in the layout phase after the insert, so what the user reads does not move. It does not rely on CSS `overflow-anchor`, which Safari lacks.
- **Accessibility.** `viewportProps` make the container keyboard-scrollable (`tabIndex={0}`) and tell screen readers it is an append-only log (`role="log"`, `aria-relevant="additions"`). The app marks a streaming item `aria-busy`, so a screen reader reads it once it is done, not token by token.
- **No animation.** Every programmatic scroll is instant, never smooth, so there is no conflict with `prefers-reduced-motion`.

### 4.4 useComposerInput

```ts
interface ComposerInputSource {
  text: string;
  setText(text: string): void;
  canSend: boolean;
  send(): void;
  addAttachments(files: ReadonlyArray<File>): void;
}

function useComposerInput(composer: ComposerInputSource): {
  inputProps: {
    ref: React.RefCallback<HTMLTextAreaElement | HTMLInputElement>;
    value: string;
    onChange(event: React.ChangeEvent<HTMLTextAreaElement | HTMLInputElement>): void;
    onKeyDown(event: React.KeyboardEvent<HTMLTextAreaElement | HTMLInputElement>): void;
    onPaste(event: React.ClipboardEvent<HTMLTextAreaElement | HTMLInputElement>): void;
    onDragOver(event: React.DragEvent<HTMLTextAreaElement | HTMLInputElement>): void;
    onDrop(event: React.DragEvent<HTMLTextAreaElement | HTMLInputElement>): void;
  };
  focus(): void;
};
```

`useComposer()`'s result is a `ComposerInputSource` and is passed as it is, for a session and for a new conversation alike. `inputProps` go on a `textarea` or `input`.

- **Text.** `value` and `onChange` are `composer.text` and `composer.setText`.
- **Enter.** Enter sends, Shift+Enter breaks the line. Sending is `composer.send()`, only when `composer.canSend`; an Enter handled as send is always `preventDefault`ed and inserts no line break.
- **Input methods.** During composition Enter never sends: `event.nativeEvent.isComposing`, or a `keyCode` of 229 (Safari's confirming key after `compositionend` still has 229), counts as composing. Escape is not handled, and is left to the input method and the app.
- **Focus.** `focus()` focuses the field synchronously in the caller's handler, never deferred to `requestAnimationFrame` or a timer: iOS Safari opens the keyboard only within the synchronous call of a user gesture. After Enter sends, the focus stays in the field.
- **Attachments.** When a paste or a drop holds files, `onPaste` and `onDrop` prevent the browser's default and pass the files in order to `composer.addAttachments` (3.6.9); `onDragOver` allows a drop of files. A paste of text only goes into the field as usual. Attachments over the limits are reported by `useComposer().attachmentProblem`, which the app shows.
- The hook does not grow the field; the app uses CSS (`field-sizing: content`) or its design system.

### 4.5 Interactions without a hook

These have no behaviour hook, because the app's design system or the browser already gets them right:

- **Buttons.** Stop, retry, discard and back-to-bottom are plain buttons calling data hook functions; when they apply comes from facts (`canStop`, `PendingInput.state`, `following`).
- **Question options.** A single-choice sub-question is the design system's radio group (shadcn's `RadioGroup`, or native `<input type="radio">`), a multiple-choice one is checkboxes (`Checkbox`), with the right roles, roving tabindex and checked state; their values go to `useQuestionForm`'s `draft` and `toggleOption`, free text to `setText`.
- **The session list.** Each entry is a link or a button, and the selected session is the app's route; the browser's Tab and Enter are enough.
- **Collapsing, popovers, menus.** A tool call card's expansion and a child thread's collapse use the design system's components (shadcn's `Collapsible` and others).

---

## 5. The registry

### 5.1 What it is, and why there is only a registry

The registry is a set of shadcn-style components in the namespace `@paddockai`: an app registers it once in `components.json` (2.2) and copies source into `components/paddock/` with `npx shadcn@latest add @paddockai/<item>`. The entry item `@paddockai/starter` installs a running conversation page (5.5); each component also installs on its own. They are built on `@paddockai/react`'s data hooks and `@paddockai/react-dom`'s behaviour hooks, with Tailwind 4 and shadcn's base components (the `base-nova` style, on Base UI). Once copied, they are the app's code.

**Why no packaged styled components.** Apps built on paddock are mostly written and changed by AI coding agents. Source copied into the app is something an agent reads and changes line by line, and setting up Tailwind and shadcn is one command for it (`npx shadcn@latest init`). A packaged component is a black box to agents and people alike, configurable only through the props it planned for; anything else means working around it or rewriting it (ChatKit's iframe is that road's end, openai/chatkit-js#86). So paddock provides only the registry and publishes no npm package of styled components.

**Wording lives here only.** Tool call labels ("ran pnpm test", "read src/x.ts"), a turn's work summary ("3 commands · 2 edits"), state groupings and text (5.4), step descriptions and the formats of durations and token counts are in the registry's `components/paddock/format.ts`. They are app-level display decisions: A apps use them as they are, B apps may copy from them.

### 5.2 What it is built with

The components are written on `@paddockai/react` and `@paddockai/react-dom` with shadcn (`base-nova`), Tailwind 4 and Base UI.

- **A brand is variable values.** The components use only shadcn's standard design variables and hold no colour or font of paddock's; an app gets its look by assigning those variables.
- **The registry is the only conversation UI.** No other package of paddock has conversation components.

### 5.3 Components

The registry holds the conversation UI only. Each component installs on its own with `npx shadcn@latest add @paddockai/<item>`, together with the components it uses and `format.ts`; the starter holds them all. The components import no web framework: navigation goes through props (`onSessionCreated`, `onNavigate`), so they run in any React app on the web.

| Item                           | Shows                                                                                                                                                                                                                                                                                                                        | Hooks                                                                   | Other dependencies               |
| ------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------- | -------------------------------- |
| `session-view` (`SessionView`) | One session: connection notice, timeline, pending questions, composer, inside a `SessionScope`. With `sessionId` `null` it is a new conversation, whose first message creates the session with the optional `session` settings and passes its id to `onSessionCreated`, where the app moves the address; until then the first message shows as sending, or failed with retry and discard, and `onPendingChange(true)` lets the app lock its agent and harness pickers                                                           | all the components below                                                | —                                |
| `timeline`                     | The scrollable main timeline, queued and pending messages at its end; loads earlier turns automatically with the reading position kept; "load earlier" and back-to-bottom buttons                                                                                                                                            | `useTimeline`, `useStickToBottom`                                       | —                                |
| `turn-view`                    | A turn: inputs, text, tool calls, markers; a finished turn folds its tool calls into a one-line work summary, except a call that spawned a child thread, whose `subagent` and stop button stay in view; the turn footer                                                                                                      | `useTurn`, `useItem`                                                    | —                                |
| `user-message`                 | User, stop, compact and system inputs; a pending send shows only "sending" or "failed · retry / discard"; attachment names and sizes, image thumbnails (`ses.readAttachment`), how each reached the harness (`deliveries`) in details                                                                                        | `useItem` (`MessageItem`), `useComposer().pending`, `usePaddock`        | —                                |
| `assistant-text`               | Markdown; `superseded` and `unfinished` text, `phase` and the stop reason of its model message in details (5.4)                                                                                                                                                                                                              | `useItem` (`MessageItem`), `useTurn` (`TurnHead`)                       | `streamdown`                     |
| `reasoning`                    | Collapsible reasoning                                                                                                                                                                                                                                                                                                        | `useItem` (`MessageItem`)                                               | —                                |
| `tool-call`                    | A tool call card: label, input, live progress, result; the per-tool format table is in `components/paddock/format.ts` for the app to extend. A call that spawned a child thread shows `subagent` under it; a call that continues one shows a link to it                                                                      | `useItem` (`MessageItem`)                                               | —                                |
| `subagent`                     | The child thread inline under the call that spawned it: type, state, result, and its timeline when expanded; a stop button while `canStop`                                                                                                                                                                                   | `useThread`, `useSession().stop`                                        | —                                |
| `task-card`                    | A task in the timeline (a task reference): command or monitor, state, output tail; a stop button while `canStop`                                                                                                                                                                                                             | `useItem` (`SessionTaskStartedItem`), `useTask`, `useSession().stop`    | —                                |
| `plan-list`                    | A plan item, and `LatestPlan`: the thread's latest plan while the thread runs and an entry is open, shown by `session-view` above the composer; each with the done count                                                                                                                                                     | `useItem` (`MessageItem`), `useThread` (`Thread.plan`)                  | —                                |
| `question-card`                | Pending questions one by one above the composer: single choice, multiple choice, free text, answer and dismiss; a question item in the timeline as a summary (where to answer while pending, the answer once answered)                                                                                                       | `useSession` (`summary.pendingQuestions`), `useQuestionForm`, `useItem` | shadcn `radio-group`, `checkbox` |
| `error-notice`                 | Error items, among them the error of a failed turn, which `Turn.error` repeats; a `retrying` error shows its attempt                                                                                                                                                                                                         | `useItem` (`SessionErrorRaisedItem`)                                    | —                                |
| `marker-row`                   | A marker's title; by default only the kind users care about (sandbox lost), the rest in details (5.4). A `session.config.applied` marker whose `had` and `refused` are empty has no row: the session took over a commit, which has a row of its own                                                                                                                                                                              | `useMarker`                                                             | —                                |
| `turn-footer`                  | Duration (`stats.durationMs`), tokens, cost, context use (`stats.context`);     Claude Code's run results (`Turn.results`) in details                                                                                                                                                                                        | `useTurn` (`TurnHead`)                                                  | —                                |
| `composer`                     | The input, attachments (pick, paste, drop, remove, over-limit notice), send and stop. Without arguments the current session's composer; with `agentId` a new conversation's, whose first message creates the session; agent switching is blocked while the first message is `sending` (resends of unknown outcomes included) | `useComposer`, `useThread`, `useSession`, `useComposerInput`            | —                                |
| `connection-banner`            | "connecting", in red with the reason when it fails, "reconnecting in X s", "deleted", an error in red with retry                                                                                                                                                                                                             | `useSession`                                                            | —                                |
| `session-list`                 | The session list: external id or session id, running state, pending question count, latest activity; each entry is a link to the session under `basePath`, and `onNavigate`, when given, receives a plain click's address for the app's router; the reason when there is no list or it has ended                                        | `useSessions`                                                           | —                                |

### 5.4 Defaults and details

The view has many more facts than a person in a chat needs: a turn has 7 states, a thread 7, a task 6, each with a `reason`, a dozen of them for `killed`; `killed (superseded)`, `unknown (sandbox_asleep)`, `phase: final_answer`, `agent.daemon.upgraded`, commit ids, superseded retry text and CLI result lines mean nothing to a user. Hooks give every fact (3.7), but the default UI should not lay them all out.

- **Five user states.** `components/paddock/format.ts` exports a table that groups turn, thread and task states into five, and the registry's components show only these by default:

  | Users see             | `Turn.state`                      | `Thread.state`      | `Task.state`       |
  | --------------------- | --------------------------------- | ------------------- | ------------------ |
  | Working               | `running`                         | `running`           | `running`          |
  | Status unknown        | `unknown`                         | `unknown`           | `unknown`          |
  | Done                  | `completed`                       | `completed`, `idle` | `completed`        |
  | Stopped               | `stopped`                         | `stopped`           | `stopped`          |
  | Failed or interrupted | `failed`, `interrupted`, `killed` | `failed`, `killed`  | `failed`, `killed` |

  Work whose status is unknown may still run, so its turn stays unfolded and its plan stays in view. A state value the view adds later falls into "Failed or interrupted" and shows as it is in details. B apps may use the table as it is or copy it.

- **Every other fact is in details.** Each component has a "details" toggle, closed by default, that shows the facts as they are: `reason`, `superseded` and `unfinished` text, a text's `phase` and its model message's stop reason, `Turn.results`, an input's `deliveries`, the `agent.daemon.upgraded`, `agent.commit.accepted`, `session.config.applied` and `session.harness.changed` markers, and `session.harness.emitted` items. A steered input (`turnId` equal to `queuedDuringTurn`) has no label: a steered message sits in the middle of the turn, which says it.
- **Defaults only.** Groupings and the details toggle live only in the registry; hook results do not change, and every fact can be seen in details.

### 5.5 The starter

An A developer wants a page that works when opened, not components to assemble. The assembly has fixed parts too, the token route, the Provider that makes the `PaddockClient` and the page layout, which come out nearly the same in every app. So the registry has an entry item, `@paddockai/starter`, that installs a running conversation app.

The starter targets the Next.js App Router. Apps on other frameworks install the components one by one (5.3) and write their own routes and pages; starters for other frameworks can be added later.

```
app/agent/layout.tsx                 the Provider and the session list, shared by every session page
app/agent/conversations.tsx          the session list on the left, navigating with Next.js's router
app/agent/[sessionId]/page.tsx       the session page
app/agent/[sessionId]/session.tsx    the session on the right
app/api/paddock-token/route.ts       the token route of 2.1 (reads PADDOCK_CREDENTIAL)
components/paddock/provider.tsx      PaddockProvider, and the PaddockClient with its token callback
components/paddock/format.ts         all wording and formats: tool labels, state groups and text, durations, token counts
components/paddock/<each component>  every component of 5.3
.env.example                         PADDOCK_CREDENTIAL, PADDOCK_PROJECT, PADDOCK_AGENT_ID, and PADDOCK_BASE_URL, the deployment's origin URL
```

**Layout.** The page's address is `/agent/<sessionId>`, and `/agent/new` is a new conversation. On the left is `session-list`, which switches sessions; on the right is `session-view`, which in a new conversation uses the `composer` with `agentId`, and moves the address to `/agent/<sessionId>` once the first message created the session. The Provider and the session list sit in the layout, above the `[sessionId]` segment, so switching sessions keeps the client, its stores and the drafts, and does not reload the list. The token route is the one of 2.1: agents scope `sessions:manage`, session scope `sessions:send`, which are what these components need. The starter has no sign-in to call, so its route defines `requireUser` and `agentsOf` in the file: every caller is one placeholder user, allowed the agent of `PADDOCK_AGENT_ID`. `PADDOCK_PROJECT` names that agent's project, for the token route. Anyone who reaches the app can use that agent, so before the app is deployed these two are replaced with the app's sign-in. `PADDOCK_BASE_URL`, empty for paddockai.dev, points both the token route's server SDK and the layout's `Provider` at another paddock server, such as `paddock server`.

**Names.**

- **Environment variables and the token route carry the service name.** `PADDOCK_CREDENTIAL`, `PADDOCK_AGENT_ID` and `/api/paddock-token`, like `OPENAI_API_KEY` or Clerk's and NextAuth's routes, are recognizable among the app's own.
- **The component directory is `components/paddock/`,** as registries do (AI Elements into `components/ai-elements/`, assistant-ui into `components/assistant-ui/`): it does not clash with the app's files, and `npx shadcn@latest diff` compares it with upstream (5.7).
- **Page paths carry no brand.** `/agent/...` is the app's address, seen by the app's users.
- **Component names carry no brand.** `SessionView` and `SessionList` belong to the app once copied, and their names say only what they show.

### 5.6 Theme

- **Only shadcn's standard design variables.** Colours, radii and fonts use only shadcn's variables (`--background`, `--foreground`, `--primary`, `--muted`, `--muted-foreground`, `--accent`, `--destructive`, `--border`, `--radius`, …); there are no paddock variables. The five user states' colours are those variables too ("Failed or interrupted" is `--destructive`). An app's shadcn theme applies as it is.
- **Customizing is editing source.** No `classNames` map and no theme parameter: the look, the wording or one tool's display change by editing the copied files.

### 5.7 Experimental

The registry is experimental and outside the framework:

- Components, file layout and wording may change in any version, with no migration.
- Copied components are source, so an update never changes them; an app reviews upstream changes with `npx shadcn@latest diff` and decides what to merge.
- The framework's compatibility promise covers `@paddockai/react`'s Provider, `SessionScope` and hooks (with their result types) and `@paddockai/react-dom`'s hooks.

---

## 6. React Native

**paddock ships no React Native package:** no RN components, no RN interaction hooks, no RN registry. An RN app uses `@paddockai/react`: the Provider, `SessionScope` and every data hook use no DOM (1.2), run on Hermes as they are, need no polyfill of their own, and have the same state and semantics as on the Web (subscriptions, frames, optimistic sends, attachments, question drafts). The app draws everything with its own RN components (2.4). `@paddockai/react-dom` and the registry are Web only, and RN apps do not install them.

What the app does itself:

- **Lists and scrolling.** An inverted `FlatList` (or `@legendapp/list` with `maintainScrollAtEnd`) keeps the bottom; `useTimeline`'s `loadMore` goes on `onEndReached`; keys are `Entry.id`.
- **Input, keyboard and focus.** A `TextInput`'s Enter and input methods are native; `useComposer`'s `text`, `setText`, `send` and `canSend` go on the `TextInput` and a button, and the app passes attachments from its image picker to `addAttachments`. Keyboard avoidance and focus are the app's (for example `react-native-keyboard-controller`).
- **Question options.** `Pressable` with `accessibilityRole="radio"` or `"checkbox"` and `accessibilityState={{ checked }}`; drafts and submits through `useQuestionForm` as usual.
- **Foreground and background (`AppState`).** This library does nothing about them; after the app returns to the foreground the SDK finds a dead connection and reconnects (3.2.5). An app that wants faster recovery may listen to `AppState` itself.

`PaddockClient` takes an injected `fetch` and `WebSocket` (264 §8.2). What the client itself needs of the platform, React Native included, is the client's matter (264 §8.5); `@paddockai/react` adds nothing to it.

---

## 7. Screens and layers

The table lists the screens of an app and what paddock gives for each. A screen with no `react-dom` hook is one a B app gets right with data hooks and its own components. Rows marked "later" have no hook or component; apps use the SDK through `usePaddock()` for them.

| Screen                                                              | Data hooks                                  | `react-dom` hook   | Registry                               |
| ------------------------------------------------------------------- | ------------------------------------------- | ------------------ | -------------------------------------- |
| One session (all below)                                             | `SessionScope`                              | —                  | `session-view`                         |
| Subscription, connection, disconnect notice                         | `useSession`                                | —                  | `connection-banner`                    |
| The timeline (turns, items, markers by `position`)                  | `useTimeline`                               | —                  | `timeline`                             |
| Loading earlier, "load earlier", reading position                   | `useTimeline().loadMore`                    | `useStickToBottom` | `timeline`                             |
| Following and back to bottom                                        | —                                           | `useStickToBottom` | `timeline`                             |
| Turn header, state, reason, results, usage                          | `useTurn`                                   | —                  | `turn-view`, `turn-footer`             |
| A turn's items and markers                                          | `useTurn`, `useItem`, `useMarker`           | —                  | `turn-view`                            |
| User inputs (steer, stop, compact, system) and attachments          | `useItem`, `usePaddock` (`readAttachment`)  | —                  | `user-message`                         |
| Streaming and superseded text                                       | `useItem`                                   | —                  | `assistant-text`                       |
| Reasoning                                                           | `useItem`                                   | —                  | `reasoning`                            |
| Tool calls and their labels                                         | `useItem`                                   | —                  | `tool-call`                            |
| A turn's work summary                                               | `useTurn`                                   | —                  | `turn-view`                            |
| Child threads (inline, expand, stop, link when continued)           | `useThread`, `useSession().stop`            | —                  | `subagent`                             |
| Tasks in the timeline                                               | `useItem`, `useTask`, `useSession().stop`   | —                  | `task-card`                            |
| Plans                                                               | `useItem`, `useThread`                      | —                  | `plan-list`                            |
| Questions (answered above the composer, summarized in the timeline) | `useSession`, `useQuestionForm`             | —                  | `question-card`                        |
| Errors and retrying errors                                          | `useItem`                                   | —                  | `error-notice`                         |
| Markers (sandbox, commit, config, daemon, …)                        | `useMarker`                                 | —                  | `marker-row`                           |
| Five user states and details                                        | —                                           | —                  | `format.ts` (5.4)                      |
| Composer: send, attachments, stop, compact                          | `useComposer`, `useThread`, `useSession`    | `useComposerInput` | `composer`                             |
| Queued inputs                                                       | `useTimeline` (end)                         | —                  | `timeline`                             |
| Optimistic sends, resends, retry, discard                           | `useComposer`, `useTimeline` (end)          | —                  | `timeline`, `user-message`             |
| New conversation and its first message                              | `useComposer({ agentId })`                  | `useComposerInput` | `composer`                             |
| Session list                                                        | `useSessions`                               | —                  | `session-list`                         |
| Agent and sandbox state                                             | `useAgent`                                  | —                  | later (`status-pill`)                  |
| Background tasks                                                    | `useTasks({ allThreads: true })`            | —                  | later (`background-panel`)             |
| Running child threads                                               | `useThreads()`                              | —                  | later (`background-panel`)             |
| Run timer                                                           | later                                       | —                  | later (`working-indicator`)            |
| Files                                                               | later (`useFiles`, `useFile`)               | —                  | later (`file-browser`, `file-preview`) |
| Terminal                                                            | later (`useTerminal`)                       | —                  | later (`terminal`)                     |
| Session config (model, effort, permission mode)                     | `useSession().session.config`, `usePaddock` | —                  | —                                      |
| Live facts (commands, skills, model, context window, MCP state)     | `useLive`                                   | —                  | —                                      |
| Management: agent config, secrets, commits, sandbox recreation      | —                                           | —                  | —                                      |

---

## 8. What this layer relies on in the SDK

- **The `session` frame.** When a session's metadata or config changes, `ses.watch()` pushes the whole `Session` (264 §4.3); the store replaces `session` with it (3.2.2).
- **Unknown types carry the shared fields.** The fallback members of `Item` and `Marker` carry every field that all items or all markers share (264 §8.1), so the store places them by `id` and `position` (3.2.2).
- **Whole streaming items.** `ses.watch()` applies the `delta` frames and yields each streaming item whole each time it grows (264 §8.4), and each connection pushes an item whole before its first `delta`, a child thread's streaming item included (264 §4.3); the store replaces items by id and gets no `delta` (3.2.5).
- **The queue from the inputs.** The watch pushes every change of an input as an `item` frame and no frame of the queue (264 §4.3); the store keeps the queue from them (3.2.2).
- **A bounded snapshot and resume.** A snapshot holds one page and the open work, and a watch resumed with `since` pushes what changed and the open work (264 §4.2, §4.3), so neither grows with the session's length; history cursors stay valid across a resume, so a kept window pages on (3.2.1, 3.2.2).

---

## Appendix A. Industry practice

Chat and agent UI libraries split into four layers: **state** (the object holding the conversation on the client, usually a store), **hooks** (the functions components read state and start actions with), **headless components** (structure, keyboard and state, no styles) and **styled components** (ready-made, already drawn). This design has the first two, plus two behaviour hooks for browser interactions and a registry copied into the app.

- **assistant-ui.** A React-free runtime; hooks narrowed to one `useAuiState(s => …)` with a selector, so a component reads only its part. Headless components nest Thread > Message > Part. Its styled package is deprecated in favour of a CLI registry; `@assistant-ui/react-native` exists.
- **Vercel AI SDK 7 `useChat` and shadcn's AI components (formerly AI Elements).** State in a `Chat` instance shared by components (`useChat({ chat })`); one hook returns messages, state and actions. No headless layer. AI Elements is deprecated and folded into shadcn/ui as copied components. React Native uses the same hook with polyfills.
- **Radix / Base UI.** Generic headless components and the reference for that layer: a namespace with parts (`Popover.Root`, `Popover.Trigger`, …), state in `Root`, state to CSS through `data-*`. Radix swaps elements with `asChild`, Base UI with a `render` prop. New shadcn projects use Base UI.
- **LangGraph `useStream`.** One main hook per run's subscription; small selector hooks for the rest (`useMessages(stream, subagent)`, `useChannel`), subscribed by reference count: a subagent's messages load only while shown. No headless or styled layer.
- **OpenAI ChatKit.** Styled only: the whole UI in an iframe served by openai.com, themable with a few parameters, no own CSS (openai/chatkit-js#86), custom content only in its Widgets language (openai/chatkit-js#165).
- **CopilotKit.** Hooks such as `useAgent`, `useInterrupt`, `useHumanInTheLoop`, and ready-made components with slots. Its "headless" entry still bundles the whole UI (CopilotKit/CopilotKit#7882); `@copilotkit/react-native` exists.
- **Clerk Core 3.** Not chat, but the reference for "a working UI in a few lines": `<SignIn />` and others with `appearance`, and hooks such as `useAuth`, `useSignIn`. Its headless Clerk Elements is deprecated; custom flows use hooks, on Expo too.

| Consensus                                                             | Where                                                                                                                | This design                                                                                                                                            |
| --------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------ |
| One store per conversation; components select only their part         | assistant-ui `useAuiState`, AI SDK `Chat`, LangGraph selector hooks                                                  | One internal store per session; fine-grained hooks (3.2, 3.6)                                                                                          |
| Subscribe per item: streaming re-renders only the item that changes   | vercel/ai#4741 and assistant-ui/assistant-ui#6725 are counterexamples (each token re-renders the list)               | A `delta` changes one item and re-renders only its `useItem` subscribers (3.2.6, 3.6.4)                                                                |
| Custom UIs on hooks; a headless suite does not last                   | Clerk Elements deprecated for hooks; CopilotKit's headless entry bundles the UI (CopilotKit/CopilotKit#7882)         | No headless components; two behaviour hooks return props for the app's elements (section 4)                                                            |
| Styled components as source copied into the app                       | AI Elements into shadcn; assistant-ui's styled package deprecated; ChatKit's iframe the counterexample               | The registry is shadcn-style source, the app's once copied (1.2, section 5)                                                                            |
| With AI agents writing the app, open source beats packaged components | shadcn's "open code, readable and editable by AI" principle                                                          | No styled npm package, only the registry (5.1)                                                                                                         |
| One shared subscription per conversation                              | AI SDK's shared `Chat` (vercel/ai#13863 the counterexample), LangGraph's reference counts                            | One store per session in the Provider, opened by the first user and closed after the last (3.1, 3.2.1)                                                 |
| Stopping is not disconnecting                                         | AI SDK with resume, where `stop()` only disconnects, is the counterexample; LangGraph splits `stop` and `disconnect` | `stop()` is a server action that ends the turn; a subscription closes only on unmount and is never called a stop (3.5)                                 |
| React Native gets hooks; the app draws                                | Clerk Expo; assistant-ui RN (a core duplicated beside the Web package is the counterexample)                         | No RN package; `@paddockai/react` needs no polyfill, browser interactions are in `@paddockai/react-dom`, which RN apps do not install (1.2, section 6) |
| Complex multi-step flows get hooks only                               | Clerk Elements deprecated, CopilotKit/CopilotKit#7882                                                                | The question form's draft and submit are `useQuestionForm`; options are the design system's radio group and checkboxes (3.6.8, 4.5)                    |
| Ids stay stable while streaming and are React keys                    | vercel/ai#5318 the counterexample (ids change while generating)                                                      | The view's ids are used as they are: `Entry.id` is the key, the client never makes keys (3.2.1)                                                        |

**Where this design differs, and why.** The server folds the view (other libraries convert streamed events into messages on the client: assistant-ui's `convertMessage`, AI SDK's `UIMessage`), so the store only applies frames by id (3.2). Several child threads run at once, and each `Thread` has its own turns and timeline (3.6.6); LangGraph's `subagents` comes closest but indexes by tool call. The server decides steering or queueing, so the composer has no mode (3.5). The timeline has markers between turns (3.2.3). Tasks are live and stop on their own (3.6.7). A question has several sub-questions with multiple choice and free text (3.6.8). No AI SDK adapter: threads, tasks, markers and steering have no place in `UIMessage` (0.2).
