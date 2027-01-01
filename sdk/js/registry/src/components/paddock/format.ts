import type {
  AgentCommitAcceptedData,
  AssistantToolCallMessage,
  HarnessError,
  ItemAnswer,
  Marker,
  PlanItem,
  Question,
  SessionContextCompactedData,
  SessionErrorRaisedData,
  TurnStats,
} from "@paddockai/client";
import type { AttachmentProblem, Connection } from "@paddockai/react";

export type UserState = "working" | "unknown" | "done" | "stopped" | "failed";

const userStates: Record<string, UserState> = {
  running: "working",
  unknown: "unknown",
  completed: "done",
  idle: "done",
  stopped: "stopped",
};

export function userState(of: { state: string }): UserState {
  return userStates[of.state] ?? "failed";
}

export const userStateText: Record<UserState, string> = {
  working: "Working",
  unknown: "Status unknown",
  done: "Done",
  stopped: "Stopped",
  failed: "Failed or interrupted",
};

export const userStateClass: Record<UserState, string> = {
  working: "text-primary",
  unknown: "text-muted-foreground",
  done: "text-muted-foreground",
  stopped: "text-muted-foreground",
  failed: "text-destructive",
};

interface ToolFormat {
  running: string;
  done: string;
  subject: string[];
  one: string;
  many: string;
}

export const toolFormats: Record<string, ToolFormat> = {
  shell: { running: "Running", done: "Ran", subject: ["command", "cmd"], one: "command", many: "commands" },
  file_read: {
    running: "Reading",
    done: "Read",
    subject: ["file_path", "path"],
    one: "file read",
    many: "file reads",
  },
  file_write: { running: "Writing", done: "Wrote", subject: ["file_path", "path"], one: "edit", many: "edits" },
  file_edit: { running: "Editing", done: "Edited", subject: ["file_path", "path"], one: "edit", many: "edits" },
  glob: { running: "Finding", done: "Found", subject: ["pattern"], one: "search", many: "searches" },
  grep: { running: "Searching for", done: "Searched for", subject: ["pattern"], one: "search", many: "searches" },
  web_fetch: { running: "Fetching", done: "Fetched", subject: ["url"], one: "web page", many: "web pages" },
  web_search: {
    running: "Searching the web for",
    done: "Searched the web for",
    subject: ["query"],
    one: "web search",
    many: "web searches",
  },
  subagent: {
    running: "Running a subagent:",
    done: "Ran a subagent:",
    subject: ["description", "prompt"],
    one: "subagent",
    many: "subagents",
  },
  skill: { running: "Using skill", done: "Used skill", subject: ["skill", "name"], one: "skill", many: "skills" },
};

const otherTool: ToolFormat = { running: "Using", done: "Used", subject: [], one: "tool call", many: "tool calls" };

export function toolLabel(call: AssistantToolCallMessage, running: boolean): string {
  const format = toolFormats[call.tool] ?? otherTool;
  const input = (call.input ?? {}) as Record<string, unknown>;
  const given = format.subject.map((name) => input[name]).find((v) => typeof v === "string" && v.trim() !== "");
  const subject = given ? String(given).trim().split("\n")[0] : call.rawName;
  return `${running ? format.running : format.done} ${subject}`;
}

export function workSummary(tools: readonly string[]): string {
  const work = new Map<string, { many: string; n: number }>();
  for (const tool of tools) {
    const { one, many } = toolFormats[tool] ?? otherTool;
    work.set(one, { many, n: (work.get(one)?.n ?? 0) + 1 });
  }
  return [...work].map(([one, { many, n }]) => `${n} ${n === 1 ? one : many}`).join(" · ");
}

export function duration(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)} ms`;
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m} min ${s % 60} s` : `${m} min`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h} h ${m % 60} min` : `${h} h`;
}

export function tokenCount(n: number): string {
  if (n < 1000) return String(n);
  if (n < 1_000_000) return `${(n / 1000).toFixed(n < 10_000 ? 1 : 0)}k`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

export function cost(usd: number): string {
  return usd < 1 ? `$${usd.toFixed(4)}` : `$${usd.toFixed(2)}`;
}

export function fileSize(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

export function sinceText(iso: string, now = Date.now()): string {
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return new Date(iso).toLocaleDateString();
}

export function turnFacts(stats: TurnStats | null): string[] {
  if (!stats) return [];
  const facts: string[] = [];
  if (stats.durationMs !== null) facts.push(duration(stats.durationMs));
  facts.push(`${tokenCount(stats.usage.inputTokens + stats.usage.outputTokens)} tokens`);
  if (stats.costUsd !== null) facts.push(cost(stats.costUsd));
  if (stats.context?.usedTokens != null) {
    facts.push(`${Math.round((stats.context.usedTokens / stats.context.windowTokens) * 100)}% of context`);
  }
  return facts;
}

export function connectionText(connection: Connection, retryInMs: number | null): string | null {
  switch (connection) {
    case "connecting":
      return "Connecting…";
    case "reconnecting":
      return retryInMs === null ? "Reconnecting…" : `Reconnecting in ${Math.max(1, Math.ceil(retryInMs / 1000))} s…`;
    case "deleted":
      return "This conversation was deleted.";
    case "error":
      return "Disconnected.";
    case "live":
      return null;
  }
}

export const inputLabel: Record<string, string> = {
  "user.stop": "Stop requested",
  "user.compact": "Compact requested",
  system: "Note to the agent",
};

export const cutText: Record<string, string> = { superseded: "Replaced", unfinished: "Unfinished" };

export const inputStateText: Record<string, string> = {
  queued: "Queued",
  cancelled: "Cancelled",
  refused: "Not delivered",
};

export const pendingText = { sending: "Sending…", failed: "Not sent" } as const;

export const attachmentProblemText: Record<AttachmentProblem, string> = {
  too_many: "Attach at most 10 files.",
  file_too_large: "Each file must be 20 MB or smaller.",
  total_too_large: "Attachments must total 32 MB or less.",
};

const errorTitles: Record<string, string> = {
  model_unavailable: "The model is unavailable",
  rate_limited: "Rate limited",
  auth_failed: "The model provider rejected the credentials",
  context_too_long: "The conversation is too long for the model",
  harness_failed: "The agent failed",
};

export type RaisedError = HarnessError & Partial<SessionErrorRaisedData>;

export function errorTitle(error: RaisedError): string {
  const title = errorTitles[error.type] ?? "Something went wrong";
  if (!error.retrying) return title;
  return `${title} · retrying${error.attempt != null ? ` (attempt ${error.attempt})` : ""}`;
}

export function compactionText(item: SessionContextCompactedData): string {
  const sizes =
    item.tokensBefore !== null && item.tokensAfter !== null
      ? `: ${tokenCount(item.tokensBefore)} → ${tokenCount(item.tokensAfter)} tokens`
      : "";
  return `Context compacted${sizes}`;
}

export function planDone(entries: readonly PlanItem[]): string {
  const done = entries.filter((e) => e.status === "completed").length;
  return `${done} of ${entries.length} done`;
}

export const questionStateText: Record<string, string> = {
  pending: "Waiting for your answer below",
  answered: "Answered",
  dismissed: "Dismissed",
  timed_out: "Timed out",
  closed: "Closed",
};

export function answerText(question: Question, given: ItemAnswer | undefined): string | null {
  const answer = given?.answers[question.id];
  if (!answer) return null;
  const labels = question.options.filter((o) => answer.optionIds.includes(o.id)).map((o) => o.label);
  return [...labels, answer.text].filter((s): s is string => !!s).join(", ") || null;
}

const commitAuthorText: Record<string, string> = {
  agent: "The agent changed itself",
  developer: "The developer changed the agent",
  paddock: "Paddock changed the agent",
};

function commitText({ author, message }: AgentCommitAcceptedData): string {
  const change = commitAuthorText[author.kind] ?? "The agent was changed";
  const first = message.split("\n", 1)[0];
  return first ? `${change}: ${first}` : change;
}

const markerTexts: Record<string, string> = {
  "agent.sandbox.lost": "The agent's computer was lost",
  "agent.sandbox.recreated": "Sandbox recreated",
  "agent.sandbox.rolled_back": "Sandbox rolled back",
  "agent.sandbox.rebooted": "Sandbox rebooted",
  "agent.sandbox.failed": "Sandbox failed",
  "agent.daemon.upgraded": "Agent runtime upgraded",
  "agent.commit.rolled_back": "A change to the agent did not start and was undone",
  "agent.metadata.updated": "Details changed",
  "session.config.updated": "Settings changed",
  "session.config.applied": "Settings changed",
  "session.harness.changed": "Agent setup changed",
  "session.metadata.updated": "Details changed",
};

export function markerText(marker: Marker): { title: string; prominent: boolean } | null {
  const { type, data } = marker;
  if (type === "session.config.applied" && !Object.keys({ ...data.had, ...data.refused }).length) return null;
  const title = type === "agent.commit.accepted" ? commitText(data) : (markerTexts[type] ?? type);
  return { title, prominent: type === "agent.sandbox.lost" };
}
