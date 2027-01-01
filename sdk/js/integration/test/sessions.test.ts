// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, onTestFinished } from "vitest";
import type {
  SessionsUpdate,
  ClientToken,
  Item,
  Session,
  TerminalConnection,
  TerminalMessage,
  Turn,
  ViewUpdate,
} from "@paddockai/client";
import { newMessageId, PaddockClient } from "@paddockai/client";
import {
  agent,
  caught,
  client,
  eventually,
  paddock,
  server,
  template,
  unique,
  until,
  type Grant,
  mint,
} from "./helpers";

const all: Grant[] = ["sessions:send", "sessions:manage", "files:read", "files:write", "terminal"];

function itemOf(u: ViewUpdate): Item | null {
  return u.kind === "item" ? (u as { item: Item }).item : null;
}

const isText = (it: Item | null) => it?.message?.kind === "assistant.text";
const isInput = (it: Item) => it.actor !== undefined;

function text(u: ViewUpdate): string | null {
  const it = itemOf(u);
  return it?.message?.kind === "assistant.text" && it.state === "complete" ? it.message.text : null;
}

interface Collected {
  text: string;
  lastOutputAt: number;
  marks: { at: number; message: TerminalMessage }[];
}

function collect(conn: TerminalConnection): Collected {
  const c: Collected = { text: "", lastOutputAt: Date.now(), marks: [] };
  const dec = new TextDecoder();
  void (async () => {
    for await (const m of conn) {
      if (m.kind === "output") {
        c.text += dec.decode(m.data, { stream: true });
        c.lastOutputAt = Date.now();
      } else c.marks.push({ at: c.text.length, message: m });
    }
  })().catch(() => undefined);
  return c;
}

async function quiet(c: Collected): Promise<void> {
  await eventually(
    async () => Date.now() - c.lastOutputAt,
    (ms) => ms >= 1500,
  );
}

function markers(text: string): number {
  return text.split("marker-42").length - 1;
}

function turnEnded(u: ViewUpdate): boolean {
  const t = u.kind === "turn" ? (u as { turn: { endedAt: unknown; threadId: string } }).turn : null;
  return t !== null && t.threadId === "main" && t.endedAt !== null;
}

describe("sessions through a client token", () => {
  it("creates with an externalId and a first message: a retry gives one session and one message", async () => {
    const p = paddock();
    const id = await agent(p);
    const minted: ClientToken[] = [];
    const c = client(p, id, ["sessions:manage"], { minted });
    const externalId = unique("thread");
    const message = { messageId: newMessageId(), text: "hello" };
    const first = await c.agent(id).sessions.create({ externalId, message });
    const again = await c.agent(id).sessions.create({ externalId, message, metadata: { ignored: true } });
    expect(first.created).toBe(true);
    expect(again).toMatchObject({
      created: false,
      messageId: message.messageId,
      session: { id: first.session.id, externalId },
    });
    expect(again.session.metadata).toEqual({});
    const page = await eventually(
      () => c.session(first.session.id).history(),
      (h) => h.turns.some((t) => t.state === "completed"),
    );
    const inputs = page.turns.flatMap((t) => t.items).filter(isInput);
    expect(inputs.map((i) => i.id)).toEqual([message.messageId]);
    const listed = [];
    for await (const s of c.agent(id).sessions.list()) listed.push(s.id);
    expect(listed).toEqual([first.session.id]);
    expect(minted.map((t) => t.session).sort()).toEqual([first.session.id, null].sort());
  });

  it("creates a session whose own config turns an entry of the agent off with an enabled-only entry", async () => {
    const p = paddock();
    const { project } = server();
    const docs = "  mcp_servers:\n    - name: docs\n      kind: http\n      url: https://mcp.example.com/mcp\n";
    const ref = await template(p, project, unique("tpl"), { extra: docs });
    const id = (await p.project(project).agents.create({ template: ref })).id;
    const created = await p.agent(id).sessions.create({ config: { mcpServers: { docs: { enabled: false } } } });
    const layers = await p.session(created.session.id).config.get();
    expect(layers.session?.mcpServers).toEqual([{ name: "docs", enabled: false }]);
    expect(layers.merged.mcpServers).toEqual([expect.objectContaining({ name: "docs", enabled: false })]);
    const ghost = { mcpServers: { ghost: { enabled: false } } };
    expect(await caught(p.agent(id).sessions.create({ config: ghost }))).toMatchObject({ status: 404 });
    expect(await caught(p.agent(id).sessions.create({ config: ghost, message: { text: "hello" } }))).toMatchObject({
      status: 404,
    });
  });

  it("refuses a client token on the project's session list, model catalog and usage", async () => {
    const p = paddock();
    const id = await agent(p);
    const { baseUrl, project } = server();
    const { token } = await mint(p, id, {
      author: { id: "usr_integration" },
      grants: ["sessions:manage", "usage:read"],
    });
    for (const route of ["sessions", "models", "usage"]) {
      const r = await fetch(`${baseUrl}/v1/projects/${project}/${route}`, {
        headers: { Authorization: `Bearer ${token}` },
      });
      expect(r.status, route).toBe(403);
    }
  });

  it("refuses a token narrowed to a session the project does not have", async () => {
    const p = paddock();
    const id = await agent(p);
    const refused = await caught(
      mint(p, id, {
        author: { id: "usr_integration" },
        grants: ["sessions:send"],
        session: "ses_01h455vb4pex5vsknk084sn02q",
      }),
    );
    expect(refused).toMatchObject({ status: 400, details: { field: "session" } });
  });

  it("creates no session when its first message is refused, and ends a watch when the session is deleted", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const externalId = unique("thread");
    const refused = await caught(
      c.agent(id).sessions.create({ externalId, message: { messageId: "msg_bad", text: "x" } }),
    );
    expect(refused.status).toBe(400);
    const listed = [];
    for await (const s of p.project(server().project).sessions.list({ agents: [id] })) listed.push(s.id);
    expect(listed).toEqual([]);

    const created = await c.agent(id).sessions.create({ externalId });
    const watch = c.session(created.session.id).watch();
    await until(watch, (u) => u.kind === "synced");
    await p.session(created.session.id).delete();
    const ended = await until(watch, (u) => u.kind === "end");
    expect(ended.at(-1)).toEqual({ kind: "end", reason: "deleted" });
  });

  it("shows a send under its own id: queued, accepted, then steered into the running turn", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const created = await c.agent(id).sessions.create({});
    const ses = c.session(created.session.id);
    const watch = ses.watch();
    await until(watch, (u) => u.kind === "synced");
    const first = newMessageId();
    const receipt = await ses.send({ text: "wait", messageId: first });
    expect(receipt).toEqual({ messageId: first, sessionId: created.session.id });
    const states: string[] = [];
    await until(watch, (u) => {
      const it = itemOf(u) as { id: string; state: string } | null;
      if (it?.id === first) states.push(it.state);
      return states.includes("accepted");
    });
    expect(states[0]).toBe("queued");
    const steer = newMessageId();
    await ses.send({ text: "more", messageId: steer });
    const steered = await until(watch, (u) => {
      const it = itemOf(u) as { id?: string; state?: string } | null;
      return it?.id === steer && it.state === "accepted";
    });
    const last = itemOf(steered.at(-1)!) as { queuedDuringTurn: string | null; turnId: string };
    expect(last.queuedDuringTurn).not.toBeNull();
    expect(last.queuedDuringTurn).toBe(last.turnId);
    expect((await ses.send({ text: "more", messageId: steer })).messageId).toBe(steer);
    await ses.stop();
    await until(watch, turnEnded);
    watch.close();
  });

  it("stops a child thread by its target, and answers a question", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const created = await c.agent(id).sessions.create({ message: { text: "child" } });
    const ses = c.session(created.session.id);
    await eventually(
      () => ses.getThread("sub-1").catch(() => null),
      (t) => t?.state === "running",
    );
    const watch = ses.watch();
    await until(watch, (u) => u.kind === "synced");
    const stopped = await ses.stop({ target: { threadId: "sub-1" } });
    expect(stopped.messageId).toMatch(/^msg_/);
    const seen = await until(watch, (u) => itemOf(u)?.id === stopped.messageId);
    watch.close();
    expect(itemOf(seen.at(-1)!)!.message).toEqual({
      id: stopped.messageId,
      kind: "user.stop",
      threadId: "sub-1",
      taskId: null,
      cancelQueued: false,
      replyTo: null,
      metadata: {},
    });
    await eventually(
      () => ses.getThread("sub-1"),
      (t) => t.state === "stopped",
    );

    const asked = await c.agent(id).sessions.create({ message: { text: "ask" } });
    const q = c.session(asked.session.id);
    const pending = await eventually(
      () => q.view(),
      (s) => s.turns.some((t) => t.items.some((i) => i.type === "session.question.asked")),
    );
    const question = pending.turns.flatMap((t) => t.items).find((i) => i.type === "session.question.asked")!;
    const answer = { messageId: newMessageId(), answers: { q1: { optionIds: ["my"] } } };
    const answered = await q.answer(question.id, answer);
    expect(answered).toEqual({ messageId: answer.messageId, sessionId: asked.session.id });
    expect(await q.answer(question.id, answer)).toEqual(answered);
    expect(await caught(q.answer(question.id, { dismiss: true }))).toMatchObject({
      code: "conflict",
      reason: "question_not_pending",
    });
    const watched = await until(q.watch(), (u) => questionIn(u, question.id)?.state === "answered");
    expect(questionIn(watched.at(-1)!, question.id)).toMatchObject({
      answer: { actor: { kind: "user", id: "usr_integration" }, answers: { q1: { optionIds: ["my"] } } },
    });
    const answers = await p.session(asked.session.id).events.list({ types: ["session.question.answered"] });
    expect(answers.data).toHaveLength(1);
    const done = await eventually(
      () => q.history(),
      (h) => h.turns.at(-1)?.state === "completed",
    );
    expect(JSON.stringify(done.turns.at(-1)!.items)).toContain("answered");
  });

  it("shows an input a stop cancelled outside every turn, in the snapshot and in history", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const created = await c.agent(id).sessions.create({});
    const ses = c.session(created.session.id);
    const watch = ses.watch();
    await until(watch, (u) => u.kind === "synced");
    const queued = newMessageId();
    await ses.send({ text: "never taken", messageId: queued });
    await ses.stop();
    const frames = await until(watch, (u) => {
      const it = itemOf(u);
      return it?.id === queued && it.state !== "queued";
    });
    watch.close();
    expect(itemOf(frames.at(-1)!)).toMatchObject({ state: "cancelled", turnId: null });
    const isQueued = (i: { id?: unknown }) => i.id === queued;
    const snap = await eventually(
      () => ses.view(),
      (v) => v.items.some(isQueued),
    );
    expect(snap.queue).toEqual([]);
    expect(snap.markers.some(isQueued)).toBe(false);
    expect(snap.turns.flatMap((t) => t.items).some(isQueued)).toBe(false);
    const page = await ses.history();
    expect(page.items.filter(isQueued)).toHaveLength(1);
    expect(page.items.find(isQueued)).toMatchObject({
      message: { kind: "user.text" },
      state: "cancelled",
      turnId: null,
    });
  });

  it("cancels the queued messages on a stop as cancelQueued says, by default only without a target", async () => {
    const p = paddock();
    const cases = [
      { stop: {}, want: "message.cancelled" },
      { stop: { cancelQueued: true }, want: "message.cancelled" },
      { stop: { cancelQueued: false }, want: "message.accepted" },
      { stop: { target: { taskId: "bg-none" } }, want: "message.accepted" },
      { stop: { target: { taskId: "bg-none" }, cancelQueued: false }, want: "message.accepted" },
      { stop: { target: { taskId: "bg-none" }, cancelQueued: true }, want: "message.cancelled" },
    ] as const;
    await Promise.all(
      cases.map(async (c) => {
        const id = await agent(p);
        const created = await p.agent(id).sessions.create({ message: { text: "hold" } });
        const ses = p.session(created.session.id);
        const first = async (
          types: ("session.turn.started" | "message.accepted" | "message.cancelled")[],
          messageId?: string,
        ) =>
          await eventually(
            async () =>
              (await ses.events.list({ types })).data.find(
                (e) =>
                  messageId === undefined || (e as { data?: { messageId?: string } }).data?.messageId === messageId,
              ),
            (e) => e !== undefined,
            120_000,
          );
        await first(["session.turn.started"]);
        const queued = newMessageId();
        await ses.send({ text: "after", messageId: queued });
        await ses.stop(c.stop);
        await ses.stop({ cancelQueued: false });
        const fate = await first(["message.accepted", "message.cancelled"], queued);
        expect({ stop: c.stop, type: fate!.type }).toEqual({ stop: c.stop, type: c.want });
      }),
    );
  });

  it("pages history in whole turns, oldest first", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const created = await c.agent(id).sessions.create({ message: { text: "one" } });
    const ses = c.session(created.session.id);
    for (const t of ["two", "three"]) {
      await eventually(
        () => ses.history(),
        (h) => h.turns.at(-1)?.state === "completed",
      );
      await ses.send({ text: t });
    }
    await eventually(
      () => ses.history(),
      (h) => h.turns.length === 3 && h.turns.at(-1)?.state === "completed",
    );
    const text = (t: Turn) =>
      t.items.flatMap((i) => (i.message?.kind === "user.text" ? [i.message.text] : [])).join(",");
    const seen: string[] = [];
    let pages = 0;
    for await (const page of ses.history({ limit: 1 }).pages()) {
      pages++;
      expect(page.turns).toHaveLength(1);
    }
    expect(pages).toBe(3);
    for await (const t of ses.history({ limit: 1 })) seen.unshift(text(t));
    expect(seen).toEqual(["one", "two", "three"]);
    expect((await ses.history({ limit: 1 }).all()).map(text)).toEqual(["three", "two", "one"]);
  });

  it("resumes a session watch from its cursor across a forced reconnect, with the delta text exact", async () => {
    const p = paddock();
    const id = await agent(p);
    const cut = new AbortController();
    const watches: { url: URL; authorization: string | null }[] = [];
    const fetchWatch: typeof fetch = (input, init) => {
      const url = new URL(input instanceof Request ? input.url : input);
      if (!/\/sessions\/[^/]+\/watch$/.test(url.pathname)) return fetch(input, init);
      watches.push({ url, authorization: new Headers(init?.headers).get("Authorization") });
      if (watches.length !== 1) return fetch(input, init);
      const signal = init?.signal ? AbortSignal.any([cut.signal, init.signal]) : cut.signal;
      return fetch(input, { ...init, signal });
    };
    const minted: ClientToken[] = [];
    const c = client(p, id, ["sessions:manage"], { fetch: fetchWatch, minted, ttlSeconds: 600 });
    const created = await c.agent(id).sessions.create({});
    const ses = c.session(created.session.id);
    const watch = ses.watch();
    onTestFinished(() => watch.close());
    await until(watch, (u) => u.kind === "synced");
    await ses.send({ text: "stream with acknowledgements" });
    const ack = (prefix: string) => p.agent(id).files.write("stream-ack", prefix);
    const seen = await until(watch, (u) => isText(itemOf(u)));
    const first = itemOf(seen.at(-1)!)!;
    expect(first).toMatchObject({ message: { kind: "assistant.text", text: "one" }, state: "streaming" });
    const itemId = first.id;
    const grows = async (text: string) => {
      const frames = await until(watch, (u) => isText(itemOf(u)) || turnEnded(u));
      seen.push(...frames);
      expect(itemOf(frames.at(-1)!), "the text as it grows").toMatchObject({
        id: itemId,
        state: "streaming",
        message: { text },
      });
    };
    await ack("one");
    await grows("one ");
    const reconnectAt = watch.cursor;
    expect(reconnectAt).not.toBeNull();
    cut.abort();
    seen.push(...(await until(watch, (u) => u.kind === "connection" && u.state === "reconnecting")));
    expect(watch.cursor).toBe(reconnectAt);
    const synced = await until(watch, (u) => u.kind === "synced");
    seen.push(...synced);
    expect(synced.map(itemOf)).toContainEqual(
      expect.objectContaining({
        id: itemId,
        state: "streaming",
        message: expect.objectContaining({ text: "one " }),
      }),
    );
    expect(watches).toHaveLength(2);
    expect(watches[0]!.url.searchParams.get("since")).toBeNull();
    expect(watches[1]!.url.searchParams.get("since")).toBe(reconnectAt);
    expect(watches[1]!.authorization).toBe(watches[0]!.authorization);
    const sessionTokens = minted.filter((t) => t.session === created.session.id).map((t) => `Bearer ${t.token}`);
    expect(sessionTokens).toEqual(expect.arrayContaining([watches[0]!.authorization, watches[1]!.authorization]));

    let prefix = "one ";
    for (const append of ["two ", "three ", "four ", "five ", "six"]) {
      await ack(prefix);
      prefix += append;
      await grows(prefix);
    }
    await ack(prefix);
    seen.push(...(await until(watch, turnEnded)));
    const expected = { id: itemId, state: "complete", message: { text: "one two three four five six" } };
    const items = seen.map(itemOf).filter((i) => i !== null);
    expect(items.filter(isText).at(-1), "complete watch frame").toMatchObject(expected);
    expect(seen.some((u) => u.kind === "snapshot")).toBe(false);
    const stored = items.filter((i) => !isText(i)).map((i) => JSON.stringify(i));
    expect(new Set(stored).size).toBe(stored.length);
    const history = await ses.history();
    expect(
      history.turns.flatMap((turn) => turn.items).find((i) => i.id === itemId),
      "persisted history item",
    ).toMatchObject(expected);

    const at = watch.cursor!;
    watch.close();

    await ses.send({ text: "after the close" });
    const resumed = ses.watch({ since: at });
    const later = await until(resumed, (u) => text(u) === "echo: after the close");
    expect(later.some((u) => u.kind === "snapshot")).toBe(false);
    const ids = later
      .map(itemOf)
      .filter((i) => i !== null)
      .map((i) => `${(i as { id: string }).id}:${JSON.stringify(i)}`);
    expect(new Set(ids).size).toBe(ids.length);
    resumed.close();
    const bad = ses.watch({ since: "not-a-cursor" as never });
    const refused: unknown = await until(bad, (u) => u.kind === "snapshot", 30_000).catch((e: unknown) => e);
    expect(refused).toMatchObject({ status: 400 });
  });

  it("follows the agent's session watch, resumes it from a cursor, narrows it to a token's session, and reports deletes", async () => {
    const p = paddock();
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const watch = c.agent(id).sessions.watch();
    await until(watch, (u) => u.kind === "synced");
    const mine = await p.agent(id).sessions.create({});
    const other = await p.agent(id).sessions.create({});
    const sessionOf = (u: SessionsUpdate) => (u.kind === "session" ? u.session : null);
    await until(watch, (u) => sessionOf(u)?.id === other.session.id);
    const at = watch.cursor!;
    watch.close();

    const agentWatch = c.agent(id).watch();
    const agentFrames = await until(agentWatch, (u) => u.kind === "synced");
    expect(agentFrames.some((u) => (u.kind as string) === "session")).toBe(false);
    agentWatch.close();

    const narrowed = new PaddockClient({
      baseUrl: server().baseUrl,
      token: () => mint(p, id, { author: { id: "u" }, grants: ["sessions:send"], session: mine.session.id }),
    });
    const nw = narrowed.agent(id).sessions.watch();
    await until(nw, (u) => u.kind === "synced");
    await p.session(other.session.id).update({ metadata: { touched: "other" } });
    await p.session(mine.session.id).update({ metadata: { touched: "mine" } });
    const frames = await until(nw, (u) => sessionOf(u)?.id === mine.session.id);
    for (const f of frames) {
      if (f.kind === "session") expect(f.session.id).toBe(mine.session.id);
    }
    const listed = [];
    for await (const s of narrowed.agent(id).sessions.list()) listed.push(s.id);
    expect(listed).toEqual([mine.session.id]);
    nw.close();

    const resumed = c.agent(id).sessions.watch({ since: at });
    const touched = new Set<string>();
    const later = await until(resumed, (u) => {
      const s = sessionOf(u);
      if (s?.metadata.touched) touched.add(s.id);
      return touched.size === 2;
    });
    for (const f of later) {
      const s = sessionOf(f);
      if (s?.metadata.touched) expect(s.metadata.touched).toBe(s.id === mine.session.id ? "mine" : "other");
    }
    await p.session(mine.session.id).delete();
    await p.agent(id).delete();
    const gone = new Set<string>();
    await until(resumed, (u) => {
      if (u.kind === "sessionDeleted") gone.add(u.sessionId);
      return gone.size === 2;
    });
    expect([...gone].sort()).toEqual([mine.session.id, other.session.id].sort());
    resumed.close();
  });

  it("follows an agent's newest sessions as one list, and older ones with a larger limit", async () => {
    const p = paddock();
    const id = await agent(p);
    const { sessions } = client(p, id, ["sessions:manage"]).agent(id);
    const made: string[] = [];
    for (let i = 0; i < 3; i++) made.unshift((await sessions.create({})).session.id);
    const follow = sessions.follow({ limit: 2 });
    const lists = follow[Symbol.asyncIterator]();
    const next = async () => {
      let { value } = await lists.next();
      while (value.kind !== "list") ({ value } = await lists.next());
      return { ids: value.sessions.map((s: Session) => s.id), hasMore: value.hasMore };
    };
    expect(await next()).toEqual({ ids: made.slice(0, 2), hasMore: true });
    const { session } = await sessions.create({});
    let list = await next();
    while (list.ids.length < 3) list = await next();
    expect(list).toEqual({ ids: [session.id, ...made.slice(0, 2)], hasMore: true });
    follow.reconnect();
    await p.session(session.id).delete();
    while (list.ids.length > 2) list = await next();
    expect(list).toEqual({ ids: made.slice(0, 2), hasMore: true });
    follow.close();
    for await (const all of sessions.follow({ limit: 5 })) {
      if (all.kind !== "list") continue;
      expect(all.sessions.map((s) => s.id)).toEqual(made);
      expect(all.hasMore).toBe(false);
      break;
    }
  });

  it("reads and writes files, and reattaches a terminal with its scrollback, also after a drop with the token it still holds", async () => {
    const p = paddock();
    const id = await agent(p);
    const sockets: { ws: WebSocket; protocols: string[] }[] = [];
    class Recording extends WebSocket {
      constructor(url: string | URL, protocols?: string | string[]) {
        super(url, protocols);
        sockets.push({ ws: this, protocols: [protocols ?? []].flat() });
      }
    }
    const minted: ClientToken[] = [];
    const a = client(p, id, all, { minted, ttlSeconds: 600, WebSocket: Recording }).agent(id);
    await a.files.write("notes/a.txt", "hello file");
    expect(new TextDecoder().decode((await a.files.read("notes/a.txt")).data)).toBe("hello file");
    const names = [];
    for await (const e of a.files.list({ path: "notes" })) names.push(e.path);
    expect(names.some((n) => n.endsWith("a.txt"))).toBe(true);
    await a.files.delete("notes/a.txt");
    expect((await caught(a.files.read("notes/a.txt"))).status).toBe(404);

    const term = unique("t");
    await a.terminals.open(term, { command: ["sh"] });
    expect((await a.terminals.list()).find((t) => t.id === term)).toMatchObject({ cols: 80, rows: 24 });
    const firstConn = a.terminals.attach(term);
    firstConn.write("echo marker-$((40+2))\n");
    const first = collect(firstConn);
    await eventually(
      async () => first.text,
      (t) => t.includes("marker-42"),
    );
    await quiet(first);
    const printed = markers(first.text);
    firstConn.close();

    const secondConn = a.terminals.attach(term);
    const second = collect(secondConn);
    await eventually(
      async () => markers(second.text),
      (n) => n >= printed,
    );
    await quiet(second);
    expect(markers(second.text)).toBe(printed);
    expect(second.marks.map((m) => m.message)).toEqual([{ kind: "connection", state: "open" }]);

    expect(sockets).toHaveLength(2);
    sockets[1]!.ws.close(4000, "dropped by the test");
    const reattached = await eventually(
      async () =>
        second.marks.slice(1).find((m) => m.message.kind === "connection" && m.message.state === "open") ?? null,
      (m) => m !== null,
    );
    expect(second.marks.map((m) => m.message)).toEqual([
      { kind: "connection", state: "open" },
      { kind: "connection", state: "reconnecting" },
      { kind: "connection", state: "open" },
    ]);
    await eventually(
      async () => markers(second.text.slice(reattached!.at)),
      (n) => n >= printed,
    );
    expect(sockets).toHaveLength(3);
    const bearer = (s: { protocols: string[] }) => s.protocols.find((x) => x.startsWith("bearer."));
    expect(bearer(sockets[2]!)).toBe(bearer(sockets[1]!));
    expect(minted.map((t) => `bearer.${t.token}`)).toEqual(
      expect.arrayContaining([bearer(sockets[1]!), bearer(sockets[2]!)]),
    );
    secondConn.write("echo live-$((1+1))\n");
    await eventually(
      async () => second.text.slice(reattached!.at),
      (t) => t.includes("live-2"),
    );
    secondConn.close();
    await a.terminals.close(term);
  });

  it("ends the next turn with model_unavailable once the session's model provider is deleted", async () => {
    const p = paddock();
    const prj = server().project;
    const name = unique("gone").replace(/-/g, "");
    const mp = server().modelProvider;
    await p.project(prj).modelProviders.create({
      name,
      protocols: ["anthropic"],
      baseUrl: mp.baseUrl,
      apiKey: mp.apiKey,
      models: ["m1"],
    });
    const id = await agent(p);
    const c = client(p, id, ["sessions:manage"]);
    const created = await c.agent(id).sessions.create({ config: { model: `${name}/m1` } });
    await p.project(prj).modelProviders.delete(name);
    const ses = c.session(created.session.id);
    await ses.send({ text: "hello" });
    const page = await eventually(
      () => ses.history(),
      (h) => h.turns.some((t) => t.state === "failed"),
    );
    const turn = page.turns.find((t) => t.state === "failed");
    expect(turn?.reason).toBe("model_unavailable");
    expect(turn?.error?.type).toBe("model_unavailable");
    expect(turn?.error?.message).toMatch(new RegExp(`^no model provider offers ${name}/m1 to claude-code: `));
    const errors = turn?.items.flatMap((i) => (i.type === "session.error.raised" ? [i.data] : []));
    expect(errors).toEqual([{ ...turn?.error, retrying: false, attempt: null }]);
  });

  it("refuses a missing grant with 403, another session's read with 404 and its write with 403", async () => {
    const p = paddock();
    const id = await agent(p);
    const mine = await p.agent(id).sessions.create({});
    const other = await p.agent(id).sessions.create({});
    const none = client(p, id, []);
    expect((await caught(none.session(mine.session.id).send({ text: "x" }))).status).toBe(403);
    expect((await caught(none.agent(id).sessions.create({}))).status).toBe(403);
    expect((await caught(none.agent(id).files.read("a"))).status).toBe(403);
    expect((await caught(none.agent(id).files.write("a", "x"))).status).toBe(403);
    expect((await caught(none.agent(id).terminals.open("t1"))).status).toBe(403);
    expect((await none.agent(id).get()).id).toBe(id);
    expect((await none.session(mine.session.id).get()).id).toBe(mine.session.id);

    const narrowedTo = (sessionId: string, grants: Grant[]) =>
      new PaddockClient({
        baseUrl: server().baseUrl,
        token: () => mint(p, id, { author: { id: "u" }, grants, session: sessionId }),
      });
    const n = narrowedTo(mine.session.id, ["sessions:manage"]);
    expect((await caught(n.agent(id).sessions.create({}))).status).toBe(403);
    expect((await caught(n.agent(id).files.read("a"))).status).toBe(403);
    expect((await caught(n.agent(id).files.write("a", "x"))).status).toBe(403);
    expect((await caught(n.agent(id).terminals.open("t1"))).status).toBe(403);
    expect((await n.agent(id).get()).id).toBe(id);
    const s = new PaddockClient({
      baseUrl: server().baseUrl,
      token: () => mint(p, id, { author: { id: "u" }, grants: ["sessions:send"], session: mine.session.id }),
    });
    const wrong = s.session(other.session.id);
    expect((await caught(wrong.get())).status).toBe(404);
    expect((await caught(wrong.history())).status).toBe(404);
    expect((await caught(wrong.send({ text: "x" }))).status).toBe(403);
    expect((await caught(wrong.stop())).status).toBe(403);
  });
});

function questionIn(u: ViewUpdate, id: string): Item | undefined {
  const items = u.kind === "snapshot" ? u.session.turns.flatMap((t) => t.items) : u.kind === "item" ? [u.item] : [];
  return items.find((i) => i.id === id);
}
