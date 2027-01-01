// SPDX-License-Identifier: Apache-2.0

export * from "./types";
export type { AgentConfigWriteOptions, ConfigEntries, ConfigHandle, ToggleableConfigEntries } from "./config";
export { PaddockError, PaddockConnectionError, PaddockTimeoutError } from "./errors";
export { messageIdFrom, newAgentId, newMessageId } from "./ids";
export type { MessageOptions, RequestOptions, WebSocketConstructor, WriteOptions } from "./options";
export type { List, ListParams, Page } from "./list";
export type { Grant, TokenScope } from "./tokens";
export type { SubscriptionState } from "./loop";
export type { ConnectionUpdate } from "./subscription";
export type {
  AgentSubscription,
  AgentUpdate,
  AgentWatchOptions,
  SessionSubscription,
  SessionsSubscription,
  SessionsUpdate,
  SessionsWatchOptions,
  ViewUpdate,
  WatchOptions,
} from "./view";
export type { CreateSessionRequest, SessionMessage } from "./sessions";
export { sessionOrder, type SessionList, type SessionOrder, type SessionsFollow } from "./session-list";
export type { HistoryParams, SessionListParams, ViewParams } from "./gen/methods";
export type { FileContent, FileData, FileRange, FileWatch, FileWatchEvent, ListFilesParams } from "./files";
export type { AttachmentInput, Attachments } from "./attachments";
export type { Exec, ExecEvent, ExecResult, ExecStream } from "./exec";
export type { TerminalConnection, TerminalMessage } from "./terminals";
export type { UsageGroup, UsageQuery } from "./usage";
