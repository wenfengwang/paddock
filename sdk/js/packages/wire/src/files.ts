// SPDX-License-Identifier: Apache-2.0

import { inputError } from "./errors";
import { list, type List, type ListParams } from "./list";
import type { RequestOptions, WriteOptions } from "./options";
import { Routes, longTimeoutMs } from "./routes";
import { Subscription } from "./subscription";
import { encode, type BodyBytes, type BodyStream, type Transport } from "./transport";
import type { FileEntry, WatchChange } from "./types";

/** A byte range of a file: from start to end, both included, or the last suffix bytes. */
export type FileRange = { start: number; end?: number } | { suffix: number };

/** A file read: its bytes, and for a ranged read the range served. */
export interface FileContent {
  data: Uint8Array;
  /** The whole file's size. */
  size: number;
  /** The bytes served, both ends included; null for a whole read. */
  range: { start: number; end: number } | null;
}

/** What a directory listing reads. */
export interface ListFilesParams extends ListParams {
  /** The directory: relative to the workspace, or absolute. Default the workspace. */
  path?: string;
  /** Every entry under the directory, not only its children. */
  recursive?: boolean;
}

/** The bytes of a file write. The SDK sends a ReadableStream as it is read; a fetch that reads a body whole before sending, such as expo/fetch, holds it whole. */
export type FileData = Uint8Array | Blob | string | ReadableStream<Uint8Array>;

/** One frame of a file watch. */
export type FileWatchEvent =
  { kind: "resync" } | { kind: "change"; path: string; change: WatchChange["change"]; to: string | null };

/** A file watch; it reconnects by itself, and each connection starts with resync. */
export interface FileWatch extends AsyncIterable<FileWatchEvent> {
  close(): void;
}

/**
 * A path as a route takes it. A ".." in it is resolved before a server sees it, so it is refused here. A route has no
 * segment that is empty, so those of the path are taken out.
 */
export function filePath(path: string): string {
  const segments = path.split("/").map((s) => encode("path", s));
  if (segments.includes("..")) throw inputError("path", "path must not contain ..");
  return segments.join("/").replace(/\/+/g, "/").replace(/^\//, "%2F");
}

function rangeHeader(range: FileRange): string {
  if ("suffix" in range) return `bytes=-${range.suffix}`;
  return range.end === undefined ? `bytes=${range.start}-` : `bytes=${range.start}-${range.end}`;
}

async function open<T extends BodyBytes | BodyStream>(
  transport: Transport,
  path: string,
  range: FileRange | undefined,
  read: "bytes" | "stream",
  o?: RequestOptions,
): Promise<T> {
  return await transport.request<T>({
    method: "GET",
    path,
    headers: range ? { Range: rangeHeader(range) } : undefined,
    read,
    options: o,
  });
}

export async function readContent(
  transport: Transport,
  path: string,
  range: FileRange | undefined,
  o?: RequestOptions,
): Promise<FileContent> {
  const res = await open<BodyBytes>(transport, path, range, "bytes", o);
  return res.range
    ? { data: res.data, size: res.range.size, range: { start: res.range.start, end: res.range.end } }
    : { data: res.data, size: res.data.byteLength, range: null };
}

/** The files of an agent's sandbox: relative paths are under /home/user/workspace, absolute ones anywhere. */
export class Files<A extends object = object> extends Routes {
  /** Lists a directory. */
  list(p: ListFilesParams = {}, o?: RequestOptions): List<FileEntry> {
    return list<FileEntry>(this.transport, this.at("files"), { ...p }, o);
  }

  /**
   * Reads a file, or one byte range of it; a range outside the file is PaddockError 416 range_not_satisfiable. Bytes
   * that disagree with the response's Content-Range or Content-Length are a PaddockConnectionError.
   */
  async read(path: string, p: { range?: FileRange } = {}, o?: RequestOptions): Promise<FileContent> {
    return await readContent(this.transport, this.at("files", filePath(path)), p.range, o);
  }

  /**
   * Reads a file, or one byte range of it, as the fetch's own body stream, never holding it whole; the signal in the
   * options cancels it while it is read.
   */
  async readStream(
    path: string,
    p: { range?: FileRange } = {},
    o?: RequestOptions,
  ): Promise<ReadableStream<Uint8Array>> {
    const res = await open<BodyStream>(this.transport, this.at("files", filePath(path)), p.range, "stream", o);
    return res.body;
  }

  /**
   * Replaces a file, creating its directories. A stream is sent as it is read and, being read once, never retried. Each
   * attempt has 10 minutes unless timeoutMs says otherwise.
   */
  async write(path: string, data: FileData, o?: WriteOptions & A): Promise<FileEntry> {
    return await this.transport.request<FileEntry>({
      method: "PUT",
      path: this.at("files", filePath(path)),
      body: data as BodyInit,
      contentType: "application/octet-stream",
      timeoutMs: longTimeoutMs,
      options: o,
    });
  }

  /** Deletes a file, or a directory with recursive. A retry's 404 after an unanswered attempt counts as done. */
  async delete(path: string, p: { recursive?: boolean } = {}, o?: WriteOptions & A): Promise<void> {
    await this.transport.request({
      method: "DELETE",
      path: this.at("files", filePath(path)),
      query: { recursive: p.recursive },
      read: "none",
      retry: "delete",
      options: o,
    });
  }

  /** Watches the files under a path, the workspace by default. It neither wakes the sandbox nor holds it awake. */
  watch(p: { path?: string } = {}, o?: { signal?: AbortSignal }): FileWatch {
    return new Subscription<FileWatchEvent>(this.transport, {
      path: this.at("file-watch"),
      query: { path: p.path },
      signal: o?.signal,
      decode: (frame) => {
        if (frame.event === "resync") return { kind: "resync" };
        if (frame.event !== "change") return undefined;
        const c = JSON.parse(frame.data) as WatchChange;
        return { kind: "change", path: c.path, change: c.change, to: c.to };
      },
    });
  }
}
