"use client";

import type { AssistantToolCallMessage, Item } from "@paddockai/client";
import { ChevronRight, LoaderCircle } from "lucide-react";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Details } from "@/components/paddock/details";
import { toolLabel } from "@/components/paddock/format";
import { Subagent } from "@/components/paddock/subagent";

function Code({ value }: { value: unknown }) {
  const text = typeof value === "string" ? value : JSON.stringify(value, null, 2);
  return (
    <pre className="max-h-64 overflow-auto rounded-md bg-muted p-2 font-mono text-xs whitespace-pre-wrap">{text}</pre>
  );
}

export function ToolCall({ item, message }: { item: Item; message: AssistantToolCallMessage }) {
  const { tool, rawName, input } = message;
  const result = item.result?.message;
  return (
    <div className="flex flex-col gap-2" data-tool={tool}>
      <Collapsible className="rounded-lg border text-sm">
        <CollapsibleTrigger className="group flex w-full cursor-pointer items-center gap-2 px-3 py-2 text-left select-none">
          <ChevronRight className="size-3.5 shrink-0 text-muted-foreground transition-transform group-data-[panel-open]:rotate-90" />
          <span className="min-w-0 flex-1 truncate">{toolLabel(message, item.state === "running")}</span>
          {item.state === "running" && (
            <LoaderCircle className="size-3.5 animate-spin text-primary" aria-label="Running" />
          )}
          {(item.state === "error" || result?.isError) && <span className="text-xs text-destructive">Failed</span>}
        </CollapsibleTrigger>
        <CollapsibleContent className="flex flex-col gap-2 border-t px-3 py-2">
          <Code value={input} />
          {item.progress && <Code value={item.progress} />}
          {result && <Code value={result.output} />}
          <Details facts={{ tool, rawName, state: item.state }} />
        </CollapsibleContent>
      </Collapsible>
      {item.spawnedThreadId && <Subagent threadId={item.spawnedThreadId} />}
      {item.continuedThreadId && (
        <a href={`#thread-${item.continuedThreadId}`} className="text-xs text-muted-foreground underline">
          Continued the subagent above
        </a>
      )}
    </div>
  );
}
