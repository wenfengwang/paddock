// SPDX-License-Identifier: Apache-2.0

/**
 * What the functions under `inbox` of an agent's directory are written with (design/spec/351 section 5): their types,
 * and `schedule`, which runs a function at its times.
 */

/** The agent a function belongs to. */
export interface Agent {
  /**
   * A session of the agent: by its name, which makes a new session when the agent has none of that name, or by its id,
   * which begins with `ses_`.
   */
  session(nameOrId: string): {
    /**
     * Notes a message for the session. The messages of a run go out together when the function has returned, and none
     * of them when it throws. An entry delivers one `id` to one session once, however often it is sent.
     */
    send(text: string, options?: { id?: string }): Promise<void>;
  };
}

/**
 * A function that runs for every request to the address of its entry. Without a `Response` from it, the sender gets a
 * 200 with an empty body.
 */
// eslint-disable-next-line @typescript-eslint/no-invalid-void-type
export type Handler = (req: Request, agent: Agent) => Promise<Response | void> | Response | void;

/** One run of a schedule. */
export interface Tick {
  /** The planned time, in ISO 8601. */
  scheduledAt: string;
  /** The time the run began, in ISO 8601. */
  startedAt: string;
}

/**
 * Code that takes care of one platform: registering the webhook, checking signatures, leaving out repeats. An entry's
 * module has one as its default export, in place of a function. `State` is what `open` returned, as JSON.
 */
export interface Source<State = unknown> {
  /** With it, the entry runs at these times and has no address. The body `fetch` gets is the `Tick`. */
  schedule?: { cron: string; timezone: string } | { at: string };
  /**
   * Runs after the entry was added or changed: register `url` with the platform. With a `state`, which is what `open`
   * returned before, it is registered already: change that registration.
   */
  open?(ctx: { url: string; state?: State }): Promise<State>;
  /** Runs after the entry was taken out: unregister. */
  close?(ctx: { state: State }): Promise<void>;
  /** Runs once per event: check it, then call the user's function. */
  // eslint-disable-next-line @typescript-eslint/no-invalid-void-type
  fetch(req: Request, agent: Agent, ctx: { state: State }): Promise<Response | void>;
}

/**
 * Runs a function at its times: `cron`, five fields, in the time zone `timezone`, an IANA name; or once, `at` a moment
 * in ISO 8601 with its offset.
 *
 * @example
 * export default schedule({ cron: "0 17 * * 5", timezone: "Europe/Berlin" }, async (tick, agent) => {
 *   await agent.session("weekly").send("Summarize what was deployed this week.");
 * });
 */
export function schedule(
  when: { cron: string; timezone: string } | { at: string },
  handler: (tick: Tick, agent: Agent) => Promise<void> | void,
): Source {
  const problem = check(when, handler);
  if (problem) throw new Error(problem);
  return { schedule: when, fetch: async (req, agent) => handler(await req.json(), agent) };
}

const FORM = "schedule() takes { cron, timezone } or { at }";
const MOMENT = /^\d{4}-\d\d-\d\dT\d\d:\d\d(:\d\d(\.\d+)?)?(Z|[+-]\d\d:\d\d)$/;

function check(when: unknown, handler: unknown): string | undefined {
  const { cron, timezone, at } = { ...(when as { cron?: unknown; timezone?: unknown; at?: unknown }) };
  if ((cron === undefined && at === undefined) || typeof handler !== "function") {
    return `${FORM}, and then the function to run`;
  }
  if (cron !== undefined && at !== undefined) return `${FORM}, not both`;
  if (at !== undefined) {
    if (typeof at === "string" && MOMENT.test(at)) return undefined;
    return `at must be a moment in ISO 8601 with its offset, such as "2027-01-05T09:00:00-05:00", not ${shown(at)}`;
  }
  if (typeof cron !== "string" || cron.trim().split(/\s+/).length !== 5) {
    return `cron must have five fields, minute, hour, day of month, month and day of week, not ${shown(cron)}`;
  }
  if (typeof timezone !== "string" || timezone === "") {
    return 'a cron needs a timezone, an IANA name such as "Europe/Berlin"';
  }
  return undefined;
}

function shown(value: unknown): string {
  return typeof value === "string" ? JSON.stringify(value) : String(value);
}
