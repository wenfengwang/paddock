"use client";

import type { ReactNode } from "react";
import { useParams, useRouter } from "next/navigation";
import { SessionList } from "@/components/paddock/session-list";

export function Conversations({ agentId, children }: { agentId: string; children: ReactNode }) {
  const router = useRouter();
  const { sessionId } = useParams<{ sessionId?: string }>();
  return (
    <div className="flex h-dvh">
      <SessionList
        agentId={agentId}
        activeSessionId={sessionId && sessionId !== "new" ? sessionId : null}
        basePath="/agent"
        onNavigate={(href) => router.push(href)}
        className="w-64 shrink-0 border-r"
      />
      {children}
    </div>
  );
}
