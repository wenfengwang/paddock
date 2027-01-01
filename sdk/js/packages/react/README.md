# @paddockai/react

React bindings for the paddock client SDK: `PaddockProvider`, `SessionScope`, one store per session and per agent, and the data hooks. It touches no DOM, so it runs on React Native (Hermes) as it is. The browser interaction hooks are in `@paddockai/react-dom`.

```tsx
import { PaddockClient, PaddockError, type ClientToken, type TokenScope } from "@paddockai/client";
import {
  PaddockProvider,
  SessionScope,
  useComposer,
  useItem,
  useMarker,
  useTimeline,
  useTurn,
  type Entry,
} from "@paddockai/react";

async function token(scope: TokenScope): Promise<ClientToken> {
  const res = await fetch("/api/paddock-token", { method: "POST", body: JSON.stringify(scope) });
  if (res.status === 403) {
    throw new PaddockError({ status: 403, code: "forbidden", message: "Access denied", retryable: false });
  }
  if (!res.ok) throw new Error(`token: ${res.status}`);
  return (await res.json()) as ClientToken;
}

const client = new PaddockClient({ baseUrl, token });

export function Conversation({ sessionId }: { sessionId: string }) {
  return (
    <PaddockProvider client={client}>
      <SessionScope sessionId={sessionId}>
        <Timeline />
      </SessionScope>
    </PaddockProvider>
  );
}

function Timeline() {
  const { entries } = useTimeline();
  const composer = useComposer();
  return (
    <>
      {entries.map((e) => (
        <Row key={e.id} entry={e} />
      ))}
      <textarea value={composer.text} onChange={(e) => composer.setText(e.target.value)} />
      <button disabled={!composer.canSend} onClick={() => composer.send()}>
        Send
      </button>
    </>
  );
}

function Row({ entry }: { entry: Entry }) {
  switch (entry.kind) {
    case "turn":
      return <Turn id={entry.id} />;
    case "item":
      return <Item id={entry.id} />;
    case "marker":
      return <Marker id={entry.id} />;
    case "pending":
      return <Pending id={entry.id} />;
  }
}

function Turn({ id }: { id: string }) {
  const { entries } = useTurn(id);
  return (
    <>
      {entries.map((e) => (
        <Row key={e.id} entry={e} />
      ))}
    </>
  );
}

function Item({ id }: { id: string }) {
  const item = useItem(id);
  switch (item?.message?.kind) {
    case "user.text":
    case "assistant.text":
      return <p className={item.state}>{item.message.text}</p>;
    default:
      return null;
  }
}

function Marker({ id }: { id: string }) {
  const marker = useMarker(id);
  return marker ? <hr title={marker.type} /> : null;
}

function Pending({ id }: { id: string }) {
  const { pending, retry, discard } = useComposer();
  const p = pending.find((x) => x.messageId === id);
  if (!p) return null;
  return (
    <p className={p.state}>
      {p.text}
      {p.state === "failed" && (
        <>
          <button onClick={() => retry(id)}>Retry</button>
          <button onClick={() => discard(id)}>Discard</button>
        </>
      )}
    </p>
  );
}
```

| Hook                                                          | Gives                                                                                                      |
| ------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------- |
| `useSession()`                                                | `connection`, `session` with its summary, `stop()`, `compact()`, `reconnect()`                             |
| `useTimeline()`                                               | the main thread's rows by position, then queued inputs and pending sends; `loadMore()`                     |
| `useTurn(id)`, `useItem(id)`, `useMarker(id)`                 | a turn's header and rows; one item, re-rendered alone while it streams; one marker                         |
| `useLive(sessionId)`                                          | live facts the harness last reported (commands, skills, model), with `checkedAt`; null until reported      |
| `useThread(id)`, `useTasks()`, `useTask(id)`                  | a thread with `canStop` and its lazily loaded timeline; tasks                                              |
| `useThreads()`                                                | known child threads by position, including all open ones; `useThreadList()` pages through all children     |
| `useQuestionForm(id)`                                         | a question's facts, its draft, `submit()` and `dismiss()`                                                  |
| `useComposer()`, `useComposer({ agentId, onSessionCreated })` | the composer of a session, or of a new conversation whose first send creates the session; optimistic sends |
| `useAgent(id?)`, `useSessions(agentId, { order })`            | an agent from its watch; the agent's sessions, kept current                                                |
| `usePaddock()`                                                | the client, for everything else                                                                            |

### The main thread: `useTimeline()` and `useThread("main")`

Both hooks give the main thread's rows from the same store; they differ in what makes the component render again. `useTimeline()` re-renders only when rows are added, removed or reordered, or the paging state changes. `useThread(id)` also gives the thread's record and `canStop`, and re-renders when either changes; for the main thread that happens each time a turn starts or ends or an input is queued.

The message list is the heaviest component of a chat screen: it renders a long timeline and keeps the bottom in view while text streams. So the message list reads `useTimeline()`. `useThread(id)` is for what needs the thread itself: the stop button (`canStop`) and a header showing the thread read `useThread("main")`, and a subagent's thread, rendered under the tool call that spawned it, reads `useThread(threadId)`. With `Row` from the example above:

```tsx
import { useSession, useThread, useTimeline } from "@paddockai/react";

function ChatScreen() {
  return (
    <>
      <Header />
      <Messages />
    </>
  );
}

function Header() {
  const { stop } = useSession();
  const { canStop } = useThread("main");
  return (
    <button disabled={!canStop} onClick={() => stop()}>
      Stop
    </button>
  );
}

function Messages() {
  const { entries } = useTimeline();
  return (
    <>
      {entries.map((e) => (
        <Row key={e.id} entry={e} />
      ))}
    </>
  );
}
```

Hook actions never reject; a failure is in the hook's `error`. In `useSession()`, `useAgent()` and `useSessions()` that is also why there is no connection: final when `connection` is `error`, and otherwise the client goes on trying. The full contract is [design/spec/365-react.md](../../../../design/spec/365-react.md).
