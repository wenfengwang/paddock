// SPDX-License-Identifier: Apache-2.0

import { Platform } from "react-native";

export interface Plan {
  runId: string;
  baseUrl: string;
  proxyUrl: string;
  closedUrl: string;
  fixturesUrl: string;
  credential: string;
  projectId: string;
  template: string;
  seeded: { agentId: string; sessionId: string; messageId: string };
}

export interface CaseReport {
  name: string;
  ok: boolean;
  ms: number;
  error?: string;
}

export interface ProxiedRequest {
  method: string;
  path: string;
}

const hostUrl = Platform.OS === "android" ? "http://10.0.2.2:8781" : "http://localhost:8781";

function once(method: string, path: string, body: unknown): Promise<unknown> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open(method, hostUrl + path);
    xhr.timeout = 30_000;
    xhr.setRequestHeader("Content-Type", "application/json");
    xhr.onload = () => {
      if (xhr.status !== 200) reject(new Error(`${method} ${path}: HTTP ${xhr.status} ${xhr.responseText}`));
      else resolve(xhr.responseText ? JSON.parse(xhr.responseText) : null);
    };
    xhr.onerror = () => reject(new Error(`${method} ${path}: no response`));
    xhr.ontimeout = () => reject(new Error(`${method} ${path}: timed out`));
    xhr.send(body === undefined ? null : JSON.stringify(body));
  });
}

async function call<T>(method: string, path: string, body?: unknown, attempts = 5): Promise<T> {
  for (let i = 1; ; i++) {
    try {
      return (await once(method, path, body)) as T;
    } catch (e) {
      if (i >= attempts) throw e;
      await new Promise((r) => setTimeout(r, 1000 * i));
    }
  }
}

export const host = {
  plan: () => call<Plan>("GET", `/plan?platform=${Platform.OS}`, undefined, 30),
  report: (runId: string, report: CaseReport) => call<null>("POST", "/report", { runId, ...report }),
  done: (runId: string, names: string[]) => call<null>("POST", "/done", { runId, names }),
  log: (runId: string, line: string) => call<null>("POST", "/log", { runId, line }, 1).catch(() => null),
  drop: () => call<{ dropped: number }>("POST", "/proxy/drop"),
  proxied: () => call<ProxiedRequest[]>("GET", "/proxy/requests"),
};
