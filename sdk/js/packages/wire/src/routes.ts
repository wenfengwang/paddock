// SPDX-License-Identifier: Apache-2.0

import { newMessageId } from "./ids";
import type { Transport } from "./transport";

export const longTimeoutMs = 600_000;

export class Routes {
  protected readonly transport: Transport;
  protected readonly path: string;

  constructor(transport: Transport, path: string) {
    this.transport = transport;
    this.path = path;
  }

  protected at(...segments: string[]): string {
    return [this.path, ...segments].join("/");
  }
}

export function withId<T extends { messageId?: string }>(message: T): T & { messageId: string } {
  return { ...message, messageId: message.messageId ?? newMessageId() };
}
