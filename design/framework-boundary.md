# The framework boundary

paddock is a framework. Apps put a user interface or a backend in front of its agents. Every new requirement from any app raises the same question: does it belong in paddock, or in the app that asked for it?

This document answers that question. Section 1 gives the principles every requirement is judged by. Section 2 lists the decisions they produce for the features paddock has. Section 3 details the decision about session lists. Section 4 lists what the framework does not do.

The specs apply these rules to each resource and route; [264 §1.3](spec/264-api-and-sdk.md#13-ground-rules) states them for the public API.

## Contents

1. Principles
2. Decisions
3. Session lists
4. What the framework does not do

---

## 1. Principles

1. **Facts are the framework's.** The facts the framework produces (events, state, creation time, last-activity time, usage, and the information a harness reports) are provided by the framework. Callers may sort, filter, group and count, and subscribe on these fact fields.
2. **App data is stored, not interpreted.** An app's data (metadata) is only stored by the framework. The framework does not interpret it, and does not sort or filter by its values. What a value means is the app's business.
3. **Business meaning is the app's.** Anything that carries business meaning (titles, archiving, pinning, grouping, judgments such as "waiting"), and any filtering or sorting based on it, belongs to the app.
4. **A hard reason, written down first.** Before work starts, write one sentence answering "why can't the app layer do this by composing the existing public APIs?". Without a hard reason (a low-level capability, or correctness, atomicity or performance that cannot be achieved from outside), it does not go into the framework. This applies equally to requests from any app.
5. **One owner per concept.** A concept has exactly one owner.
6. **Harness-reported facts are data.** A fact a harness reports is never deleted because it "looks like UI data" or because "nobody uses it yet".

## 2. Decisions

| Topic                             | Decision                                                                                                                                                                                                                                                                                                                                                             |
| --------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Session title                     | paddock has no title convention: `metadata.title` is not a framework key, and an app takes the title it shows from the metadata it wrote                                                                                                                                                                                                                             |
| Inbox functions                   | The functions a webhook or a schedule starts are the framework's. They are files of the agent's directory, so the agent can write them itself, and they need no backend of the developer's (351 §5). Which event matters, which session to tell and what to say is decided in the function: the framework has no rule for it and no source of its own for a platform |
| Messages out                      | Messages out of an agent are the application's. paddock delivers none and has no tool for them, because the agent, which is running, can call an API itself. paddock's part is what the agent cannot do: take a message in while it sleeps, store it and wake it (261 §3.1)                                                                                          |
| Turn count and turn time          | The number of turns and their total duration are facts of the session, served in the session summary (264 §4.1), not in usage                                                                                                                                                                                                                                        |
| Component registry and starter    | The conversation components and the starter live in this repository and are copied into the app, which owns them from then on (365 section 5)                                                                                                                                                                                                                        |
| Usage on fork                     | A fork does not copy usage records: they record work the source did (509)                                                                                                                                                                                                                                                                                            |
| Session lists                     | Lists sort only on the framework's own facts and are never filtered by metadata (section 3)                                                                                                                                                                                                                                                                          |
| Commands and subagent definitions | The slash commands and the subagents a harness offers are facts of the agent, readable when it has no session (264 §3.1)                                                                                                                                                                                                                                             |
| Client-chosen agent id            | A client may choose the agent's id (264 §3.1)                                                                                                                                                                                                                                                                                                                        |
| File changes on tool results      | paddock does not report which files a call or a turn changed; a diff is the app's (261 §3.2)                                                                                                                                                                                                                                                                         |
| Background counts in the summary  | The session summary counts its work by the framework's own categories: child conversation type, whether the main conversation started it directly, and task type. Which of these counts as "waiting" is the app's judgment                                                                                                                                           |
| Message-id deduplication          | Deduplication keeps its own table, `gw_message_ids`, rather than an index on the events table. The event log is designed to be storable in object storage, so deduplication cannot depend on an index of the events table                                                                                                                                            |
| Last-activity time                | The last-activity time is a fact and a sortable field. Each session event updates only that session's own row                                                                                                                                                                                                                                                        |
| Model provider status             | A model provider's status is a fact the framework produces. A call the provider answers with 401 or 403 marks the provider `failing`, and a successful call marks it `ok` again; `statusChangedAt` is when the status last changed (264 §3.2)                                                                                                                        |

## 3. Session lists

An app lists the sessions of an agent or of a project. The framework sorts these lists only by its own facts, the creation time and the last-activity time, and never filters them by metadata (264 §3.3). The lists are read from the sessions table through its indexes, so an append maintains no separate index of a project (263 §3.7).

There is no live subscription to a project's sessions. An app subscribes to the sessions of a single agent, or reads the project's list again.

Metadata is stored, changed through its routes and recorded in change events. Changing it is not activity.

**What an append writes synchronously:**

- the event log itself;
- the tables correctness depends on, each written only when a relevant event occurs: questions, the message queue, turns, message-id deduplication, the check records used to decide that a turn or session has ended, the closing of live output, the inbox, and request receipts;
- the session's own row (the sequence number of its latest event, and its last-activity time);
- the agent's activity time, which the idle sleep timer uses.

An agent-level event is not written once per session, so the writes do not grow with the number of sessions.

## 4. What the framework does not do

- A schedule has no pause and is not run ahead of its time. Taking its entry out of `inbox` pauses it, and a run it had can be repeated (351 §5.4, §11).
- The api's configuration does not declare a local instance of the paddock server; sandbox instances are listed only in the runtime's configuration.
