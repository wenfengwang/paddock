// SPDX-License-Identifier: Apache-2.0

"use client";

import { useState } from "react";
import { SessionView } from "@/components/paddock/session-view";

export function Pending({ agentId }: { agentId: string }) {
  const [changes, setChanges] = useState<boolean[]>([]);
  const [created, setCreated] = useState("");
  return (
    <div className="flex min-w-0 flex-1 flex-col">
      <output aria-label="Pending changes">{changes.join(",")}</output>
      <output aria-label="Created session">{created}</output>
      <SessionView
        agentId={agentId}
        sessionId={null}
        onSessionCreated={setCreated}
        onPendingChange={(pending) => setChanges((c) => [...c, pending])}
        className="flex-1"
      />
    </div>
  );
}
