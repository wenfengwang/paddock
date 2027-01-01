"use client";

import { useRouter } from "next/navigation";
import { SessionView } from "@/components/paddock/session-view";

export function Session({ agentId, sessionId }: { agentId: string; sessionId: string | null }) {
  const router = useRouter();
  return (
    <SessionView
      agentId={agentId}
      sessionId={sessionId}
      onSessionCreated={(id) => router.replace(`/agent/${id}`)}
      className="min-w-0 flex-1"
    />
  );
}
