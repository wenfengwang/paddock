// SPDX-License-Identifier: Apache-2.0

import { randomInt } from "node:crypto";
import { createSocket, type Socket } from "node:dgram";
import { once } from "node:events";
import { createServer, type Server } from "node:net";

export async function listen(server: Server, port = 0): Promise<number> {
  server.listen(port, "127.0.0.1");
  await once(server, "listening");
  const addr = server.address();
  if (!addr || typeof addr === "string") throw new Error("no TCP listener");
  return addr.port;
}

// Share the UDP lease convention of internal/platform/porttest for child processes.
export class PortLeases {
  readonly #leases: Socket[] = [];

  async reserve(): Promise<number> {
    const start = randomInt(10000);
    for (let i = 0; i < 10000; i++) {
      const port = 20000 + ((start + i) % 10000);
      const lease = createSocket("udp4");
      try {
        lease.bind(port, "127.0.0.1");
        await once(lease, "listening");
        const probe = createServer();
        await listen(probe, port);
        await new Promise<void>((resolve) => probe.close(() => resolve()));
        this.#leases.push(lease);
        return port;
      } catch (err) {
        lease.close();
        if ((err as NodeJS.ErrnoException).code !== "EADDRINUSE") throw err;
      }
    }
    throw new Error("no loopback ports available for a child process");
  }

  close(): void {
    for (const lease of this.#leases.splice(0)) lease.close();
  }
}
