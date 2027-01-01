// SPDX-License-Identifier: Apache-2.0

import { fetch as expoFetch } from "expo/fetch";
import { Paddock } from "@paddockai/server";
import { host } from "./control";
import { cases, type Context } from "./suite";

export interface Row {
  name: string;
  state: "waiting" | "running" | "passed" | "failed";
  detail?: string;
}

const caseTimeoutMs = 150_000;

function describe(e: unknown): string {
  if (!(e instanceof Error)) return String(e);
  const fields = e as Error & { status?: number; code?: string; requestId?: string | null; cause?: unknown };
  const extra =
    fields.status === undefined ? "" : ` (status ${fields.status}, code ${fields.code}, requestId ${fields.requestId})`;
  const cause = fields.cause === undefined ? "" : `; cause: ${describe(fields.cause)}`;
  const stack = (e.stack ?? "").split("\n").slice(1, 6).join("\n");
  return `${e.name}: ${e.message}${extra}${cause}${stack ? `\n${stack}` : ""}`;
}

function withTimeout<T>(p: Promise<T>, ms: number): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`the case did not finish in ${ms} ms`)), ms);
  });
  return Promise.race([p, timeout]).finally(() => clearTimeout(timer));
}

export async function runSuite(show: (rows: Row[], summary: string) => void): Promise<void> {
  const rows: Row[] = cases.map((c) => ({ name: c.name, state: "waiting" }));
  show(rows, "fetching the plan");
  const plan = await host.plan();
  const fatal = (globalThis as { ErrorUtils?: { setGlobalHandler(h: (e: unknown, fatal?: boolean) => void): void } })
    .ErrorUtils;
  fatal?.setGlobalHandler((e, isFatal) => void host.log(plan.runId, `${isFatal ? "fatal" : "error"}: ${describe(e)}`));
  const ctx: Context = {
    plan,
    paddock: new Paddock({
      baseUrl: plan.baseUrl,
      credential: plan.credential,
      fetch: expoFetch as unknown as typeof globalThis.fetch,
    }),
    agentId: "",
    sessionId: "",
  };
  let failed = 0;
  for (const [i, c] of cases.entries()) {
    const row = rows[i] as Row;
    row.state = "running";
    show([...rows], `running ${i + 1} of ${cases.length}`);
    const start = Date.now();
    let error: string | undefined;
    try {
      await withTimeout(c.run(ctx), caseTimeoutMs);
    } catch (e) {
      error = describe(e);
    }
    const ms = Date.now() - start;
    row.state = error === undefined ? "passed" : "failed";
    row.detail = error ?? `${ms} ms`;
    if (error !== undefined) failed++;
    console.log(
      `[rn-device] ${error === undefined ? "PASS" : "FAIL"} ${c.name} (${ms} ms)${error ? `: ${error}` : ""}`,
    );
    await host.report(plan.runId, { name: c.name, ok: error === undefined, ms, ...(error ? { error } : {}) });
  }
  await host.done(
    plan.runId,
    cases.map((c) => c.name),
  );
  show([...rows], failed === 0 ? `all ${cases.length} passed` : `${failed} of ${cases.length} failed`);
}
