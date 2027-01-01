"use client";

import type { PlanItem } from "@paddockai/client";
import { useThread } from "@paddockai/react";
import { Check, Circle, CircleDot } from "lucide-react";
import { planDone } from "@/components/paddock/format";
import { cn } from "@/lib/utils";

function Plan({ entries, label, className }: { entries: readonly PlanItem[]; label: string; className?: string }) {
  return (
    <div className={cn("flex flex-col gap-1.5 rounded-lg border p-3 text-sm", className)}>
      <span className="text-xs text-muted-foreground">
        {label} · {planDone(entries)}
      </span>
      <ol className="flex flex-col gap-1">
        {entries.map((entry, i) => (
          <li key={i} className="flex items-start gap-2">
            {entry.status === "completed" ? (
              <Check className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-label="Done" />
            ) : entry.status === "in_progress" ? (
              <CircleDot className="mt-0.5 size-4 shrink-0 text-primary" aria-label="In progress" />
            ) : (
              <Circle className="mt-0.5 size-4 shrink-0 text-muted-foreground" aria-label="To do" />
            )}
            <span className={entry.status === "completed" ? "text-muted-foreground line-through" : ""}>
              {entry.text}
            </span>
          </li>
        ))}
      </ol>
    </div>
  );
}

export function PlanList({ entries }: { entries: readonly PlanItem[] }) {
  return <Plan entries={entries} label="Plan" />;
}

export function LatestPlan({ threadId = "main", className }: { threadId?: string; className?: string }) {
  const { thread } = useThread(threadId);
  const entries = thread?.plan;
  const open = thread?.state === "running" || thread?.state === "unknown";
  if (!open || !entries || entries.length === 0 || entries.every((e) => e.status === "completed")) return null;
  return (
    <section aria-label="Current plan">
      <Plan entries={entries} label="Current plan" className={className} />
    </section>
  );
}
