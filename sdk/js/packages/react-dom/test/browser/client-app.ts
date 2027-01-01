// SPDX-License-Identifier: Apache-2.0

import { PaddockClient, PaddockError } from "@paddockai/client";

declare global {
  interface Window {
    readRetryAfter(baseUrl: string): Promise<{ status: number; code: string; retryAfterMs: number | null }>;
  }
}

window.readRetryAfter = async (baseUrl) => {
  const client = new PaddockClient({
    baseUrl,
    maxRetries: 0,
    token: async (scope) => ({
      token: "pdk_at_test",
      id: "tok_test",
      projectId: "prj_test",
      agents: ["agt_test"],
      session: "sessionId" in scope ? scope.sessionId : null,
      grants: [],
      author: { kind: "user", id: "usr_test", name: null },
      expiresAt: new Date(Date.now() + 3_600_000).toISOString(),
    }),
  });
  try {
    await client.session("ses_test").get();
  } catch (e) {
    if (e instanceof PaddockError) return { status: e.status, code: e.code, retryAfterMs: e.retryAfterMs };
    throw e;
  }
  throw new Error("the call did not fail");
};
