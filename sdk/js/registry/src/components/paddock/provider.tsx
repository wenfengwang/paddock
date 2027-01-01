"use client";

import { useState, type ReactNode } from "react";
import { PaddockClient, PaddockError, type ClientToken, type TokenScope } from "@paddockai/client";
import { PaddockProvider } from "@paddockai/react";

async function token(scope: TokenScope): Promise<ClientToken> {
  const res = await fetch("/api/paddock-token", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(scope),
  });
  if (res.status === 403) {
    throw new PaddockError({ status: 403, code: "forbidden", message: "Access denied", retryable: false });
  }
  if (!res.ok) throw new Error(`paddock token: ${res.status}`);
  return (await res.json()) as ClientToken;
}

export function Provider({ baseUrl, children }: { baseUrl: string; children: ReactNode }) {
  const [client] = useState(() => new PaddockClient({ baseUrl, token }));
  return <PaddockProvider client={client}>{children}</PaddockProvider>;
}
