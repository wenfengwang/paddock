// SPDX-License-Identifier: Apache-2.0

import { inputError } from "./errors";
import type { MessageOptions } from "./options";
import { longTimeoutMs, withId } from "./routes";
import type { SessionMessage } from "./sessions";
import { checkRequest, segment, type Call, type Transport } from "./transport";
import type { WrittenAttachment } from "./types";

/** One attachment given as bytes; a File gives its own name and type. */
export interface AttachmentInput {
  /** The file's name: UTF-8, 1 to 255 bytes, no "/" and no NUL, not "." or "..". */
  name: string;
  /** The bytes; a stream is not taken, since a retry replays the request. A Blob is read whole before sending. */
  data: Blob | Uint8Array;
  /** type/subtype, without its parameters; left out, the Blob's type, else application/octet-stream. */
  mediaType?: string;
}

/** A message's attachments: at most 10, each at most 20 MiB, 32 MiB together. */
export type Attachments = Array<File | AttachmentInput>;

function readWithFileReader(blob: Blob): Promise<ArrayBuffer> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(reader.result as ArrayBuffer);
    reader.onerror = () => reject(reader.error ?? new Error("FileReader failed"));
    reader.readAsArrayBuffer(blob);
  });
}

/** The bytes of an attachment. A Blob without arrayBuffer(), such as React Native's, is read with the platform's FileReader. */
async function bytesOf(name: string, data: Blob | Uint8Array | ArrayBuffer): Promise<BodyInit> {
  if (ArrayBuffer.isView(data) || data instanceof ArrayBuffer) return data as BodyInit;
  const what = `attachment ${JSON.stringify(name)}`;
  if (typeof data?.size !== "number") throw inputError("attachments", `${what} is neither a Uint8Array nor a Blob`);
  try {
    const bytes = await (data.arrayBuffer ? data.arrayBuffer() : readWithFileReader(data));
    if (bytes.byteLength !== data.size) throw new Error(`${bytes.byteLength} of its ${data.size} bytes came`);
    return bytes;
  } catch (cause) {
    const why = cause instanceof Error ? cause.message : String(cause);
    throw Object.assign(inputError("attachments", `${what} cannot be read: ${why}`), { cause });
  }
}

/**
 * Sends a message by its route, the messages of a session or the sessions of an agent. Its files go first, each with a
 * request of its own under the message's id, and the message names what their writes answered.
 */
export async function postMessage<T>(
  transport: Transport,
  path: string,
  req: { message: SessionMessage },
  o: MessageOptions = {},
): Promise<T> {
  const { attachments = [], ...message } = withId(req.message);
  if (attachments.length > 10) throw inputError("attachments", "a message has at most 10 attachments");
  const messages = path.replace(/[^/]+$/, "messages");
  return await transport.together(`POST ${path}`, o, async (options) => {
    const files: Call[] = [];
    for (const a of attachments) {
      const data = "data" in a ? a.data : a;
      files.push({
        method: "PUT",
        path: `${messages}/${segment("messageId", message.messageId)}/attachments/${segment("attachments", a.name)}`,
        body: await bytesOf(a.name, data),
        contentType: ("data" in a && a.mediaType) || (data as Blob).type || "application/octet-stream",
        timeoutMs: longTimeoutMs,
        retry: "message",
        options,
      });
      checkRequest(options);
    }
    const written = await Promise.all(files.map((file) => transport.request<WrittenAttachment>(file)));
    const named = { ...message, ...(written.length > 0 && { attachments: written }) };
    return await transport.request<T>({
      method: "POST",
      path,
      json: { ...req, message: named },
      retry: "message",
      options,
    });
  });
}
