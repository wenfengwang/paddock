// SPDX-License-Identifier: Apache-2.0

import type {
  Agent,
  AgentSandbox,
  ClientToken,
  ModelProvider,
  Project,
  SecretInfo,
  SendReceipt,
  Template,
} from "../src/types";

const at = "2026-12-08T10:00:00.000Z";

export const fakeProject = (id = "prj_1", name = "default"): Project => ({ id, name, createdAt: at, updatedAt: at });

export const fakeSandbox: AgentSandbox = {
  state: "sleeping",
  provider: "e2b",
  scope: "deployment",
  holds: null,
  idleSleepSeconds: 600,
};

export const fakeAgent = (fields: Partial<Agent> = {}): Agent => ({
  id: "agt_1",
  projectId: "prj_1",
  commit: "63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34",
  selfEdit: true,
  template: { name: "triage", version: 7, latest: 7 },
  metadata: {},
  sandboxProvider: "e2b",
  idleSleepSeconds: null,
  sandbox: fakeSandbox,
  createdAt: at,
  ...fields,
});

export const fakeTemplate: Template = {
  name: "triage",
  version: 7,
  harness: "claude-code",
  model: null,
  description: null,
  digest: "sha256:00",
  createdAt: at,
  message: null,
};

export const fakeModelProvider: ModelProvider = {
  name: "acme",
  protocols: ["openai", "anthropic"],
  baseUrl: "https://llm.acme.test",
  keyPreview: "sk-…abcd",
  models: [{ id: "acme-1" }],
  status: "ok",
  lastError: null,
  statusChangedAt: at,
  createdAt: at,
  updatedAt: at,
};

export const fakeSecret: SecretInfo = { name: "TOKEN", setAt: at, hosts: null };

export const fakeClientToken: ClientToken = {
  token: "ptk_1",
  id: "tok_1",
  projectId: "prj_1",
  agents: ["agt_1"],
  session: null,
  grants: ["sessions:send"],
  author: { kind: "user", id: "u1", name: null },
  expiresAt: at,
};

export const fakeReceipt: SendReceipt = { messageId: "msg_1", sessionId: "ses_1" };
