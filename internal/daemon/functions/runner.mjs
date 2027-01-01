// SPDX-License-Identifier: AGPL-3.0-only

import { readSync, writeSync } from "node:fs";
import * as nodeModule from "node:module";
import { pathToFileURL } from "node:url";
import { inspect, types } from "node:util";

const TASK = 3;
const RESULT = 4;
const MAX_NAME = 500;
const MAX_TEXT = 1 << 16;
const MISSING = /\[object Object\]|(?<![\p{L}\p{N}])(?:undefined|null|NaN)+(?![\p{L}\p{N}])/u;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;

let over = false;

function read(size) {
  const bytes = Buffer.alloc(size);
  for (let at = 0; at < size; ) {
    const n = readSync(TASK, bytes, at, size - at, null);
    if (n === 0) process.kill(process.pid, "SIGKILL");
    at += n;
  }
  return bytes;
}

function write(value) {
  const bytes = Buffer.from(JSON.stringify(value));
  for (let at = 0; at < bytes.length; ) at += writeSync(RESULT, bytes, at);
}

function finish(result) {
  if (over) return;
  over = true;
  write(result);
  read(1);
}

function kind(value) {
  if (value === null || value === undefined || Number.isNaN(value)) return String(value);
  if (Array.isArray(value)) return "an array";
  return typeof value === "object" ? "an object" : `a ${typeof value}`;
}

function amount(bytes) {
  for (const [unit, size] of [["MiB", 1 << 20], ["KiB", 1 << 10]]) {
    if (bytes >= size && bytes % size === 0) return `${bytes / size} ${unit}`;
  }
  return `${bytes} bytes`;
}

function describe(value, depth = 0) {
  try {
    if (!(value instanceof Error) && !types.isNativeError(value)) {
      return { kind: kind(value), text: typeof value === "string" ? value : inspect(value, { breakLength: Infinity }) };
    }
    const text = String(value);
    const [before, ...after] = String(value.stack ?? "").split(text);
    const [head, frames] = after.length > 0 ? [before, after.join(text)] : ["", before];
    const out = { text: text.slice(0, MAX_TEXT), head: head.slice(0, MAX_TEXT), frames: frames.slice(0, MAX_TEXT) };
    if (depth < 3) {
      if (value.cause !== undefined) out.cause = describe(value.cause, depth + 1);
      if (Array.isArray(value.errors)) out.errors = value.errors.slice(0, 5).map((e) => describe(e, depth + 1));
    }
    return out;
  } catch {
    return { text: "an error that cannot be printed" };
  }
}

function locate(owner, name) {
  const original = owner[name];
  const { [name]: located } = {
    [name](...args) {
      const here = {};
      Error.captureStackTrace(here, located);
      return original.apply(this, args).catch((error) => {
        if (types.isNativeError(error) && !error.stack?.includes("file://")) {
          error.stack += here.stack.slice(here.stack.indexOf("\n"));
        }
        throw error;
      });
    },
  };
  Object.defineProperty(owner, name, { ...Object.getOwnPropertyDescriptor(owner, name), value: located });
}

function collectMessages({ source, messages, messageBytes }) {
  const out = { sent: [], failure: null };
  const refuse = (type, text) => {
    const error = new type(text);
    out.failure ??= error;
    throw error;
  };
  const session = (name) => {
    if (typeof name !== "string") {
      refuse(TypeError, `agent.session() takes the name of a session, a string, not ${kind(name)}`);
    }
    if (name === "") refuse(TypeError, "agent.session() got an empty name");
    const missing = MISSING.exec(name);
    if (missing) {
      refuse(Error, `the session name ${JSON.stringify(name)} contains ${missing[0]}: a value it is made from is missing`);
    }
    if (CONTROL.test(name) || !name.isWellFormed()) {
      refuse(Error, `the session name ${JSON.stringify(name)} contains a control character`);
    }
    if (Buffer.byteLength(name) > MAX_NAME) {
      refuse(RangeError, `the session name ${JSON.stringify(name.slice(0, 60))}… has more than ${MAX_NAME} bytes`);
    }
    return { send: (text, options = {}) => send(name, text, options) };
  };
  const send = (name, text, options) => {
    if (typeof text !== "string") {
      refuse(TypeError, `send() takes the text of a message, a string, not ${kind(text)}`);
    }
    if (text === "") refuse(TypeError, `the message to ${name} is empty`);
    if (options === null || typeof options !== "object") {
      refuse(TypeError, `send() takes { id } after the text, not ${kind(options)}`);
    }
    const other = Object.keys(options).find((key) => key !== "id");
    if (other !== undefined) refuse(TypeError, `send() takes { id } after the text, and knows no ${other}`);
    const id = Number.isFinite(options.id) ? String(options.id) : options.id;
    if (id !== undefined && typeof id !== "string") {
      refuse(TypeError, `the id of a message is a string, not ${kind(id)}`);
    }
    if (id === "") refuse(TypeError, `the id of the message to ${name} is empty`);
    const whole = `${source}\n${text}`;
    if (Buffer.byteLength(whole) > messageBytes) {
      const most = `a message has at most ${amount(messageBytes)}`;
      refuse(RangeError, `the message to ${name} is too long: ${most}. Write the rest to a file and name the file`);
    }
    if (out.sent.length === messages) refuse(RangeError, `a run sends at most ${messages} messages`);
    out.sent.push({ session: name, text: whole, id: id ?? "" });
    return Promise.resolve();
  };
  out.agent = { session };
  return out;
}

async function answer(value, limit) {
  if (value === undefined) return {};
  const response = value !== null && typeof value === "object" && typeof value.status === "number";
  if (!response || typeof value.headers?.[Symbol.iterator] !== "function") {
    return { problem: `returned ${kind(value)}. Return a Response, such as Response.json({ ok: true }), or nothing` };
  }
  if (value.status < 200 || value.status > 599) {
    return { problem: `returned a Response with the status ${value.status}. A status is from 200 to 599` };
  }
  if (value.bodyUsed) {
    return { problem: "returned a Response whose body it had already read. Return a new Response with that body" };
  }
  const decoded = value.url ? /^content-(encoding|length)$/i : /^$/;
  const headers = [...value.headers].map(([name, value]) => ({ name, value })).filter(({ name }) => !decoded.test(name));
  let size = headers.reduce((sum, { name, value }) => sum + name.length + value.length, 0);
  const chunks = [];
  for await (const chunk of value.body ?? []) {
    chunks.push(Buffer.from(chunk));
    size += chunk.length;
    if (size > limit) break;
  }
  if (size > limit) {
    return { problem: `returned a Response that is too long. A response has at most ${amount(limit)}` };
  }
  return { response: { status: value.status, headers, body: Buffer.concat(chunks).toString("base64") } };
}

function notJSON(value, path, above = []) {
  if (value === null || typeof value === "string" || typeof value === "boolean" || Number.isFinite(value)) return "";
  if (typeof value !== "object") return `${path} is ${kind(value)}`;
  if (above.includes(value)) return `${path} contains itself`;
  const proto = Object.getPrototypeOf(value);
  if (!Array.isArray(value) && proto !== null && Object.getPrototypeOf(proto) !== null) {
    return `${path} is a ${proto.constructor?.name || "class instance"}`;
  }
  for (const [key, inner] of Object.entries(value)) {
    if (inner === undefined && !Array.isArray(value)) continue;
    const why = notJSON(inner, `${path}.${key}`, [...above, value]);
    if (why) return why;
  }
  return "";
}

function examine(source) {
  const form = "Write export default async (req, agent) => { … }";
  if (typeof source === "function") {
    const isClass = /^class\b/.test(Function.prototype.toString.call(source));
    return isClass ? { problem: `has a class as its default export. ${form}` } : {};
  }
  if (source === null || typeof source !== "object") {
    return { problem: `has ${kind(source)} as its default export. ${form}` };
  }
  if (typeof source.fetch !== "function") {
    return { problem: `has an object without a fetch function as its default export. ${form}` };
  }
  for (const key of ["open", "close"]) {
    if (source[key] !== undefined && typeof source[key] !== "function") {
      return { problem: `exports a source whose ${key} is ${kind(source[key])}, not a function` };
    }
  }
  const { schedule } = source;
  if (schedule === undefined) return { connects: source.open !== undefined };
  if (schedule === null || typeof schedule !== "object") {
    return { problem: `exports a source whose schedule is ${kind(schedule)}, not { cron, timezone } or { at }` };
  }
  const { cron, timezone, at } = schedule;
  for (const [key, value] of Object.entries({ cron, timezone, at })) {
    if (value !== undefined && typeof value !== "string") {
      return { problem: `exports a source whose schedule.${key} is ${kind(value)}, not a string` };
    }
  }
  if (!cron && !at) return { problem: "exports a source whose schedule has neither cron nor at" };
  return { schedule: { cron, timezone, at }, connects: source.open !== undefined };
}

async function run(source, task) {
  let req;
  if (task.tick) {
    const headers = { "content-type": "application/json" };
    req = new Request(`schedule:${task.name}`, { method: "POST", headers, body: JSON.stringify(task.tick) });
  } else {
    const { method, url, headers = [], body = "" } = task.request;
    const init = { method, headers: new Headers() };
    for (const { name, value = "" } of headers) init.headers.append(name, value);
    if (method !== "GET" && method !== "HEAD") init.body = Buffer.from(body, "base64");
    req = new Request(url, init);
  }
  const out = collectMessages(task);
  const value =
    typeof source === "function"
      ? await source(req, out.agent)
      : await source.fetch(req, out.agent, { state: task.state });
  if (out.failure) throw out.failure;
  return { ...(await answer(value, task.responseBytes)), messages: out.sent };
}

async function perform(task) {
  const { default: source } = await import(pathToFileURL(task.code).href);
  const found = examine(source);
  if (task.op === "load" || found.problem) return found;
  if (task.op === "run") return run(source, task);
  if (typeof source[task.op] !== "function") return { absent: true };
  const state = await source[task.op]({ url: task.url, state: task.state });
  if (task.op === "close" || state === undefined) return {};
  const why = notJSON(state, "state");
  return why ? { problem: `returned a state from open that is not JSON: ${why}` } : { state };
}

process.on("uncaughtException", (error) => finish({ error: describe(error) }));
process.on("unhandledRejection", (reason) => finish({ error: describe(reason) }));
process.on("beforeExit", () => finish({ stuck: true }));
process.on("exit", (code) => finish({ exited: { text: `process.exit(${code})`, frames: new Error().stack } }));

for (const stream of [process.stdout, process.stderr]) stream._handle?.setBlocking?.(true);
Error.stackTraceLimit = 50;
// From Node 24 on, the stack of what these reject with does not say who called them.
locate(globalThis, "fetch");
for (const { prototype } of [Request, Response]) {
  for (const name of ["arrayBuffer", "blob", "bytes", "formData", "json", "text"]) {
    if (Object.hasOwn(prototype, name)) locate(prototype, name);
  }
}
new Response(new Request("http://localhost/").body);

const task = JSON.parse(read(read(4).readUInt32BE(0)));
write({ begun: true });

if (typeof nodeModule.setSourceMapsSupport !== "function") finish({ old: process.version });
nodeModule.setSourceMapsSupport(true, { nodeModules: false, generatedCode: false });

perform(task).then(finish, (error) => finish({ error: describe(error) }));
