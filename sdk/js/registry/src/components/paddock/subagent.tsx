"use client";

import { useSession, useThread } from "@paddockai/react";
import { Bot } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Details } from "@/components/paddock/details";
import { userState, userStateClass, userStateText } from "@/components/paddock/format";
import { ThreadEntries } from "@/components/paddock/turn-view";

export function Subagent({ threadId }: { threadId: string }) {
  const { thread, canStop, entries, hasMore, loadMore, loadingMore } = useThread(threadId);
  const { stop } = useSession();
  if (!thread) return null;
  const state = userState(thread);
  return (
    <div
      id={`thread-${threadId}`}
      className="ml-4 flex flex-col gap-2 rounded-lg border-l-2 pl-3 text-sm"
      data-subagent
    >
      <div className="flex items-center gap-2">
        <Bot className="size-4 shrink-0 text-muted-foreground" />
        <span className="min-w-0 flex-1 truncate">{thread.description ?? thread.agentType ?? "Subagent"}</span>
        <span className={`text-xs ${userStateClass[state]}`}>{userStateText[state]}</span>
        {canStop && (
          <Button size="xs" variant="outline" onClick={() => void stop({ threadId })}>
            Stop
          </Button>
        )}
      </div>
      {thread.result && <p className="text-muted-foreground whitespace-pre-wrap">{thread.result}</p>}
      {thread.error && <p className="text-destructive whitespace-pre-wrap">{thread.error}</p>}
      <Collapsible>
        <CollapsibleTrigger className="cursor-pointer text-xs text-muted-foreground select-none hover:text-foreground">
          Steps
        </CollapsibleTrigger>
        <CollapsibleContent className="mt-2 flex flex-col gap-3">
          {hasMore && (
            <Button size="xs" variant="ghost" disabled={loadingMore} onClick={() => void loadMore()}>
              Load earlier
            </Button>
          )}
          <ThreadEntries entries={entries} />
        </CollapsibleContent>
      </Collapsible>
      <Details
        facts={{
          kind: thread.kind,
          agentType: thread.agentType,
          state: thread.state,
          reason: thread.reason,
          model: thread.model,
        }}
      />
    </div>
  );
}
