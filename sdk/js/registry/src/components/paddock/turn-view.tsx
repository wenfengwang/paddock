"use client";

import { createContext, useContext, useEffect, useMemo, useState } from "react";
import { useItem, useTurn, type Entry } from "@paddockai/react";
import { ChevronRight } from "lucide-react";
import { AssistantText } from "@/components/paddock/assistant-text";
import { Details } from "@/components/paddock/details";
import { ErrorNotice } from "@/components/paddock/error-notice";
import { compactionText, workSummary } from "@/components/paddock/format";
import { MarkerRow } from "@/components/paddock/marker-row";
import { PlanList } from "@/components/paddock/plan-list";
import { QuestionSummary } from "@/components/paddock/question-card";
import { Reasoning } from "@/components/paddock/reasoning";
import { Subagent } from "@/components/paddock/subagent";
import { TaskCard } from "@/components/paddock/task-card";
import { ToolCall } from "@/components/paddock/tool-call";
import { TurnFooter } from "@/components/paddock/turn-footer";
import { InputNote, PendingMessage, UserMessage } from "@/components/paddock/user-message";

const Fold = createContext<{ folded: boolean; report(itemId: string, tool: string | null): void } | null>(null);

export function ItemView({ itemId }: { itemId: string }) {
  const item = useItem(itemId);
  const fold = useContext(Fold);
  const message = item?.message;
  const work = message?.kind === "assistant.tool_call" && !item?.spawnedThreadId ? message.tool : null;
  useEffect(() => {
    fold?.report(itemId, work);
    return () => fold?.report(itemId, null);
  }, [fold, itemId, work]);
  if (!item || (work && fold?.folded)) return null;
  switch (message?.kind) {
    case "user.text":
      return <UserMessage item={item} message={message} />;
    case "user.stop":
    case "user.compact":
    case "system":
      return <InputNote item={item} message={message} />;
    case "assistant.text":
      return <AssistantText item={item} message={message} />;
    case "assistant.reason":
      return <Reasoning item={item} message={message} />;
    case "assistant.tool_call":
      return <ToolCall item={item} message={message} />;
    case "assistant.plan":
      return <PlanList entries={message.items} />;
  }
  switch (item.type) {
    case "session.question.asked":
      return <QuestionSummary item={item} />;
    case "session.error.raised":
      return <ErrorNotice error={item.data} />;
    case "session.context.compacted":
      return <p className="text-center text-xs text-muted-foreground">{compactionText(item.data)}</p>;
    case "session.task.started":
      return <TaskCard taskId={item.data.taskId} />;
    case "session.thread.started":
      return item.spawnedThreadId && <Subagent threadId={item.spawnedThreadId} />;
    case "session.harness.emitted":
      return <Details label={`Agent fact: ${item.data.rawType}`} facts={{ data: item.data.raw }} />;
  }
  return <Details label="Unsupported item" facts={{ item }} />;
}

export function Entries({ entries }: { entries: readonly Entry[] }) {
  return entries.map(({ kind, id }) => {
    switch (kind) {
      case "turn":
        return <TurnView key={id} turnId={id} />;
      case "item":
        return <ItemView key={id} itemId={id} />;
      case "marker":
        return <MarkerRow key={id} markerId={id} />;
      case "pending":
        return <PendingMessage key={id} messageId={id} />;
    }
  });
}

export function ThreadEntries({ entries }: { entries: readonly Entry[] }) {
  return (
    <Fold.Provider value={null}>
      <Entries entries={entries} />
    </Fold.Provider>
  );
}

export function TurnView({ turnId }: { turnId: string }) {
  const { turn, entries } = useTurn(turnId);
  const [open, setOpen] = useState(false);
  const [work, setWork] = useState<Record<string, string | null>>({});
  const finished = Boolean(turn?.endedAt);
  const folded = finished && !open;
  const fold = useMemo(
    () => ({
      folded,
      report: (itemId: string, tool: string | null) =>
        setWork((w) => ((w[itemId] ?? null) === tool ? w : { ...w, [itemId]: tool })),
    }),
    [folded],
  );
  const tools = entries.flatMap(({ id }) => work[id] ?? []);
  return (
    <section aria-busy={turn?.state === "running"} className="flex flex-col gap-3" data-turn={turnId}>
      {finished && tools.length > 0 && (
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((o) => !o)}
          className="flex items-center gap-1 self-start text-xs text-muted-foreground hover:text-foreground"
        >
          <ChevronRight className={`size-3.5 transition-transform ${open ? "rotate-90" : ""}`} />
          {workSummary(tools)}
        </button>
      )}
      <Fold.Provider value={fold}>
        <Entries entries={entries} />
      </Fold.Provider>
      {turn && <TurnFooter turn={turn} />}
    </section>
  );
}
