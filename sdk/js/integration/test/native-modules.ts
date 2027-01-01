// SPDX-License-Identifier: Apache-2.0

import { randomUUID } from "node:crypto";
import { request, type ClientRequest, type IncomingMessage } from "node:http";

type Listener = (...args: unknown[]) => void;
type Headers = [string, string][];

class SharedObject {
  #listeners = new Map<string, Set<Listener>>();

  addListener(event: string, listener: Listener): { remove(): void } {
    let set = this.#listeners.get(event);
    if (!set) this.#listeners.set(event, (set = new Set()));
    set.add(listener);
    return { remove: () => this.removeListener(event, listener) };
  }

  removeListener(event: string, listener: Listener): void {
    this.#listeners.get(event)?.delete(listener);
  }

  removeAllListeners(event: string): void {
    this.#listeners.delete(event);
  }

  emit(event: string, ...args: unknown[]): void {
    for (const listener of [...(this.#listeners.get(event) ?? [])]) listener.apply(this, args);
  }
}

function concat(chunks: Uint8Array[]): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(chunks.reduce((n, c) => n + c.byteLength, 0));
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.byteLength;
  }
  return out;
}

class NativeResponse extends SharedObject {
  #message: IncomingMessage | null = null;
  #url = "";
  #chunks: Uint8Array[] = [];
  #streaming = false;
  #completed = false;
  #failure: string | null = null;
  #settled: Promise<void>;
  #settle!: () => void;
  #used = false;

  constructor() {
    super();
    this.#settled = new Promise((resolve) => (this.#settle = resolve));
  }

  received(url: string, message: IncomingMessage): void {
    this.#url = url;
    this.#message = message;
    message.on("data", (chunk: Buffer) => {
      const data = new Uint8Array(chunk);
      if (this.#streaming) this.emit("didReceiveResponseData", data);
      else this.#chunks.push(data);
    });
    message.on("end", () => {
      this.#completed = true;
      this.#settle();
      if (this.#streaming) this.emit("didComplete");
    });
    message.on("error", (e) => this.failed(e.message));
  }

  failed(error: string): void {
    if (this.#completed || this.#failure !== null) return;
    this.#failure = error;
    this.#settle();
    if (this.#streaming) this.emit("didFailWithError", error);
  }

  get bodyUsed(): boolean {
    return this.#used;
  }

  get _rawHeaders(): Headers {
    const raw = this.#message?.rawHeaders ?? [];
    const out: Headers = [];
    for (let i = 0; i < raw.length; i += 2) out.push([raw[i]!, raw[i + 1]!]);
    return out;
  }

  get status(): number {
    return this.#message?.statusCode ?? 0;
  }

  get statusText(): string {
    return this.#message?.statusMessage ?? "";
  }

  get url(): string {
    return this.#url;
  }

  get redirected(): boolean {
    return false;
  }

  async startStreaming(): Promise<Uint8Array<ArrayBuffer> | null> {
    this.#used = true;
    if (this.#completed) return concat(this.#chunks.splice(0));
    this.#streaming = true;
    for (const data of this.#chunks.splice(0)) this.emit("didReceiveResponseData", data);
    if (this.#failure !== null) this.emit("didFailWithError", this.#failure);
    return null;
  }

  cancelStreaming(): void {
    this.#message?.destroy();
  }

  async #read(): Promise<Uint8Array<ArrayBuffer>> {
    this.#used = true;
    await this.#settled;
    if (this.#failure !== null) throw new Error(this.#failure);
    return concat(this.#chunks.splice(0));
  }

  async arrayBuffer(): Promise<ArrayBuffer> {
    return (await this.#read()).buffer;
  }

  async text(): Promise<string> {
    return new TextDecoder().decode(await this.#read());
  }
}

class NativeRequest extends SharedObject {
  readonly #response: NativeResponse;
  #request: ClientRequest | null = null;
  readonly bodies: Uint8Array[];

  constructor(response: NativeResponse, bodies: Uint8Array[]) {
    super();
    this.#response = response;
    this.bodies = bodies;
  }

  start(url: string, init: { headers?: Headers; method?: string }, body: Uint8Array | null): Promise<void> {
    if (body !== null) this.bodies.push(body);
    return new Promise((resolve, reject) => {
      const req = request(url, { method: init.method ?? "GET", headers: Object.fromEntries(init.headers ?? []) });
      this.#request = req;
      req.on("response", (message) => {
        this.#response.received(url, message);
        resolve();
      });
      req.on("error", (e) => {
        this.#response.failed(e.message);
        reject(e);
      });
      req.end(body === null ? undefined : Buffer.from(body.buffer, body.byteOffset, body.byteLength));
    });
  }

  cancel(): void {
    this.#request?.destroy();
    this.#response.failed("canceled");
  }
}

interface BlobData {
  blobId: string;
  offset?: number;
  size?: number;
  type?: string;
}

type BlobPart = { type: "blob"; data: BlobData } | { type: "string"; data: string };

class BlobStore {
  #blobs = new Map<string, Uint8Array>();

  put(bytes: Uint8Array): string {
    const blobId = randomUUID();
    this.#blobs.set(blobId, new Uint8Array(bytes));
    return blobId;
  }

  read(data: BlobData): Uint8Array {
    const bytes = this.#blobs.get(data.blobId);
    if (!bytes) throw new Error(`no blob ${data.blobId}`);
    const offset = data.offset ?? 0;
    return bytes.subarray(offset, offset + (data.size ?? bytes.byteLength - offset));
  }

  createFromParts(parts: BlobPart[], blobId: string): void {
    const chunks = parts.map((p) => (p.type === "blob" ? this.read(p.data) : new TextEncoder().encode(p.data)));
    this.#blobs.set(blobId, concat(chunks));
  }

  release(blobId: string): void {
    this.#blobs.delete(blobId);
  }
}

interface DeviceEventEmitter {
  emit(event: string, payload: unknown): void;
}

class WebSocketModule {
  #sockets = new Map<number, WebSocket>();
  #emitter: DeviceEventEmitter | null = null;

  connect(url: string, protocols: string[] | null, _options: unknown, id: number): void {
    const ws = new WebSocket(url, protocols ?? []);
    ws.binaryType = "arraybuffer";
    this.#sockets.set(id, ws);
    ws.onopen = () => this.#emit("websocketOpen", { id, protocol: ws.protocol });
    ws.onmessage = (ev) =>
      this.#emit(
        "websocketMessage",
        typeof ev.data === "string"
          ? { id, type: "text", data: ev.data }
          : { id, type: "binary", data: Buffer.from(ev.data as ArrayBuffer).toString("base64") },
      );
    ws.onclose = (ev) => {
      this.#sockets.delete(id);
      this.#emit("websocketClosed", { id, code: ev.code, reason: ev.reason });
    };
    ws.onerror = () => this.#emit("websocketFailed", { id, message: "connection failed" });
  }

  send(data: string, id: number): void {
    this.#sockets.get(id)?.send(data);
  }

  sendBinary(base64: string, id: number): void {
    this.#sockets.get(id)?.send(Buffer.from(base64, "base64"));
  }

  ping(): void {}

  close(code: number, reason: string, id: number): void {
    this.#sockets.get(id)?.close(code, reason);
  }

  addListener(): void {}

  removeListeners(): void {}

  attach(emitter: DeviceEventEmitter): void {
    this.#emitter = emitter;
  }

  #emit(event: string, payload: unknown): void {
    this.#emitter?.emit(event, payload);
  }
}

export interface NativeModules {
  modules: Record<string, unknown>;
  expo: Record<string, unknown>;
  /** The request bodies expo/fetch's native side was given, in order. */
  bodies: Uint8Array[];
  /** Hands the runtime's RCTDeviceEventEmitter to the native side, which emits WebSocket events through it. */
  connect(emitter: DeviceEventEmitter): void;
}

export function nativeModules(): NativeModules {
  const bodies: Uint8Array[] = [];
  const store = new BlobStore();
  const BlobModule = {
    getConstants: () => ({ BLOB_URI_SCHEME: "content", BLOB_URI_HOST: null }),
    addNetworkingHandler() {},
    addWebSocketHandler() {},
    removeWebSocketHandler() {},
    sendOverSocket() {},
    createFromParts: (parts: BlobPart[], blobId: string) => store.createFromParts(parts, blobId),
    release: (blobId: string) => store.release(blobId),
  };
  const FileReaderModule = {
    readAsDataURL: async (data: BlobData) =>
      `data:${data.type || "application/octet-stream"};base64,${Buffer.from(store.read(data)).toString("base64")}`,
    readAsText: async (data: BlobData) => new TextDecoder().decode(store.read(data)),
  };
  const ExpoFetchModule = {
    NativeRequest: class extends NativeRequest {
      constructor(response: NativeResponse) {
        super(response, bodies);
      }
    },
    NativeResponse,
    unstable_createBlobData: async (bytes: Uint8Array) => store.put(bytes),
  };
  const WebSocket = new WebSocketModule();
  const PlatformConstants = {
    getConstants: () => ({
      forceTouchAvailable: false,
      interfaceIdiom: "phone",
      isTesting: true,
      osVersion: "26.0",
      reactNativeVersion: { major: 0, minor: 88, patch: 1, prerelease: null },
      systemName: "iOS",
    }),
  };
  return {
    modules: { BlobModule, FileReaderModule, WebSocketModule: WebSocket, PlatformConstants },
    expo: { ExpoFetchModule },
    bodies,
    connect: (emitter) => WebSocket.attach(emitter),
  };
}
