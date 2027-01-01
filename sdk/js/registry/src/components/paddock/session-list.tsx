"use client";

import type { MouseEvent } from "react";
import { useSessions } from "@paddockai/react";
import { LoaderCircle, MessageCircleQuestion, Plus } from "lucide-react";
import { Button } from "@/components/ui/button";
import { sinceText } from "@/components/paddock/format";
import { cn } from "@/lib/utils";

export function SessionList({
  agentId,
  activeSessionId,
  basePath,
  onNavigate,
  className,
}: {
  agentId: string;
  activeSessionId: string | null;
  basePath: string;
  onNavigate?(href: string): void;
  className?: string;
}) {
  const navigate = (e: MouseEvent<HTMLAnchorElement>) => {
    if (!onNavigate || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    onNavigate(e.currentTarget.getAttribute("href")!);
  };
  const { sessions, loading, hasMore, loadMore, loadingMore, connection, error } = useSessions(agentId, {
    order: "lastActivityAt",
  });
  return (
    <nav aria-label="Conversations" className={cn("flex min-h-0 flex-col gap-1 overflow-y-auto p-2", className)}>
      <a
        href={`${basePath}/new`}
        onClick={navigate}
        aria-current={activeSessionId === null ? "page" : undefined}
        className="mb-1 flex items-center gap-2 rounded-md px-2 py-1.5 text-sm hover:bg-muted aria-[current=page]:bg-muted"
      >
        <Plus className="size-4" />
        New conversation
      </a>
      {loading && <LoaderCircle className="mx-auto size-4 animate-spin text-muted-foreground" aria-label="Loading" />}
      {error && connection !== "reconnecting" && <p className="px-2 text-xs text-destructive">{error.message}</p>}
      <ul className="flex flex-col gap-0.5">
        {sessions.map((session) => {
          const questions = session.summary.pendingQuestions.length;
          return (
            <li key={session.id}>
              <a
                href={`${basePath}/${session.id}`}
                onClick={navigate}
                aria-current={session.id === activeSessionId ? "page" : undefined}
                className="flex flex-col gap-0.5 rounded-md px-2 py-1.5 text-sm hover:bg-muted aria-[current=page]:bg-muted"
              >
                <span className="flex items-center gap-1.5">
                  <span className="min-w-0 flex-1 truncate">{session.externalId ?? session.id}</span>
                  {session.summary.running && (
                    <LoaderCircle className="size-3.5 shrink-0 animate-spin text-primary" aria-label="Working" />
                  )}
                  {questions > 0 && (
                    <span
                      className="flex items-center gap-0.5 text-xs text-primary"
                      aria-label={`${questions} questions waiting`}
                    >
                      <MessageCircleQuestion className="size-3.5" />
                      {questions}
                    </span>
                  )}
                </span>
                <span className="text-xs text-muted-foreground">{sinceText(session.summary.lastActivityAt)}</span>
              </a>
            </li>
          );
        })}
      </ul>
      {hasMore && (
        <Button variant="ghost" size="sm" disabled={loadingMore} onClick={() => void loadMore()}>
          Load more
        </Button>
      )}
    </nav>
  );
}
