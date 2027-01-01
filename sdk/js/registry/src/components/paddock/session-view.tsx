"use client";

import { SessionScope, type NewSession } from "@paddockai/react";
import { Composer } from "@/components/paddock/composer";
import { ConnectionBanner } from "@/components/paddock/connection-banner";
import { LatestPlan } from "@/components/paddock/plan-list";
import { PendingQuestions } from "@/components/paddock/question-card";
import { Timeline } from "@/components/paddock/timeline";
import { cn } from "@/lib/utils";

export function SessionView({
  agentId,
  sessionId,
  session,
  onSessionCreated,
  onPendingChange,
  className,
}: {
  agentId: string;
  sessionId: string | null;
  session?: NewSession["session"];
  onSessionCreated(sessionId: string): void;
  onPendingChange?(pending: boolean): void;
  className?: string;
}) {
  if (sessionId === null) {
    return (
      <div className={cn("flex min-h-0 flex-col justify-end", className)}>
        <div className="mx-auto w-full max-w-3xl p-4">
          <Composer
            agentId={agentId}
            session={session}
            onSessionCreated={onSessionCreated}
            onPendingChange={onPendingChange}
          />
        </div>
      </div>
    );
  }
  return (
    <SessionScope sessionId={sessionId}>
      <div className={cn("flex min-h-0 flex-col", className)}>
        <ConnectionBanner />
        <Timeline className="flex-1" />
        <div className="mx-auto flex w-full max-w-3xl flex-col gap-2 p-4 pt-0">
          <LatestPlan />
          <PendingQuestions />
          <Composer />
        </div>
      </div>
    </SessionScope>
  );
}
