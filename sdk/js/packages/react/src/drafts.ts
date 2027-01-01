// SPDX-License-Identifier: Apache-2.0

import {
  newMessageId,
  type AttachmentInput,
  type Attachments,
  type MessageOptions,
  type QuestionAnswer,
  type SessionMessage,
} from "@paddockai/client";
import { Emitter } from "./emitter";
import { asActionError, type ActionError } from "./errors";
import type { AttachmentProblem, PendingInput } from "./types";

const sendForMs = 30_000;
const maxFiles = 10;
const maxFileBytes = 20 << 20;
const maxTotalBytes = 32 << 20;

type StagedAttachment = AttachmentInput & { mediaType: string };

interface BlobOrBytes {
  readonly type?: string;
  readonly size?: number;
  readonly byteLength?: number;
}

type SentMessage = SessionMessage & { messageId: string };

export interface QuestionDraft {
  answers: Readonly<Record<string, QuestionAnswer>>;
  submitting: boolean;
  error: ActionError | null;
}

const emptyQuestion: QuestionDraft = { answers: {}, submitting: false, error: null };

function stage(a: Attachments[number]): StagedAttachment {
  const input: AttachmentInput = "data" in a ? a : { name: a.name, data: a };
  const declared = input.mediaType || (input.data as BlobOrBytes).type || "application/octet-stream";
  return { ...input, mediaType: declared.replace(/;.*/s, "").trim().toLowerCase() };
}

function sizeOf(a: StagedAttachment): number {
  const { size, byteLength } = a.data as BlobOrBytes;
  return size ?? byteLength ?? 0;
}

export class Drafts extends Emitter {
  text = "";
  attachments: readonly StagedAttachment[] = [];
  pending: readonly PendingInput[] = [];
  readonly #createsSession: boolean;
  readonly #sends = new Map<string, { start(): Promise<void>; stop(): void }>();
  readonly #recordedAt = new Map<string, number>();
  readonly #questions = new Map<string, QuestionDraft>();
  #lastFailed = "";

  constructor(createsSession = false) {
    super();
    this.#createsSession = createsSession;
  }

  get problem(): AttachmentProblem | null {
    const sizes = this.attachments.map(sizeOf);
    if (sizes.length > maxFiles) return "too_many";
    if (sizes.some((size) => size > maxFileBytes)) return "file_too_large";
    return sizes.reduce((sum, size) => sum + size, 0) > maxTotalBytes ? "total_too_large" : null;
  }

  get ready(): boolean {
    if (this.#createsSession && this.pending.length > 0) return false;
    return (this.text.trim() !== "" || this.attachments.length > 0) && this.problem === null;
  }

  get error(): ActionError | null {
    return this.#sent(this.#lastFailed)?.error ?? null;
  }

  readonly setText = (text: string): void => {
    if (text !== this.text) this.#compose(text, this.attachments);
  };

  readonly addAttachments = (files: ReadonlyArray<Attachments[number]>): void => {
    if (files.length > 0) this.#compose(this.text, [...this.attachments, ...files.map(stage)]);
  };

  readonly removeAttachment = (index: number): void => {
    const rest = this.attachments.filter((_, i) => i !== index);
    if (rest.length < this.attachments.length) this.#compose(this.text, rest);
  };

  #compose(text: string, attachments: readonly StagedAttachment[]): void {
    this.text = text;
    this.attachments = attachments;
    this.emit();
  }

  send<T>(
    metadata: Record<string, unknown> | undefined,
    call: (message: SentMessage, options: MessageOptions) => Promise<T>,
    done?: (result: T, entry: PendingInput) => void,
  ): void {
    const messageId = newMessageId();
    const text = this.text.trim();
    const attachments = [...this.attachments];
    const message = { messageId, text, ...(metadata && { metadata }), ...(attachments.length > 0 && { attachments }) };
    const entry: PendingInput = {
      messageId,
      text,
      attachments: attachments.map((a) => ({ name: a.name, mediaType: a.mediaType, size: sizeOf(a) })),
      metadata: metadata ?? null,
      state: "sending",
      error: null,
    };
    let controller: AbortController;
    const start = async (): Promise<void> => {
      const { signal } = (controller = new AbortController());
      let result: T;
      try {
        result = await call(message, { signal, retryForMs: sendForMs });
      } catch (e) {
        if (signal.aborted) return;
        this.#lastFailed = messageId;
        return this.#change(messageId, { state: "failed", error: asActionError(e) });
      }
      if (signal.aborted) return;
      if (this.#createsSession) this.#drop([messageId]);
      else this.#recordedAt.set(messageId, Date.now());
      done?.(result, entry);
    };
    this.#sends.set(messageId, { start, stop: () => controller.abort() });
    this.pending = [...this.pending, entry];
    this.#compose("", []);
    void start();
  }

  adopt(entry: PendingInput): void {
    if (this.#sent(entry.messageId)) return;
    this.#recordedAt.set(entry.messageId, Date.now());
    this.pending = [...this.pending, entry];
    this.emit();
  }

  confirm(arrived: (messageId: string, recordedAt: number) => boolean): void {
    const ids = this.pending.map((p) => p.messageId);
    const confirmed = ids.filter((id) => arrived(id, this.#recordedAt.get(id) ?? Infinity));
    if (confirmed.length > 0) this.#drop(confirmed);
  }

  readonly retry = (messageId: string): void => {
    if (this.#sent(messageId)?.state !== "failed") return;
    this.#change(messageId, { state: "sending", error: null });
    void this.#sends.get(messageId)?.start();
  };

  readonly discard = (messageId: string): void => {
    if (this.#sent(messageId)?.state === "failed") this.#drop([messageId]);
  };

  stop(): void {
    for (const send of this.#sends.values()) send.stop();
  }

  #sent(messageId: string): PendingInput | undefined {
    return this.pending.find((p) => p.messageId === messageId);
  }

  #change(messageId: string, to: Pick<PendingInput, "state" | "error">): void {
    this.pending = this.pending.map((p) => (p.messageId === messageId ? { ...p, ...to } : p));
    this.emit();
  }

  #drop(ids: readonly string[]): void {
    for (const id of ids) {
      this.#sends.get(id)?.stop();
      this.#sends.delete(id);
      this.#recordedAt.delete(id);
    }
    this.pending = this.pending.filter((p) => !ids.includes(p.messageId));
    if (this.#createsSession) this.#compose("", []);
    else this.emit();
  }

  question(id: string): QuestionDraft {
    return this.#questions.get(id) ?? emptyQuestion;
  }

  setQuestion(id: string, to: Partial<QuestionDraft>): void {
    this.#questions.set(id, { ...this.question(id), ...to });
    this.emit();
  }
}
