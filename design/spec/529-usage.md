# paddock usage (529)

## Contents

1. Purpose and scope
2. What is measured
3. Where the facts come from
4. Storage: raw records and sums
5. Cost
6. The API
7. Permissions
8. How each consumer uses it
9. What is not covered

This document covers only what paddock, the framework, measures and serves. What a deployment builds on top of these numbers is its own business and is not part of paddock.

---

## 1. Purpose and scope

### 1.1 Who needs usage data

An agent spends two things while it works: model tokens and sandbox time. Four kinds of reader want to know how much:

- **The deployment's own systems.** A hosted deployment's console, for example, shows how much each project, agent and model used over a period, day by day. What a deployment does with the numbers is up to the deployment.
- **Apps built on paddock.** A coding app has a usage page: the tokens of the last 24 hours to 90 days, charted by provider and model, with the cache hit rate. Inside one session the person also wants to see at any moment what this session has used so far, as Claude Code's `/usage` command shows it.
- **The CLI**, for a developer who wants the same numbers in a terminal.
- **The agent itself**, which finds the tokens it used today and this month among the files that tell it how things stand (351 §7).

So paddock answers questions at three levels:

| Level       | The question it answers                                                                                 | Typical reader                                             |
| ----------- | ------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------- |
| **Session** | How much has this session used so far, and on which models                                              | An app's session details, a panel like `/usage`            |
| **Agent**   | How many model tokens and how much sandbox time did this agent use over a period                        | An app's agent page, a console's agent details             |
| **Project** | How much did this project use over a period, cut by hour or by day, and split by agent, model and so on | A deployment's console, an app's usage page                |

### 1.2 Two resources, both from providers

An agent consumes two resources:

- **Model tokens**: each time a harness calls a model.
- **Sandbox time**: for as long as the agent's sandbox runs.

Both come from **providers**: a model comes from a model provider, a sandbox from a sandbox provider instance. A provider is configured in one of two places:

- **The deployment.** The deployment's file lists model providers, with the model vendor keys it holds, and sandbox provider instances, which serve every project, each under its name (675 §5).
- **The project.** A project adds model providers with its own API keys, each with its name as its id (264 §3.2), and sandbox provider instances with its own credentials, such as its own E2B key or its own SSH machine, each with its `sbp_` id (395 §3.5).

Where a provider is configured decides only where its keys come from. Usage treats every provider alike: a record, an answer of the API and a group key carry the provider's name or id and its **scope**, `deployment` or `project`, and nothing else about it. A deployment provider and a project provider may share a name; the scope tells them apart.

### 1.3 The boundary

paddock is a framework, and it is deployed in very different shapes: one person on their own computer, a team on its own infrastructure, a hosted service for many tenants. paddock knows projects, and nothing of tenants or of what a deployment does with usage (371 §1.1).

- **paddock** measures usage, stores it per project and serves it through the API.
- **The deployment** builds its own pages and policies on those numbers, outside paddock.
- **An app** reads the numbers through the SDK and shows them.

---

## 2. What is measured

### 2.1 Model calls

Each model request a harness sends is one record:

| Field                         | Meaning                                                                                                                                            |
| ----------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `id`                          | The call's id, which the model endpoint gives it when the request arrives                                                                          |
| `at`                          | When the request ended                                                                                                                             |
| `project`, `agent`, `session` | Who sent it                                                                                                                                        |
| `provider`                    | The model provider's name (section 1.2)                                                                                                            |
| `scope`                       | `deployment` for a provider of the deployment's file, `project` for one of the project's                                                           |
| `model`                       | The model id the harness asked for, as the provider names it: the provider's raw model id, never rewritten, and never the version name a vendor answers with |
| `mode`                        | The vendor's service mode the request asked for, such as `fast`; none for the standard mode, and none for a translated call, which has no fast mode (811 §4.3) |
| `servedSpeed`                 | The native vendor's reported speed, `standard` or `fast`; absent for translated calls or without confirmation |
| `reportKind`                  | `final` for a final usage report, `partial` for only a running report, `missing` for no usable report |
| `usage`                       | The token counts the vendor reported in its response, as the existing `Usage` type: `inputTokens`, `outputTokens`, `cacheReadTokens`, `cacheWriteTokens` (264 §4.1); for a call the model endpoint translated to another vendor's API, the vendor's counts converted as 811 §8 says |
| `durationMs`                  | How long the request took, from when it was sent until it ended                                                                                    |
| `ok`                          | Whether the vendor answered normally                                                                                                               |

Only the model endpoint sees the vendor's reports, which the harness cannot supply and the public aggregates cannot reconstruct. A call's outcome, usage report and speed are independent. A failure may have final or partial counts. An explicit zero is a report; an initialized counter, an estimate or a synthesized response is not. The endpoint uses the last cumulative counts it receives, never the sum of successive reports. A generation with no report counts as a request with no known tokens. Token-count operations and requests rejected before generation do not count.

Native Responses confirm `fast` with `service_tier: priority` or `fast`, and `standard` with `default`, on the answer or the stream's terminal report, not `response.created`. Native Messages use the last explicit `usage.speed`, not the capacity tier. Absent, ambiguous and `auto` values do not confirm a speed. The harness setting and requested mode never fill in a missing result. Of a stream, the endpoint keeps the latest usage in a complete event. If cancellation prevents a final report, those counts are partial. Without a report the counts are missing.

### 2.2 Sandbox runs

Each stretch during which a sandbox runs without a break is one record:

| Field                  | Meaning                                                          |
| ---------------------- | ---------------------------------------------------------------- |
| `startedAt`, `endedAt` | The start and the end of the stretch (section 3.2 cuts it)       |
| `project`, `agent`     | Whose sandbox it is                                              |
| `provider`             | The sandbox provider instance: a project instance's `sbp_` id, or a deployment instance's name |
| `scope`                | `deployment` or `project`, as for a model call                   |
| `vcpus`, `memoryGiB`   | The sandbox's size during the stretch, as its provider reports it; none for a provider that reports no size, such as SSH |

Three quantities follow from it: **seconds**, **vCPU-seconds** and **GiB-seconds**, the size times the time. Sandbox vendors such as E2B measure their own usage the same way.

An agent has one sandbox, which all its sessions share, so sandbox time counts toward the agent and the project and is never split across sessions.

On an SSH machine the record is the time the agent was awake on the machine, not what the machine itself costs.

---

## 3. Where the facts come from

### 3.1 Model calls: the model endpoint writes the database

Every model request of an agent goes through the model endpoint that paddock runs (263 §6.2, 675 §6), at `models.public_url`. It forwards the requests for the deployment's model providers with the deployment's vendor keys and those for a project's model providers with the project's keys. A hosted deployment runs it as `paddock models serve`; `paddock server` mounts it at `/models` in its own process.

**The model endpoint records usage; the harness's figures are not used.** The endpoint is the one place that sees every request, and the one place outside the user's control. A harness runs in the user's sandbox, where the user has a terminal and could change any number it reports; and some harnesses report no cost at all.

The endpoint knows the request's project and agent from the agent's signed model credential (265 §5.2). The daemon adds the session: every harness's model request carries the header `Paddock-Session` with the session's id (263 §6.2). The trial of a new version (351 §9) sends the id of the session whose settings it has. The endpoint records the id as the header gives it and does not check it: a user who forges the header can only move usage between the sessions of the same agent, since a session's usage counts only the calls of its own agent (section 6.7), and the agent's and the project's totals stay right. A request without the header is recorded with no session: it counts toward the agent and the project only.

**The endpoint writes straight to paddock's database.** The model endpoint already holds a connection to it (`database.url`, 675 §3.3): that is how it reads the project's model providers and their keys. So recording usage needs no new connection. When the call's result is known and the endpoint has finished or abandoned writing the response, the endpoint writes, in one transaction, the raw record and its addition to its minute (section 4); a retried write of the same call counts once, by its `id`. This is the last step of the request, after the answer's last byte, so a server that finishes its requests before it stops has recorded their usage too. When the database cannot be written for a moment, the endpoint retries the write a few times, within 30 seconds: the harness has the whole answer by then, only the end of its connection waits. In `paddock server` the endpoint runs in the same process as the api and writes the same way.

Both write the same tables. The tables' schema belongs to the api's migrations, as that of the model provider tables the model endpoint reads does; 263 §2.1 states this as the one exception to its rule that no service touches another's tables.

The `TurnStats` a harness reports at the end of a turn (tokens, cost, the context left) stays on each turn of the session view (264 §4.1) as the harness's own account of that turn. It is not usage and is never added to it.

### 3.2 Sandbox runs: the runtime hands them over as they go

paddock's runtime starts, wakes, pauses and recreates sandboxes, and records each of these as a lifecycle event (263 §6). It writes a sandbox run record at these moments:

- when the sandbox goes to sleep, is stopped or is found lost, it ends the current run;
- while the sandbox keeps running, it ends the current run with each keepalive, about every ten minutes (263 §6.1), and starts a new one at that moment.

So for a sandbox that runs ten hours in a row, its usage is stored as it goes, not when it stops.

The runtime does not write the api's tables itself (263 §2.1): it hands each ended run to the api (`RecordSandboxRun`, 263 §2.3), which writes the raw record and adds its time to the minutes it touches in one transaction. A run the api could not take is kept by the runtime and handed again; one handed twice counts once, by its agent and `startedAt`.

---

## 4. Storage: raw records and sums

Usage is stored in two tables:

| Table               | What it holds                                                                                                                                                                                                                                                                                                                                                     | Kept for |
| ------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------- |
| `api_usage_records` | The raw records of sections 2.1 and 2.2, one row per model call and per sandbox run: its id, its time, its project and the record as a document                                                                                                                                                                                                                   | 72 hours |
| `api_usage`         | The sums, one row per minute and per project, agent, session, provider and its scope, model, requested mode, served speed, report kind and outcome: the summed tokens (`Usage`), the count of requests, the count of errors, the summed request time, and the summed seconds, vCPU-seconds and GiB-seconds. Sandbox time has a row of its own, without session, model, mode, speed, report kind and outcome | For good |

Minutes, hours and days are UTC.

**Why the minute.** A reader may cut time inside an hour. A deployment's billing period can begin at any minute, and then each part of that hour is read by itself: the usage from 14:00 to 14:37 and that from 14:37 to 15:00 add up to the hour's, and nothing is in both.

**Writing.** Each raw record has an id: a model call its `id`, a sandbox run its agent and `startedAt`, to the millisecond. Inserting a record whose id is already stored adds nothing. A model call is added to the minute of its `at`; a sandbox run is cut at every full minute, and each piece is added to its minute. Both happen in the same transaction as the insert, and only when the insert added a row, so a write retried after a commit whose answer was lost counts once. Records and sums always agree, and no separate job makes the sums.

**Retention.** A periodic job of the api deletes the raw records older than the retention period, 72 hours, a constant of paddock's (675 §9). The sums are not touched.

**What each is for.**

- **Raw records** answer for a single call or a single run of the last 72 hours: to look into a problem, or to check one minute's numbers. They are in the database only; no route serves them.
- **Sums** answer every usage route, at all three levels and for any period.

**Late records.** A record whose write succeeded on a retry may land after its minute has passed; it is added to that minute all the same. A sandbox run is written when it ends, so its minutes are added about ten minutes after they pass (section 3.2). A record that arrives more than the retention period after its own time is not written, because its raw duplicate may already be gone and its id can no longer be checked. So a minute's sums may still change for a while after the minute ends. A reader that needs final numbers reads only periods that ended more than an hour ago.

**Deletion.** When a project is deleted, its raw records and its sums are deleted with it (264 §3.9). Deleting an agent or a session deletes none of its usage: it stays in the project's numbers.

---

## 5. Cost

Usage is counted in tokens and sandbox time, not money. paddock holds no prices and computes no cost; the model catalog, filled from models.dev, carries none: what a token costs depends on who pays the vendor and on what terms, which is the deployment's business (section 1.3). A deployment or an app chooses its own policy. The public usage totals are not a settlement input for policies that depend on the served speed, report kind or outcome. Such a deployment must use the separated facts of section 7 and verify its consumers before enabling the writers.

The `costUsd` a harness reports on a turn's `TurnStats` (264 §4.1) is the harness's own figure for that turn and is not part of usage.

---

## 6. The API

Each level has one route. All three take the same parameters and answer with one list of rows, over a different scope. The names follow 264's conventions: token counts reuse the existing `Usage` type, a duration is `durationMs`, and a list field is a plural noun.

### 6.1 Rows

```ts
interface UsageRows {
  rows: UsageRow[];
}
interface UsageRow {
  start: string | null; // the start of the row's bucket; null without `bucket`
  agent: string | null; // a field `group` does not name is null
  session: string | null; // also null for calls recorded with no session, and for sandbox time
  scope: "deployment" | "project" | null; // set exactly when provider is
  provider: string | null; // the model provider's name; for sandbox time the sandbox provider instance: a project instance's sbp_ id or a deployment instance's name
  model: string | null; // also null for sandbox time
  mode: string | null; // the service mode the calls asked for, such as "fast"; also null for calls in the standard mode, and for sandbox time
  usage: Usage; // the model calls' summed inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens
  requests: number;
  errors: number; // requests the vendor did not answer normally
  durationMs: number; // the requests' summed time
  seconds: number; // the sandbox time
  vcpuSeconds: number;
  gibSeconds: number;
}
```

Without `bucket` and `group` the answer is one row, the total, also when nothing was used. `bucket` cuts the period and `group` splits it: then there is one row per bucket and per combination of the fields `group` names, and none for a bucket or a combination without usage. Every number is a sum, so rows add up: a reader that shows the models and their total asks for the models only.

Model calls and sandbox time that no named field tells apart are in one row. Sandbox time has an agent and a provider and none of the other fields, so by `model` it is in the row whose `model` is null, by itself, and by `mode` in the row of the standard mode.

The rows are ordered by `start`, then by the fields in the order above.

### 6.2 A session's usage

`GET /sessions/{sessionId}/usage?from=&to=&bucket=&group=` returns what the session's model calls used, without a period from its creation until now. It has no sandbox time: that is the agent's (section 2.2).

The session's age is from its own `createdAt` (264 §3.11), which an app uses to show how long the session has lasted. Its turn count and turn time are facts of the session, not usage: they are `turns` and `turnsDurationMs` in its summary (264 §4.1). A deleted session's usage still reads, as the deleted session itself does (264 §4.2).

How it maps onto the Session part of Claude Code's `/usage`:

| Claude Code `/usage` shows                                                  | Field                                                                                 |
| --------------------------------------------------------------------------- | ------------------------------------------------------------------------------------- |
| Total model request time (API duration)                                     | `durationMs`                                                                          |
| Wall duration                                                               | From the session's `createdAt` to now                                                 |
| Turns and their time                                                        | The session's `summary.turns` and `summary.turnsDurationMs` (264 §4.1)                |
| Input, output, cache read and cache write per model                         | `usage` of each row with `group` `provider`, `model` and `mode`                       |
| Cache statistics (requests, share of input tokens from cache)               | `requests`; the share from `usage.cacheReadTokens` and `usage.inputTokens`            |

The answer includes the latest calls: a request is counted within seconds of its end.

### 6.3 An agent's usage

`GET /agents/{agentId}/usage?from=&to=&bucket=&group=` returns what the agent's model calls and its sandbox used, without a period from its creation until now.

Once an agent is deleted, its usage route and those of its sessions answer `404 not_found`, as every route of the agent does (264 §3.1). Its usage is not deleted: it stays in the project's, where `agent` and `group=agent` still name it (section 6.4).

### 6.4 A project's usage

`GET /projects/{projectId}/usage?from=&to=&bucket=&group=&agent=` returns what the project's agents used, deleted ones included, without a period from the project's creation until now. It takes a deployment credential only: the project's usage is the app's backend's and the deployment's to read, and a client token is `403 forbidden` there (section 7).

### 6.5 Parameters and errors

| Parameter    | Meaning                                                                                                                                                       |
| ------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `from`, `to` | The period                                                                                                                                                    |
| `bucket`     | `hour` or `day`, both UTC: cuts the period. A bucket sums its minutes within the period, and its `start` is the start of its hour or day                      |
| `group`      | The fields to split by; repeatable: `agent`, `session`, `provider`, `model` and `mode`. `provider` splits by the provider and its scope                       |
| `agent`      | A project's usage only: only this agent's; repeatable                                                                                                         |

- **Times.** `from` and `to` are RFC 3339 times (264 §2.3). Usage is kept by the minute, so the period covers the minutes whose start is at or after `from` rounded down to its minute and before `to`. Two periods that meet at a full minute have none in common. `from` after `to` is `400 invalid_request` with `details.field` `from`.
- **Values.** A `bucket` other than `hour` and `day` and a `group` value outside the list are `400 invalid_request` with `details.field` naming the parameter. An `agent` that is not an agent of the project is `400 invalid_request` with `details.field` `agent`; a deleted agent of the project is accepted.
- **Size.** An answer of more than 10,000 rows is `400 invalid_request` with `details.field` `from`: the caller asks for a shorter period, a larger bucket or fewer `group` fields.

### 6.6 SDKs and CLI

|            | Session                              | Agent                              | Project                                                       |
| ---------- | ------------------------------------ | ---------------------------------- | ------------------------------------------------------------- |
| Server SDK | `ses.usage(query?)`                  | `agt.usage(query?)`                | `prj.usage(query?)`                                           |
| Client SDK | `client.session(s).usage(query?)`    | `client.agent(a).usage(query?)`    | —                                                             |
| React      | `useSessionUsage(sessionId, query?)` | `useAgentUsage(agentId, query?)`   | —                                                             |
| CLI        | `paddock usage --session <id>`       | `paddock usage --agent <id>`       | `paddock usage [--from] [--to] [--bucket] [--group <field>]…` |

The Go SDK has the same methods with Go names. A query is one type, and a project's adds its agents:

```ts
interface UsageQuery {
  from?: string;
  to?: string;
  bucket?: "hour" | "day"; // a day is a UTC day
  group?: UsageGroup[];
}
interface ProjectUsageQuery extends UsageQuery {
  agents?: string[]; // the repeatable agent parameter; an empty list is refused before sending, as in prj.sessions.list({ agents }) (264 §8.2)
}
type UsageGroup = "agent" | "session" | "provider" | "model" | "mode";
```

The client SDK and React read a session's and an agent's usage, not a project's: the client serves an app's end users and knows no project, so a project's usage is read by the app's backend with the server SDK (264 §3.9).

`useSessionUsage` reads `ses.usage()` again each time a turn of the session ends, so the numbers on a session panel follow without the app polling (365 §3.6).

The CLI prints a session's usage the way Claude Code's `/usage` does, with the turns from the session's summary:

```text
Model time:            6m 20s
Session age:           6h 33m 10s
Turns:                 18 (41m 05s)
Usage by model:
  claude-opus-5-5:     1.2k input, 5.3k output, 940.0k cache read, 50.0k cache write
Prompt cache:          214 requests · 91% of input tokens from cache
```

An agent's usage prints the same totals and models, with a line per sandbox provider in place of the session's age and turns. A project's usage is cut by the day unless `--bucket` says otherwise, and prints its model calls, one line per bucket and combination, then its sandbox time, which only `agent` and `provider` split. `--json` prints the answer as it is.

### 6.7 Which service serves them

All three routes are served by the api, which reads its sums. For a session it asks the gateway for the session's agent (`FindSession`, 263 §2.3), because sessions are the gateway's, and reads the sums of that agent and that session id.

The api also answers the gateway's `GetAgentUsage` (263 §2.3) from the sums: an agent's tokens since midnight and since the first of the month, both UTC. The daemon writes them to `usage` in `status/agent.json` (263 §5.5, 351 §7).

---

## 7. Permissions

Reading usage is the action `usage.read` on its scope, which the deployment's auth plugin allows or denies like any other (371 §3.4): on the agent for an agent's or a session's usage, and on the project with no agent for the project's.

A client token reads usage with the grant `usage:read` (264 §3.9):

- a token of a set of agents with `usage:read` reads the usage of those agents and of their sessions; the project's usage is `403 forbidden` for it;
- a token narrowed to one session with `usage:read` reads only that session's usage; the agent's and the project's are `403 forbidden` for it.

A token without the grant is `403 forbidden` on every usage route, and no client token reads a project's usage, whatever its grants.

The raw records are in the database only and have no route. A deployment's own systems use the deployment's credential to read each project's usage through the API.

**In-process policy checks.** A deployment's auth plugin (371 §4.2) can implement `SetDeploymentUsageReader(apiserver.DeploymentUsageReader)`. After migration and before serving requests, `apiserver.Run` supplies this reader once. The plugin chooses the project IDs it may combine for a policy decision. An empty list returns no rows.

The reader takes a single snapshot of the recorded sums of deployment providers, for the UTC hours that start in `[from, to)`. For each project and hour it returns token counts by `Model`, `RequestedMode`, `ServedSpeed`, `ReportKind` and `Outcome` (`success` or `failure`), and a separate row for sandbox vCPU-seconds and GiB-seconds. Empty report kind and outcome preserve unsplit periods without attributing them to individual outcomes or speeds. The public routes sum all known counts in their requested groups, including counts from failures. Neither a mode nor an error count determines which tokens belong to a speed or a successful call. It includes the current hour when requested, subject to the recording delays in section 3. The deployment applies its own prices. The reader runs inside the api process without a credential or a call back to the plugin.

---

## 8. How each consumer uses it

**An app's usage page** is served by the app's backend, which reads `prj.usage({ bucket: "day", group: ["provider", "model"] })` with the server SDK and charts tokens, and cost at its own prices. The cache hit rate comes from `cacheReadTokens` and `inputTokens`. Sandbox time is shown where the app wants it.

**An app's session panel** calls `useSessionUsage` and shows what Claude Code's `/usage` shows, with the turns from the session's summary.

**The agent** reads `usage` in `status/agent.json`, like any other file.

**The numbers of one turn** (its tokens, its cost, the context left) still come from the turn's `TurnStats`.

**A deployment's console** reads each project's usage and shows it by project, agent, provider, model and day. Each row's `scope` tells the deployment's own providers from the project's. Its agent details read the agent's usage.

---

## 9. What is not covered

- **Calls that bypass the model endpoint.** A user who sets a vendor key by hand in the sandbox so that the harness calls the vendor directly makes calls paddock never sees. They are not in usage.
- **Storage.** Workspace files, the event log and attachments are not measured. Storage can be added later as a third resource without changing the other two.
- **Splitting a session's usage by skill, subagent or MCP server.** The model endpoint does not see that level.
- **Lines of code added and removed.** paddock does not track which files a turn changes, so it has no line counts; an app that wants them computes them with exec and Git.
