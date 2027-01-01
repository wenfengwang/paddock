// SPDX-License-Identifier: Apache-2.0

import { createElement as h, Fragment, type ReactNode } from "react";
import { create, type ReactTestRenderer } from "react-test-renderer";
import { PaddockClient, PaddockError, type Item, type Marker, type PaddockClientOptions } from "@paddockai/client";
import {
  PaddockProvider,
  SessionScope,
  useAgent,
  useComposer,
  useItem,
  useMarker,
  usePaddock,
  useSession,
  useSessions,
  useTimeline,
  useTurn,
  type Composer,
} from "@paddockai/react";

export interface ChatResult {
  sessionId: string;
  texts: string[];
  connection: string;
  agentConnection: string;
  listed: boolean;
  pendingLeft: number;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function waitFor(what: string, ok: () => boolean, timeoutMs = 60_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!ok()) {
    if (Date.now() > deadline) throw new Error(`${what}: not reached in ${timeoutMs} ms`);
    await sleep(50);
  }
}

export async function chat(options: PaddockClientOptions, agentId: string): Promise<ChatResult> {
  const client = new PaddockClient(options);
  const texts = new Map<string, string>();
  let created: string | null = null;
  let composer: Composer | null = null;
  let connection = "";
  let agentConnection = "";
  let listed: string[] = [];

  function ItemView({ id }: { id: string }) {
    const item = useItem(id);
    if (item?.message?.kind === "assistant.text" && item.state === "complete") texts.set(id, item.message.text);
    return null;
  }
  function TurnView({ id }: { id: string }) {
    const { entries } = useTurn(id);
    return h(Fragment, null, ...entries.map((e) => (e.kind === "item" ? h(ItemView, { key: e.id, id: e.id }) : null)));
  }
  function Chat() {
    const { entries } = useTimeline();
    connection = useSession().connection;
    agentConnection = useAgent().connection;
    listed = useSessions(agentId).sessions.map((s) => s.id);
    composer = useComposer();
    return h(Fragment, null, ...entries.map((e) => (e.kind === "turn" ? h(TurnView, { key: e.id, id: e.id }) : null)));
  }
  function NewChat() {
    composer = useComposer({ agentId, onSessionCreated: (id) => (created = id) });
    return null;
  }

  const tree = (body: ReactNode) => h(PaddockProvider, { client }, body);
  const renderer: ReactTestRenderer = create(tree(h(NewChat)));
  try {
    await waitFor("the new composer", () => composer !== null);
    composer!.setText("hello from react");
    composer!.send();
    await waitFor("the session", () => created !== null);
    const sessionId = created as unknown as string;
    renderer.update(tree(h(SessionScope, { sessionId }, h(Chat))));
    await waitFor("the first reply", () => [...texts.values()].includes("echo: hello from react"));
    composer!.setText("and again");
    composer!.send();
    await waitFor("the second reply", () => [...texts.values()].includes("echo: and again"));
    await waitFor("the session list", () => listed.includes(sessionId));
    await waitFor("the agent watch", () => agentConnection === "live");
    return {
      sessionId,
      texts: [...texts.values()],
      connection,
      agentConnection,
      listed: listed.includes(sessionId),
      pendingLeft: composer!.pending.length,
    };
  } finally {
    renderer.unmount();
  }
}

export async function followCommit(
  options: PaddockClientOptions,
  sessionId: string,
  commit: () => Promise<string>,
): Promise<Marker[]> {
  const client = new PaddockClient(options);
  const shown = new Map<string, Marker>();
  let connection = "";

  function MarkerView({ id }: { id: string }) {
    const marker = useMarker(id);
    if (marker) shown.set(id, marker);
    return null;
  }
  function Conversation() {
    const { entries } = useTimeline();
    connection = useSession().connection;
    return h(
      Fragment,
      null,
      ...entries.map((e) => (e.kind === "marker" ? h(MarkerView, { key: e.id, id: e.id }) : null)),
    );
  }

  const renderer = create(h(PaddockProvider, { client }, h(SessionScope, { sessionId }, h(Conversation))));
  try {
    await waitFor("the session", () => connection === "live");
    const made = await commit();
    await waitFor("the commit's row", () =>
      [...shown.values()].some((m) => m.type === "agent.commit.accepted" && m.data.commit === made),
    );
    return [...shown.values()];
  } finally {
    renderer.unmount();
  }
}

export interface AttachResult {
  sessionId: string;
  firstId: string;
  first: Item;
  thumbnail: Uint8Array;
  retriedId: string;
  sends: { messageId: string; idempotencyKey: string | null }[];
  limit: string | null;
  limitSendable: boolean;
  refused: { state: string; status: number | null } | null;
}

export async function attach(
  options: PaddockClientOptions,
  agentId: string,
  image: Uint8Array<ArrayBuffer>,
): Promise<AttachResult> {
  const sends: { messageId: string; idempotencyKey: string | null }[] = [];
  let lost: { input: Parameters<typeof fetch>[0]; init: RequestInit } | null = null;
  const loseFirstSend: typeof fetch = async (input, init) => {
    if (!/\/sessions\/[^/]+\/messages$/.test(String(input))) return await fetch(input, init);
    const { message } = JSON.parse(String(init!.body)) as { message: { messageId: string } };
    const idempotencyKey = new Headers(init!.headers).get("Idempotency-Key");
    sends.push({ messageId: message.messageId, idempotencyKey });
    if (sends.length === 1) {
      lost = { input, init: { ...init, signal: null } };
      throw new TypeError("fetch failed");
    }
    if (lost) {
      const first = lost;
      lost = null;
      const res = await fetch(first.input, first.init);
      await res.body?.cancel();
    }
    return await fetch(input, init);
  };
  const client = new PaddockClient({ ...options, maxRetries: 0, fetch: loseFirstSend });
  const inputs = new Map<string, Item>();
  let created: string | null = null;
  let composer: Composer | null = null;
  let paddock: PaddockClient | null = null;

  function ItemView({ id }: { id: string }) {
    const item = useItem(id);
    if (item?.actor) inputs.set(id, item);
    return null;
  }
  function TurnView({ id }: { id: string }) {
    const { entries } = useTurn(id);
    return h(Fragment, null, ...entries.map((e) => (e.kind === "item" ? h(ItemView, { key: e.id, id: e.id }) : null)));
  }
  function Chat() {
    const { entries } = useTimeline();
    composer = useComposer();
    paddock = usePaddock();
    return h(
      Fragment,
      null,
      ...entries.map((e) =>
        e.kind === "turn"
          ? h(TurnView, { key: e.id, id: e.id })
          : e.kind === "item"
            ? h(ItemView, { key: e.id, id: e.id })
            : null,
      ),
    );
  }
  function NewChat() {
    composer = useComposer({ agentId, onSessionCreated: (id) => (created = id) });
    return null;
  }

  const tree = (body: ReactNode) => h(PaddockProvider, { client }, body);
  const renderer: ReactTestRenderer = create(tree(h(NewChat)));
  try {
    await waitFor("the new composer", () => composer !== null);
    composer!.addAttachments([new File([image], "pixel.png", { type: "image/png" })]);
    composer!.setText("look");
    composer!.send();
    await waitFor("the first pending send", () => composer!.pending.length === 1);
    const firstId = composer!.pending[0]!.messageId;
    await waitFor("the session", () => created !== null);
    const sessionId = created as unknown as string;
    renderer.update(tree(h(SessionScope, { sessionId }, h(Chat))));
    await waitFor("the first input, delivered", () => inputs.get(firstId)?.deliveries !== undefined);
    const thumbnail = (await paddock!.session(sessionId).readAttachment(firstId, "pixel.png")).data;

    composer!.addAttachments([{ name: "notes.txt", data: new TextEncoder().encode("notes"), mediaType: "text/plain" }]);
    composer!.send();
    const resent = () =>
      [...inputs.values()].find(
        (i) => i.message?.kind === "user.text" && i.message.attachments?.[0]?.name === "notes.txt",
      );
    await waitFor("the resent input, taken", () => resent()?.turnId != null);
    const retriedId = resent()!.id;
    await waitFor("no pending send", () => composer!.pending.length === 0);

    composer!.addAttachments(Array.from({ length: 11 }, (_, i) => ({ name: `f${i}.txt`, data: new Uint8Array(1) })));
    await waitFor("the limit check", () => composer!.attachments.length === 11);
    const limit = composer!.attachmentProblem;
    const limitSendable = composer!.canSend;
    for (let i = 0; i < 11; i++) composer!.removeAttachment(0);
    await waitFor("the cleared attachments", () => composer!.attachments.length === 0);

    composer!.addAttachments([{ name: "bad.bin", data: new Uint8Array(1), mediaType: "not a media type" }]);
    composer!.send();
    await waitFor("the refusal", () => composer!.pending[0]?.state === "failed");
    const failed = composer!.pending[0]!;
    const refused = { state: failed.state, status: PaddockError.is(failed.error) ? failed.error.status : null };
    return {
      sessionId,
      firstId,
      first: inputs.get(firstId)!,
      thumbnail,
      retriedId,
      sends,
      limit,
      limitSendable,
      refused,
    };
  } finally {
    renderer.unmount();
  }
}
