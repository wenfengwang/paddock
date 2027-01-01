# paddock core model (261)

## Contents

1. Purpose and scope
2. Concepts
3. Messages
4. How a turn ends
5. Lifecycle
6. Adapter contract
7. Configuration
8. Human in the loop
9. Events
10. Facts on the agent and session resources, and the session view
11. Fork and rewind
12. Deferred to implementation

Appendix A. Per-harness support

---

## 1. Purpose and scope

### 1.1 What 261 owns: the boundary rule

The core of the design has five areas, each with a spec of its own:

| Spec                              | Area             | Owns                                                                                                                                                                                             |
| --------------------------------- | ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| 261, this document                | Core model       | Semantics and contracts: everything observable outside the daemon. That includes the daemon's retry, stop, sleep and update semantics for turns, and what every harness adapter must report      |
| [262](262-adapters-and-daemon.md) | Harness adapters | The mechanism inside the sandbox: how the daemon and each adapter achieve the contract, including the changes the agent makes inside a session, for example `codex mcp add`                      |
| [263](263-server-and-protocol.md) | Server side      | The daemon–gateway protocol and the server side: transport, runtime leases, thresholds, races                                                                                                    |
| [264](264-api-and-sdk.md)         | API / SDK        | The API and SDK that serve the agent and session resources with their facts and the session view (section 10), push their changes to subscribers, and the answer API for questions (section 8.2) |
| [265](265-security.md)            | Security         | How secrets reach the harness                                                                                                                                                                    |

**Model vs mechanism.** This document says _what_ must hold and _what_ is recorded. _How_ it is achieved is mechanism and belongs to 262 or 263. Section 12 lists every mechanism left to them.

### 1.2 Defer what can be extended later

The model contains only constraints that cannot be added later. Anything that can be added later without conflicting with what exists (events, fields, capability flags for features not built yet) is left out until it is needed. Session fork and rewind (section 11) are the clearest case.

### 1.3 Purpose: the agent's self-awareness

The whole event model exists to give **the agent itself** (the model running in the harness) awareness of itself. The agent is the first reader of the log, ahead of any UI or operator.

From the log, the agent must be able to answer:

- **Who am I, and where:** which version of my directory is live and who changed it, my harness and config, and whether my sandbox just slept, rebooted, rolled back or was recreated.
- **What just happened to me:** which turn was stopped and by whom, why I was interrupted, which errors appeared, which questions I asked and how they were answered.
- **What I still have running:** which child threads and background tasks are running. The session view answers it from the log (section 10.5), in which the daemon ends what the harness does not have any more (`Work`, section 6.2).
- **Me and the outside world:** which messages came in, from where and from whom.

This shapes the whole design:

- **Names that say what they are, and no vague values.** The agent cannot reason about a vague type. Stored data has no "unknown" (section 9.1 rule 6). Where paddock cannot tell whether something still runs, the session view says `unknown` and always names why (section 10.5.5).
- **Resources hold facts, not business or UI logic.** The agent needs facts, not "can a stop button be pressed".
- **Every event has an `actor`, and a `cause` when another event caused it.** For example: "the user stopped this turn; the system did not fail", or "this session exists because of GitHub PR #42".
- **Messages and session events are kept apart.** The conversation is already in the harness. The log adds what happens outside the conversation, which the agent cannot see otherwise.

**Two paths to awareness:**

- **Push:** when something happens that the agent must know, paddock sends it a `system` message (sections 4 and 5): an interrupted turn being continued, a rollback, a recreated sandbox, a lost conversation, or a notice about its own directory (351 §8).
- **Pull:** the agent reads how it is doing in the files of `~/.paddock/status/` (351 §7). Tools that read its events (section 9) can come later (section 12, "Later").
- **What it may read:** only its own agent's log. Reading other agents' logs is not supported; it can be added later without conflict.

**Scope is the whole agent, not one session.** All of an agent's sessions share one sandbox and one workspace. From session A, the agent must be able to see what session B is changing, B's running tasks, and every agent-level event. Otherwise sessions step on each other.

---

## 2. Concepts

### 2.1 Agent, session, thread, turn, task, message

**Agent.** Owns one directory, one sandbox, one workspace, one event log and its sessions. All of the agent's sessions share the directory, the sandbox and the workspace.

- **It is its directory.** `~/.paddock` in its sandbox is a git repository that holds the agent's whole definition: its instructions, skills and config, and the webhooks and schedules that wake it. The agent and its developer change it by commits. The latest commit paddock accepted is the agent's **live version**, and it is what runs (351).
- **From a template, or bare.** A template is an optional start: an agent begins with a copy of one template version's files, or bare, with an empty instructions file and nothing else. From then on the directory is the agent's own, and a newer version of the template changes nothing in it (351 §10). Every agent's sandbox runs its provider instance's base image (395 §3.1).
- **Metadata.** An agent carries app metadata, as a session does. It is set when the agent is created and can be changed later (`agent.metadata.updated`). It is never sent to the harness.

**Session:** one harness conversation.

- Users send messages only to a session.
- A session has a tree of threads.
- **One harness per session.** Each session runs one harness (Claude Code, Codex, Pi or Paddock Harness), chosen when the session is created and fixed for its whole life. **Native** (`native`) names the framework's selection of Paddock Harness (262 §4.5). A session that names no harness runs the `harness` its agent's live version names (351 §2.2); when that names none, creating a session without one is refused. Different sessions of one agent may run different harnesses: every base image supports all four, and the sessions share the sandbox and the workspace (section 1.3).

**Thread:** one line of execution inside a session.

- **Main thread:** exactly one per session. It is the only thread that takes user messages. It exists from session start, and its id is always `main`.
- **Child thread:** a subagent spawned by a tool call in some thread, or a workflow.
  - Every agent in a workflow is a child thread of that workflow.
  - A subagent spawned by a subagent sits under the thread that spawned it.
  - Child threads take **no** user messages. A child thread is spawned or continued only by the agent in its session.
- **A thread is not a session.** It has no token or metadata of its own.
- **Identity:** a child thread's id is the harness's own id for the execution line (Claude's agentId, Codex's thread id). The main thread's id is assigned by paddock: the fixed id `main`. It stays `main` when a new conversation replaces a lost one (section 4.5). The harness's id for the conversation is recorded separately, as the main thread's harness session id, and it changes when a new conversation starts. The spawning call (thread + tool call) is recorded as a link. Thread ids are unique within a session.
  - Threads must be identified by agentId, not by call id: when a Claude subagent is continued, its output carries the original call id while its progress and end notices carry the SendMessage call id.
- **Kinds:** `main`, `subagent`, `workflow`, `workflow_agent`.
- **Lifecycle:** running, then ended with one of three outcomes, as the harness reports it:

| Thread outcome | Meaning                                                                                                                   |
| -------------- | ------------------------------------------------------------------------------------------------------------------------- |
| completed      | Ended normally                                                                                                            |
| failed         | Ended with an error                                                                                                       |
| stopped        | Stopped by a stop (a foreground child thread with its turn, section 3.5) or by a stop that names the thread (section 3.5) |

**Idle child thread.** A child thread that finished its latest run, can be continued (for example a Claude Code subagent, or a Codex idle child) and has no open turn is **idle** (section 6.4). When the agent continues it, it runs again with a new turn. An idle child thread is not work, so it never keeps the sandbox awake (section 5.1).

A child thread gets an end event when its adapter reports that it ended. The end of a child thread's turn is not the end of the thread: a completed subagent run ends only its turn, because the agent can continue the same thread later (with `SendMessage` on Claude Code and Native). Claude Code reports a thread ended only for a stopped run, a finished workflow or a finished workflow agent; its adapter also ends, as `stopped`, what ran and runs no more without a report: Claude Code does not list it any more, the main thread's turn it ran inside ended, or Claude Code's process ended (262 §4.2). The same holds for its tasks. If no adapter reports the end, or the system kills the thread (restart, crash, hung daemon, cold boot, lost sandbox), the thread has no end event, and the session view decides its state from the log (section 10.5.5); where nothing else in the log shows that the thread is gone, `session.thread.killed` says it (section 9.5.19).

**Turn:** one stretch of work on one thread, from `session.turn.started` to its end. A turn can span several harness runs, and one run can produce several model messages (section 3.2.1).

- **Each thread has at most one open turn at a time.** A session can therefore have several turns running at once.
- Main-thread turns have an **origin**:
  - `user`: a turn that handles user messages;
  - `harness`: a harness-initiated turn, for example after a background task or a child thread's run ends. Its **triggers**, when reported, each identify a task or child thread and the outcome of that work. The child thread itself can be idle;
  - `system`: a turn whose inputs are all `system` messages, paddock's own notices to the agent, such as a continuation after an interruption (section 4.5).
- Harness-initiated turns are always their own turns. They are never merged into a user turn.
- Child-thread turns: the first turn is the run that spawned the thread. Each time the agent continues the child thread (`SendMessage` on Claude Code and Native) a new turn starts on that thread and matches one harness run.

**Task (background task):** work that runs outside any turn, for example a Claude background shell. A task is not a thread. Each task is recorded on the session with the thread that owns it, its start, its end and its result. Kinds: `shell`, `monitor`, `other`.

- **A task can outlive its thread.** A task keeps running after the thread that started it has ended. Its end is still reported and recorded on that thread, after the thread's end: this is the one exception to the rule that nothing is reported on a thread after its end.

**Message:** content with an author. User text, stop, paddock's notices to the agent, model replies, reasoning, tool calls and tool results are all messages (section 3).

- A message the model or a tool produces belongs to one turn on one thread. Live partial messages (`message.partial`, section 9.6.5) are attached to their thread and turn as well.
- A user message is queued on the session and belongs to a turn once a turn accepts it (section 3.4).
- Every produced message belongs to an open turn on its own thread: a child thread's messages are never appended to a parent turn that has already ended.

**Containment:** message ⊂ turn ⊂ thread ⊂ session ⊂ agent.

### 2.2 How the harnesses map

|             | Main-thread turn                                                                                   | Child thread                                                                                | Child-thread turn                                                                                    | Task                                      |
| ----------- | -------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- | ----------------------------------------- |
| Claude Code | One or more CLI runs when messages delivered during a run keep the turn open (262 §4.2)           | An agent spawned by an Agent/Task call (agentId); a workflow (task_id) and the agents in it | One run (task_started → task_updated/notification). SendMessage starts a new turn on the same thread | Background Bash (local_bash)              |
| Codex       | turn/started → turn/completed                                                                      | A thread spawned by subAgentActivity                                                        | A turn on that thread                                                                                | A command still open after its turn ended |
| Pi          | prompt → agent_settled                                                                             | none                                                                                        | —                                                                                                    | none                                      |
| Native      | A model and tool loop, including a turn triggered by background work, or a manual compaction (262 §4.5) | A subagent spawned by `Agent` | One run; `SendMessage` starts another turn on the same idle thread | Background Bash, including a command moved to the background by a steer |

A background subagent's output goes into its own thread's turn and is visible live. A completion notice to the parent does not move those messages into the parent's turn.

---

## 3. Messages

### 3.1 Messages in and out

paddock takes in the messages for an agent and never reads their payloads. What the agent sends out, it sends itself.

**Messages in.** A message reaches a session from outside it in one of three ways:

| Way in | What it is | The message's actor |
| --- | --- | --- |
| The API | An app sends a text, a stop or a compact to a session, or creates a session with a first message (264 §3.3, §3.4) | The user or the service that asks |
| An inbox entry | A function in the agent's directory. A request to its address, or a time of its schedule, runs it, and it sends messages to sessions (351 §5) | `external`, with the entry's name as its id |
| The tool `session_send` | The model of one session sends a text to another session of its agent (351 §11) | `agent`, with the sending session's id as its id |

1. **All three use one queue.** A session takes its messages in the order they were queued, whichever way they came, by the rules of sections 3.3 and 3.4.
2. **A message never crosses agents.** A function and `session_send` reach only the sessions of their own agent.
3. **A message can create its session.** A function and `session_send` name a session by its external id. When the agent has no session of that name, `session.lifecycle.created` is written in the same append as `message.queued`, before it and with the same actor. The new session has the agent's config and no config of its own (section 7.1).
4. **A request is stored before it is handled.** Each request to an entry, and each run of its schedule, is an **event** of that entry: it has a number, it waits while the sandbox sleeps, and it runs again when its function failed and was fixed (351 §6). All of an event's messages are queued together, once, when its function has returned.

**Messages out.** paddock delivers no message out of an agent. The agent calls the API of the application or the service itself, from its sandbox, with a secret of its own (265 §4). A message that comes in may find the agent asleep, so paddock takes it, stores it and wakes the agent. One that goes out is sent by an agent that is running, and the application says who gets it, on which channel, and whether it may interrupt a person. After a crash, paddock continues the interrupted turn in a new one (section 4.5, 262 §6.7), in which the agent may make a call again that had gone through, so an API that must not act twice takes an idempotency key.

### 3.2 The message structure

```json
{
  "id": "msg_01JEXAMPLE",
  "kind": "user.text",
  "text": "Fix the login bug",
  "replyTo": null,
  "metadata": {}
}
```

| Field    | Meaning                                                                                                                                                                                                                                                                   |
| -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| id       | paddock's own message id: `msg_` followed by a ULID, unique in its agent's log. Adapters pass it to the harness where the harness can record it. An app that sends a message through the API may supply it; otherwise paddock mints it                                                                                 |
| kind     | One of the kinds below                                                                                                                                                                                                                                                    |
| its kind's own fields | What the message says, by the last column of the table below. In JSON they stand beside the other fields |
| replyTo  | The message this one answers, as `{turnId, messageId}`: of a tool result, its call and the turn that the call is in. Both ids are paddock's, never the harness's. Null on every other message, and when the call has no `message.created` in the log |
| metadata | App metadata                                                                                                                                                                                                                                                              |

Who said it is the event envelope's `actor`. Which session, thread and turn it belongs to are the envelope's `sessionId`, `threadId` and `turnId` (section 9.3).

**A client-supplied id makes a send safe to retry.** A client that supplies the id can send again after a lost answer. A second incoming message whose id is already in the log is refused, unless it is a retry of the same send, which is answered with the first send's result and queues nothing. How long a retry is recognized is 264's.

| kind                  | Meaning                                                                 | its own fields |
| --------------------- | ----------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| user.text             | Text from the user                                                      | `{text, attachments}`; `attachments` are the files sent with it, each `{name, path, mediaType, size, sha256}`, left out when there are none (264 §3.4)                                                                                                                                     |
| user.stop             | Stop                                                                    | `{threadId, taskId, cancelQueued}`: both ids null stop the session's running turn; one set stops that child thread or task; `cancelQueued` also cancels the queued messages (section 3.5)                                                                                                  |
| user.compact          | Compact the main thread's context (section 3.6)                         | `{}`                                                                                                                                                                                                                                                                                       |
| assistant.text        | Each text the model writes, the last one of a turn included              | `{text, phase}`; `phase` is the harness's own fact on the text, null when it reports none (below)                                                                                                                                                                                    |
| assistant.reason      | Reasoning                                                               | `{text}`                                                                                                                                                                                                                                                                                   |
| assistant.tool_call   | A tool call                                                             | `{tool, rawName, input}`. `tool` is paddock's name for the tool, such as `shell`, and `rawName` is the harness's own name. The set of `tool` names is open: clients must accept names they don't know (section 9.1 rule 9). An unmapped tool is `tool: "other"`                            |
| assistant.tool_result | A tool result                                                           | `{tool, output, isError, report}`; `replyTo` is the call. `output` is the result the model sees, and `report` the harness's own structured result of the call (below)                                                                                                                     |
| assistant.plan        | The thread's plan: its checklist as it stands now                       | `{items: [{text, status}]}`; `status` is `pending`, `in_progress` or `completed`; the adapter maps the harness's statuses onto these, and one with no counterpart is `pending`. Each one is a full snapshot that replaces the thread's previous plan, so a client shows the latest plan of each thread (`PlanContent`, section 6.3) |
| system                | paddock's notice to the agent; one kind for every reason | `{text, reason}`; `reason` is one of `interrupted`, `rolled_back`, `recreated`, `conversation_lost`, `inbox_failed`, `change_not_live`, `version_start_failed` or `template_available` (section 4.5) |

These kinds are **business message kinds**: they live inside a message. Adding a kind never changes the event catalog (section 9.1).

**Every text the model writes is an `assistant.text`.** paddock makes no judgment about text: it does not mark one message as the answer, the end of a step or a repeat of an earlier one. How to show the messages is the client's business. What a harness itself says about a message is kept on it as a fact:

- **Codex:** `phase` is the phase Codex gives the `agentMessage`, such as `final_answer`.
- **Native:** `phase` is the phase of the Responses message item when supplied, otherwise null.
- **Pi:** `phase` is null. Pi has no result.
- **Claude Code:** `phase` is null. Claude Code's `result` line is not a message. It is the record of the end of one CLI run, written as `session.run.ended` on the turn it belongs to (section 9.5.18), with its subtype, whether it is an error, its usage, cost, duration and result text. The text before it is an ordinary `assistant.text`. An API error that Claude Code reports as an assistant line is not a message either: the model did not write it, and it is recorded only as the error, `session.error.raised` (262 §4.2).

**A tool result keeps the harness's own result.** A harness may report a result of a call beyond what the model sees: Claude Code's `tool_use_result` and Pi's `details`, such as the files and lines a search found or the patch of an edit. It is the result's `report`, copied whole and unchanged, and left out when the harness reports none. Its shape is the harness's and the tool's, as the call's `input` is (262 §4.1). A result that is too large for the daemon's link is cut, the `report` first, and says how large it was (263 §5.6).

**paddock does not report which files a call or a turn changed.** The harness's own report of an edit stays on the call and its result in the harness's form: Codex's file changes in the call's input, and a Claude Code or Pi edit in its result's `report`. Edits made by shell commands are reported by no harness, and a diff of a turn's changes is the app's (264 Appendix A, row 42).

#### 3.2.1 Model messages and blocks

A **model message** is one native assistant response. Its blocks can become several paddock messages, for example a text and two tool calls. The order and words of those messages alone cannot tell a reader which came from the same response. The adapter preserves two independent facts on each block:

- `modelMessageId` groups blocks of **one instance** of a model message. The key is `(sessionId, threadId, turnId, modelMessageId)`. The adapter assigns a short, nonempty, opaque ASCII string safe as a map key, not the provider's id, a `msg_`, an `evt_`, a tool id or a run record id. Each identifiable new response, including a retry or new output after a resume, gets a distinct key even if the provider repeats an id or the text is identical. Replaying recorded output keeps its key.
- `blockIndex` is the block's zero-based index in the native response. Gaps are valid. It is neither the item's position in the conversation nor the order in which blocks finish.

Each field is `null` unless the harness gives enough evidence for it (262 §4). Never group by text, timing or proximity. A tool result answers a call by `replyTo`; it has block facts of its own only if the result itself is a native block, never by inheritance from the call. Inputs, notices, errors and derived plans are not model blocks.

These facts travel on `message.partial` and `message.created`, not on the shared `Message` type. The stop reason belongs to the group, not to any one block (section 9.5.21). It neither sets a text's `phase` nor identifies an answer.

### 3.3 States of an incoming message

An incoming message has a single state machine. Every state change is an event, except the refusal of a message still queued when its session is deleted (below).

```
queued ──the harness took it, as its adapter reports──► accepted (by turn T)
   │
   ├── a stop is executed while it is still queued ──► cancelled
   ├── the session is deleted while it is still queued ──► refused
   └── the turn ended before the harness took it ──► stays queued
```

| State     | Meaning                                                                                                                 | Event                                          |
| --------- | ----------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------- |
| queued    | Handed to the session; the harness has not seen it. Always safe to send                                                 | `message.queued`                               |
| accepted  | The harness took it, as its adapter reports; records which turn took it. No later turn gets it again                     | `message.accepted`                             |
| cancelled | Never enters the context                                                                                                | `message.cancelled`                            |
| refused   | Never enters the context: the session was deleted while it was queued                                                   | none; derived from `session.lifecycle.deleted` |

A message still queued when its session is deleted is never delivered. No message event records this; the session view shows it as `refused`, derived from the `session.lifecycle.deleted` (section 10.5.2).

- **Accepted means the harness took it.** A message is accepted when the adapter reports that the harness took it (section 6.2). The one exception is a turn that cannot start, such as one whose session's working directory does not exist: the daemon accepts its messages into a turn that it ends `failed` at once (section 4.2), so they reach a final state instead of waiting for a harness that cannot take them (262 §6.4).
- **An accepted message is never sent to a later turn.** If the turn fails afterwards, recovery continues the conversation and does not resend the text (section 4.5).
- **A message still queued is sent normally in the next turn.** That is its first real delivery, not a resend, unless the daemon ended before the log had the message as accepted: then the next turn may hand it over again (262 §6.4).
- There is no "processed" or "processing" state. "Being handled" is an accepted message whose turn is still running.
- Delivery from the gateway to the daemon is transport, not a message state (263).

### 3.4 Messages during a run, and several queued messages

- When the main thread has a turn running, whatever its origin, a new message goes **straight into that turn** (Claude fold, Codex `turn/steer`, Pi `steer`, Native steering). The harness takes it at its next step, and it is recorded as accepted by that turn. Native can reach that step without waiting for a foreground Bash command to finish (262 §4.5). There is no per-message choice.
- Only when the harness refuses (for example Codex during a review or an automatic compaction) does the message stay queued for the next turn.
- A turn that runs a `user.compact` takes no other message. Messages sent while it runs stay queued for the next turn (section 3.6).
- When the next turn starts, all queued messages are sent together, up to the first queued `user.compact`, and every queued `system` notice (section 4.5), even one queued behind that `user.compact`. Each keeps its own identity and is accepted on its own; they are not joined into one block of text, except on Pi, whose `prompt` takes one text (Appendix A.1). If the harness takes only some of them, those are accepted by the turn and the rest stay queued (section 6.2).

Example: the agent is changing code when the user says "don't touch the tests". The agent sees it at its next step instead of finishing the whole turn first.

### 3.5 Stop

A stop is a message of kind `user.stop`. An app sends it through the API, it is queued like any user message, and it is consumed with `message.accepted` (the session took it and executes it). Its content names a target: nothing, one child thread (`threadId`) or one task (`taskId`). At most one is set. It also says whether the stop cancels the queued messages (`cancelQueued`).

- A stop that names no target ends **only the main thread's running turn** (`stopped`), together with any foreground child thread running inside its tool call. That child thread also ends `stopped`, with actor and cause from the stop, when its end is reported. If the adapter has to end the harness process (below), it reports the end of the child thread too.
- It does **not** stop background work: workflows, background subagents and tasks. A stop that names one of them stops it: the daemon executes it through the adapter's `StopThread` or `StopTask` (section 6.2). The target's end (`session.turn.ended`, `session.thread.ended` or `session.task.ended`, outcome `stopped`) carries the stop's actor, with the stop's `message.accepted` as its cause. A stop that names a target does not end the main thread's turn. `main` is not a target; the stop that names no target stops it.
- A target that is not running (idle, ended or never seen) has nothing to stop: the stop is accepted and does nothing else, the same as a stop that names no target while no turn runs. Whether a target runs is the harness's fact, so a stop of a target is never refused for it. A harness that refuses the stop leaves the target running, which the session view shows (section 10.5).
- When a stop with `cancelQueued` set is executed, the messages still **queued** are **cancelled** (`message.cancelled`, reason `stopped`). They never enter the context. How a client shows this is up to the client. Without it, the queued messages stay queued, and the next turn takes them. Only the notice that would continue an interrupted turn (section 4.5) is cancelled by every stop that names no target. The public stop sets it by default only for a stop that names no target (264 §3.4).

**A stop always ends the running turn.** If the harness does not end the turn after being asked to stop, the adapter ends the harness process and reports the turn's end as stopped with no summary (section 6.3). The turn is recorded as `stopped`, with a null summary. How long the adapter waits before it ends the process is implementation (262). Nor does a stop get lost when the daemon goes away: a turn that has a stop ends `stopped`, whoever writes its end, and is not continued (section 4.4). A stop can be sent by a user or by a service holding a deployment credential. paddock does not judge whether a turn has run too long; the business system or the user decides that and sends a stop, which lets a business system enforce its own time limit.

### 3.6 Compact

A compact is a message of kind `user.compact`. It asks the harness to summarize the main thread's earlier context, as the harness does by itself when the context fills up. An app sends it through the API and it is queued like any user message, so it has an actor, an order relative to the other messages and the states of section 3.3.

- **It runs as its own main-thread turn.** It never enters a running turn. Once the main thread is idle, it starts a turn of its own, ahead of every user message queued behind it. Queued `system` notices are the exception: they go first into the next turn even when they are queued behind the compact (section 3.4). Messages sent while another turn runs still go into that turn (section 3.4), so they come before the compaction; the messages already queued behind the compact when that turn started wait for the compaction. A compact turn takes no other message.
- **Accepted** when the harness has taken it (section 6.2). The turn has origin `user` and holds the `session.context.compacted` with trigger `manual`.
- **Outcome.** The turn ends `completed` when the harness compacted. It ends `failed` with a section 4.2 error type when the harness refused or failed to compact, for example when there is nothing to compact: the type of the harness's typed signal when it reports one (section 4.2), otherwise `harness_failed`.
- **Stop.** A stop ends a running compact turn `stopped`, and a stop that cancels the queued messages cancels a compact still queued like any other (section 3.5).
- A `user.text` whose text is a harness's own command, such as Claude Code's `/compact`, stays a text message: it is recorded as text, and what it does is harness-specific.

---

## 4. How a turn ends

### 4.1 Outcomes

A turn's outcome is a result plus a reason, recorded on its end event.

| Outcome     | Reason                                                                  | Example                                                                        |
| ----------- | ----------------------------------------------------------------------- | ------------------------------------------------------------------------------ |
| completed   | —                                                                       | The harness ended the turn normally                                            |
| stopped     | — (`reason` is null; the stop is the `cause`, and its user the `actor`) | The user's stop (section 3.5)                                                  |
| failed      | error type (4.2); the turn's `error` is the error it failed with        | The model returned 529                                                         |
| interrupted | system cause (4.3)                                                      | Main-thread turns only. `paddockd restart`; a sandbox reboot for a hung daemon |

**A failed turn always says why.** A turn ends `failed` only together with the error it failed with: a `session.error.raised` of that turn, not retrying, whose message says what went wrong, and which the end repeats as its `error` (section 9.5.9). Whoever finds the failure reports it: the daemon, with actor `system`, when a main-thread turn cannot start (section 4.2); the adapter, with actor `agent`, when the harness fails a turn it runs or its process ends while the turn is open (section 6.3).

**A stop is not a failure.** A turn that the session's stop ended is `stopped`, whatever the harness reports then (section 3.5), and records no error of its own. A main-thread turn ends `stopped` only after a stop: when the harness ends it unfinished without one, such as by aborting or interrupting it by itself, the turn ends `failed`. A child-thread turn ends `stopped` when the harness reports it stopped: by a stop that names its thread, by the session's stop of a foreground child, or by the agent stopping its own subagent.

`interrupted` means "cut off by the system". It is neither the agent's own failure nor the user stopping it. The daemon decides `interrupted`, not the adapter.

Only the main thread's turn ends `interrupted`. Child-thread turns, child threads and tasks cut off by the system get no end event; the session view decides their state, `killed` or `unknown`, by the rules of section 10.5.5.

A child-thread turn that never gets an end signal from the harness has no end event; the session view decides its state by the same rules.

### 4.2 Error types

One shared set across harnesses. They appear as `session.error.raised.type` and as the reason of a `failed` turn.

| Type              | Meaning                                         |
| ----------------- | ----------------------------------------------- |
| model_unavailable | The model provider is unavailable or overloaded, or the harness cannot run the session's model |
| rate_limited      | Rate limited                                    |
| auth_failed       | Authentication failed, or the deployment refused the model call (371 §3.4 `models.use`) |
| context_too_long  | The context exceeds the model's window          |
| harness_failed    | The harness failed, or could not be started for the session |

Harnesses retry temporary API errors themselves before they report a failure; such a retry is recorded as `session.error.raised` with `retrying: true`.

A retry is never the error a turn failed with. A harness that gives up reports its final error, and that error, not its retries, is the error of the turn it fails.

A main-thread turn that cannot start ends `failed` at once. A confirmed missing route or a configured model the harness cannot run is `model_unavailable`. Failure to verify a default model or a required effort, to put the session's permission mode or its `rules` in force, to open the harness or to use the working directory is `harness_failed`. Native requires explicit `bypass` in the merged config (`harness_failed` if absent or different), then a model (`model_unavailable` if absent). The daemon records the cause as the turn's `session.error.raised`, whose message says which, and the turn's `error` repeats it as any failed turn's does (section 9.5.9). This turn takes its batch without passing it to the harness. The next message is checked independently (262 §6.4).

**A version that does not start fails no turn.** While a new version of the agent is on trial, the messages of the sessions that it changes something for stay queued. When it does not start, they go to the last good version (351 §9). Each failed attempt is recorded as `agent.commit.start_failed`, with an error of the types above.

An error's type comes only from a typed signal the harness reports with it: an HTTP status in a field of its own, Codex's `codexErrorInfo`, Claude Code's `error` field or a Responses error code or type from Native. The text of an error is never read to pick a type. Every other error is `harness_failed`, with the harness's message kept unchanged, so the same failure gets the same type from every harness that reports it the same way. When the harness process exits, the message ends with the last lines it printed, without any secret (265 §4.8). Pi reports errors only as text, so its errors are `harness_failed`. A confirmed lost conversation is not a turn error: opening the adapter fails with `ErrConversationLost` (262 §4.1), and the daemon reports it as the `conversation_lost` system notice (section 4.5).

### 4.3 Interrupt causes

| Cause          | When                                                                                               |
| -------------- | -------------------------------------------------------------------------------------------------- |
| daemon_restart | A planned restart (`paddockd restart`)                                                             |
| daemon_crash   | The daemon process exited; the sandbox is intact                                                   |
| daemon_update  | The daemon exited for a self-update with the turn still open (section 5.4 rule 3)                  |
| daemon_hung    | The daemon was disconnected or silent too long, and the sandbox was rebooted or stopped (section 5.4 rule 11) |
| cold_boot      | The sandbox cold-booted, and its processes restarted with its disk kept                            |
| sandbox_lost   | The sandbox is proven gone                                                                         |

These causes are the `reason` of an interrupted main-thread turn.

A rollback is not an interrupt cause of its own. A rollback is found only when a sleeping sandbox wakes, and the sandbox sleeps with a turn open only while that turn waits on a pending question (section 5.1), so a rollback cuts off no running turn. A turn that slept waiting on a question is handled as after a cold boot: its harness process came back from an older snapshot and no longer matches the log, so the turn ends `interrupted (cold_boot)` and is continued at most once (section 5.2). The agent learns about the rollback itself from a `system` message (section 5.2).

### 4.4 Who writes the end

- When the daemon knows it is about to stop (a planned restart), it **writes the main thread's turn end first, then exits**.
- After a daemon crash or a sandbox reboot (a hung daemon or a cold boot), the new daemon writes the end as `interrupted`, with the known cause, when it starts (section 5.4 rule 3).
- After a wake from an older snapshot, the daemon that comes back with it writes the end (section 5.2).
- When no daemon comes back, the gateway writes the end, in the same append as the sandbox's event: `interrupted (sandbox_lost)` with `agent.sandbox.lost`, and `interrupted (daemon_hung)` with `agent.sandbox.failed`, when the runtime stops a sandbox whose daemon stays hung (section 5.4 rule 11).
- **A stop goes first.** When the turn has a stop, whoever writes the end writes `stopped` instead, with the stop's actor and the stop as the cause, and the turn is not continued. A stop is one that names no target and that a daemon accepted for the turn, or that still waits for a daemon.

### 4.5 Continuation rules

Recovery never sends an accepted message again (section 3.3). It is a new **continuation turn** in the same conversation: origin `system`, `continues` pointing to the turn it continues, and as input a `system` message from paddock, for example:

> "Your previous turn (started at 14:02 UTC) was interrupted by a daemon restart. The restart succeeded. Check the current state before you continue."

The `system` message quotes the messages that the turn took since the agent last said or did something in it (262 §6.5). A harness says that it has taken a message before it has written it down, so the conversation that the continuation resumes may lack them.

| Ended turn                                                                           | What happens                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| ------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| failed                                                                               | **No automatic continuation.** The turn's accepted messages stay accepted and are never resent. The next step is up to the user                                                                                                                                                                                                                                                                                                                                                                                                                          |
| interrupted, main thread, origin `user` or `system`, any cause except `sandbox_lost` | Once the system has recovered (the daemon is back after a restart or crash, or after a sandbox reboot), **continue automatically** with a `system` message that says what happened and, after a planned restart, what no longer runs (for example "Background subagent T2 is no longer running"). At most once per cause: if the continuation is interrupted again by the same cause, it ends `interrupted` and is not continued again                                                                                                                                                             |
| interrupted (`sandbox_lost`)                                                         | **No continuation.** The sandbox is taken as gone, and the conversation with it. After the user recreates the sandbox (section 5.2), each session's next turn opens a new conversation. That turn begins with a `system` message (reason `recreated`) saying that the sandbox and the conversation history are new, and queued messages are delivered there for the first time. |
| conversation lost                                                                    | Opening the session's harness on the conversation failed with `ErrConversationLost` (section 6.2), so the message is still queued. The daemon opens the harness again without a conversation, which starts a new one; a `system` message says the earlier history is gone (with one exception, 262 §6.4), then the queued message is delivered there for the first time. History is not rebuilt or carried over                                                                                        |
| stopped, completed                                                                   | No continuation                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| harness-initiated turns, child-thread turns                                          | Never continued automatically                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |

- Child threads and tasks killed by the system are not restarted.
- If a user message arrives while a continuation is pending, it goes into the continuation turn (section 3.4), and no separate continuation runs.
- **The daemon queues the continuation message**, in every case: after a planned restart, a crash or a reboot. To keep to "at most once per cause", it uses the recovery state the gateway sends it when it connects (section 5.4 rule 13): the main thread's open turn, whether that turn was already continued, and its cause.
- The daemon also queues the other `system` notices about the runtime: the `recreated` and `conversation_lost` notices of this section and the `rolled_back` notice of section 5.2.
- **Notices about the agent's directory** have the reasons `inbox_failed`, `change_not_live`, `version_start_failed` and `template_available`. When each is sent, to which session and with what text is 351 §8. The daemon queues `change_not_live`, the gateway the other three.

---

## 5. Lifecycle

The agent's runtime is its sandbox plus the daemon inside it. This section says what the outside world sees when the runtime sleeps, wakes, updates, restarts, crashes, disconnects, is lost or is rolled back. The mechanism (runtime leases, E2B calls, the supervisor) belongs to 262 and 263.

### 5.1 Two separate things

1. **Sandbox state.** Its changes are recorded in the log, and the agent resource reads it from the runtime in real time (section 10.2). It has exactly three values: `sleeping`, `awake` and `lost`.
2. **Work.** It is a condition for the transitions between sandbox states, not a state itself. It is read across all of the agent's sessions and inbox entries and is one of:
   - **work:** a message is queued, a turn is open, a child thread has an open turn, a task is running, an inbox event waits to run or runs (351 §6), or an open entry of the inbox was never loaded (351 §12.3). An idle child thread (section 2.1) has no open turn, so it is not work and never keeps the sandbox awake. A session whose only open thing is a pending question (section 8.2) is not work either: every open turn in it waits on a pending question, no message is queued and no task is running. A person may take hours to answer, and the sandbox need not stay awake for that;
   - **quiet:** none of these;
   - **hold:** there is no work, but sleeping would cut something off. An outside client is using the sandbox (section 5.6): a file operation is in progress, an exec is running, or a PTY is live. A PTY is live while a client is attached to it, and for the hold period after its latest input or output. Or a commit made in the sandbox is on its way to the server (351 §3.1), or a new version is on trial (351 §9). Or the setup script of a new sandbox runs (262 §6.8). The agent does not sleep during a hold. A file watch is not a hold. A hold writes no event; the agent resource names the holds of an awake sandbox (section 10.2). How long the hold period is, is decided in implementation (263).

Sleep, wake and recovery are gated on this, **not on `seq`**. `seq` only orders events and serves as the read cursor.

### 5.2 Sandbox state machine

```text
            wake: work appears, or a sandbox operation starts
 sleeping ─────────────────────────────────────────────► awake
          ◄─────────────────────────────────────────────
            sleep: quiet with no hold for the idle sleep, or failed: the daemon stays hung

 sleeping / awake ── the sandbox is proven gone ──► lost
 lost ── recreated by hand ──► sleeping, then awake once the new sandbox has started
```

| Transition                    | Trigger                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | Events written                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| ----------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| sleeping → awake              | Work appears, or an outside client starts a sandbox operation: a file operation, an exec, or opening, attaching to or closing a PTY (section 5.6). A file watch does not wake the sandbox                                                                                                                                                                                                                                                                                                                             | `agent.sandbox.woke`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| sleeping → awake, rolled back | The wake succeeds, but the sandbox comes back from an older snapshot than the one it went to sleep on. Files are as they were at the snapshot time, and file changes made after it are gone. The conversations are among those files, so a harness no longer knows the turns its session had after the snapshot; the log keeps them. No running work is cut off, because the sandbox slept only when no work was running; a turn that waits on a pending question is handled as 263 §6.4 describes                                                                                                                                                            | `agent.sandbox.rolled_back` with the snapshot time, instead of `agent.sandbox.woke`. The daemon then ends each session's open main-thread turn, which can only be one waiting on a question, as `session.turn.ended (interrupted, cold_boot)`: the request ends with it, and the turn is continued at most once, as after a cold boot (section 4.5). Each session's next turn begins with a `system` message (reason `rolled_back`) saying what is gone, file changes and turns of the conversation; the rollback alone starts no turn |
| awake → sleeping              | Quiet with no hold for the idle sleep: the agent's own setting, else that of its sandbox's provider instance, by default 10 min or never (395 §3.7). A sandbox that an inbox event woke, and in which nothing else happened, sleeps 30 to 60 seconds after its last event instead, unless the setting is never (351 §6.5) | `agent.sandbox.slept` |
| awake → sleeping, failed      | The daemon is hung and the reboot limit is reached or a reboot needs an external change (section 5.4 rule 11): the runtime stops trying and pauses the sandbox | `agent.sandbox.failed (daemon_hung)`. In the same append, the main thread's open turn of each session ends `session.turn.ended (interrupted, daemon_hung)`, and is continued at most once after a later wake succeeds (section 4.5). Queued messages stay queued |
| sleeping / awake → lost       | The sandbox is proven gone                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | `agent.sandbox.lost`; the main thread's open turn `session.turn.ended (interrupted, sandbox_lost)`, which is not continued (section 4.5)                                                                                                                                                                                                                                                                                                                                                                                            |
| sleeping / awake → sleeping, by a fork | The agent is forked (509 §3): every process ends and no memory is kept | `agent.sandbox.rebooted (cold_boot)`, then `agent.sandbox.slept` if it was awake. An open main-thread turn ends `interrupted (cold_boot)` when the daemon next starts, and is continued as after a cold boot (section 4.5) |
| sleeping → awake: a forked agent's first wake | Its first sandbox holds the source's `/home/user` (509 §6) | `agent.sandbox.woke` with trigger `fork` |
| sleeping → awake: an inbox entry has work | An inbox entry received a request, its schedule came due, or one of its events is run again (351 §5); or the agent has entries that were never loaded, as when it was just created (351 §12.3) | `agent.sandbox.woke` with trigger `inbox` |
| sleeping → awake: a commit has entries to load | A developer's commit changes an inbox entry, which is loaded before the commit is accepted (351 §12) | `agent.sandbox.woke` with trigger `commit` |
| sleeping → lost: a forked agent's first wake | The fork failed or was interrupted (509 §9) | `agent.sandbox.lost` with the reason |
| lost → sleeping, then awake   | The user recreates the sandbox by hand (`recreate-sandbox`)                                                                                                                                                                                                                                                                                                                                                                                                                                                           | `agent.sandbox.recreated`. The state is `sleeping` until the new sandbox has started, which has no event of its own. Nothing is continued: each session's next turn opens a new conversation and begins with a `system` message (reason `recreated`) saying that the sandbox and the conversation history are new (section 4.5)                                                                                                                                                                                                                                                                                               |

If a wake fails, the state stays `sleeping` and no event is written. The wake is retried with backoff, except a wake that failed for good, such as one whose provider credentials are refused or whose daemon version was never published: it runs again only when a wake is asked for again (263 §6.2). A wake is refused while the sandbox is `lost`.

**When paddock stops trying.** Two failures stop the sandbox from running the agent's work until something outside changes, and both are recorded as `agent.sandbox.failed` with a typed reason, so a client sees why queued messages wait: the deployment refused to start or wake the sandbox (`refused`, 371 §3.4 `sandboxes.run`), which leaves the state as it was, and the hung daemon exhausted its reboots or a reboot needs an external change (`daemon_hung`), which puts the sandbox to sleep. After either, the sandbox does not run, queued messages stay queued, and paddock does not start it by itself: the next message, answer, inbox event, file operation, exec or PTY, or a developer's commit whose functions have to be loaded, asks for a wake again.

A loss is proven only from the provider's answers, and every field of a provider instance's configuration may change at any time (395 §3.5): a wrong change points the instance at another service, account or machine, where the sandbox is not, so the sandbox is proven gone although it still exists. A configuration fixed before the loss is proven loses nothing: the loss proof checks the sandbox again over several minutes, and a check that finds it ends the suspicion (263 §6.5). A configuration fixed after the loss does not end it: the sandbox stays `lost` until it is recreated.

### 5.3 Things that happen while awake without changing the state

| What happens                                                      | The main thread's open turn                                                             | Events written                                                 |
| ----------------------------------------------------------------- | --------------------------------------------------------------------------------------- | -------------------------------------------------------------- |
| Daemon self-update                                                | Not interrupted: the update waits until the agent is quiet and no turn is open          | `agent.daemon.upgraded`                                        |
| Self-update of a daemon that the gateway refuses (section 5.4)    | `interrupted (daemon_update)`, written by the new daemon, then continued                | `agent.daemon.upgraded`, then that turn's end                  |
| Manual restart                                                    | `interrupted (daemon_restart)`, written by the daemon before it exits, then continued   | that turn's end                                                |
| Daemon crash: the daemon process exits, and the sandbox is intact | `interrupted (daemon_crash)`, written by the new daemon, then continued                 | that turn's end                                                |
| Sandbox reboot: the daemon is hung, or the sandbox cold-booted    | `interrupted (daemon_hung)` or `(cold_boot)`, written by the new daemon, then continued | `agent.sandbox.rebooted` with the reason, then that turn's end |
| Disconnect                                                        | Not affected                                                                            | nothing; connection state is not recorded and is not a fact    |

**Sandbox reboot.** A reboot restarts the sandbox's processes and keeps its disk. The sandbox is `awake` before and after.

1. When the runtime reboots a hung daemon's sandbox, it writes `agent.sandbox.rebooted` with reason `daemon_hung`; when it stops a sandbox to copy it for a fork, with reason `cold_boot` (509 §3).
2. Every other cold boot is recorded by the new daemon. When the new daemon finds that it started fresh after a reboot, and its recovery state (section 5.4 rule 13) shows no `agent.sandbox.rebooted` for this boot, it writes `agent.sandbox.rebooted` with reason `cold_boot` itself.
3. After the reboot, the new daemon writes the main thread's open turn as `session.turn.ended (interrupted, daemon_hung)` or `(interrupted, cold_boot)`, with the reboot's reason, and queues one continuation, exactly as after a crash (section 4.5).
4. The continuation resumes the same conversation: the daemon opens the session's harness on the main thread's harness session id (section 6.2). After a hang its `system` message tells the agent to check the current state before it continues, so a turn that had in fact finished before the reboot is not redone blindly.
5. Child threads and tasks are killed by the reboot and get no end event (section 5.4 rule 4).

### 5.4 Rules

1. **Work is never killed to sleep or to update.** The agent sleeps only when it is quiet. It self-updates only when it is quiet and no turn is open, not even a turn waiting on a pending question, because an update ends the harness processes. The gateway, which decides on sleep, says when (263 §6.3). A child thread's or task's end does not make it quiet at once: the harness may start a turn of its own to react to that end (origin `harness`), so a self-update also waits until the agent has had no activity for a short settle (263 §5.8). A self-update has no maximum wait. Only a daemon whose protocol version the gateway refuses does not wait (263 §5.5): nothing that its harnesses do reaches the log.
2. **A planned exit writes the end first.** Before a manual restart exits, the daemon writes `session.turn.ended (interrupted)` for the main thread's open turn.
3. **An unplanned loss is written afterwards.** A new daemon ends every main-thread turn that the log has open: the same end as rule 2, with the known cause. After a crash that is `daemon_crash`; after a sandbox reboot (a hung daemon or a cold boot), the reboot's reason (section 5.3); after a self-update that did not wait (rule 1), `daemon_update`. No daemon comes after a lost sandbox, nor after one that was stopped for a hung daemon (rule 11), so there the gateway writes the end (section 4.4).
4. **Child threads and tasks get no end event when interrupted.** No `session.turn.ended` is written for their turns, and no `session.thread.ended` or `session.task.ended`. The session view decides their state from the log (section 10.5.5): the interruption's own event shows that they are gone, and where there is none, `session.thread.killed` or `session.task.killed` says it (sections 9.5.19 and 9.5.20). When they end by themselves, their end events are written as usual.
5. **Recovery follows section 4.5.** Child threads and tasks are not restarted.
6. **Recovery after a wake.** No turn is running at a wake, because the sandbox sleeps only when quiet; a turn that waits on a pending question may be open, and its answer is passed to the harness once it arrives. A wake that finds an older snapshot ends such a turn as a cold boot does (section 5.2). After a wake, the gateway delivers queued messages for the first time. If the wake found an older snapshot, each session's next turn begins with a `system` message that says so (reason `rolled_back`, section 5.2).
7. **Queued messages and stored inbox events survive everything.** The messages are delivered for the first time, and the events run, once the runtime is back.
8. **A disconnect alone ends nothing**, because the processes may still be alive. Work is ended only once its processes are **proven gone**: the sandbox is lost or rebooted, or the daemon exited.
9. **Tasks keep the agent awake for as long as they run.** There is no cap.
10. **A lost sandbox is recreated only by hand** (`recreate-sandbox`). There is no automatic recreate.
11. **A hung daemon gets a sandbox reboot.** Every other bound depends on the daemon itself, so a hung daemon would otherwise keep its sandbox awake forever. The runtime reboots the sandbox without the daemon (section 5.3). A daemon is hung when it has not connected, or not been heard, for too long since the sandbox's processes were last started or resumed: a wake, a reboot, a recreate or a resume. Reboots are bounded (263 §5.8). Once the limit is reached, or earlier if a reboot needs an external change to succeed, the runtime puts the sandbox to sleep and writes `agent.sandbox.failed (daemon_hung)` (section 5.2), so a sandbox whose daemon never comes back stops holding its resources.
12. **A lost conversation is not carried over.** Nothing is rebuilt or prefixed; the agent gets only a `system` message saying the history is gone.
13. **A new daemon's recovery state comes from the log.** When a daemon process starts, the gateway sends it, for each session, the harness session id, the main thread's open turn (its cause, whether it was already continued, and the stop that was accepted for it), the previously applied config, the queued messages and the answered questions of open turns, together with the agent's latest `agent.sandbox.rebooted`. All of it is derived from the log, not from the daemon's disk. The agent's live version and last good version come with it, from the agent's repository on the server (351 §4). The transport is 263's.
14. **Sleeping with a pending question.** A session whose only open thing is a pending question lets the sandbox sleep (section 5.1). A sleep pauses the sandbox with its memory, so the harness still waits on the question when the sandbox wakes, and the answer is passed to it then. An answer wakes the sandbox, because the turn has work again. If the sandbox instead boots from its disk (a cold boot) or comes back from an older snapshot (a rollback, section 5.2), the turn is interrupted under the rules of section 5.3, and its question cannot be answered.

### 5.5 Examples

- **Session B asks for an update while session A works.** The update waits until A's turn and its background agents finish, so A is never cut off.
- **`paddockd restart` during a turn.**
  1. `session.turn.ended (interrupted, daemon_restart)` is written before the exit.
  2. The daemon restarts.
  3. A continuation turn starts with the `system` message: "Your previous turn (started at 14:02 UTC) was interrupted by a daemon restart. The restart succeeded. Check the current state before you continue."

  The restart is not run a second time.

- **The daemon hangs during a turn.** The sandbox is `awake`. Once the daemon has been disconnected or silent for too long, the runtime reboots the sandbox and writes `agent.sandbox.rebooted (daemon_hung)`; the sandbox stays `awake`. The new daemon writes `session.turn.ended (interrupted, daemon_hung)`, and the turn is continued in the same conversation (section 4.5). The continuation's `system` message tells the agent to check the current state first, so work the turn had already finished is not redone blindly.
- **The daemon never connects after a wake.** A message wakes the sandbox, but its daemon does not connect. Once the sandbox has been awake for the disconnected threshold with no daemon, the runtime reboots it for `daemon_hung`, and the new daemon gets the threshold again. A daemon still hung after 3 reboots within an hour is not rebooted again: the runtime pauses the sandbox and writes `agent.sandbox.failed (daemon_hung)`. The message stays queued, and the client sees why; the next message wakes the sandbox again.
- **The sandbox is lost while a message is queued.** The runtime writes `agent.sandbox.lost`, and the state becomes `lost`. Wakes are refused, so the message stays queued. When the user recreates the sandbox, `agent.sandbox.recreated` ends the lost state, and the new sandbox is started. The session's next turn opens a new conversation. It begins with a `system` message (reason `recreated`) saying that the sandbox and the conversation history are new, and the queued message is delivered there for the first time.
- **A wrong configuration change loses the sandbox.** A project changes its provider instance's `apiKey` to a key of another account. The runtime no longer finds the agent's sandbox there, proves it gone, and writes `agent.sandbox.lost`; the open main-thread turn ends `interrupted (sandbox_lost)`. The project puts the old key back. The sandbox stays `lost`, and wakes are refused. The user recreates it: the runtime removes the old sandbox, makes a new one on the instance, and writes `agent.sandbox.recreated`. Each session's next turn opens a new conversation.

### 5.6 Sandbox access

An app built around an agent often shows the agent's workspace: an editor, a terminal, a diff. These must read and run in the same sandbox the agent works in. Besides the files API, outside clients therefore reach the sandbox through three primitives:

| Primitive  | What it does                                                                  |
| ---------- | ----------------------------------------------------------------------------- |
| Exec       | Runs a command in the sandbox and returns or streams its output and exit code |
| PTY        | A terminal in the sandbox that outlives the clients attached to it            |
| File watch | Streams the changes to the files under a path                                 |

Rules:

1. **They act on the agent's sandbox, not on a session.** The sandbox and the workspace are shared by all of the agent's sessions (section 1.3).
2. **They write no events.** They are neither part of a conversation nor a change of the sandbox's state, so the log does not record them. An exec or a PTY ends when the sandbox's processes end (a reboot, a cold boot, a rollback, a loss or a recreate), and that end writes no event either. The agent sees what they changed the next time it looks, as it does for the files API.
3. **They are not work, but exec and PTY are a hold** (section 5.1). An exec, or opening, attaching to or closing a PTY, wakes a sleeping sandbox. A PTY's process lives on through a sleep only where the provider's pause keeps the sandbox's memory; where it does not, a sleep ends it as a cold boot does (395 §5.4). Closing a PTY kills its process. A file watch neither wakes the sandbox nor holds it.
4. **One process serves them.** A process of its own inside the sandbox, `paddockd sandbox`, serves the three primitives and the files API's operations, apart from the daemon, so a terminal survives a daemon restart. The mechanism is 262's and 263's.
5. **Ports are reached through the provider.** paddock has no port proxy. A client reaches a port in the sandbox through the address the provider gives that port (E2B gives each port a URL of its own).

---

## 6. Adapter contract

The adapter is the part of the daemon that drives one harness process, which runs the conversation of one paddock session. This section says **what** every adapter must do so that sections 2–5 hold: the calls that it takes, the events that it reports and the facts that it tells. **How** each adapter does it with its harness is 262's; Appendix A covers the external CLIs and 262 §4.5 covers Native.

This contract is the framework's execution boundary. The framework owns the session lifecycle, message acceptance, public turn identity, stop and continuation semantics, and the event log. The harness decides how to run its steps and what context to send to a model. It reports observable facts through its adapter. Its private transcript is for resuming execution, never a second authority on what the log records. Running Paddock Harness on its own creates no framework resources.

The interface, its options and its event are in `agentsdk/adapter`. What an event holds, the settings and the facts are the log's own types, in `agentsdk/proto/paddock/core/v1`: the sections below and sections 7, 9 and 10 describe them by their Go names. The enums and the errors that an adapter shares with the daemon are in `agentsdk/types` (262 §2.1). Code blocks omit package clauses and imports.

### 6.1 Principles

1. **Everything belongs to a thread.** Every event names the thread it belongs to. Session-wide reports, such as a harness change, belong to the main thread.
2. **The harness's own ids.** Threads, tasks, tool calls and conversations are identified by the harness's own ids. The adapter never invents them. There are two exceptions: the main thread has paddock's fixed id `main` in every harness, and a text or a plan that the harness gives no id gets one from the adapter.
3. **Not reported is null, never estimated.** A value the harness does not report is `nil` in Go and `null` in the log. The comment on a nullable field names harnesses that never report it.
4. **Capabilities, not harness names.** The daemon decides by the harness's `Capabilities` which calls it makes. They are constants of each adapter, not reports of the harness, and are known without a process. The API does not serve them: an application that adapts to a harness branches on the session's `harness`, with the values in the table below, which the documentation's Concepts page repeats.
5. **The harness says what it runs.** `Facts` tells what the harness runs now, not what it was given. Where that differs from the session's desired config (section 7), the fact wins.
6. **How is the adapter's business.** The adapter carries out each setting in whatever way its harness allows: a protocol call, a file edit followed by a reload, or a file that the next process reads. The caller learns what the harness had, what it refused, and whether something waits for a new process.
7. **An adapter is one process of a harness.** It ends with the process, and starts no other one. The daemon opens the next one on the same conversation, and ends a running one for a setting only when no turn, child thread or task is running, because work is never killed (section 5.4 rule 1).
8. **The settings come from the daemon's config apply alone** (section 7.3). A config changes only at its source, by a commit to the agent's directory or through the session's own config (section 7.1), never by a call from outside. That way every change is recorded by `session.config.applied` and is not reverted by the next one. The facts are served to outside callers as the session's live facts (section 10.3).

The capabilities of each harness:

| Capability | What it means | Claude Code (`claude-code`) | Codex (`codex`) | Pi (`pi`) | Native (`native`) |
| --- | --- | --- | --- | --- | --- |
| `deliverIntoRunningTurn` | A message sent while the main thread's turn runs goes into that turn | yes | yes | yes | yes |
| `childThreads` | The harness starts child threads, such as subagents and workflows, and a stop can target one | yes | yes | no | yes |
| `harnessTurns` | The harness starts main-thread turns by itself, of origin `harness` | yes | yes | no | yes |
| `tasks` | The harness runs background tasks, and a stop can target one | yes | yes | no | yes |

### 6.2 Interface

```go
// Open starts harness h for one session with the settings now, after it took
// out of the harness's files what only last had put there. The harness runs
// without the settings that are refused. The error is ErrConversationLost
// when the harness cannot go on with o.Conversation, and a *TurnError when
// its process ended.
func Open(ctx context.Context, h Harness, l Launch, o Options, now, last *Config) (Adapter, Refused, error)

// Adapter is one process of a harness, which runs one conversation. A call
// that the process can no longer take returns ErrEnded; the conversation
// goes on when it is opened again.
type Adapter interface {
	// Set compares what the harness runs with now, puts in force what a
	// running process takes, and writes the rest for the next one. had is
	// what the harness had at each path that it changed or refused: a fact as
	// LiveFacts has it, for env the variables in question as a
	// map[string]*string, nil for nothing. refused has every setting that the
	// harness does not take, each time. reopen says that something of now
	// waits for a new process.
	Set(ctx context.Context, now *Config) (had map[string]any, refused Refused, reopen bool, err error)

	// Idle says whether nothing runs that a new process would end. It may ask
	// the harness.
	Idle() bool

	// StartTurn has the harness take msgs together in a new turn, Compact has
	// it compact the conversation in one, and Deliver puts msg into the turn
	// that runs. They only write. Each message is answered with a
	// MessageAcceptedData: after the start of the turn that takes it, or with
	// why the harness has not taken it. It has its answer before the turn's
	// end, and before Close returns. ErrEnded says that nothing was written.
	StartTurn(msgs []Message) error
	Compact(msg Message) error
	Deliver(msg Message) error

	// StopTurn stops the main thread's turn, also one whose start is on its
	// way, with the children that run inside it. It returns at once. A turn
	// that the harness does not end, the adapter ends with the process.
	StopTurn()

	// StopThread and StopTask stop a child thread or a task. nil means that
	// the harness took the request, or that nothing of that id runs. A thread
	// that cannot be stopped on its own is ErrUnsupported.
	StopThread(ctx context.Context, threadID string) error
	StopTask(ctx context.Context, taskID string) error

	// AnswerQuestion answers the questions asked in the event with this
	// Request, by the ids of the questions.
	AnswerQuestion(ctx context.Context, requestID string, answers map[string]*QuestionAnswer) error

	// Facts returns what the harness runs with, as far as it could be read,
	// and why the rest is missing. An empty value says that the harness has
	// none.
	Facts(ctx context.Context) (*LiveFacts, error)

	// Work returns what the harness says of its threads and tasks now: the
	// main thread, the child threads that it has or had, and the tasks that
	// run. What runs is as the harness has it when it can be asked, not only
	// as it was reported.
	Work(ctx context.Context) (*LiveWork, error)

	// Close ends the process. A turn that runs then gets no end. Nothing is
	// reported once Close has returned.
	Close() error
}

// Options are what one start of a harness is for.
type Options struct {
	// SystemPrompt is the session's system prompt, or "" for the harness's
	// own.
	SystemPrompt string
	// Conversation is the harness's id of the one to go on with, or nil for
	// a new one.
	Conversation *string
	// Before is the session's last adapter, which has been closed, or nil. The
	// next one knows its child threads: one that goes on is not started again.
	Before Adapter
	// Probe starts the harness outside any session, with every hook disabled
	// and no MCP server, so that starting it and reading its lists runs
	// nothing of the agent's.
	Probe bool
	// Report takes what the harness reports, one event after the other. It
	// may be called before the harness is open, and is not called after it is
	// closed. A harness that fails to open has reported the end of all that it
	// had begun. The adapter may hold its lock meanwhile, so Report waits for
	// no call to the adapter.
	Report func(Event)
}

// Message is a message for the harness, with the files that it takes
// natively.
type Message struct {
	*corev1.Message
	Files []Attachment
}

// Refused holds why a harness did not take a setting, by its field path:
// "model", "smallModel", "effort", "speed", "permissionMode", "rules", "env",
// and "mcpServers.NAME", "marketplaces.NAME", "plugins.NAME" and
// "skills.NAME". The harness runs with the other settings. An error that is a
// *TurnError says that no turn can run, and why.
type Refused map[string]error
```

**The settings.** `Open` and `Set` take all settings of the session at once. The rules for them:

- **One refused setting leaves the others in force.** The harness then runs with what it had in its place. The caller gives the refused value again with the next `Set` or `Open`.
- **What was there before is taken out by name.** `last` is what the harness's files can still hold of earlier settings. What it has and `now` does not have goes; an entry, a rule or a variable that comes from elsewhere, such as the agent's own `codex mcp add` or a repository's settings, stays, and is no difference.
- **`had` names what was different, and nothing else.** A setting that the config leaves out, and that was not taken away just now, is not in it, also when the harness has a value of its own for it.
- **A setting that takes effect only in a new process** (Appendix A.5) is written where that process reads it, and `reopen` is true each time until then. `Idle` says when a new process would end nothing: no turn, and no child thread or task that runs.
- **An effort holds only for a model that is confirmed.** When the model is refused, an effort that differs is refused for the same reason.
- **A reason why no turn can run** is a `*TurnError` in `Refused`, though the harness has the setting: Native without a model, or without `bypass`. The caller does not start a turn then (section 4.2).

**The messages.** `StartTurn`, `Compact` and `Deliver` write and return. What the harness made of a message comes as an event of its own, the `message.accepted` of that message, once and in its place in the order of the reports: behind the start of the turn that took it, and before that turn's end. `Err` in that event says why the harness did not take it; the message then stays queued. So some messages of one start can be taken and others not. The harness can also refuse by itself what it was given while it runs a turn that it began itself, with `ErrTurnRunning`: the message is then delivered into that turn.

**The reports.** An adapter puts its events and its answers out one after the other, under one lock:

- `Report` can be called with the adapter's lock held. So the caller never calls an adapter, no method of it, while it holds a lock that `Report` takes, and `Report` never waits for an adapter.
- `Report` does nothing slow: no file, no network, no wait for the gateway. A harness goes on writing while the gateway is away.
- When `Close` has returned, no report comes any more, and what a harness still reports before that never lands in the state of the one opened after it.
- An answer to somebody else never overtakes an event: what the harness had reported by then is in the caller's record already, and the caller answers from that record what it is asked about the work that runs (262 §6.9).

```go
// Capabilities says which parts of the contract the harness has. A false
// field means the harness has no such concept: the matching methods are not
// called and the matching events never arrive.
type Capabilities struct {
	// DeliverIntoRunningTurn is true when a message can be delivered into
	// the main thread's running turn (Deliver).
	DeliverIntoRunningTurn bool
	// ChildThreads is true when the harness has child threads: subagents,
	// workflows or workflow agents (StopThread; children in Work).
	ChildThreads bool
	// HarnessTurns is true when the harness starts main-thread turns by
	// itself (OriginHarness).
	HarnessTurns bool
	// Tasks is true when the harness has background tasks (Work, StopTask).
	Tasks bool
	// Attachments are the media types the harness takes natively in a user
	// message. An attachment of another type, or one that is too large,
	// reaches the harness only as its path in the message's text.
	Attachments []NativeAttachment
}
```

### 6.3 Events

An adapter reports the data of a log event (section 9), with the harness's own ids:

```go
// Event is one report of a harness.
type Event struct {
	// ThreadID is the thread the event belongs to.
	ThreadID string
	// Data is the data of one of the events below. Once the event is on its
	// way, Data belongs to its reader.
	Data proto.Message
	// Err is why the harness has not taken the message that Data answers.
	Err error
	// Request is the harness's id for the request of a question, which
	// AnswerQuestion takes. Not written to the log.
	Request string
}
```

The daemon puts paddock's ids in the place of the harness's and adds what only it knows: the event's id, time, session, turn, actor and cause, the turn that a turn continues, the state of a message, how its attachments went along, and a failed turn's reason, which is the type of its error (262 §6.3).

| Event | What the adapter says with it |
| --- | --- |
| session.thread.started | A new thread. The main thread's reports a new conversation once the harness has it, right before the start of the turn that creates it; a process that ran no such turn has no conversation and reports none. No message, progress, question, child thread or task comes before it. When a new conversation replaces a lost one, the main thread keeps the id `main` and is reported again with the new `harnessSessionId` |
| session.thread.ended | The thread will produce nothing more. It does not come when one of its turns ends: a Claude Code subagent whose run completed can be continued later, so its end comes only from a stopped run, a finished workflow or a finished workflow agent (section 2.1). Nothing follows it on the thread but the reports of a task that the thread started, since a task can outlive it, and a second `session.thread.started`, with which the harness begins a second life of the same id (section 10.5.3) |
| session.turn.started | A turn began. What follows on the thread belongs to it until its end. `origin` and `triggers` are set on the main thread only, `via` on a child thread that a tool call continued |
| session.turn.ended | `completed`; `stopped`, on the main thread only after `StopTurn` and then whatever the harness reports (section 3.5), on a child thread when the harness reports a stop; or `failed`, always with the `error` that the turn failed with: its type from the harness's typed signal, `harness_failed` without one, and a message that says what went wrong (section 4.2). A harness that ends a main-thread turn unfinished without a stop, such as by aborting it by itself, fails it. `summary` is what the harness says about the turn, null when it gives no statistics, including when its process ends |
| session.run.ended | Claude Code's `result` line: inside the open main-thread turn that the run belongs to, and before that turn's end, also when the same line ends the turn. An empty acknowledgement of historical task notifications on resume is not a run. The other harnesses report none |
| message.created | A finished message of the model or a tool: a reply, reasoning, a tool call, a tool result or a plan. Its id is the one that the harness gives it, `replyTo` of a tool result that of its call. A plan, which the adapter builds after a call that changed the checklist, has an id that is unique within the session |
| message.partial | A new piece of a text or of reasoning that is being generated, appended to the pieces before it. **A text has one id from its first piece to its finished message**, and no piece comes after that message |
| session.model_message.stopped | One model message's stop reason, once, after a block of it (section 9.5.21) |
| message.progress | New output of a tool call that runs, where the harness reports it; `callId` is the id of the call's message |
| message.accepted | The answer to a message that the harness was given (section 6.2). `Err` says why it did not take the message |
| session.task.started | A new background task |
| session.task.ended | The task is over. It may come after the end of the thread that started it |
| session.error.raised | An error, also a temporary one that the harness retries by itself (`retrying`). The error that a turn fails with is on the turn's end too, whether or not it was reported before |
| session.context.compacted | The harness summarized earlier context: `manual` inside a turn of `Compact` or a harness command sent as text (Claude Code's `/compact`), else `auto` |
| session.harness.changed | What the harness has changed of its own environment, each changed list whole; at the start of a process, what is not as the process before it (`Options.Before`) told. The state now is in `Facts` |
| session.harness.emitted | A harness event that the adapter does not map, unchanged and always a JSON object (section 9.1 rule 6); on the main thread when it names no thread |
| session.question.asked | The harness asks a person and waits (section 8.2). The turn stays open meanwhile. When it ends without an answer, the adapter reports nothing more about the question |

**The end of all that began.** An adapter reports the end of everything whose start it reported, at the latest when its harness does not list it any more or its process has ended. That end is `stopped` when the harness gives none.

**A spawning call comes before the thread it spawns.** The log names the calls of `spawnedBy` and `via` by the turn and the message id of the call's `message.created` (sections 9.5.6 and 9.5.8). So an adapter reports the message of the call before the thread or the turn that names it.

The types that these events share:

```go
// Origin says who started a main-thread turn (section 2.1).
type Origin string

const (
	// OriginUser is a turn started with user messages, or one of Compact.
	OriginUser Origin = "user"
	// OriginHarness is a turn the harness started by itself, for example
	// after a child thread or task ended.
	OriginHarness Origin = "harness"
	// OriginSystem is a turn started with only a system message: paddock's
	// continuation after an interruption (section 4.5).
	OriginSystem Origin = "system"
)

// Trigger identifies the child thread whose run ended, or the task
// that ended, causing a harness-origin turn.
type Trigger struct {
	// Kind says whether ID is a thread or a task.
	Kind TriggerKind
	// ID is the harness's id of the thread or task.
	ID string
	// Outcome is how it ended: OutcomeCompleted, OutcomeFailed or
	// OutcomeStopped.
	Outcome Outcome
}

// TriggerKind is what a Trigger points to.
type TriggerKind string

const (
	// TriggerThread points to a child thread.
	TriggerThread TriggerKind = "thread"
	// TriggerTask points to a task.
	TriggerTask TriggerKind = "task"
)

// TurnError is the error a turn failed with, as an adapter's calls return it.
type TurnError struct {
	// Type is one of the shared error types (section 4.2), from the
	// harness's typed signal; ErrorHarnessFailed when it reports none.
	Type ErrorType
	// Message says what went wrong; never empty. It is the harness's error
	// text, unchanged; where the harness gave none, the adapter's account of
	// what it saw, such as the process exit status or signal with the last
	// lines the process printed, without any secret (265 §4.8).
	Message string
	// HTTPStatus is the model API's HTTP status. nil when the harness does
	// not report it.
	HTTPStatus *int
}

// Error returns the reported cause without additional context.
func (e *TurnError) Error() string { return e.Message }

// TurnStats describes one finished turn.
type TurnStats struct {
	// Usage is the tokens the turn used.
	Usage Usage
	// CostUSD is the turn's cost in US dollars. nil when the harness does
	// not report it; Codex and Native: never.
	CostUSD *float64
	// StopReason is the model's stop reason for the turn's last reply.
	// nil when the harness does not report it; Codex: never.
	StopReason *string
	// RoundTrips is the number of model requests in the turn. nil when the
	// harness does not report it; Codex: never.
	RoundTrips *int
	// DurationMs is how long the turn ran, as the harness measured it. nil
	// when the harness does not report it; Pi: never.
	DurationMs *int64
	// Context is the context usage at the end of the turn, recorded once
	// per turn. nil when the harness does not report it.
	Context *ContextUsage
}

// Usage counts tokens.
type Usage struct {
	// InputTokens is the input tokens not read from the cache.
	InputTokens int64
	// OutputTokens is the output tokens, reasoning included.
	OutputTokens int64
	// CacheReadTokens is the input tokens read from the prompt cache.
	CacheReadTokens int64
	// CacheWriteTokens is the input tokens written to the prompt cache.
	CacheWriteTokens int64
}

// ContextUsage is how full the context window is at one moment.
type ContextUsage struct {
	// UsedTokens is the tokens in the context. nil when the harness does
	// not report it; Pi: nil right after a compaction.
	UsedTokens *int64
	// WindowTokens is the size of the model's context window.
	WindowTokens int64
}

// CompactTrigger says what started a compaction.
type CompactTrigger string

const (
	// CompactAuto is a compaction the harness started when the context
	// filled up.
	CompactAuto CompactTrigger = "auto"
	// CompactManual is a compaction someone asked for, either a
	// user.compact turn (Compact) or a harness command sent as text
	// (Claude Code's /compact), and it is inside that turn.
	CompactManual CompactTrigger = "manual"
)

// Question is one question a harness asks a person.
type Question struct {
	// ID is unique within its request; the answers are keyed by it. It is
	// the harness's id for the question, or, where the harness has none
	// (Claude Code), the question's position, "1" for the first.
	ID string
	// Header is a short label for the question. nil when the harness gives
	// none.
	Header *string
	// Prompt is the question.
	Prompt string
	// Options are the choices offered. Empty for a question answered only
	// with text.
	Options []QuestionOption
	// MultiSelect is true when several options may be chosen.
	MultiSelect bool
	// FreeText is true when a typed answer is allowed, beside or instead of
	// the options.
	FreeText bool
}

// QuestionOption is one choice of a question.
type QuestionOption struct {
	// ID is unique within its question. It is the harness's id for the
	// option, or, where the harness has none, the option's label.
	ID string
	// Label is the choice's short text.
	Label string
	// Description explains the choice. nil when the harness gives none.
	Description *string
}

// QuestionAnswer is the answer to one question. The empty answer, with no
// option and no text, means the question was not answered; a dismissal or a
// timeout gives it to every question (section 8.2).
type QuestionAnswer struct {
	// OptionIDs are the chosen options: at most one unless the question is
	// MultiSelect.
	OptionIDs []string
	// Text is the typed answer; only when the question allows FreeText. nil
	// when none was typed, and then left out of the JSON.
	Text *string
}

// Message is one message (section 3.2). The daemon passes incoming messages
// to StartTurn, Deliver and Compact; the adapter reports produced ones as
// message.created.
type Message struct {
	// ID is paddock's message id for an incoming message, which the adapter
	// passes to the harness where the harness can record it. On a produced
	// message it is the stable id the harness gives the message.
	ID string
	// Kind is one of the Kind constants.
	Kind Kind
	// Content is the kind's own fields (section 3.2). In JSON they stand
	// beside the other fields.
	Content any
	// ReplyTo is the call that a tool result answers (section 3.2). nil on
	// every other message.
	ReplyTo *MessageRef
	// Metadata is app metadata.
	Metadata map[string]any
}

// Kind is a business message kind (section 3.2).
type Kind string

const (
	// KindUserText is text from the user: {text, attachments}.
	KindUserText Kind = "user.text"
	// KindUserStop is a stop: StopContent. It is executed through StopTurn,
	// StopThread or StopTask, never passed to StartTurn or Deliver.
	KindUserStop Kind = "user.stop"
	// KindUserCompact is a request to compact the main thread's context: {}.
	// It is passed only to Compact, never to StartTurn or Deliver.
	KindUserCompact Kind = "user.compact"
	// KindAssistantText is a message the model writes:
	// AssistantTextContent.
	KindAssistantText Kind = "assistant.text"
	// KindAssistantReason is reasoning: {text}.
	KindAssistantReason Kind = "assistant.reason"
	// KindAssistantToolCall is a tool call: {tool, rawName, input}.
	KindAssistantToolCall Kind = "assistant.tool_call"
	// KindAssistantToolResult is a tool result: {tool, output, isError,
	// report}; report is the harness's own structured result of the call,
	// unchanged, and absent when the harness reports none.
	KindAssistantToolResult Kind = "assistant.tool_result"
	// KindAssistantPlan is the thread's plan, a full checklist snapshot:
	// PlanContent.
	KindAssistantPlan Kind = "assistant.plan"
	// KindSystem is paddock's notice to the agent: {text, reason}.
	KindSystem Kind = "system"
)

// AssistantTextContent is the content of an assistant.text message. Phase
// is the harness's own fact about the message; paddock judges nothing from
// it (section 3.2).
type AssistantTextContent struct {
	// Text is the message's text.
	Text string `json:"text"`
	// Phase is the phase of Codex's agentMessage or Native's Responses
	// message, such as final_answer. nil when the harness gives none;
	// Claude Code and Pi: never.
	Phase *string `json:"phase"`
}

// StopContent is the content of a user.stop message. At most one of
// ThreadID and TaskID is set. With neither, the stop ends the session's
// running turn; with one, it stops that child thread or task (section 3.5).
type StopContent struct {
	// ThreadID is the child thread to stop.
	ThreadID *string `json:"threadId"`
	// TaskID is the task to stop.
	TaskID *string `json:"taskId"`
	// CancelQueued says the stop also cancels the session's queued messages;
	// the daemon does that, not the adapter.
	CancelQueued bool `json:"cancelQueued"`
}

// PlanContent is the content of an assistant.plan message: the thread's
// whole checklist as it stands now. Each one replaces the thread's previous
// plan. The adapter builds it from the harness's own plan tools: Claude
// Code's TaskCreate and TaskUpdate, whose files the adapter reads, and
// Codex's update_plan. Pi and Native have no plan tool and report none.
type PlanContent struct {
	// Items are the checklist's entries, in the harness's order.
	Items []PlanItem
}

// PlanItem is one entry of a plan.
type PlanItem struct {
	// Text is what the entry says.
	Text string
	// Status is pending, in_progress or completed. The adapter maps the
	// harness's statuses onto these; a status with no counterpart is pending.
	Status PlanStatus
}

// PlanStatus is the state of one plan entry.
type PlanStatus string

const (
	// PlanPending means the entry is not started.
	PlanPending PlanStatus = "pending"
	// PlanInProgress means the entry is being worked on.
	PlanInProgress PlanStatus = "in_progress"
	// PlanCompleted means the entry is done.
	PlanCompleted PlanStatus = "completed"
)
```

### 6.4 Threads, tasks and facts

```go
// LiveWork is what the harness says of its threads and tasks when it is asked
// (Work), and what no event has.
type LiveWork struct {
	// Threads are the main thread, and the child threads that the harness has
	// or had.
	Threads []LiveThread
	// Tasks are the background tasks that run.
	Tasks []LiveTask
}

// LiveThread is what the harness says of one thread now.
type LiveThread struct {
	// ID is the thread's id: main for the main thread; for a child thread,
	// the harness's id.
	ID string
	// Running is false for a thread that rests or has ended. A child thread
	// rests when its latest run is over and it can be continued (for example a
	// Claude Code subagent, or a Codex idle child); it is not work then
	// (section 5.1).
	Running bool
	// Model is the model the thread runs. nil when the harness does not
	// report it; Claude Code: for a subagent, the model its latest
	// assistant line names; for a workflow agent, the one workflow_progress
	// names; never for a workflow.
	Model *string
	// Usage is the tokens the thread has used so far. nil when the harness
	// does not report it; Claude Code: never for child threads, which
	// report only TotalTokens.
	Usage *Usage
	// TotalTokens is the tokens the thread has used so far, as one total,
	// for a harness that does not split them into Usage. nil otherwise;
	// Claude Code: set on child threads.
	TotalTokens *int64
	// Phases are a workflow's phases in the order the harness reports them.
	// nil for other kinds, and when the harness does not report them.
	Phases []WorkflowPhase
	// Phase is the Index of the workflow phase a workflow agent runs in.
	// nil for other kinds, and when the harness does not report it.
	Phase *int
	// Result is the final answer of a workflow agent or a workflow, as the
	// harness reports it: an agent's result preview, a workflow's result.
	// nil until it finishes, for other kinds, and when the harness does not
	// report it; Claude Code: a workflow's result is the result in the
	// output file its task_notification names, as compact JSON, nil when
	// it or the output file is over a size limit (264 §2.9).
	Result *string
	// Error is a workflow agent's error, as the harness reports it, also for
	// an agent the user skipped. nil for other kinds, and when the harness
	// reports none.
	Error *string
}

// WorkflowPhase is one phase of a workflow. A workflow agent's Phase is the
// Index of the phase it runs in.
type WorkflowPhase struct {
	// Index is the phase's index as the harness reports it.
	Index int
	// Title is the phase's title.
	Title string
}

// ThreadKind is the kind of a thread (section 2.1).
type ThreadKind string

const (
	// ThreadMain is the session's main thread, the only one that takes user
	// messages.
	ThreadMain ThreadKind = "main"
	// ThreadSubagent is a subagent spawned by a tool call.
	ThreadSubagent ThreadKind = "subagent"
	// ThreadWorkflow is a workflow.
	ThreadWorkflow ThreadKind = "workflow"
	// ThreadWorkflowAgent is an agent inside a workflow.
	ThreadWorkflowAgent ThreadKind = "workflow_agent"
)

// LiveTask is what the harness says of one task that runs.
type LiveTask struct {
	// ID is the harness's id for the task.
	ID string
	// Output is the end of what the task has written so far, read from the
	// harness each time. nil when the harness does not report it; Claude Code:
	// shells and monitors only; Codex: never.
	Output *TaskOutput
}

// TaskOutput is the end of what a task wrote, as the harness keeps it.
type TaskOutput struct {
	// Text is the end of the output, decoded as UTF-8: stdout and stderr
	// together, escape sequences included. Claude Code keeps the last 8 KiB,
	// and may end the output of an ended shell or monitor with a line such
	// as "[exited with code 3]" or "[killed]".
	Text string
	// TotalBytes is how many bytes the task has written in all.
	TotalBytes int64
	// Truncated is true when Text holds only the end of a longer output.
	Truncated bool
}

// TaskKind is the kind of a task (section 2.1).
type TaskKind string

const (
	// TaskShell is a background shell command.
	TaskShell TaskKind = "shell"
	// TaskMonitor is a watcher that reports what it sees, such as Claude
	// Code's Monitor.
	TaskMonitor TaskKind = "monitor"
	// TaskOther is any other background task.
	TaskOther TaskKind = "other"
)

// LiveContext is the main thread's context usage now.
type LiveContext struct {
	// ContextUsage is how full the context window is now.
	ContextUsage
	// AutoCompact is the harness's automatic compaction.
	AutoCompact AutoCompact
	// Breakdown splits UsedTokens by category. nil when the harness does
	// not report it; Codex, Pi and Native: never.
	Breakdown []ContextCategory
	// MemoryFiles are the instruction files loaded into the context, such
	// as CLAUDE.md or AGENTS.md. nil when the harness does not report them.
	MemoryFiles []MemoryFile
}

// AutoCompact describes the harness's automatic compaction.
type AutoCompact struct {
	// ThresholdTokens is the context size at which compaction starts. nil
	// when the harness does not report it; Codex and Pi: never.
	ThresholdTokens *int64
	// Enabled is true when automatic compaction is on. nil when the harness
	// does not report it.
	Enabled *bool
	// Running is true while a compaction runs. nil when the harness does
	// not report it.
	Running *bool
}

// ContextCategory is the tokens of one category in the context.
type ContextCategory struct {
	// Name is the harness's name for the category, such as "System
	// prompt", "Messages" or "Free space".
	Name string
	// Tokens is the category's size.
	Tokens int64
}

// MemoryFile is one instruction file loaded into the context.
type MemoryFile struct {
	// Path is the file's path.
	Path string
	// Tokens is the file's size in the context. nil when the harness does
	// not report it; Codex, Pi and Native: never.
	Tokens *int64
}

// Command is one slash command the harness offers now.
type Command struct {
	// Name is the command's name, without the slash.
	Name string
	// Description says what the command does. nil when the harness does
	// not report it.
	Description *string
	// ArgumentHint describes the command's arguments. nil when the harness
	// does not report it.
	ArgumentHint *string
	// Scope is where the command comes from. nil when the harness does not
	// report it.
	Scope *Scope
}

// Subagent is one subagent the harness can call now.
type Subagent struct {
	// Name is the name the harness calls the subagent by.
	Name string
	// Description says what the subagent is for. nil when the harness does
	// not report it.
	Description *string
}
```

### 6.5 Config types

```go
// Effort is how much the main thread's model reasons.
// The five levels mean the same in every harness; a model offers some or
// all of them.
//   - Claude Code: effortLevel, checked against ModelInfo.Efforts, and
//     for a model without a ModelInfo against the level that Claude Code
//     then runs with.
//   - Codex: the thread's reasoning effort, checked against
//     ModelInfo.Efforts.
//   - Pi: the thinking level, checked against the model's available
//     thinking levels.
//   - Native: the Responses effort, checked against ModelInfo.Efforts.
type Effort string

const (
	EffortLow    Effort = "low"
	EffortMedium Effort = "medium"
	EffortHigh   Effort = "high"
	EffortXHigh  Effort = "xhigh"
	EffortMax    Effort = "max"
)

// Speed is the main thread's model speed.
type Speed string

const (
	// SpeedStandard is the model's normal speed.
	SpeedStandard Speed = "standard"
	// SpeedFast is a faster, more expensive run of the same model.
	//   - Claude Code: fast mode, on models that offer it; a model offers
	//     it when paddock's model metadata says so (claude-opus-5-5;
	//     675 section 5.4).
	//   - Codex: the service tier priority, on models that offer it.
	//   - Pi and Native: refused (ErrUnsupported).
	SpeedFast Speed = "fast"
)

// PermissionMode is what the harness may do without asking.
type PermissionMode string

const (
	// PermissionBypass allows everything and asks nothing.
	//   - Claude Code: permission mode bypassPermissions, with the OS
	//     sandbox off. AskUserQuestion still reaches the adapter through
	//     can_use_tool (section 8.2).
	//   - Codex: sandbox danger-full-access, approvalPolicy never.
	//   - Pi: its native behaviour, since Pi has no permission system.
	//   - Native: required explicitly to run tools without approval.
	PermissionBypass PermissionMode = "bypass"

	// PermissionAuto lets the harness's own automatic reviewer decide each
	// risky call. No human is asked.
	//   - Claude Code: permission mode auto (its classifier).
	//   - Codex: sandbox workspace-write, approvalPolicy on-request and
	//     approvalsReviewer auto_review, so the Guardian auto-reviewer
	//     decides each escalation.
	//   - Pi and Native: refused (ErrPermissionModeUnsupported).
	PermissionAuto PermissionMode = "auto"

	// PermissionWorkspace allows writes only inside the workspace and the
	// writable directories, and asks nothing.
	//   - Claude Code: permission mode default, with the OS sandbox on and
	//     allow rules that limit writes to the writable directories. Of the
	//     permission requests that reach it through can_use_tool, the adapter
	//     allows the calls of MCP tools, unless a rule asks for them, and
	//     denies every other one except AskUserQuestion (section 8.2), so no
	//     person is asked for a permission. Mode dontAsk is not used,
	//     because it denies AskUserQuestion too.
	//   - Codex: sandbox workspace-write with the writable directories as
	//     writable roots, network on, approvalPolicy never.
	//   - Pi and Native: refused (ErrPermissionModeUnsupported).
	PermissionWorkspace PermissionMode = "workspace"
)
```

Each mode's exact behaviour per harness may be tuned; the three names are fixed.

```go
// Rules are the allow and deny rules for tool calls. Each rule is written in
// the harness's own rule syntax. When the harness cannot read one of them, or
// one would not do what its list says, all of them are refused with an error
// that quotes the rule and says what to write instead.
//   - Claude Code: permission rules such as `Bash(npm test)`.
//   - Codex: exec-policy rules such as
//     `prefix_rule(pattern=["npm", "test"], decision="allow")`, which the
//     adapter writes to CODEX_HOME/rules/paddock.rules. Codex loads them
//     once, when a thread is created. A prefix_rule without a decision
//     allows what it matches, so one in Deny needs decision="forbidden".
//   - Pi and Native: refused (ErrUnsupported).
type Rules struct {
	// Allow lists the rules for calls the harness runs without asking.
	Allow []string
	// Deny lists the rules for calls the harness refuses.
	Deny []string
}

// Scope is where an MCP server, skill or slash command is configured.
type Scope string

const (
	// ScopeHome is the harness's user-level configuration.
	ScopeHome Scope = "home"
	// ScopeProject is the workspace's own configuration.
	ScopeProject Scope = "project"
	// ScopePlugin comes with a plugin.
	ScopePlugin Scope = "plugin"
	// ScopeBuiltin is built into the harness.
	ScopeBuiltin Scope = "builtin"
)

// LiveMCPServer is one MCP server as the harness reports it now.
type LiveMCPServer struct {
	// Name is the server's name.
	Name string
	// State is loaded, failed or disabled.
	State MCPState
	// Scope is where the server is configured. nil when the harness does
	// not report it.
	Scope *Scope
	// Error says why the server is not loaded. nil unless State is
	// MCPFailed.
	Error *string
	// Tools are the names of the server's tools. nil when the harness does
	// not report them; Pi: never.
	Tools []string
	// Kind is stdio or http. nil when the harness does not report it,
	// or reports one paddock does not have.
	Kind *MCPKind
	// Command is the program the server runs as. nil for http servers,
	// and when the harness does not report it.
	Command *string
	// Args are the program's arguments. nil for http servers, and when the
	// harness does not report them.
	Args []string
	// Env is the extra environment the program gets. nil for http servers,
	// and when the harness does not report it.
	Env map[string]string
	// URL is the server's address. nil for stdio servers, and when the
	// harness does not report it.
	URL *string
	// Headers are the extra HTTP headers sent to the server. nil for stdio
	// servers, and when the harness does not report them.
	Headers map[string]string
}

// MCPState is an MCP server's state.
type MCPState string

const (
	// MCPLoaded means the server is connected and its tools are usable.
	MCPLoaded MCPState = "loaded"
	// MCPFailed means the server is enabled but not usable: it failed to
	// start, still waits to start, or needs authentication. Error says
	// which.
	MCPFailed MCPState = "failed"
	// MCPDisabled means the server is configured but switched off.
	MCPDisabled MCPState = "disabled"
)

// MCPServerConfig describes an MCP server.
type MCPServerConfig struct {
	// Name is the server's name.
	Name string
	// Kind is stdio or http.
	Kind MCPKind
	// Command is the program to run. stdio only.
	Command string
	// Args are the program's arguments. stdio only.
	Args []string
	// Env is extra environment for the program. stdio only.
	Env map[string]string
	// URL is the server's address. http only.
	URL string
	// Headers are extra HTTP headers sent to the server. http only.
	Headers map[string]string
	// Enabled is true when the server should be switched on.
	Enabled bool
}

// MCPKind is how the harness talks to an MCP server.
type MCPKind string

const (
	// MCPStdio runs the server as a child process and talks over its
	// standard input and output.
	MCPStdio MCPKind = "stdio"
	// MCPHTTP talks to the server over streamable HTTP.
	MCPHTTP MCPKind = "http"
)

// LiveMarketplace is one plugin marketplace as the harness reports it now:
// a source that plugins are installed from.
type LiveMarketplace struct {
	// Name is the marketplace's name.
	Name string
	// Source is where the marketplace comes from, such as a git URL or a
	// local path. nil when the harness does not report it.
	Source *string
}

// MarketplaceConfig describes a marketplace.
type MarketplaceConfig struct {
	// Name is the name the marketplace declares. Adding fails when the
	// marketplace at Source declares another name.
	Name string
	// Source is where to add it from, such as a git URL or a local path.
	Source string
}

// LivePlugin is one installed plugin as the harness reports it now. On Pi a
// plugin is a Pi package.
type LivePlugin struct {
	// Name is the plugin's name.
	Name string
	// Version is the installed version. nil when the harness does not
	// report it.
	Version *string
	// Enabled is true when the plugin is switched on.
	Enabled bool
	// Source is where the plugin was installed from: a marketplace for
	// Claude Code and Codex, a package source for Pi. nil when the harness
	// does not report it.
	Source *string
}

// PluginConfig describes a plugin.
type PluginConfig struct {
	// Name is the plugin's name.
	Name string
	// Source is where to install it from: a marketplace for Claude Code and
	// Codex, a package source for Pi. nil for the harness's default.
	Source *string
	// Enabled is true when the plugin should be switched on.
	Enabled bool
}

// LiveSkill is one skill as the harness reports it now.
type LiveSkill struct {
	// Name is the skill's name.
	Name string
	// Description is the skill's description. nil when the harness does
	// not report it.
	Description *string
	// Scope is where the skill is configured. nil when the harness does
	// not report it.
	Scope *Scope
	// Enabled is true when the skill is switched on.
	Enabled bool
}

// SkillConfig describes a skill.
type SkillConfig struct {
	// Name is the skill's name and the name of its folder.
	Name string
	// Files are the skill folder's files, keyed by path relative to the
	// folder. SKILL.md is required.
	Files map[string][]byte
	// Enabled is true when the skill should be switched on.
	Enabled bool
}
```

### 6.6 Errors and shared enums

The error types and their meanings are the shared set in section 4.2; the constants below are their Go names.

```go
// Outcome is how a turn, thread or task ended (sections 2.1 and 4.1).
type Outcome string

const (
	// OutcomeCompleted means it ended normally.
	OutcomeCompleted Outcome = "completed"
	// OutcomeStopped means a stop ended it.
	OutcomeStopped Outcome = "stopped"
	// OutcomeFailed means it ended with an error.
	OutcomeFailed Outcome = "failed"
	// OutcomeInterrupted means the system cut off a main-thread turn. Only
	// the daemon uses it; the adapter never reports it.
	OutcomeInterrupted Outcome = "interrupted"
)

// ErrorType is one of the shared error types in section 4.2.
type ErrorType string

const (
	// ErrorModelUnavailable is model_unavailable (section 4.2).
	ErrorModelUnavailable ErrorType = "model_unavailable"
	// ErrorRateLimited is rate_limited (section 4.2).
	ErrorRateLimited ErrorType = "rate_limited"
	// ErrorAuthFailed is auth_failed (section 4.2).
	ErrorAuthFailed ErrorType = "auth_failed"
	// ErrorContextTooLong is context_too_long (section 4.2).
	ErrorContextTooLong ErrorType = "context_too_long"
	// ErrorHarnessFailed is harness_failed (section 4.2).
	ErrorHarnessFailed ErrorType = "harness_failed"
)

// ErrConversationLost is returned by Open when the harness cannot go on with
// Options.Conversation (section 4.5).
var ErrConversationLost = errors.New("conversation lost")

// ErrPermissionModeUnsupported is why a harness refuses a permission mode
// that it does not have (section 6.5).
var ErrPermissionModeUnsupported = errors.New("permission mode unsupported")

// ErrUnsupported is why a harness refuses a setting that it does not have,
// such as a small model on Codex or rules on Pi, and what StopThread returns
// for a Claude Code workflow agent.
var ErrUnsupported = errors.New("unsupported")

// ErrEffortUnsupported is why a harness refuses an effort that the model
// does not offer.
var ErrEffortUnsupported = errors.New("unsupported reasoning effort")

// ErrEnded means that the harness process has ended or is about to, and took
// nothing of the call.
var ErrEnded = errors.New("the harness process has ended")

// ErrTurnRunning is the answer to a message for a new turn while the harness
// runs a turn that it began itself.
var ErrTurnRunning = errors.New("a turn of the harness's own is running")

// RefusedError is the answer to a message that the harness does not take at
// this moment. The message stays queued for the next turn (section 3.4).
type RefusedError struct {
	// Reason is the harness's reason, for example that the turn cannot be
	// steered during a review or a compaction.
	Reason string
}

// Error returns the refusal as text.
func (e *RefusedError) Error() string { return "refused: " + e.Reason }
```

---

## 7. Configuration

### 7.1 The agent's config and the session's own

A session runs its agent's config, with the session's own config on top:

| Source | What it is | Changed by |
| --- | --- | --- |
| The agent's config | `config` in the `paddock.yaml` of the agent's live version (351 §2.2). Every session of the agent runs it | A commit: the agent's own, or the developer's, whose writes to the agent's config route each make one (351 §12.1) |
| The session's own config | What holds for this session alone, for any Config field. It is not in the agent's directory | The request that creates the session, and then the session's config route (264 §3.8) |

- **How the two merge.** Field by field; what the session sets covers what the agent sets:
  - The single-valued fields (model, small model, effort, speed, permission mode, question timeout) and the rules are taken whole from the session when it sets them, and else from the agent. Rules are not merged rule by rule.
  - Env merges per key. A session clears a key by setting it to the empty string.
  - Each list (MCP servers, plugins, marketplaces, skills) merges per entry name, and an entry with a new name is added. The agent's config holds only **full entries**, the whole spec with its `enabled` flag. A session's own entry is a full entry, which takes the place of the agent's, or an **enabled-only entry** `{name, enabled}`, which only turns the agent's entry of that name on or off. Enabled-only entries exist for MCP servers, plugins and skills; a marketplace has no `enabled` flag.
  - An enabled-only entry leaves the definition to the agent, so a later change to it takes effect with the switch kept: a commit that changes an MCP server's URL reaches a session that turned that server off, which keeps it off.
  - An enabled-only entry whose name is not in the agent's config acts on nothing: the merged config has no entry of that name, and the harness gets none. The entry stays in the session's own config, is never removed by itself, and acts again once the agent's config has the name again.
  - A session cannot drop a key or an entry that the agent sets. It turns an MCP server, plugin or skill off with an entry of its own whose `enabled` is false, full or enabled-only. Removing its own entry, of either form, lets the agent's entry take effect again; it does not turn the entry off.
- **A change of the agent's config keeps the sessions' own values**, so a value a person chose in a session is never replaced behind them. For example, with model A on the agent and model B on one session, a commit that sets model C keeps that session on B, and the sessions with no model of their own run C. The agent's config route takes a parameter, `resetSessions`, that also clears each session's own value at every field and entry name the call changes, enabled-only entries included: the session on B then runs C. It is off by default. Each session whose own config it changes gets a `session.config.updated` in the same append.
- **The harness's actual state is the source of truth.** The config says what the harness should run; its facts (section 6.2) say what it actually runs. Where the two differ, the fact wins.
- **The harness.** A session runs the harness its creation names, or the `harness` its agent's live version names when it names none (section 2.1). It is fixed for the session's life, so it is not part of the Config type, and `session.lifecycle.created` records it. Every base image supports all four harnesses. A Config field that a session's harness cannot carry, such as a small model on a Codex session or rules on a Pi session, fails for that change only, in that session's `session.config.applied` (section 7.5); the agent's other sessions are not affected.
- **Native.** The merged config must name a model and explicitly set permission mode `bypass` for Native to run. Neither is inferred from the harness choice or an earlier turn. When the merged mode is no longer `bypass`, the adapter withdraws permission even if the replacement mode is unsupported. With that grant, tools run without per-call approval. Native has no rule engine, fast speed, small model, plugins or marketplaces (262 §4.5).
- **Secrets.** `paddock.yaml` lists the names of the secrets the agent uses, and nothing else about them. A secret itself, its value and its optional hosts, is set by the developer and is part of neither config (265 §4). A listed name without a value does not hold up a commit: its output says that only the developer can set the value (351 §3.2).
- **Instructions and memory** are files of the agent's directory that every session shares (351 §2.3). They are not part of the Config type, and no adapter call applies them: the daemon writes them into the user-level memory file of each session's own home (351 §2.4, 262 §6.11).
- **The system prompt.** A session may be created with a system prompt. It is fixed when the session is created and cannot be changed afterwards, so it is no fact and not part of the Config type (section 7.2). The daemon hands it to the harness each time one opens for the session (section 6.2). It is stored with the session and handed to the harness, but no event records its text: `session.lifecycle.created` and `session.config.updated` do not carry it.

### 7.2 The Config type

The config is everything paddock tells the harness to run, plus how long a question may wait for its answer. It is one Go struct. The harness is given all of it but `AskUserTimeout` (section 6.2), and says of each field what it runs now (section 10.3). `AskUserTimeout` is not sent to the harness: the gateway reads it to time questions (section 8.2). The struct reuses the types of section 6.5.

```go
// Config is the config of one session: the agent's config and the session's
// own merged into what the session's harness should run (section 7.1). The
// agent's config is a Config too, holding the fields paddock.yaml sets; the
// session's own is a LayerConfig. A field that neither sets is nil or
// empty. Section 7.3 covers removal of a previous setting.
type Config struct {
	// Model is the main thread's model. When neither the agent nor the
	// session sets one, the external CLIs keep their model. Native requires
	// an explicit model (section 7.1).
	Model *string
	// SmallModel is the model behind the harness's small-model alias, Claude
	// Code's haiku. Codex, Pi and Native have no small model.
	SmallModel *string
	// Effort is how much the main thread's model reasons.
	Effort *Effort
	// Speed is the main thread's model speed. Pi and Native have only
	// standard.
	Speed *Speed
	// PermissionMode is what the harness may do without asking.
	PermissionMode *PermissionMode
	// Rules are the allow and deny rules for tool calls. Pi and Native have
	// no rule system.
	Rules *Rules
	// Env is the environment variables the config manages. Only these keys
	// are compared and changed; every other variable in the harness's
	// environment, such as PATH and HOME, is left untouched (section 7.3).
	Env map[string]string
	// MCPServers are the MCP servers, each with its enabled flag.
	MCPServers []MCPServerConfig
	// Plugins are the plugins, each with its enabled flag.
	Plugins []PluginConfig
	// Marketplaces are the plugin marketplaces that Plugins are installed
	// from. Pi and Native have no marketplaces.
	Marketplaces []MarketplaceConfig
	// Skills are the skills, each with its enabled flag.
	Skills []SkillConfig
	// AskUserTimeout is how long a question waits for its answer, in
	// seconds, before it is answered with the empty answers (section 8.2). nil
	// when it is not set; the timeout is then 24 hours. It is not harness
	// config: the gateway reads it, and the daemon never applies it.
	AskUserTimeout *int64
}

// LayerConfig is a session's own config (section 7.1): the fields the
// session sets. Each field means what the Config field of the same name
// means. Only MCPServers, Plugins and Skills differ: each of their entries
// is a full entry or an enabled-only entry.
type LayerConfig struct {
	Model          *string
	SmallModel     *string
	Effort         *Effort
	Speed          *Speed
	PermissionMode *PermissionMode
	Rules          *Rules
	Env            map[string]string
	MCPServers     []LayerMCPServer
	Plugins        []LayerPlugin
	Marketplaces   []MarketplaceConfig
	Skills         []LayerSkill
	AskUserTimeout *int64
}

// LayerMCPServer is one entry of a LayerConfig's MCPServers: exactly one of
// Full and EnabledOnly is set. In JSON it is that entry itself, so a list
// holds full entries and enabled-only entries side by side; an entry with
// only name and enabled is an enabled-only entry. LayerPlugin and LayerSkill
// are the same for a PluginConfig and a SkillConfig.
type LayerMCPServer struct {
	// Full is a full entry: the whole spec with its enabled flag.
	Full *MCPServerConfig
	// EnabledOnly is an enabled-only entry.
	EnabledOnly *EnabledOnlyEntry
}

// EnabledOnlyEntry is an entry of a LayerConfig's MCPServers, Plugins or
// Skills that sets only the enabled flag of an entry of the agent's config
// (section 7.1).
type EnabledOnlyEntry struct {
	// Name is the name of the entry in the agent's config.
	Name string
	// Enabled is the flag the session sets.
	Enabled bool
}
```

`paddock.yaml` holds more than `config` (351 §2.2): the instructions, the setup script, the default harness, the names of secrets and the inbox entries. None of it is part of Config, and none is sent to the adapter. Secrets are not part of `Env`; how they reach the harness is 265 §4.

### 7.3 How a change is applied

When a session starts, each time the daemon opens the session's harness, and whenever the agent's live version or the session's own config changes, the daemon:

1. merges the two into the session's desired Config, by the rule of section 7.1;
2. gives it to the harness, whole: to a new process as it opens, to a running one with `Set` (section 6.2);
3. writes `session.config.applied` with the version it took the agent's config from, the desired Config whole, what the harness had where it was not so, and what it refused (section 7.4). After a harness that ended because its session was idle, it writes this only when there is news (262 §6.8).

- **A new version is taken over at the next turn at the latest**, once its trial has shown that it starts (351 §3.4, §9). The session writes `session.config.applied` when it takes a version over, also when nothing changes for it, so the log says which version each session runs.
- **The flow runs at every open, including when the conversation goes on.** What the harness's files still hold of earlier settings, and the config has no more, is taken out then (262 §6.8).
- **Check every new main turn the daemon starts.** Before sending input or a manual compaction, the daemon gives the harness the settings once more, which puts back what somebody else changed. The turn starts only when the harness refuses none of these: the main and small models, the effort, the permission mode and the `rules`. A harness with no small-model slot (`ErrUnsupported`) needs neither the setting nor a route for it. On a model endpoint the daemon also checks the routes of those models, including the one that Codex runs when no model was configured (section 4.2). Neither a harness-origin turn nor a delivery into an open turn starts a new turn here. A harness can make other requests, including automatic compaction, on its own settings.
- **A refused permission mode and refused rules hold the next new main turn.** It does not start (section 4.2): its error is `config.permissionMode: ` or `config.rules: ` and the adapter's message, one line for each of the two. This holds for every mode, `bypass` included, and on every harness: Pi has only `bypass`, so a Pi session starts no turn in another one. A harness without rules (`ErrUnsupported`) needs none: `session.config.applied` has them as refused, and the turn starts. What runs without a new main turn, such as a child thread or a turn the harness begins by itself, goes on in the mode and under the rules that the harness had, and proves no new version (351 §9).
- **The model is applied first.** An effort applies only once the target model is confirmed, and only when that model offers the level. Only a level the config sets is required; removing a session's own value can expose the agent's. Taking an effort out is a removal, not a request to disable reasoning; Codex starts anew for it, and the turns until then keep the level (262 §4.3). The speed is checked against the current model but a speed failure does not block a start.
- **A message waits for a config change.** A batch starting a new turn waits for the session's apply. A failed change without a waiting batch does not create a turn.
- `AskUserTimeout` is not given to the harness: the gateway reads it from the merged config.
- A list entry (an MCP server, plugin, marketplace or skill) is removed only when the merged config no longer has it: a commit took it out of `paddock.yaml`, or the session removed its own. An enabled-only entry whose name the agent's config does not have adds nothing (section 7.1). Entries the harness has from elsewhere, such as built-in skills, are left alone.
- **Env works the same way, per key.** Only the keys that the config manages are compared: those it sets, and those it no longer sets, which are unset. Every other variable, such as PATH and HOME, is left untouched. What `session.config.applied` says the harness had at `env` holds only the keys that differed.
- **Afterwards the facts are the source of truth**, whether a change succeeded or failed.
- **Only this flow changes the settings** (section 6.1 principle 8), so what the harness changed by itself in between is put back at the next apply, and recorded there as what it had.
- A change that needs a new process waits until no turn, child thread or task is running (section 6.1 principle 7). When nothing runs it is in force at once, and otherwise as soon as the last of them has ended, not only with the next message.
- When each change takes effect is the adapter's business. Appendix A.5 lists the timing for the external CLIs; 262 §4.5 covers Native.

### 7.4 Config events

| Event | Meaning | data |
| --- | --- | --- |
| agent.commit.accepted | The agent has a new live version. When the commit changed `config`, its sessions apply it | `{commit, previous, message, author, files}` |
| session.config.updated | The session's own config changed, at any of its fields | `{from, to}`, each the session's own config whole |
| session.config.applied | The session took over a version or applied a change of its own config | `{commit, config, had, refused}` |

What a commit changed in the agent's config is in the commit itself: `agent.commit.accepted` names the files, and the difference is read with the commit (351 §12.1). Full shapes are in section 9.

**The session's own config, before and after.** `from` and `to` of `session.config.updated` are the session's own config (a LayerConfig), whole, with its enabled-only entries. What changed is the difference of the two.

**What the harness runs.** `config` of `session.config.applied` is the desired Config, whole but for `askUserTimeout`, which is null there, so the session's latest such event says what it runs from then on, but for what `refused` names. `had` says what was there before, and `refused` why the harness did not take a setting, both by **field path**, a path into the Config type in the camelCase names of its fields:

- a single-valued field is its name: `model`, `smallModel`, `effort`, `speed`, `permissionMode`, `rules`, `env`;
- one entry of a list is the list's name and the entry's name: `mcpServers.github`, `plugins.formatter`, `marketplaces.team`, `skills.review`.

`had` has a path for each setting that was not as `config` says, with the value that the harness had before the apply, in the Config's shape, and `null` where the harness had nothing. So a setting that is new is `null` in `had`, one that changed has its old value there, and one that is gone is in `had` and not in `config`. What the harness changed by itself is there too: an apply that puts a setting back has the harness's own value in `had`, though the config wanted is the same as before. An empty `had` says that nothing had to change. For a harness that starts, `had` is what the session's last such event said it had, and nothing before the first one.

A skill is named without its `files` in `from`, in `config` and in `had`. What `had` shows of a secret's variable and of an MCP server is 265 sections 4.6 and 4.7.

### 7.5 Failure examples

| Example                                                                                      | Recorded                                                                                                         | In effect afterwards                            |
| -------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------- | ----------------------------------------------- |
| A commit names a launch setting on which the harness does not start | `agent.commit.start_failed` for each attempt, then `agent.commit.rolled_back` (351 §9) | The last good version |
| The setup script fails in a new sandbox | `agent.setup.failed` | The live version; the agent works without what the script would have prepared |
| A session sets a model that Claude Code rejects | `session.config.applied` with the setting in `refused`; the session's next turn ends `failed` (`model_unavailable`) with that error, before the harness is asked | The previous model, on which no turn starts |
| A Pi session sets permission mode `workspace`, which Pi does not have | `session.config.applied` with the setting in `refused`; the session's next turn ends `failed` (`harness_failed`) with that error, before the harness is asked | `bypass`, in which no turn starts |
| A Claude Code session on Haiku 4.5 sets permission mode `auto`, which Claude Code does not have on that model | The same | The previous mode, in which no turn starts |
| The agent's config sets a small model; the agent has a Claude Code session and a Codex session | The Claude Code session's `session.config.applied` takes it; the Codex session's has it in `refused` | The small model in the Claude Code session only |
| A Native session changes from `bypass` to `workspace` | `session.config.applied` with the setting in `refused`; the next start fails with `harness_failed` | No permission to run |
| A Codex session gets a deny rule in Claude Code's notation, or one without a decision | `session.config.applied` with the setting in `refused`, which ends with Codex's own message about the rule; the session's next turn ends `failed` (`harness_failed`) with that error, before the harness is asked | The previous rules, on which no turn starts |
| A Pi session sets speed `fast`                                                               | `session.config.applied` with the setting in `refused`                                                            | `standard`                                      |
| A Claude Code session on Haiku sets speed `fast`                                             | `session.config.applied` with the setting in `refused`                                                            | `standard`                                      |
| A Codex session on gpt-5.5 sets effort `max` | `session.config.applied` with the setting in `refused`; the next new turn fails with `harness_failed` if the level still cannot be applied | No new input runs at a substituted level |
| An added MCP server fails to start                                                           | `session.config.applied` succeeds; `session.harness.changed` shows the server as `failed`                        | The config, with that server failing            |

---

## 8. Human in the loop

An agent reaches a person in two ways:

- **Requests** that the agent sends out itself, answered by a message (section 8.1). The application defines them, and paddock never reads them.
- **Questions** the harness itself asks a person in the middle of a turn, such as Claude Code's AskUserQuestion (section 8.2). paddock carries the question and its answer, and records both in the log.

None of the three permission modes (section 6.5) asks a person for a permission. Codex raises no approval requests under them. Claude Code's `can_use_tool` requests do occur, because Claude Code is started with `--permission-prompt-tool stdio` for AskUserQuestion (section 8.2), but the adapter answers every one of them at once, except AskUserQuestion, and never puts one to a person: under `workspace` it allows the calls of MCP tools that no rule asks for, and it denies all others. paddock has no approvals of its own: an approval is a request of section 8.1.

### 8.1 Requests

A request goes out in a call that the agent makes, and its answer comes back as a message. The application defines both.

1. **The agent sends.** It calls an API of the application, or writes to where people read, such as an issue or a chat (section 3.1).
2. **The agent does not wait.** The turn ends as usual, and the agent can do other things.
3. **The answer is a new message.** The application sends it to the session through the API, or it arrives at one of the agent's inbox entries, whose function sends it on (section 3.1). Section 3.4's rules handle it: it goes into the running main-thread turn if one is running, and otherwise starts a new turn.

For example, an agent sends an approval request and ends its turn; the approval arrives later as a message.

- paddock never reads the request or the answer.
- Who answers, and how, is the application's concern.

### 8.2 Questions

Each harness can ask the user a question in the middle of a turn and wait for the answer. A question offers options, allows a typed answer, or both, and the turn stays open until the harness has its answer. paddock carries these questions to a person and the answers back. They are questions only: a harness's permission requests are never put to a person (section 8).

**Where questions come from.** Each harness asks in its own way, and its adapter reports every question the same way (section 6.3):

| Harness     | Source                                                                                                                                                                                                                                                                                                                                      |
| ----------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Claude Code | The AskUserQuestion tool. Its call reaches the adapter as a `can_use_tool` control request, which Claude Code sends only when it is started with `--permission-prompt-tool stdio`; the adapter always starts it so. This works under `bypassPermissions`; `dontAsk` denies the call, which is why `workspace` does not use it (section 6.5) |
| Codex       | The `item/tool/requestUserInput` request                                                                                                                                                                                                                                                                                                    |
| Pi          | Pi has no question tool of its own, so its adapter gives it one: a built-in tool, `ask_user`                                                                                                                                                                                                                                                |
| Native      | The built-in `AskUser` tool on `main` only (262 §4.5) |

**Questions are not messages.** They do not go through the session's queue. Two events record them, both on the thread and turn that asked:

1. **Asked.** The daemon writes `session.question.asked` with the questions (section 9.5.16). Its event id is the question request's id. The request is **pending** from then on.
2. **Answered.** `session.question.answered` records the answers and who gave them (section 9.5.17), with `by`:
   - `user`: a person answered through the answer API (264 §6). Answers arrive only through that API, never as a message.
   - `dismissed`: a person dismissed the request, for example by closing it. Every question gets the empty answer, no option and no text.
   - `timeout`: no answer came within the session's `askUserTimeout` (section 7.2; 24 hours when it is not set). The gateway times each pending request. On expiry it writes the empty answer for every question, and wakes the sandbox when it sleeps.

   The request is answered once. A second answer is refused (409 in the API) and writes nothing.

3. **Passed to the harness.** The daemon gives the answers to the harness through `AnswerQuestion`, and the turn goes on. What the harness then does with them, such as a tool result, is recorded as usual (`message.created`).

**When the turn ends first.** A stop, an interruption or any other end of the turn while a request is pending ends the request: it cannot be answered (409 in the API), and no event is written for it. There is no cancelled event. A request is therefore pending while it has no `session.question.answered` and its turn is open: the turn has no `session.turn.ended`, and, for a child thread's turn, the system has not killed it (a child thread's turn killed by the system gets no end event, section 5.4 rule 4). The session resource lists the pending ones (section 10.3).

**Waiting does not keep the sandbox awake.** A person may take hours to answer. While the only open thing in a session is a pending question, the session is not work, and the sandbox may sleep (section 5.1). Where the provider's pause keeps the sandbox's memory, the harness still waits when the sandbox wakes, and the answer wakes it. A cold boot or a rollback instead interrupts the turn under the rules of section 5.3 (section 5.4 rule 14), and on a provider whose pause keeps no memory every wake is a cold boot (395 §5.4).

### 8.3 How the harnesses wait

Observed behaviour of Claude Code 2.1.300, Codex 0.162.1 and Pi 1.6.1, for the requests a harness raises itself. Neither Claude Code nor Codex has a timeout of its own, and neither re-asks after a process death (Pi raises no requests). The missing timeout is why the gateway times questions itself (section 8.2).

|                                | Claude Code                                                                                                       | Codex                                                                                                                                                                                                                               | Pi                                      |
| ------------------------------ | ----------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------- |
| Permission requests            | `control_request can_use_tool`, only with `--permission-prompt-tool stdio` and an asking mode                     | JSON-RPC requests (`item/commandExecution/requestApproval`, `item/fileChange/requestApproval`, `item/permissions/requestApproval`, `item/tool/requestUserInput`, `mcpServer/elicitation/request`) under `untrusted` or `on-request` | None; the adapter accepts only `bypass` |
| Turn while waiting             | Blocked; nothing is streamed                                                                                      | Blocked (the next model call waits); the model stream continues and later calls can ask too                                                                                                                                         | —                                       |
| Parallel requests              | One at a time for unsafe tools; concurrent for safe tools and subagents                                           | Concurrent for parallel `exec_command`; `apply_patch` serial                                                                                                                                                                        | —                                       |
| New user message while waiting | Queued and folded into the same turn after the answer; `priority:"now"` cancels the request and starts a new turn | `turn/steer` (or `turn/start`) is queued into the same turn; nothing is cancelled                                                                                                                                                   | —                                       |
| Interrupt while waiting        | Request cancelled (`control_cancel_request`), rejection tool result; a late answer is ignored silently            | Turn `interrupted`, request resolved; a late answer is only logged                                                                                                                                                                  | —                                       |
| Timeout                        | None (700 s tested)                                                                                               | None (900 s tested)                                                                                                                                                                                                                 | —                                       |
| Subagents / child threads      | Same stdout, with `agent_id` = `task_id`                                                                          | Same connection, with the child's `threadId`                                                                                                                                                                                        | —                                       |
| Answer scope                   | Allow once; `updatedPermissions` (session or settings files); `updatedInput`                                      | `accept`; `acceptForSession` (memory); exec-policy / network amendments (rules file); `decline` (turn goes on); `cancel` (turn ends interrupted)                                                                                    | —                                       |
| Process death                  | Not re-asked; on resume a synthetic "Tool call interrupted…" result; stdin EOF denies and the turn goes on        | Not re-asked after death; while the server lives, `thread/resume` replays the same request                                                                                                                                          | —                                       |
| Re-attach while alive          | `initialize` returns `pending_permission_requests`                                                                | `thread/resume` replays pending requests                                                                                                                                                                                            | —                                       |

---

## 9. Events

### 9.1 Rules

0. **The agent is the first reader** (section 1.3). Every event must make sense to the agent on its own. The agent can read its whole agent's log, not only the current session's. Reading other agents' logs is not supported; it can be added later without conflict.
1. **One log per agent.** Append-only and immutable; `seq` has no gaps. Every event lives in its agent's log; `sessionId`, `threadId` and `turnId` only decide where it is shown.
   - **The events a session shows** are every event of that session, and the agent-level events (those without a `sessionId`) appended after the session was created, that is, with a `seq` greater than the `seq` of its `session.lifecycle.created`. Earlier agent-level events are not among them. This governs only what a session shows: the log stays complete, and the agent itself reads its whole log (rule 0). It is a filter of the log, not the session view of section 10.5.
2. **Two layers.**
   - **Global events** are the types stored in the log. They say what happened in the system and never look inside a message body or an inbox payload.
   - **Business message kinds** live inside a message (section 3.2); the session interprets them. Adding a kind never changes the event catalog.
3. **Message vs session event.** A message is content with an author. A session event is something that happens and has no author: compaction, an error, a thread, a turn, a task, a config change, a harness change, a question asked or answered.
4. **Containment:** message ⊂ turn ⊂ thread ⊂ session ⊂ agent. Nothing is appended to a turn after its `session.turn.ended`.
5. **Every observable state change is an event**, except the end of child threads and tasks that an event about something else takes down (section 5.4 rule 4), which the session view derives from that event (section 10.5.5); what a session's deletion ends (section 9.5.2), which the session view derives from `session.lifecycle.deleted`; and sandbox access (section 5.6), which is outside the log. The facts on the agent and session resources and the session view are derived from the log, except the parts that section 10 reads in real time or takes from what the daemon reports.
6. **No "unknown" in stored data.** An unmapped harness event becomes `session.harness.emitted`; an unmapped tool becomes `tool: "other"` with its `rawName`.
7. **Live-only, never stored:** `message.partial` (the whole text or reasoning so far of a message being generated) and `message.progress` (tool progress). They are pushed live and use the same envelope without `id` and `seq` (sections 9.6.5 and 9.6.6).
8. **A value the harness doesn't report is `null`.** It is never estimated.
9. **Clients must accept types and kinds they don't know.**
10. **Names follow `domain.object.verb`.** Three domains: `agent`, `session`, `message`.

### 9.2 Catalog

The stored events come first. The two live-only events, both in `message`, are listed after them and are never written to the log (rule 7).

| Event                     | Meaning                                                                                                              | Written by                                                             | data                          |
| ------------------------- | -------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------- | ----------------------------- |
| agent.lifecycle.created   | The agent was created; its log begins                                                                                | api                                                                    | `AgentLifecycleCreatedData`   |
| agent.lifecycle.deleted   | The agent was deleted; its log ends                                                                                  | api                                                                    | `AgentLifecycleDeletedData`   |
| agent.commit.accepted     | A commit is the agent's live version                                                                                 | gateway                                                                | `AgentCommitAcceptedData`     |
| agent.commit.rejected     | A commit the agent pushed was refused                                                                                | gateway                                                                | `AgentCommitRejectedData`     |
| agent.commit.start_failed | One attempt to start a new version ended without a word from the model                                               | daemon                                                                 | `AgentCommitStartFailedData`  |
| agent.commit.rolled_back  | A version that did not start was replaced by the last good one's files                                               | gateway                                                                | `AgentCommitRolledBackData`   |
| agent.template.available  | The agent's template has a newer version                                                                             | gateway                                                                | `AgentTemplateAvailableData`  |
| agent.setup.completed     | The setup script ran in a new sandbox                                                                                | daemon                                                                 | `AgentSetupCompletedData`     |
| agent.setup.failed        | The setup script failed in a new sandbox                                                                             | daemon                                                                 | `AgentSetupFailedData`        |
| agent.sandbox.slept       | The sandbox was paused because the agent was quiet                                                                   | runtime                                                                | `AgentSandboxSleptData`       |
| agent.sandbox.woke        | The wake finished and the daemon connected                                                                           | runtime                                                                | `AgentSandboxWokeData`        |
| agent.sandbox.lost        | The sandbox is proven gone                                                                                           | runtime                                                                | `AgentSandboxLostData`        |
| agent.sandbox.recreated   | The user replaced the sandbox with an empty one                                                                      | api                                                                    | `AgentSandboxRecreatedData`   |
| agent.sandbox.failed      | paddock stopped trying to run the sandbox: the deployment refused it, or its daemon stayed hung (section 5.2)        | runtime                                                                | `AgentSandboxFailedData`      |
| agent.sandbox.rolled_back | A wake found the sandbox on an older snapshot                                                                        | runtime                                                                | `AgentSandboxRolledBackData`  |
| agent.sandbox.rebooted    | The sandbox's processes were restarted and its disk kept                                                             | runtime; or the new daemon, for a cold boot the runtime did not record | `AgentSandboxRebootedData`    |
| agent.daemon.upgraded     | The daemon runs a new version                                                                                        | gateway                                                                | `AgentDaemonUpgradedData`     |
| agent.inbox.opened        | An entry of the inbox takes events from here on                                                                      | gateway                                                                | `AgentInboxOpenedData`        |
| agent.inbox.closed        | An entry was taken out, or its one run is done                                                                       | gateway                                                                | `AgentInboxClosedData`        |
| agent.inbox.connect_failed | An entry's source could not register with its platform, or unregister                                                | gateway                                                                | `AgentInboxConnectFailedData` |
| agent.inbox.received      | A request to an entry, or a run of its schedule, is stored and waits for the entry's function                        | gateway                                                                | `AgentInboxReceivedData`      |
| agent.inbox.handled       | The function ran for an event, and its messages are queued                                                           | gateway                                                                | `AgentInboxHandledData`       |
| agent.inbox.failed        | A run of the function failed, and none of its messages was sent                                                      | gateway                                                                | `AgentInboxFailedData`        |
| agent.inbox.rejected      | A request over a size limit was refused                                                                              | gateway                                                                | `AgentInboxRejectedData`      |
| agent.inbox.dropped       | Stored events were given up                                                                                          | gateway                                                                | `AgentInboxDroppedData`       |
| agent.metadata.updated    | The agent's app metadata changed; never sent to the harness                                                          | api                                                                    | `AgentMetadataUpdatedData`    |
| session.lifecycle.created | The session was created                                                                                              | api; gateway for a function's message, `session_send` and its own notices | `SessionLifecycleCreatedData` |
| session.lifecycle.deleted | The session was deleted                                                                                              | api                                                                    | `SessionLifecycleDeletedData` |
| session.config.updated    | The session's own config changed: the desired value, which takes effect with the next `session.config.applied`       | api                                                                    | `SessionConfigUpdatedData`    |
| session.config.applied    | The session took over a version of the agent's directory, or a change of its own config                              | daemon                                                                 | `SessionConfigAppliedData`    |
| session.metadata.updated  | App metadata changed; never sent to the harness                                                                      | api                                                                    | `SessionMetadataUpdatedData`  |
| session.thread.started    | A thread started                                                                                                     | daemon                                                                 | `SessionThreadStartedData`    |
| session.thread.ended      | A thread ended                                                                                                       | daemon                                                                 | `SessionThreadEndedData`      |
| session.thread.killed     | A child thread is gone, and nothing else in the log shows it (rule 6 of section 10.5.5)                              | daemon; gateway when that daemon is gone                               | `SessionThreadKilledData`     |
| session.turn.started      | A thread began a turn                                                                                                | daemon                                                                 | `SessionTurnStartedData`      |
| session.turn.ended        | The turn ended                                                                                                       | daemon; gateway when no daemon comes back (section 4.4), and in a fork (509 §5) | `SessionTurnEndedData`        |
| session.run.ended         | One harness run inside a main-thread turn ended: Claude Code's `result` line                                         | daemon                                                                 | `SessionRunEndedData`         |
| session.model_message.stopped | The harness reported a stop reason for one model message                                                        | daemon                                                                 | `SessionModelMessageStoppedData` |
| session.task.started      | A background task started                                                                                            | daemon                                                                 | `SessionTaskStartedData`      |
| session.task.ended        | The background task ended                                                                                            | daemon                                                                 | `SessionTaskEndedData`        |
| session.task.killed       | A task is gone, and nothing else in the log shows it (rule 6 of section 10.5.5)                                      | daemon; gateway when that daemon is gone                               | `SessionTaskKilledData`       |
| session.context.compacted | The harness compacted the context                                                                                    | daemon                                                                 | `SessionContextCompactedData` |
| session.error.raised      | A session-level error appeared                                                                                       | daemon                                                                 | `SessionErrorRaisedData`      |
| session.harness.changed   | The harness reported its environment changed                                                                         | daemon                                                                 | `SessionHarnessChangedData`   |
| session.harness.emitted   | An unmapped harness event, passed through                                                                            | daemon                                                                 | `SessionHarnessEmittedData`   |
| session.question.asked    | The harness asked a person one or more questions and waits for the answers                                           | daemon                                                                 | `SessionQuestionAskedData`    |
| session.question.answered | The questions were answered, dismissed or timed out                                                                  | api; gateway for a timeout                                             | `SessionQuestionAnsweredData` |
| message.queued            | An incoming message was handed to a session                                                                          | api; gateway for a function's message, `session_send` and its own notices; daemon for the other notices | `MessageQueuedData`           |
| message.accepted          | The session consumed the message                                                                                     | daemon                                                                 | `MessageAcceptedData`         |
| message.cancelled         | Cancelled while still queued; never enters the context                                                               | daemon; gateway in a fork (509 §5)                                     | `MessageCancelledData`        |
| message.created           | The model or a tool produced a message                                                                               | daemon                                                                 | `MessageCreatedData`          |

**Live-only events: pushed live, never stored.**

| Event            | Meaning                                                         | Pushed by                                 | data                  |
| ---------------- | --------------------------------------------------------------- | ----------------------------------------- | --------------------- |
| message.partial  | The whole text or reasoning so far of a message being generated | daemon, from the pieces the adapter reports | `MessagePartialData`  |
| message.progress | Progress of one running tool call                               | daemon, from the output the adapter reports | `MessageProgressData` |

### 9.3 Envelope

Every event in the log is one `Event`. Its `Data` holds the event's data, whose Go type the catalog names (section 9.2).

```go
// Event is one event in an agent's log. Every stored event has an ID and a
// Seq. Live-only events (section 9.1 rule 7) use the same envelope with
// neither.
type Event struct {
	// ID is globally unique: evt_ followed by a ULID. Required on every
	// stored event; absent on live-only events.
	ID string `json:"id,omitempty"`
	// Seq is the event's position in the agent's log. It starts at 1 and
	// has no gaps. Required on every stored event; absent on live-only
	// events.
	Seq int64 `json:"seq,omitempty"`
	// Type is the event's name, domain.object.verb.
	Type string `json:"type"`
	// AgentID is the agent.
	AgentID string `json:"agentId"`
	// SessionID is the session. nil for agent-level events.
	SessionID *string `json:"sessionId"`
	// ThreadID is the thread: main for the main thread; for a child
	// thread, the harness's own id. nil when the event belongs to no
	// thread.
	ThreadID *string `json:"threadId"`
	// TurnID is paddock's id for the turn that the event belongs to. The
	// start of a child thread belongs to the turn it began in. nil when the
	// event belongs to no turn.
	TurnID *string `json:"turnId"`
	// Actor is who caused the event.
	Actor Actor `json:"actor"`
	// Cause is the ID of the event that caused this one. nil when no event
	// caused it.
	Cause *string `json:"cause"`
	// OccurredAt is when it happened, on the writer's clock.
	OccurredAt time.Time `json:"occurredAt"`
	// RecordedAt is when it was appended, on the gateway's clock. It is
	// ordered like Seq.
	RecordedAt time.Time `json:"recordedAt"`
	// Data is the payload: the data type the catalog names for Type
	// (section 9.2).
	Data json.RawMessage `json:"data"`
}

// Actor is who caused an event. The credential a request used is not
// recorded in the log.
type Actor struct {
	// Kind is the kind of actor.
	Kind ActorKind `json:"kind"`
	// ID is the actor's id, such as a user id. nil when the actor has none.
	ID *string `json:"id"`
	// Name is the actor's display name. nil when the actor has none.
	Name *string `json:"name"`
}

// ActorKind is the kind of actor that caused an event.
type ActorKind string

const (
	// ActorUser is a person: one who sends a message, changes the model or
	// presses stop.
	ActorUser ActorKind = "user"
	// ActorService is a program holding a deployment credential, recorded
	// as the identity the deployment's auth plugin returns for it, such as
	// the code app backend renaming a session.
	ActorService ActorKind = "service"
	// ActorExternal is an inbox entry of the agent, by its name as the ID:
	// what its function sends, on a webhook or on a schedule.
	ActorExternal ActorKind = "external"
	// ActorAgent is the agent itself, its model or its harness: a reply, a
	// tool call, a commit. On a message one session sends to another, the ID
	// is the sending session's.
	ActorAgent ActorKind = "agent"
	// ActorSystem is paddock itself: sleep, wake, continuation notices.
	ActorSystem ActorKind = "system"
)
```

**Example:**

```json
{
  "id": "evt_01JEXAMPLE0000000000000000",
  "seq": 1042,
  "type": "session.config.updated",
  "agentId": "agt_01JEXAMPLE",
  "sessionId": "ses_01JEXAMPLE",
  "threadId": null,
  "turnId": null,
  "actor": {
    "kind": "user",
    "id": "usr_01JEXAMPLE",
    "name": "ada"
  },
  "cause": null,
  "occurredAt": "2026-12-03T10:00:00.120Z",
  "recordedAt": "2026-12-03T10:00:00.350Z",
  "data": {
    "from": {
      "model": null,
      "smallModel": null,
      "effort": null,
      "speed": null,
      "permissionMode": null,
      "rules": null,
      "env": {},
      "mcpServers": [],
      "plugins": [],
      "marketplaces": [],
      "skills": [],
      "askUserTimeout": null
    },
    "to": {
      "model": "claude-opus-5-5",
      "smallModel": null,
      "effort": null,
      "speed": null,
      "permissionMode": null,
      "rules": null,
      "env": {},
      "mcpServers": [],
      "plugins": [],
      "marketplaces": [],
      "skills": [],
      "askUserTimeout": null
    }
  }
}
```

**Time format:** RFC 3339 in UTC with exactly millisecond precision and a trailing `Z`, for example `2026-12-03T10:00:00.120Z`. Times inside `data` use the same format.

How `actor` is filled in:

- An event produced directly by an outside request carries the requester as its actor. Which credential the request used (a deployment credential or a client token) is checked when the request arrives and is not recorded.
- A message that an inbox entry's function sends has actor `external` with the entry's name as its id. One that `session_send` sends has actor `agent` with the sending session's id.
- An event caused by another event copies the `actor` of its `cause`, where its section below says so. For example, the `session.turn.ended (stopped)` caused by a user's stop has that user as actor.
- Anything the model or harness does has actor `agent`.
- Anything paddock decides on its own has actor `system`.

**Data types.** Sections 9.4 to 9.6 define one data type per event. They reuse the types of sections 6 and 7 by name. The code blocks of sections 6 and 7 omit some JSON tags; in the log their fields are written under camelCase names, as Config field paths are (section 7.4): the Go name with its first word in lower case and each initialism written as one word, so `CostUSD` is `costUsd`, `MCPServers` is `mcpServers` and `URL` is `url`. A struct embedded in another, such as `ContextUsage` in `LiveContext`, is written as its own fields. The published Go types carry JSON tags that follow this rule.

### 9.4 agent events

These events are about the agent as a whole: its lifecycle, its directory, its sandbox and daemon, its inbox, and its app metadata. They carry no `sessionId`.

| #      | Event                       | Meaning                                                                           |
| ------ | --------------------------- | --------------------------------------------------------------------------------- |
| 9.4.1  | `agent.lifecycle.created`   | The agent was created; its log begins                                             |
| 9.4.2  | `agent.lifecycle.deleted`   | The agent was deleted; its log ends                                               |
| 9.4.3  | `agent.commit.accepted`     | A commit is the agent's live version                                              |
| 9.4.4  | `agent.commit.rejected`     | A commit the agent pushed was refused                                             |
| 9.4.5  | `agent.commit.start_failed` | An attempt to start a new version failed                                          |
| 9.4.6  | `agent.commit.rolled_back`  | A version that did not start was replaced                                         |
| 9.4.7  | `agent.sandbox.slept`       | The sandbox was paused                                                            |
| 9.4.8  | `agent.sandbox.woke`        | The wake finished and the daemon connected                                        |
| 9.4.9  | `agent.sandbox.lost`        | The sandbox is proven gone                                                        |
| 9.4.10 | `agent.sandbox.recreated`   | The user replaced the sandbox with an empty one                                   |
| 9.4.11 | `agent.sandbox.rolled_back` | A wake found the sandbox on an older snapshot                                     |
| 9.4.12 | `agent.sandbox.rebooted`    | The sandbox's processes were restarted and its disk kept                          |
| 9.4.13 | `agent.daemon.upgraded`     | The daemon runs a new version                                                     |
| 9.4.14 | `agent.inbox.received`      | A request, or a run of a schedule, is stored and waits for its function           |
| 9.4.15 | `agent.inbox.rejected`      | A request over a size limit was refused                                           |
| 9.4.16 | `agent.inbox.handled`       | The function ran, and its messages are queued                                     |
| 9.4.17 | `agent.inbox.failed`        | A run of the function failed                                                      |
| 9.4.18 | `agent.inbox.dropped`       | Stored events were given up                                                       |
| 9.4.19 | `agent.metadata.updated`    | The agent's app metadata changed                                                  |
| 9.4.20 | `agent.sandbox.failed`      | paddock stopped trying to run the sandbox                                         |
| 9.4.21 | `agent.template.available`  | The agent's template has a newer version                                          |
| 9.4.22 | `agent.setup.completed`     | The setup script ran in a new sandbox                                             |
| 9.4.23 | `agent.setup.failed`        | The setup script failed in a new sandbox                                          |
| 9.4.24 | `agent.inbox.opened`        | An entry of the inbox takes events from here on                                   |
| 9.4.25 | `agent.inbox.closed`        | An entry was taken out, or its one run is done                                    |
| 9.4.26 | `agent.inbox.connect_failed` | An entry's source could not register with its platform, or unregister             |

---

#### 9.4.1 `agent.lifecycle.created`

**The agent was created; the first event of its log.**

|            |                                          |
| ---------- | ---------------------------------------- |
| Written by | api, when the create-agent API is called |
| actor      | user or service                          |

**Data:** `AgentLifecycleCreatedData`

```go
// AgentLifecycleCreatedData is the data of agent.lifecycle.created. It
// names no harness: each session has its own, the one its creation or the
// agent's live version names (section 7.1).
type AgentLifecycleCreatedData struct {
	// TemplateVersion is the template version whose files the agent begins
	// with (351 §10). nil for a bare agent.
	TemplateVersion *int `json:"templateVersion"`
	// Metadata is the agent's app metadata at creation. Later changes are
	// agent.metadata.updated.
	Metadata map[string]any `json:"metadata"`
}
```

---

#### 9.4.2 `agent.lifecycle.deleted`

**The agent was deleted; the last event of its log.**

|            |                                          |
| ---------- | ---------------------------------------- |
| Written by | api, when the delete-agent API is called |
| actor      | user or service                          |

**Data:** `AgentLifecycleDeletedData`

```go
// AgentLifecycleDeletedData is the data of agent.lifecycle.deleted. It is
// empty.
type AgentLifecycleDeletedData struct{}
```

---

#### 9.4.3 `agent.commit.accepted`

**A commit is the agent's live version from here on (351 §3).**

It is written in the append that stores the commit, together with everything the commit changes at once: the inbox entries it opens and closes, and the sessions' own values that a call with `resetSessions` clears (section 7.1). The agent's first version is one too, written when the agent is created. The event names the files; what changed in them is read with the commit (351 §12.1). A commit that was live before writes nothing when it is pushed again, unless the agent took its branch back behind the live version, which is refused (351 §3.3).

|            |                                                                                                                    |
| ---------- | ------------------------------------------------------------------------------------------------------------------ |
| Written by | gateway                                                                                                            |
| actor      | agent for a commit it pushed; user or service for one made through the API; system for paddock's own               |

**Data:** `AgentCommitAcceptedData`

```go
// AgentCommitAcceptedData is the data of agent.commit.accepted.
type AgentCommitAcceptedData struct {
	// Commit is the commit's git id, all 40 characters.
	Commit string `json:"commit"`
	// Previous is the live version it replaced. Absent for the agent's
	// first, and in a marker of the session view (section 10.5).
	Previous string `json:"previous,omitempty"`
	// Message is the commit's message.
	Message string `json:"message"`
	// Author is who made the commit.
	Author CommitAuthor `json:"author"`
	// Files are the paths it changed in the version before it.
	Files []string `json:"files"`
}

// CommitAuthor is who made a commit.
type CommitAuthor struct {
	// Kind is agent, developer or paddock.
	Kind CommitAuthorKind `json:"kind"`
	// SessionID is the session whose terminal made it. nil when it is not
	// known, and for a commit the agent did not make.
	SessionID *string `json:"sessionId"`
}

// CommitAuthorKind is the kind of a commit's author.
type CommitAuthorKind string

const (
	// CommitByAgent is a commit the agent pushed from its sandbox.
	CommitByAgent CommitAuthorKind = "agent"
	// CommitByDeveloper is a commit made through the API.
	CommitByDeveloper CommitAuthorKind = "developer"
	// CommitByPaddock is a commit of paddock's own: an agent's first
	// version, a roll back, and the one that closes a fork's inbox entries.
	CommitByPaddock CommitAuthorKind = "paddock"
)
```

---

#### 9.4.4 `agent.commit.rejected`

**A commit the agent pushed was refused; what was live stays live (351 §3.2).**

A commit through the API that fails a check is answered with an error (351 §12.1) and writes no event.

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | agent   |

**Data:** `AgentCommitRejectedData`

```go
// AgentCommitRejectedData is the data of agent.commit.rejected.
type AgentCommitRejectedData struct {
	// Commit is the refused commit's git id.
	Commit string `json:"commit"`
	// SessionID is the session whose terminal made it. nil when it is not
	// known.
	SessionID *string `json:"sessionId"`
	// Reasons has one line per problem, as the agent reads them (351 §3.3).
	Reasons []string `json:"reasons"`
}
```

---

#### 9.4.5 `agent.commit.start_failed`

**One attempt to start a new version ended without a word from the model (351 §9).**

No conversation takes part in the attempt. The daemon tries again, then it tries the last good version, and when the model answers on that one, this one once more.

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | system |

**Data:** `AgentCommitStartFailedData`

```go
// AgentCommitStartFailedData is the data of agent.commit.start_failed.
type AgentCommitStartFailedData struct {
	// Commit is the version on trial.
	Commit string `json:"commit"`
	// SessionID is the session whose settings the attempt had.
	SessionID string `json:"sessionId"`
	// Attempt counts the attempts of the trial, from 1.
	Attempt int `json:"attempt"`
	// Error is why the attempt failed.
	Error HarnessError `json:"error"`
}

// HarnessError is why a harness did not start, or why its turn failed.
type HarnessError struct {
	// Type is one of the error types of section 4.2.
	Type ErrorType `json:"type"`
	// Message says what went wrong, with the last lines the harness printed
	// when its process exited.
	Message string `json:"message"`
	// HTTPStatus is the HTTP status the harness reported. nil when it
	// reported none.
	HTTPStatus *int `json:"httpStatus"`
}
```

---

#### 9.4.6 `agent.commit.rolled_back`

**A version that did not start was replaced: a new commit restores the files of the last good one (351 §9).**

It is written in the same append as the `agent.commit.accepted` of the commit that restores them. When the agent lost a commit of its own and self-changes are on, the `message.queued` of its notice is there too, with this event as its cause.

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentCommitRolledBackData`

```go
// AgentCommitRolledBackData is the data of agent.commit.rolled_back.
type AgentCommitRolledBackData struct {
	// Commit is the commit that restores the files, live from here on.
	Commit string `json:"commit"`
	// From is the version that did not start.
	From string `json:"from"`
	// To is the last good version, whose files are back. Absent in a marker
	// of the session view (section 10.5).
	To string `json:"to,omitempty"`
	// SessionID is the session whose settings the last attempt on From had.
	// Absent in a marker of the session view.
	SessionID string `json:"sessionId,omitempty"`
	// Error is why From did not start.
	Error HarnessError `json:"error"`
}
```

---

#### 9.4.7 `agent.sandbox.slept`

**The sandbox is paused because the agent was quiet; nothing runs.**

|            |                                         |
| ---------- | --------------------------------------- |
| Written by | runtime, once it has paused the sandbox |
| actor      | system; a sleep has no `cause`          |

**Data:** `AgentSandboxSleptData`

```go
// AgentSandboxSleptData is the data of agent.sandbox.slept. It is empty.
type AgentSandboxSleptData struct{}
```

---

#### 9.4.8 `agent.sandbox.woke`

**The wake finished and the daemon is connected.**

A lost sandbox comes back through `agent.sandbox.recreated`, not a wake. A wake that finds the sandbox on an older snapshot writes `agent.sandbox.rolled_back` instead of this event.

|            |                                                                                   |
| ---------- | --------------------------------------------------------------------------------- |
| Written by | runtime                                                                           |
| actor      | system; `cause` is the event that triggered the wake; nil for a sandbox operation |

**Data:** `AgentSandboxWokeData`

```go
// AgentSandboxWokeData is the data of agent.sandbox.woke.
type AgentSandboxWokeData struct {
	// Trigger is what made the sandbox wake (section 5.2).
	Trigger WakeTrigger `json:"trigger"`
}

// WakeTrigger is what made a sleeping sandbox wake.
type WakeTrigger string

const (
	// WakeMessage is a wake for work: a queued message, or the answer to a
	// pending question (section 8.2).
	WakeMessage WakeTrigger = "message"
	// WakeFile is a wake for a file operation (section 5.6).
	WakeFile WakeTrigger = "file"
	// WakeExec is a wake for an exec (section 5.6).
	WakeExec WakeTrigger = "exec"
	// WakePTY is a wake for opening, attaching to or closing a PTY
	// (section 5.6).
	WakePTY WakeTrigger = "pty"
	// WakeFork is the first wake of a forked agent, once its sandbox holds
	// the source's files (509 §6).
	WakeFork WakeTrigger = "fork"
	// WakeInbox is a wake for an inbox entry: a request it received, a time
	// of its schedule, a rerun, or its first load (section 5.2).
	WakeInbox WakeTrigger = "inbox"
	// WakeCommit is a wake for a commit through the API whose inbox entries
	// have to be loaded before it is accepted (351 §12).
	WakeCommit WakeTrigger = "commit"
)
```

---

#### 9.4.9 `agent.sandbox.lost`

**The sandbox is proven gone.**

The main thread's open turn ends `interrupted (sandbox_lost)`, and the agent stays lost until `agent.sandbox.recreated`.

|            |                                               |
| ---------- | --------------------------------------------- |
| Written by | runtime, when it confirms the sandbox is gone |
| actor      | system                                        |

**Data:** `AgentSandboxLostData`

```go
// AgentSandboxLostData is the data of agent.sandbox.lost.
type AgentSandboxLostData struct {
	// Message describes the loss.
	Message string `json:"message"`
}
```

---

#### 9.4.10 `agent.sandbox.recreated`

**The user recreated the sandbox (manual only): a new sandbox with an empty workspace.**

It ends the lost state. Nothing is continued: a turn that ended `interrupted (sandbox_lost)` stays ended. Each session's next turn starts a new conversation and begins with a `system` message (reason `recreated`) saying that the sandbox and the conversation history are new; queued messages are delivered in that turn for the first time (section 4.5).

|            |                                      |
| ---------- | ------------------------------------ |
| Written by | api, when recreate-sandbox is called |
| actor      | user or service                      |

**Data:** `AgentSandboxRecreatedData`

```go
// AgentSandboxRecreatedData is the data of agent.sandbox.recreated. It is
// empty.
type AgentSandboxRecreatedData struct{}
```

---

#### 9.4.11 `agent.sandbox.rolled_back`

**The rollback check during a wake found an older snapshot.**

Files are as they were at the snapshot, and file changes made after it are gone. It is written instead of `agent.sandbox.woke`. No work was running, because the sandbox slept only when quiet. The daemon then ends a main-thread turn that slept waiting on a pending question as `session.turn.ended (interrupted, cold_boot)`, and the turn is continued at most once (section 5.2). Each session's next turn begins with a `system` message (reason `rolled_back`) saying what is gone, file changes and turns of the conversation (section 5.2).

|            |         |
| ---------- | ------- |
| Written by | runtime |
| actor      | system  |

**Data:** `AgentSandboxRolledBackData`

```go
// AgentSandboxRolledBackData is the data of agent.sandbox.rolled_back.
type AgentSandboxRolledBackData struct {
	// SnapshotAt is the time of the snapshot the sandbox came back from.
	// Files are as they were at this time.
	SnapshotAt time.Time `json:"snapshotAt"`
}
```

---

#### 9.4.12 `agent.sandbox.rebooted`

**The sandbox's processes were restarted and its disk was kept, because the daemon was hung or the sandbox cold-booted (section 5.3).**

A reboot does not change the sandbox state: it is `awake` before and after. The new daemon then writes the main thread's open turn as `session.turn.ended (interrupted)` with the reboot's reason, and continues it (section 5.3).

|            |                                                                                      |
| ---------- | ------------------------------------------------------------------------------------ |
| Written by | runtime; or the new daemon, for a cold boot the runtime did not record (section 5.3) |
| actor      | system                                                                               |

**Data:** `AgentSandboxRebootedData`

```go
// AgentSandboxRebootedData is the data of agent.sandbox.rebooted.
type AgentSandboxRebootedData struct {
	// Reason is why the sandbox was rebooted.
	Reason RebootReason `json:"reason"`
}

// RebootReason is why a sandbox was rebooted (section 5.3).
type RebootReason string

const (
	// RebootDaemonHung means the daemon was disconnected or silent too
	// long.
	RebootDaemonHung RebootReason = "daemon_hung"
	// RebootColdBoot means the sandbox cold-booted.
	RebootColdBoot RebootReason = "cold_boot"
)
```

---

#### 9.4.13 `agent.daemon.upgraded`

**The daemon reconnected on a new version after a self-update.**

It is written after the update, not before.

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentDaemonUpgradedData`

```go
// AgentDaemonUpgradedData is the data of agent.daemon.upgraded.
type AgentDaemonUpgradedData struct {
	// From is the daemon version before the update, such as 0.0.16.
	From string `json:"from"`
	// To is the daemon version now running, such as 0.0.17.
	To string `json:"to"`
}
```

---

#### 9.4.14 `agent.inbox.received`

**A request to an entry's address, or a run of its schedule, is stored and waits for the entry's function (351 §6).**

The sender gets its answer after this. The request's headers and body are not in the log; the event's record in the sandbox has them (351 §7).

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentInboxReceivedData`

```go
// AgentInboxReceivedData is the data of agent.inbox.received.
type AgentInboxReceivedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Number is the event's number: an entry counts its events from 1.
	Number int64 `json:"number"`
	// Bytes is the size of the request's body; 0 for a run of a schedule.
	Bytes int64 `json:"bytes"`
	// Kind is what the event is.
	Kind InboxEventKind `json:"kind"`
}

// InboxEventKind is what an event of an inbox entry is.
type InboxEventKind string

const (
	// InboxRequest is a request to the entry's address.
	InboxRequest InboxEventKind = "request"
	// InboxTick is a run of the entry's schedule.
	InboxTick InboxEventKind = "tick"
)
```

---

#### 9.4.15 `agent.inbox.rejected`

**A request to an entry was over a size limit (351 §16) and was refused.**

It never runs. It has a number, counted with the entry's events, for its record in the sandbox (351 §6.4).

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentInboxRejectedData`

```go
// AgentInboxRejectedData is the data of agent.inbox.rejected.
type AgentInboxRejectedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Number is the number of its record.
	Number int64 `json:"number"`
	// Reason is what was over its limit.
	Reason InboxRejectReason `json:"reason"`
	// Bytes is the size of what was over its limit, as far as it was read.
	Bytes int64 `json:"bytes"`
}

// InboxRejectReason is what of a request was over its limit.
type InboxRejectReason string

const (
	// RejectBodyTooLarge is the body.
	RejectBodyTooLarge InboxRejectReason = "body_too_large"
	// RejectHeadersTooLarge is the headers.
	RejectHeadersTooLarge InboxRejectReason = "headers_too_large"
)
```

---

#### 9.4.16 `agent.inbox.handled`

**The entry's function ran for an event and returned, and the event is done.**

It is the `cause` of what the run sent, which is written in the same append: the `session.lifecycle.created` of each session it creates, and a `message.queued` for each message.

|            |                                                       |
| ---------- | ----------------------------------------------------- |
| Written by | gateway                                               |
| actor      | system; `cause` is the event's `agent.inbox.received` |

**Data:** `AgentInboxHandledData`

```go
// AgentInboxHandledData is the data of agent.inbox.handled.
type AgentInboxHandledData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Number is the event's number in the entry.
	Number int64 `json:"number"`
	// Run counts the event's runs, from 1.
	Run int64 `json:"run"`
	// Commit is the version it ran on.
	Commit string `json:"commit"`
	// DurationMs is how long it ran, in milliseconds.
	DurationMs int64 `json:"durationMs"`
	// HTTPStatus is the status of the response the function returned. nil
	// when it returned none.
	HTTPStatus *int `json:"httpStatus"`
	// SessionIDs are the sessions its messages went to. Empty when it sent
	// none.
	SessionIDs []string `json:"sessionIds"`
}
```

---

#### 9.4.17 `agent.inbox.failed`

**A run of the entry's function failed, and none of its messages was sent.**

The event is kept. It runs again when a commit changes the entry, or when it is asked for (351 §6.2). A question does not run again (351 §6.4).

|            |                                                       |
| ---------- | ----------------------------------------------------- |
| Written by | gateway                                               |
| actor      | system; `cause` is the event's `agent.inbox.received` |

**Data:** `AgentInboxFailedData`

```go
// AgentInboxFailedData is the data of agent.inbox.failed.
type AgentInboxFailedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Number is the event's number in the entry.
	Number int64 `json:"number"`
	// Run counts the event's runs, from 1.
	Run int64 `json:"run"`
	// Commit is the version it ran on.
	Commit string `json:"commit"`
	// DurationMs is how long it ran, in milliseconds.
	DurationMs int64 `json:"durationMs"`
	// Error is why it failed.
	Error InboxError `json:"error"`
}

// InboxError is why a run of an inbox function failed.
type InboxError struct {
	// Message is the first line of the error.
	Message string `json:"message"`
	// File is the file of the agent's directory it came from. nil, as Line
	// and Column are, when it came from none.
	File *string `json:"file"`
	// Line and Column are the position in that file, from 1.
	Line   *int64 `json:"line"`
	Column *int64 `json:"column"`
}
```

---

#### 9.4.18 `agent.inbox.dropped`

**Stored events were given up: they do not run any more.**

|            |                                                                                                                                                                                                                       |
| ---------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by | gateway                                                                                                                                                                                                               |
| actor      | in a commit's append the actor of its `agent.commit.accepted`, which is the `cause`; otherwise system. When the end of a run brings it about, the `cause` is that run's `agent.inbox.handled` or `agent.inbox.failed` |

**Data:** `AgentInboxDroppedData`

```go
// AgentInboxDroppedData is the data of agent.inbox.dropped.
type AgentInboxDroppedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Count is how many events were given up.
	Count int64 `json:"count"`
	// Reason is why.
	Reason InboxDropReason `json:"reason"`
}

// InboxDropReason is why events were given up.
type InboxDropReason string

const (
	// DropRemoved is that a commit took the entry out, or made it an entry
	// of another kind.
	DropRemoved InboxDropReason = "removed"
	// DropExpired is that they failed 30 days ago and were not fixed, or that
	// a question could not run within a minute (351 §6.4).
	DropExpired InboxDropReason = "expired"
	// DropOverflow is that the entry had more failed events than are kept
	// (351 §16). The oldest go.
	DropOverflow InboxDropReason = "overflow"
	// DropSuperseded is that a later run of the schedule took their place.
	DropSuperseded InboxDropReason = "superseded"
)
```

---

#### 9.4.19 `agent.metadata.updated`

**The agent's app metadata changed.**

It is app data and is never sent to the harness. The metadata the agent was created with is in `agent.lifecycle.created`, so the log holds every value it ever had.

|            |                                                 |
| ---------- | ----------------------------------------------- |
| Written by | api, when the update-agent API changes metadata |
| actor      | user or service                                 |

**Data:** `AgentMetadataUpdatedData`

```go
// AgentMetadataUpdatedData is the data of agent.metadata.updated.
type AgentMetadataUpdatedData struct {
	// Changes holds each metadata key that changed, with the value before
	// and after.
	Changes map[string]FieldChange `json:"changes"`
}

// FieldChange is one key's value before and after a change.
type FieldChange struct {
	// From is the value before. JSON null where there was none.
	From json.RawMessage `json:"from"`
	// To is the value after. JSON null where there is none.
	To json.RawMessage `json:"to"`
}
```

---

#### 9.4.20 `agent.sandbox.failed`

**paddock stopped trying to run the sandbox; queued messages wait for the next wake asked for.**

After this event the sandbox does not run, and the runtime does not start it by itself: the next message, answer, inbox event, file operation, exec or PTY, or a developer's commit whose functions have to be loaded, asks for a wake again (section 5.2). Its reason says why:

- `refused`: before it creates and starts a sandbox, or wakes a sleeping one, the runtime asks the deployment's auth plugin `sandboxes.run` (371 §3.4), and the plugin said no. Nothing is started, the state does not change: the sandbox stays `sleeping`, not created, or `lost` when a recreate was refused. No turn ends. `message` is the plugin's reason. A running sandbox is never asked about.
- `daemon_hung`: the hung daemon exhausted its reboots or a reboot needs an external change (section 5.4 rule 11). The runtime paused the sandbox, so the state goes from `awake` to `sleeping`. In the same append, the main thread's open turn of each session ends `session.turn.ended (interrupted, daemon_hung)`, caused by this event (section 4.4).

|            |                                                                       |
| ---------- | --------------------------------------------------------------------- |
| Written by | runtime                                                               |
| actor      | system; for `refused`, `cause` is the event that asked for the wake, when there is one |

**Data:** `AgentSandboxFailedData`

```go
// AgentSandboxFailedData is the data of agent.sandbox.failed.
type AgentSandboxFailedData struct {
	// Reason is why paddock stopped trying.
	Reason SandboxFailure `json:"reason"`
	// Message says why: the deployment's reason for refused, shown as it
	// is; for daemon_hung, the reboot count or what blocked the restart.
	Message string `json:"message"`
}

// SandboxFailure is why paddock stopped trying to run a sandbox.
type SandboxFailure string

const (
	// SandboxRefused means the deployment refused to start or wake it.
	SandboxRefused SandboxFailure = "refused"
	// SandboxDaemonHung means the runtime stopped a hung daemon's sandbox.
	SandboxDaemonHung SandboxFailure = "daemon_hung"
)
```

---

#### 9.4.21 `agent.template.available`

**The agent's template has a newer version (351 §10).**

Its files are in the agent's repository under the tag `template-N`. Nothing the agent runs changes: whether and how to follow is the agent's decision, or its developer's.

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentTemplateAvailableData`

```go
// AgentTemplateAvailableData is the data of agent.template.available.
type AgentTemplateAvailableData struct {
	// Version is the template's newest version, the N of the tag.
	Version int `json:"version"`
	// Commit is the git id of the commit that holds its files.
	Commit string `json:"commit"`
	// Message is what its publisher says changed. nil when nothing was
	// said.
	Message *string `json:"message"`
}
```

---

#### 9.4.22 `agent.setup.completed`

**The setup script ran in a new sandbox and succeeded.**

`environment.setup` of the live version runs once in each new sandbox, before the first turn (262 §6.8).

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | system |

**Data:** `AgentSetupCompletedData`

```go
// AgentSetupCompletedData is the data of agent.setup.completed.
type AgentSetupCompletedData struct {
	// Commit is the version whose script ran.
	Commit string `json:"commit"`
	// DurationMs is how long it ran, in milliseconds.
	DurationMs int64 `json:"durationMs"`
}
```

---

#### 9.4.23 `agent.setup.failed`

**The setup script failed in a new sandbox.**

The agent works all the same, without what the script would have prepared. It can run the script itself, and the next sandbox runs it again.

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | system |

**Data:** `AgentSetupFailedData`

```go
// AgentSetupFailedData is the data of agent.setup.failed.
type AgentSetupFailedData struct {
	// Commit is the version whose script failed.
	Commit string `json:"commit"`
	// Message says why it failed, and ends with the last lines the script
	// printed (262 §6.8).
	Message string `json:"message"`
}
```

---

#### 9.4.24 `agent.inbox.opened`

**An entry takes events from here on: requests to its address, or runs of its schedule (351 §5).**

Loading its function shows which of the two it is, so the event is written once that is known: in the append of the commit that lists the entry when its functions were loaded before, and else when the daemon has loaded them. The entry's address is not in the log.

|            |                                                                                                       |
| ---------- | ----------------------------------------------------------------------------------------------------- |
| Written by | gateway                                                                                               |
| actor      | in a commit's append the actor of its `agent.commit.accepted`, which is the `cause`; otherwise system |

**Data:** `AgentInboxOpenedData`

```go
// AgentInboxOpenedData is the data of agent.inbox.opened.
type AgentInboxOpenedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Commit is the version that lists it.
	Commit string `json:"commit"`
	// Kind is what starts its function.
	Kind InboxEntryKind `json:"kind"`
	// NextRunAt is the first run of a schedule. nil for a webhook.
	NextRunAt *time.Time `json:"nextRunAt"`
}

// InboxEntryKind is what starts an inbox entry's function.
type InboxEntryKind string

const (
	// InboxWebhook is a request to its address.
	InboxWebhook InboxEntryKind = "webhook"
	// InboxSchedule is the time.
	InboxSchedule InboxEntryKind = "schedule"
)
```

---

#### 9.4.25 `agent.inbox.closed`

**An entry takes no events any more.**

|            |                                                                                                                                                                                                                       |
| ---------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by | gateway                                                                                                                                                                                                               |
| actor      | in a commit's append the actor of its `agent.commit.accepted`, which is the `cause`; otherwise system. When the end of a run brings it about, the `cause` is that run's `agent.inbox.handled` or `agent.inbox.failed` |

**Data:** `AgentInboxClosedData`

```go
// AgentInboxClosedData is the data of agent.inbox.closed.
type AgentInboxClosedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Reason is why it closed.
	Reason InboxCloseReason `json:"reason"`
}

// InboxCloseReason is why an inbox entry closed.
type InboxCloseReason string

const (
	// CloseRemoved is that a commit took it out.
	CloseRemoved InboxCloseReason = "removed"
	// CloseFinished is that it is a schedule for one moment, and has run.
	CloseFinished InboxCloseReason = "finished"
)
```

---

#### 9.4.26 `agent.inbox.connect_failed`

**The source of an entry could not register with its platform, or could not unregister (351 §5.5).**

An entry whose source could not register stays open. The next commit runs it again.

|            |         |
| ---------- | ------- |
| Written by | gateway |
| actor      | system  |

**Data:** `AgentInboxConnectFailedData`

```go
// AgentInboxConnectFailedData is the data of agent.inbox.connect_failed.
type AgentInboxConnectFailedData struct {
	// Name is the entry's name.
	Name string `json:"name"`
	// Action is what the source could not do.
	Action InboxConnectAction `json:"action"`
	// Message is the first line of the error.
	Message string `json:"message"`
}

// InboxConnectAction is one of the two calls of a source about its platform.
type InboxConnectAction string

const (
	// InboxOpen is its open.
	InboxOpen InboxConnectAction = "open"
	// InboxClose is its close.
	InboxClose InboxConnectAction = "close"
)
```

---

### 9.5 session events

These events are about one session: its lifecycle and config, its threads, turns and tasks, what its harness reports, and the questions it asks a person. Each carries the session's `sessionId`; events that belong to a thread or turn carry `threadId` and `turnId` too.

| #      | Event                       | Meaning                                           |
| ------ | --------------------------- | ------------------------------------------------- |
| 9.5.1  | `session.lifecycle.created` | The session exists                                |
| 9.5.2  | `session.lifecycle.deleted` | The session was deleted                           |
| 9.5.3  | `session.config.updated`    | The session's own config changed                  |
| 9.5.4  | `session.config.applied`    | The session's harness now runs the merged config  |
| 9.5.5  | `session.metadata.updated`  | App metadata changed                              |
| 9.5.6  | `session.thread.started`    | A new execution line started                      |
| 9.5.7  | `session.thread.ended`      | The thread will produce nothing more              |
| 9.5.8  | `session.turn.started`      | A thread began a turn                            |
| 9.5.9  | `session.turn.ended`        | The turn's outcome and summary                    |
| 9.5.10 | `session.task.started`      | A background task started                         |
| 9.5.11 | `session.task.ended`        | The task is over                                  |
| 9.5.12 | `session.context.compacted` | The harness summarized earlier context            |
| 9.5.13 | `session.error.raised`      | A session-level error appeared                    |
| 9.5.14 | `session.harness.changed`   | The harness reported that its environment changed |
| 9.5.15 | `session.harness.emitted`   | An unmapped harness event, passed through         |
| 9.5.16 | `session.question.asked`    | The harness asked a person questions              |
| 9.5.17 | `session.question.answered` | The questions were answered                       |
| 9.5.18 | `session.run.ended`         | One harness run inside a main-thread turn ended   |
| 9.5.19 | `session.thread.killed`     | A child thread is gone, and nothing else shows it |
| 9.5.20 | `session.task.killed`       | A task is gone, and nothing else shows it         |
| 9.5.21 | `session.model_message.stopped` | The stop reason for one model message         |

---

#### 9.5.1 `session.lifecycle.created`

**The session exists.**

Its main thread starts with `session.thread.started`.

|            |                                                                                                                                                                                                                                           |
| ---------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by | api, when the create-session API is called; or the gateway, when a function's message, `session_send` or a notice of its own (351 §8) names a session the agent does not have. The gateway writes it in the same append as the `message.queued`, before it (section 3.1) |
| actor      | API: user or service. Otherwise the message's actor: external for a function, agent for `session_send`, system for a notice |

**Data:** `SessionLifecycleCreatedData`

```go
// SessionLifecycleCreatedData is the data of session.lifecycle.created.
// The session's system prompt is not carried here or in any other event
// (section 7.1).
type SessionLifecycleCreatedData struct {
	// Harness is the harness the session runs, such as claude-code: the one
	// its creation named, or the one the agent's live version names. It is
	// fixed for the session's life (section 2.1).
	Harness string `json:"harness"`
	// Config is the session's own config (section 7.1): the fields the
	// session sets. A field it does not set is nil or empty.
	Config LayerConfig `json:"config"`
	// Metadata is app metadata, which paddock stores and does not interpret.
	Metadata map[string]any `json:"metadata"`
	// ExternalID is the session's external id (Session.ExternalID): the one
	// the API request gave, or the name a function, session_send or a notice
	// used. nil when none was given.
	ExternalID *string `json:"externalId"`
	// Cwd is the session's working directory, from the API request. nil
	// when none was given.
	Cwd *string `json:"cwd"`
}
```

---

#### 9.5.2 `session.lifecycle.deleted`

**The session was deleted.**

The deletion ends everything still open in the session, and no further event records it; the session view derives each from this event: every input still queued is `refused` (section 10.5.2), every pending question is `closed` (section 10.5.4), and every open turn, every `idle` child thread and every running task is `killed (session_deleted)` (section 10.5.5).

|            |                                            |
| ---------- | ------------------------------------------ |
| Written by | api, when the delete-session API is called |
| actor      | user or service                            |

**Data:** `SessionLifecycleDeletedData`

```go
// SessionLifecycleDeletedData is the data of session.lifecycle.deleted. It
// is empty.
type SessionLifecycleDeletedData struct{}
```

---

#### 9.5.3 `session.config.updated`

**The session's own config changed (section 7.1).**

It is the desired value; it takes effect with the next `session.config.applied`.

|            |                                                                                                      |
| ---------- | ---------------------------------------------------------------------------------------------------- |
| Written by | api, when the config route of the session changes it, or the agent's with `resetSessions` clears it |
| actor      | user or service                                                                                      |

**Data:** `SessionConfigUpdatedData`

```go
// SessionConfigUpdatedData is the data of session.config.updated: the
// session's own config before and after the change, each whole. Any of its
// fields may change; the harness and the system prompt never do.
type SessionConfigUpdatedData struct {
	// From names a skill without its files.
	From LayerConfig `json:"from"`
	To   LayerConfig `json:"to"`
}
```

---

#### 9.5.4 `session.config.applied`

**The session's harness now runs the merged config.**

It holds that config whole, what the harness had where it was not so, and what it refused (section 7.4). A session also writes it, with an empty `had`, when it takes over a version of the agent's directory that changes nothing for it.

|            |                                                                                                             |
| ---------- | ----------------------------------------------------------------------------------------------------------- |
| Written by | daemon, once it has applied the changes to the harness                                                      |
| actor      | system; `cause` is the `agent.commit.accepted` or `session.config.updated` it applies; there is none at start |

**Data:** `SessionConfigAppliedData`

```go
// SessionConfigAppliedData is the data of session.config.applied: the
// config that the session's harness has now, everything in Config but what
// it refused.
type SessionConfigAppliedData struct {
	// Commit is the version of the agent's directory the session runs from
	// here on.
	Commit string `json:"commit"`
	// Config is the agent's config at that version, with the session's own
	// on top and AskUserTimeout nil (section 7.4).
	Config Config `json:"config"`
	// Had is what the harness had where it was not as Config says, before the
	// apply, JSON null where there was nothing. Empty when nothing had to
	// change.
	Had map[FieldPath]json.RawMessage `json:"had"`
	// Refused says why the harness did not take a setting.
	Refused map[FieldPath]string `json:"refused"`
}

// FieldPath is a path into the Config type (section 7.4): a single-valued
// field's name, such as model, or a list's name and an entry's name, such
// as mcpServers.github.
type FieldPath string
```

**Example:**

```json
{
  "commit": "63ee660b1f0c4c1e9a5d7f28b3e64a90cd12ef34",
  "config": {
    "model": "claude-opus-5-5",
    "smallModel": null,
    "effort": null,
    "speed": null,
    "permissionMode": null,
    "rules": null,
    "env": {},
    "mcpServers": [
      {
        "name": "github",
        "kind": "http",
        "command": "",
        "args": null,
        "env": null,
        "url": "https://mcp.example.com/github",
        "headers": null,
        "enabled": true
      }
    ],
    "plugins": [],
    "marketplaces": [],
    "skills": [],
    "askUserTimeout": null
  },
  "had": {
    "mcpServers.github": null,
    "model": "claude-sonnet-5-5"
  },
  "refused": {}
}
```

---

#### 9.5.5 `session.metadata.updated`

**App metadata changed.**

It is app data and is never sent to the harness.

|            |                                                   |
| ---------- | ------------------------------------------------- |
| Written by | api, when the update-session API changes metadata |
| actor      | user or service                                   |

**Data:** `SessionMetadataUpdatedData`

```go
// SessionMetadataUpdatedData is the data of session.metadata.updated.
type SessionMetadataUpdatedData struct {
	// Changes holds each metadata key that changed, with the value before
	// and after.
	Changes map[string]FieldChange `json:"changes"`
}
```

---

#### 9.5.6 `session.thread.started`

**A new execution line: the main thread, a subagent, a workflow or a workflow agent.**

The envelope's `threadId` is the new thread: `main` for the main thread. The `turnId` of a child thread's start is the turn it began in. When a new conversation replaces a lost one, the main thread keeps the id `main`, and this event is written again for it with the new `harnessSessionId`.

|            |                                                                                                                                                      |
| ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by | daemon. The main thread starts when the session's harness conversation starts; a child thread when the adapter reports it (section 6.3) |
| actor      | agent for child threads; system for the main thread                                                                                                  |

**Data:** `SessionThreadStartedData`

```go
// SessionThreadStartedData is the data of session.thread.started.
type SessionThreadStartedData struct {
	// Kind is main, subagent, workflow or workflow_agent.
	Kind ThreadKind `json:"kind"`
	// HarnessSessionID is the harness's id for the conversation. It
	// changes when a new conversation starts. Set on the main thread only;
	// nil on child threads.
	HarnessSessionID *string `json:"harnessSessionId"`
	// ParentThreadID is the thread that spawned this one; for a workflow
	// agent, its workflow. nil for the main thread.
	ParentThreadID *string `json:"parentThreadId"`
	// SpawnedBy is the tool call that spawned the thread. nil for the main
	// thread, for workflow agents, which their workflow starts without a
	// tool call, and when no message.created for the spawning call precedes
	// this event.
	SpawnedBy *MessageRef `json:"spawnedBy"`
	// AgentType is the subagent type or the workflow's name. nil for the
	// main thread, and when the harness does not report it.
	AgentType *string `json:"agentType"`
	// Description is the short description the spawning call gave. nil
	// for the main thread, and when the harness does not report it.
	Description *string `json:"description"`
	// Prompt is the prompt the thread was spawned with. nil for the main
	// thread, and when the harness does not report it; Codex: never under
	// multi-agent v2.
	Prompt *string `json:"prompt"`
	// Background is true when the thread runs in the background, outside
	// the spawning call. nil for the main thread, and when the harness does
	// not report it; Codex: never.
	Background *bool `json:"background"`
}

// MessageRef names a message of the log: the turn of its message.created
// and its id. Both are paddock's, never the harness's.
type MessageRef struct {
	TurnID    string `json:"turnId"`
	MessageID string `json:"messageId"`
}
```

---

#### 9.5.7 `session.thread.ended`

**The thread will produce nothing more.**

A thread the system kills gets no end event (section 5.4 rule 4).

|               |                                                                                        |
| ------------- | -------------------------------------------------------------------------------------- |
| Written by    | daemon                                                                                 |
| Produced when | The harness reports the end                                                            |
| actor         | copied from `cause` for stops; agent when the harness ends it itself                   |

**Data:** `SessionThreadEndedData`

```go
// SessionThreadEndedData is the data of session.thread.ended.
type SessionThreadEndedData struct {
	// Outcome is OutcomeCompleted, OutcomeFailed or OutcomeStopped. A
	// user.stop ends a foreground child thread with the turn: when its
	// end is reported, Outcome is OutcomeStopped, and its actor and cause
	// come from the stop, also when the adapter has to end the harness
	// process. Any child thread, background ones and workflows included, is
	// also stopped by a stop that names it, with the stop's actor and cause
	// (section 3.5).
	Outcome Outcome `json:"outcome"`
}
```

---

#### 9.5.8 `session.turn.started`

**A thread began a turn.**

Messages that follow on this thread belong to this turn. A thread has at most one open turn. Which messages a turn took is recorded by `message.accepted`, not here.

|            |                                                                                                         |
| ---------- | ------------------------------------------------------------------------------------------------------- |
| Written by | daemon, when the adapter reports it (section 6.3)                                            |
| actor      | copied from `cause` for user-started turns; agent for harness-initiated turns; system for continuations |

**Data:** `SessionTurnStartedData`

```go
// SessionTurnStartedData is the data of session.turn.started.
type SessionTurnStartedData struct {
	// Origin is OriginUser, OriginHarness or OriginSystem. nil on
	// child-thread turns, which have no origin (section 2.1).
	Origin *Origin `json:"origin"`
	// Triggers identifies the child runs and tasks that caused a
	// harness-origin turn, when reported. Each trigger's Kind is
	// TriggerThread or TriggerTask.
	Triggers []Trigger `json:"triggers"`
	// HarnessTurnID is the harness's id for the turn, the same id the
	// adapter reports (section 6.3). The envelope's turnId is paddock's id.
	// nil when the harness has none; Claude Code and Pi: never.
	HarnessTurnID *string `json:"harnessTurnId"`
	// Continues is the turn a system continuation continues (section 4.5).
	// nil on every other turn.
	Continues *string `json:"continues"`
	// Via is the tool call that continued a child thread (SendMessage on
	// Claude Code and Native). nil unless a child thread is continued, and
	// when no message.created for the call precedes this event.
	Via *MessageRef `json:"via"`
}
```

---

#### 9.5.9 `session.turn.ended`

**The turn's outcome and summary (section 4).**

|               |                                                                                                                                                                                                              |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Written by    | daemon; gateway for a main-thread turn when no daemon comes back (section 4.4), or that is open in a fork's copy (509 §5)                                                                                    |
| Produced when | The adapter reports the end; a main-thread turn cannot start (section 4.2); the daemon is about to make a planned exit (it writes the end first); a new daemon finds the turn of the one before it open (section 5.4 rule 3); or the gateway learns that the work is gone and that no daemon comes back |
| actor         | copied from `cause` for stops; agent when the harness ends the turn itself; system for interruptions, for a turn that cannot start and in a fork                                                                                                                       |

**Data:** `SessionTurnEndedData`

```go
// SessionTurnEndedData is the data of session.turn.ended.
type SessionTurnEndedData struct {
	// Outcome is OutcomeCompleted, OutcomeStopped, OutcomeFailed or
	// OutcomeInterrupted. OutcomeInterrupted applies only to main-thread
	// turns; a child-thread turn cut off by the system gets no end event
	// (section 5.4 rule 4).
	Outcome Outcome `json:"outcome"`
	// Reason is, for OutcomeFailed, the ErrorType; for OutcomeInterrupted,
	// the InterruptCause. nil otherwise.
	Reason *string `json:"reason"`
	// Error is what a session.error.raised of the turn said. For
	// OutcomeFailed, the error the turn failed with, always set (section
	// 4.1). For OutcomeCompleted, its last one with Retrying false, since a
	// retry that succeeded is not the turn's error; for OutcomeStopped, its
	// last one. nil when there is none, and for OutcomeInterrupted.
	Error *HarnessError `json:"error"`
	// Summary is what the turn used and how it ran: the adapter's Summary
	// (section 6.3). Its Context is the context usage at the end of the
	// turn, recorded once per turn. A value is null when the harness doesn't
	// report it. The whole summary is nil when no statistics were reported,
	// including on a process exit, an interruption, or a turn that could not
	// start.
	Summary *TurnStats `json:"summary"`
}

// InterruptCause is the system cause that interrupted a main-thread turn
// (section 4.3).
type InterruptCause string

const (
	// InterruptDaemonRestart is a planned restart (paddockd restart).
	InterruptDaemonRestart InterruptCause = "daemon_restart"
	// InterruptDaemonCrash means the daemon process exited; the sandbox is
	// intact.
	InterruptDaemonCrash InterruptCause = "daemon_crash"
	// InterruptDaemonUpdate means the daemon exited for a self-update with
	// the turn still open.
	InterruptDaemonUpdate InterruptCause = "daemon_update"
	// InterruptDaemonHung means the daemon was disconnected or silent too
	// long, and the sandbox was rebooted.
	InterruptDaemonHung InterruptCause = "daemon_hung"
	// InterruptColdBoot means the sandbox cold-booted, and its processes
	// restarted with its disk kept.
	InterruptColdBoot InterruptCause = "cold_boot"
	// InterruptSandboxLost means the sandbox is proven gone.
	InterruptSandboxLost InterruptCause = "sandbox_lost"
)
```

**Example:**

```json
{
  "outcome": "failed",
  "reason": "model_unavailable",
  "error": {
    "type": "model_unavailable",
    "message": "overloaded",
    "httpStatus": 529
  },
  "summary": {
    "usage": {
      "inputTokens": 1200,
      "outputTokens": 340,
      "cacheReadTokens": 0,
      "cacheWriteTokens": 0
    },
    "costUsd": null,
    "stopReason": null,
    "roundTrips": null,
    "durationMs": 8200,
    "context": {
      "usedTokens": 45000,
      "windowTokens": 200000
    }
  }
}
```

---

#### 9.5.10 `session.task.started`

**A background task started: work that runs outside any turn, such as a background shell.**

It is not a thread. The envelope's `threadId` is the thread that owns it.

|            |                                                              |
| ---------- | ------------------------------------------------------------ |
| Written by | daemon, when the adapter reports it (section 6.3) |
| actor      | agent                                                        |

**Data:** `SessionTaskStartedData`

```go
// SessionTaskStartedData is the data of session.task.started.
type SessionTaskStartedData struct {
	// TaskID is the harness's id for the task.
	TaskID string `json:"taskId"`
	// Kind is shell, monitor or other.
	Kind TaskKind `json:"kind"`
	// Command is the command the task runs. nil when the harness does not
	// report it; Claude Code: the command of the tool call that started it.
	Command *string `json:"command"`
	// Description is the task's short description. nil when the harness
	// does not report it.
	Description *string `json:"description"`
}
```

---

#### 9.5.11 `session.task.ended`

**The task is over.**

A task the system kills gets no end event (section 5.4 rule 4).

|               |                                                                                      |
| ------------- | ------------------------------------------------------------------------------------ |
| Written by    | daemon                                                                               |
| Produced when | The harness reports the end                                                          |
| actor         | copied from `cause` for stops; agent when the task ends on its own                   |

**Data:** `SessionTaskEndedData`

```go
// SessionTaskEndedData is the data of session.task.ended.
type SessionTaskEndedData struct {
	// TaskID is the task that ended.
	TaskID string `json:"taskId"`
	// Outcome is OutcomeCompleted, OutcomeFailed or OutcomeStopped. A
	// stop that names no target does not end tasks; a task is stopped by a
	// stop that names it, with the stop's actor and cause (section 3.5).
	Outcome Outcome `json:"outcome"`
	// ExitCode is a shell's exit code. nil for other kinds, and when the
	// harness does not report it.
	ExitCode *int `json:"exitCode"`
	// Output is the end of what the task wrote (TaskOutput, section 6.4).
	// nil when the harness does not report it.
	Output *TaskOutput `json:"output"`
}
```

---

#### 9.5.12 `session.context.compacted`

**The harness summarized earlier context (Claude `compact_boundary`, Codex `contextCompaction`, Pi `compaction_end`).**

Trigger `manual` is a compaction someone asked for, either a `user.compact` turn (section 3.6) or a harness command sent as text (Claude Code's `/compact`), and it is inside that turn. Trigger `auto` is a compaction the harness started by itself when the context filled up, inside whatever turn was running.

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | agent  |

**Data:** `SessionContextCompactedData`

```go
// SessionContextCompactedData is the data of session.context.compacted.
type SessionContextCompactedData struct {
	// Trigger is CompactAuto or CompactManual.
	Trigger CompactTrigger `json:"trigger"`
	// TokensBefore is the context size before compaction. nil when the
	// harness does not report it.
	TokensBefore *int64 `json:"tokensBefore"`
	// TokensAfter is the context size after compaction. nil when the
	// harness does not report it.
	TokensAfter *int64 `json:"tokensAfter"`
}
```

---

#### 9.5.13 `session.error.raised`

**A session-level error appeared.**

It is a one-off record that the error happened; nothing pairs with it, and whether the turn finished is on the turn's own `session.turn.ended`.

When a call to start a turn or compact the conversation accepts nothing and leaves the input waiting, the daemon reports why on `main`, outside any turn (`turnId: null`, `retrying: false`), unless the adapter already reported it (262 §6.4). This is not a failed turn or a new message state. Only the message events tell whether the input is still queued.

|               |                                                                                                                                                         |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by    | daemon                                                                                                                                                  |
| Produced when | The adapter reports it (section 6.3), including a harness retry such as Claude `api_retry`; a turn fails with an error that was not reported yet (262 §6.3); a main-thread turn cannot start (section 4.2); or a start attempt leaves its input queued (262 §6.4) |
| actor         | agent; system for a turn that cannot start or a start error the daemon reports outside a turn                                                                                                              |

**Data:** `SessionErrorRaisedData`

```go
// SessionErrorRaisedData is the data of session.error.raised.
type SessionErrorRaisedData struct {
	// Type is one of the error types in section 4.2.
	Type ErrorType `json:"type"`
	// Message says what went wrong: the harness's error text;
	// where the harness gave none, the adapter's account of what it saw; for
	// a turn or attempt that cannot start, the daemon's. See 265 section
	// 4.8 for redaction and length limits.
	Message string `json:"message"`
	// Retrying is true when the harness is retrying by itself.
	Retrying bool `json:"retrying"`
	// Attempt is the retry's attempt number. nil when not retrying, and
	// when the harness does not report it.
	Attempt *int `json:"attempt"`
	// HTTPStatus is the model API's HTTP status. nil when the harness does
	// not report it.
	HTTPStatus *int `json:"httpStatus"`
}
```

A text or reasoning of the same thread that was still being generated when a retry was reported is a `message.created` of its own right before this event, with the state `superseded` (section 9.6.4).

---

#### 9.5.14 `session.harness.changed`

**The harness reported that its environment changed: model, MCP servers, skills, plugins, effort.**

This is information; the current state is in the session's live facts (section 10.3).

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | agent  |

**Data:** `SessionHarnessChangedData`

```go
// SessionHarnessChangedData is the data of session.harness.changed.
type SessionHarnessChangedData struct {
	// Sections holds only the sections that changed. The harness is the
	// session's, recorded in session.lifecycle.created.
	Sections HarnessSections `json:"sections"`
}

// HarnessSections is the harness's environment, one field per section. A
// section that did not change is absent.
type HarnessSections struct {
	// Model is the new model.
	Model *string `json:"model,omitempty"`
	// MCPServers is the full new list of MCP servers, with every header
	// and env value redacted (265 section 4.7).
	MCPServers *[]LiveMCPServer `json:"mcpServers,omitempty"`
	// Skills is the full new list of skills.
	Skills *[]LiveSkill `json:"skills,omitempty"`
	// Plugins is the full new list of plugins.
	Plugins *[]LivePlugin `json:"plugins,omitempty"`
	// Effort is the thinking effort the harness now runs, as the harness
	// names it, when it runs another effort than the one set.
	Effort *string `json:"effort,omitempty"`
}
```

---

#### 9.5.15 `session.harness.emitted`

**An unmapped harness event, passed through as is (for example Claude `code_change_published` and `vcs_state_changed`).**

|            |        |
| ---------- | ------ |
| Written by | daemon |
| actor      | agent  |

**Data:** `SessionHarnessEmittedData`

```go
// SessionHarnessEmittedData is the data of session.harness.emitted.
type SessionHarnessEmittedData struct {
	// RawType is the harness's own name for the event, in the session's
	// harness, recorded in session.lifecycle.created; or paddock. and the
	// adapter event's name for an adapter event the log cannot hold as is
	// (262 section 6.3).
	RawType string `json:"rawType"`
	// Raw is the harness event as it arrived.
	Raw json.RawMessage `json:"raw"`
}
```

---

#### 9.5.16 `session.question.asked`

**The harness asked a person one or more questions and waits for the answers (section 8.2).**

The envelope's `threadId` and `turnId` are the thread and the open turn that asked. The event's id is the question request's id: the answer API names it, and `session.question.answered` refers to it. The request is pending until its `session.question.answered`, or until its turn ends, which ends it without an event.

|            |                                                                |
| ---------- | -------------------------------------------------------------- |
| Written by | daemon, when the adapter reports it (section 6.3) |
| actor      | agent                                                          |

**Data:** `SessionQuestionAskedData`

```go
// SessionQuestionAskedData is the data of session.question.asked.
type SessionQuestionAskedData struct {
	// Questions are the questions asked together, at least one, each with
	// its options (section 6.3). They are answered together.
	Questions []Question `json:"questions"`
}
```

---

#### 9.5.17 `session.question.answered`

**The questions of one request were answered: by a person, by a dismissal, or by the timeout (section 8.2).**

It carries the same `threadId` and `turnId` as its `session.question.asked`; the request can be answered only while that turn is open. Each request gets at most one. The daemon then passes the answers to the harness.

|            |                                                                                                                      |
| ---------- | -------------------------------------------------------------------------------------------------------------------- |
| Written by | api, when the answer API answers or dismisses the request; gateway, when the request times out                       |
| actor      | `user` and `dismissed`: the requester, user or service. `timeout`: system, with `cause` the `session.question.asked` |

**Data:** `SessionQuestionAnsweredData`

```go
// SessionQuestionAnsweredData is the data of session.question.answered.
type SessionQuestionAnsweredData struct {
	// QuestionID is the request's id: the id of its session.question.asked.
	QuestionID string `json:"questionId"`
	// By says how the request was answered.
	By AnsweredBy `json:"by"`
	// Answers holds one answer per question, keyed by Question.ID. For
	// dismissed and timeout, every answer is the empty answer.
	Answers map[string]QuestionAnswer `json:"answers"`
	// MessageID is the message id of the answer or dismissal (264 §5.5).
	// Absent for timeout.
	MessageID *string `json:"messageId,omitempty"`
}

// AnsweredBy says how a question request was answered.
type AnsweredBy string

const (
	// AnsweredByUser means a person answered through the answer API.
	AnsweredByUser AnsweredBy = "user"
	// AnsweredByDismissed means a person dismissed the request; every
	// question got the empty answer.
	AnsweredByDismissed AnsweredBy = "dismissed"
	// AnsweredByTimeout means the request waited longer than the session's
	// askUserTimeout; every question got the empty answer.
	AnsweredByTimeout AnsweredBy = "timeout"
)
```

#### 9.5.18 `session.run.ended`

**One harness run inside a main-thread turn ended: Claude Code's `result` line.**

It is a record of the run, not a message (section 3.2). A Claude Code main-thread turn is one CLI run, or several when delivered messages are still to run at a `result` (262 §4.2), so one turn may have several, in order. A `result` that only acknowledges historical task notifications on resume is not a run. The notifications themselves are harness facts (section 9.5.15). The turn's own outcome and summary are still `session.turn.ended`. Codex, Pi and Native write none.

|            |                                                           |
| ---------- | --------------------------------------------------------- |
| Written by | daemon, when the adapter reports it (section 6.3) |
| actor      | agent                                                     |

**Data:** `SessionRunEndedData`

```go
// SessionRunEndedData is the data of session.run.ended. The thread and the
// turn are the envelope's.
type SessionRunEndedData struct {
	// Subtype is the result line's subtype, such as success or
	// error_max_turns.
	Subtype string `json:"subtype"`
	// IsError is the result line's is_error. nil when not reported.
	IsError *bool `json:"isError"`
	// Text is the result line's result text. nil when not reported.
	Text *string `json:"text"`
	// Usage is the tokens the run used. nil when not reported.
	Usage *Usage `json:"usage"`
	// CostUSD is the run's cost in US dollars. nil when not reported.
	CostUSD *float64 `json:"costUsd"`
	// DurationMs is how long the run took, as the harness measured it. nil
	// when not reported.
	DurationMs *int64 `json:"durationMs"`
}
```

**Example:**

```json
{
  "subtype": "success",
  "isError": false,
  "text": "Fixed the login bug and added a test.",
  "usage": {
    "inputTokens": 5200,
    "outputTokens": 860,
    "cacheReadTokens": 41000,
    "cacheWriteTokens": 1200
  },
  "costUsd": 0.0841,
  "durationMs": 48210
}
```

---

#### 9.5.19 `session.thread.killed`

**A child thread is gone, and nothing else in the log shows it (section 10.5.5 rule 6).**

It is not an end event, because the harness reported no end: the thread and its turn have none, and a later `session.turn.ended` or `session.thread.ended` wins (section 10.5.5). It applies only to a thread still open at its position in the log; anywhere else it changes nothing. It is not activity: it changes neither the session's `lastActivityAt` nor the agent's quiet clock, because nothing happened in the session.

|               |                                                                                                          |
| ------------- | -------------------------------------------------------------------------------------------------------- |
| Written by    | daemon; gateway for what a daemon that is gone left open                                                 |
| Produced when | The harness left the thread out of two answers in a row, or ended; or a new daemon took over (section 10.5.5 rule 6) |
| threadId      | the child thread                                                                                         |
| turnId        | the thread's open turn; null for a thread that started and has no turn yet                               |
| occurredAt    | when it was found                                                                                        |
| actor         | system                                                                                                   |

**Data:** `SessionThreadKilledData`

```go
// SessionThreadKilledData is the data of session.thread.killed.
type SessionThreadKilledData struct {
	// Reason is not_running, the killed reason of rule 6.
	Reason string `json:"reason"`
}
```

---

#### 9.5.20 `session.task.killed`

**A task is gone, and nothing else in the log shows it (section 10.5.5 rule 6).**

It is not an end event, because the harness reported no end: a later `session.task.ended` wins (section 10.5.5). It applies only to a task still open at its position in the log; anywhere else it changes nothing. It is not activity: it changes neither the session's `lastActivityAt` nor the agent's quiet clock, because nothing happened in the session.

|               |                                                                                                   |
| ------------- | ------------------------------------------------------------------------------------------------- |
| Written by    | daemon; gateway for what a daemon that is gone left open                                          |
| Produced when | The harness left the task out of two answers in a row, or ended; or a new daemon took over (section 10.5.5 rule 6) |
| threadId      | the task's thread                                                                                 |
| occurredAt    | when it was found                                                                                 |
| actor         | system                                                                                            |

**Data:** `SessionTaskKilledData`

```go
// SessionTaskKilledData is the data of session.task.killed.
type SessionTaskKilledData struct {
	// TaskID is the task.
	TaskID string `json:"taskId"`
	// Reason is not_running, the killed reason of rule 6.
	Reason string `json:"reason"`
}
```

---

#### 9.5.21 `session.model_message.stopped`

**The harness gave a nonempty stop reason for one identified model message (section 3.2.1).**

The adapter must first report at least one block with that `modelMessageId` on the same open turn, as a finished message or a piece of a text. A tool call alone suffices. The reason may arrive before the last block finishes or after all the blocks and even their tool results. Without an explicit reason attributable to that instance, the adapter reports none.

The daemon appends the first valid reason once, without delaying output or rewriting any earlier event. An identical report has no effect. An invalid report is diagnostic only (262 §6.3): it cannot overwrite a reason or assign one to another turn.

|            |                                                               |
| ---------- | ------------------------------------------------------------- |
| Written by | daemon, when the adapter reports it (section 6.3) |
| threadId   | the model message's thread                                    |
| turnId     | that thread's open turn containing the model message           |
| actor      | agent                                                         |

**Data:** `SessionModelMessageStoppedData`

```go
type SessionModelMessageStoppedData struct {
	ModelMessageID string `json:"modelMessageId"`
	StopReason     string `json:"stopReason"`
}
```

**Example:** `{"modelMessageId":"m1","stopReason":"tool_use"}`. This does not end a tool call, a CLI run or the turn.

---

### 9.6 message events

A message (section 3.2) appears only in the `data` of the four stored `message.*` events. They follow one incoming message through its states (section 3.3) and record each message the model or a tool produces. Two more `message.*` events are live-only: they show a message while it is being generated and a tool call while it runs, and are never stored (section 9.1 rule 7).

| #     | Event               | Meaning                                                                    |
| ----- | ------------------- | -------------------------------------------------------------------------- |
| 9.6.1 | `message.queued`    | An incoming message was handed to a session                                |
| 9.6.2 | `message.accepted`  | The session consumed the message                                           |
| 9.6.3 | `message.cancelled` | The message never enters the context                                       |
| 9.6.4 | `message.created`   | The model or a tool produced a message, or one was cut off |
| 9.6.5 | `message.partial`   | Live only: the whole text or reasoning so far of a message being generated |
| 9.6.6 | `message.progress`  | Live only: progress of one running tool call                               |

---

#### 9.6.1 `message.queued`

**An incoming message was handed to a session and waits to be consumed (section 3.3).**

paddock's own `system` notices are also queued here.

|               |                                                                                                                                                                                                                                                                                                                                      |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Written by    | api, for a send or a session created with a first message; gateway, for a function's message, `session_send` and its own notices; daemon, for the other `system` notices (section 4.5)                                                                                                                                               |
| Produced when | The message enters the session's queue (section 3.1)                                                                                                                                                                                                                                                                                 |
| actor         | the message's: user or service for a send of the API; external for a function's; agent for `session_send`; system for paddock's notices                                                                                                                                                                                              |
| cause         | for a function's message, the `agent.inbox.handled` of the run that sent it; for a notice, the event that prompted it when there is one, for example the `session.turn.ended (interrupted)`, `agent.sandbox.rolled_back` or `agent.commit.rolled_back`; for any other message whose append creates its session, that `session.lifecycle.created`; otherwise none |

**Data:** `MessageQueuedData`

```go
// MessageQueuedData is the data of message.queued.
type MessageQueuedData struct {
	// Message is the incoming message: user.text, user.stop, user.compact or
	// system.
	Message Message `json:"message"`
}

// SystemContent is the content of a system message: paddock's notice to
// the agent (section 3.2).
type SystemContent struct {
	// Text is the notice.
	Text string `json:"text"`
	// Reason is why paddock sent it.
	Reason SystemReason `json:"reason"`
}

// SystemReason is why paddock sent a system message.
type SystemReason string

const (
	// SystemInterrupted means a turn was interrupted and is continued
	// (section 4.5).
	SystemInterrupted SystemReason = "interrupted"
	// SystemRolledBack means a wake found the sandbox on an older snapshot:
	// the files are back at the snapshot time (section 5.2).
	SystemRolledBack SystemReason = "rolled_back"
	// SystemRecreated means the sandbox was recreated: the sandbox, its
	// workspace and the conversation history are new. It begins the first
	// turn of the new conversation (section 4.5).
	SystemRecreated SystemReason = "recreated"
	// SystemConversationLost means the conversation was lost and its
	// earlier history is gone.
	SystemConversationLost SystemReason = "conversation_lost"
	// SystemInboxFailed means a function of the agent's inbox failed (351
	// §8).
	SystemInboxFailed SystemReason = "inbox_failed"
	// SystemChangeNotLive means the agent's directory has changes that are
	// not live (351 §8).
	SystemChangeNotLive SystemReason = "change_not_live"
	// SystemVersionStartFailed means a version did not start and the last
	// good one is back (351 §9).
	SystemVersionStartFailed SystemReason = "version_start_failed"
	// SystemTemplateAvailable means the agent's template has a newer
	// version (351 §10).
	SystemTemplateAvailable SystemReason = "template_available"
)
```

**Example:**

```json
{
  "message": {
    "id": "msg_…",
    "kind": "user.text",
    "text": "Fix the login bug",
    "replyTo": null,
    "metadata": {}
  }
}
```

---

#### 9.6.2 `message.accepted`

**The session consumed the message.**

For text and manual compaction, the harness took the message or the system took it into a turn that cannot start (section 4.2). It is never sent again. For a stop, the session took it and executes it. The envelope's `threadId` and `turnId` are the turn that took it. For a stop that names a target, they are the target's thread and that thread's open turn: for a task, the thread the task runs on and a null turn. When the daemon does not know the target's thread (a thread it never saw, or a task that is not running), the stop is accepted on `main` with a null turn.

|            |                                                                                                                                                                                                                                    |
| ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Written by | daemon, when the adapter reports that the harness took the message (section 6.2), a turn cannot start, or the session takes a stop |
| actor      | copied from `cause`, which is the `message.queued`                                                                                                                                                                                 |

**Data:** `MessageAcceptedData`

```go
// MessageAcceptedData is the data of message.accepted.
type MessageAcceptedData struct {
	// MessageID is the id of the message the session consumed.
	MessageID string `json:"messageId"`
	// Deliveries say how each of the message's attachments reached the
	// harness, in their order: native, path or unavailable (264 §3.4). Absent
	// for a message without attachments.
	Deliveries []string `json:"deliveries,omitempty"`
}
```

---

#### 9.6.3 `message.cancelled`

**The message never enters the context.**

|               |                                                                |
| ------------- | -------------------------------------------------------------- |
| Written by    | daemon; gateway, in the copy of the log that a fork makes      |
| Produced when | The session executes a stop while this message is still queued; or the agent is forked with it in the queue (509 §5) |
| actor         | copied from `cause`, the stop's `message.accepted`; system, with no cause, in a fork |

**Data:** `MessageCancelledData`

```go
// MessageCancelledData is the data of message.cancelled.
type MessageCancelledData struct {
	// MessageID is the id of the cancelled message.
	MessageID string `json:"messageId"`
	// Reason is why it was cancelled.
	Reason CancelReason `json:"reason"`
}

// CancelReason is why a message was cancelled.
type CancelReason string

const (
	// CancelStopped means the session executed a stop while the message
	// was still queued.
	CancelStopped CancelReason = "stopped"
)
```

---

#### 9.6.4 `message.created`

**The model or a tool produced a message; the live `message.partial` events before it are not stored.**

**Only a message with the state `complete` is finished.** A text or reasoning that was cut off is a message too, with the text it had by then, so that nothing a user saw is lost: `superseded` when the harness raised an error and began it again, `unfinished` when its turn ended first. It comes right before the event that cut it off, the `session.error.raised` with `retrying` true or the `session.turn.ended`, in the same append. A reader that looks for what the model said reads only the `complete` ones.

|            |                                                                 |
| ---------- | --------------------------------------------------------------- |
| Written by | daemon, when the adapter reports a finished message (section 6.3), or a text is cut off |
| actor      | agent                                                           |

**Data:** `MessageCreatedData`

```go
// MessageCreatedData is the data of message.created.
type MessageCreatedData struct {
	// Message is the produced message: a reply, reasoning, a tool call, a
	// tool result or a plan.
	Message Message `json:"message"`
	// State is complete, or superseded or unfinished for a text or a
	// reasoning that was cut off.
	State MessageState `json:"state"`
	// Block facts (section 3.2.1).
	ModelMessageID *string `json:"modelMessageId"`
	BlockIndex     *int64  `json:"blockIndex"`
}

// MessageState says whether the message is finished.
type MessageState string

const (
	// MessageComplete is a message that the harness reported as finished.
	MessageComplete MessageState = "complete"
	// MessageSuperseded is a text or a reasoning that a retry of the
	// harness took the place of.
	MessageSuperseded MessageState = "superseded"
	// MessageUnfinished is a text or a reasoning whose turn ended first.
	MessageUnfinished MessageState = "unfinished"
)
```

**Example:**

```json
{
  "message": {
    "id": "msg_…",
    "kind": "assistant.tool_call",
    "tool": "shell",
    "rawName": "Bash",
    "input": {},
    "replyTo": null,
    "metadata": {}
  },
  "state": "complete",
  "modelMessageId": "m1",
  "blockIndex": 0
}
```

---

#### 9.6.5 `message.partial`

**The whole text or reasoning so far of a message being generated. Live only: pushed, never stored.**

It uses the envelope without `id` and `seq` (section 9.1 rule 7). The envelope's `threadId` and `turnId` are the turn the message belongs to.

- **Snapshot.** Each `message.partial` carries the whole text so far, not an increment. Every frame replaces the previous one with the same `messageId`.
- **Missed frames.** Frames may be dropped or missed, for example by a client that joins mid-stream. The next frame repairs that, because it carries the whole text.
- **Message id.** The daemon assigns `messageId` when the first fragment of a stream arrives. The final `message.created` carries the same id as its message's `id`, because the adapter names a text by one id from its first piece to its finished message (section 6.3).
- **Matching.** paddock matches by `messageId`: a `message.partial` and the `message.created` with the same id are one item of the session view, `streaming` and then `complete` (section 10.5.7). Known block facts (section 3.2.1) stay with that id, also when the text is cut off. Clients read that item; they do not match raw events.

|           |                                                              |
| --------- | ------------------------------------------------------------ |
| Pushed by | daemon, when the adapter reports a piece of the text (section 6.3) |
| actor     | agent                                                        |

**Data:** `MessagePartialData`

```go
// MessagePartialData is the data of message.partial: a snapshot of a
// message being generated. The thread is the envelope's threadId.
type MessagePartialData struct {
	// MessageID is the id of the message this one will become; the final
	// message.created carries the same id.
	MessageID string `json:"messageId"`
	// Kind is KindAssistantText or KindAssistantReason.
	Kind Kind `json:"kind"`
	// Text is the whole text so far. It replaces the text of the previous
	// message.partial with the same MessageID.
	Text string `json:"text"`
	// Block facts (section 3.2.1).
	ModelMessageID *string `json:"modelMessageId"`
	BlockIndex     *int64  `json:"blockIndex"`
}
```

**Every stream ends in a `message.created` of its id.** When the harness finishes the text, it is `complete`. When the harness raises an error on the same thread that it retries by itself, what the retry produces supersedes the stream, and when the turn ends first, for example because it was stopped, the stream stays unfinished; the state says which (section 9.6.4). If the harness itself reports the cut-off text as a finished message, that message is `complete` like any other. Only a stream whose daemon is gone before it can write, as after a crash or a lost sandbox, ends without one.

---

#### 9.6.6 `message.progress`

**Progress of one running tool call, where the harness reports it. Live only: pushed, never stored.**

It uses the envelope without `id` and `seq` (section 9.1 rule 7). The envelope's `threadId` and `turnId` are the turn the call belongs to.

|           |                                                                 |
| --------- | --------------------------------------------------------------- |
| Pushed by | daemon, when the adapter reports new output (section 6.3) |
| actor     | agent                                                           |

**Data:** `MessageProgressData`

```go
// MessageProgressData is the data of message.progress. The thread is the
// envelope's threadId.
type MessageProgressData struct {
	// CallID is the message id of the tool call: the id of the call's
	// message.created, never the harness's id. Progress of a call that has
	// no message.created is not pushed.
	CallID string `json:"callId"`
	// Text is a snapshot of the call's most recent output, not an
	// increment. It replaces the text of the previous message.progress
	// with the same CallID. How much recent output it keeps is 263's.
	Text string `json:"text"`
}
```

---

## 10. Facts on the agent and session resources, and the session view

### 10.1 Rule

A client needs to know some things about an agent and its sessions right now: whether the sandbox is awake, whether a session is running, which questions wait for an answer, what config a session runs, and what the conversation holds. paddock has no separate status concept for this, and no status endpoint. Each fact is a field of the resource it is about, the agent resource (section 10.2) or the session resource (section 10.3), or part of the session's view (section 10.5). The API serves all of them (264 §3, §4).

- **Derived on the server.** The backend derives the facts and the session view from the log, except those it reads in real time, the sandbox state from the runtime and the agent's holds from its daemon, and those that the daemon reports: the agent's harness facts (section 10.2), a session's live facts, and what its harness says of its threads and tasks (section 10.5.6). Clients never derive them themselves.
- **No client folds the log.** The session view is the conversation built from the log: its threads, turns, items, tasks, queue and markers. Folding events into a conversation needs knowledge only paddock has: which turn accepted a message, why a child thread the system killed has no end event, why an event a daemon sends again after a reconnect carries its old time. So paddock does it once, and every client reads the same view.
- **Pushed.** paddock pushes facts. A subscriber to an agent gets the agent's current state and then each change to the agent and its agent-level markers; a subscriber to an agent's sessions gets the sessions and then each change to one; a subscriber to a session gets its view's current state and then each change. After a disconnect, each resumes from the last position the subscriber saw (264). A client neither follows the event log nor fetches a resource again by event type. The raw log stays readable through the server API, for audits, exports and debugging.
- **Facts, not business or UI logic.** paddock has no frontend: how a client presents a fact, or what it lets the user do because of it, is the client's business logic. That covers whether stop is possible, what the last outcome was, whether the session looks blocked, and which text to show as an answer. The session view carries facts and their event semantics only: it has no labels, no way to render a tool, no grouping, no titles and no layout. It keeps every fact the harness reports.

### 10.2 The agent

The agent resource carries these facts beside the agent's own data (its id and metadata):

```go
// AgentFacts are the facts on the agent resource. Their fields are written
// in JSON under camelCase names, as event data is (section 9.3).
type AgentFacts struct {
	// Sandbox is the agent's sandbox now.
	Sandbox AgentSandbox `json:"sandbox"`
	// Commit is the agent's live version: the id of the commit that runs
	// (351 §4).
	Commit string `json:"commit"`
	// SelfEdit is false while the developer has turned off the agent's own
	// commits (351 §3.5).
	SelfEdit bool `json:"selfEdit"`
	// Template is the template the agent began from. nil for a bare agent.
	Template *TemplateRef `json:"template"`
}

// AgentSandbox is an agent's sandbox. Its instance and idle sleep are 395
// §3.9's.
type AgentSandbox struct {
	// State is the sandbox's state now: sleeping, awake or lost. It comes
	// from a real-time query of the runtime, not from the log. The
	// agent.sandbox.* events record each change.
	State SandboxState `json:"state"`
	// Holds name what holds the awake sandbox now, besides running work
	// (section 5.1): exec (a running exec), pty (a live PTY), activity (a
	// recent file operation or PTY input or output), commit (a commit made
	// in the sandbox that is on its way to the server, or a new version on
	// trial), setup (the running setup script). Empty when nothing holds it.
	// It comes from a real-time query of the daemon. nil (JSON null) while
	// the sandbox is not awake, while the daemon is not connected or cannot
	// be asked, and in every item of a list of agents.
	Holds []Hold `json:"holds"`
}

// TemplateRef is the template an agent began from.
type TemplateRef struct {
	// Name is the template's name.
	Name string `json:"name"`
	// Version is the version the agent has: the highest one in the history
	// of its live version (351 §10).
	Version int `json:"version"`
	// Latest is the template's newest version.
	Latest int `json:"latest"`
}

// Hold is the name of one thing that holds the sandbox awake.
type Hold string

const (
	HoldExec     Hold = "exec"
	HoldPTY      Hold = "pty"
	HoldActivity Hold = "activity"
	HoldCommit   Hold = "commit"
	HoldSetup    Hold = "setup"
)

// SandboxState is the sandbox's state (section 5.2). It has exactly three
// values.
type SandboxState string

const (
	// SandboxSleeping means the sandbox is asleep.
	SandboxSleeping SandboxState = "sleeping"
	// SandboxAwake means the sandbox is awake.
	SandboxAwake SandboxState = "awake"
	// SandboxLost means the sandbox is gone.
	SandboxLost SandboxState = "lost"
)
```

The live version, the switch and the template's version come from the agent's repository on the server, so they are known in every sandbox state.

**Agent harness facts.** An app wants to show what a new conversation on an agent would offer before any session exists: the slash commands for a `/` and the subagents for an `@`. Only the harness knows these lists: its built-ins ship in the harness itself, and the rest come from plugins, skills and the home's and the workspace's files. A session's live facts are what that session's running harness loaded, with its own config, working directory and home. The agent's harness facts are what a new session of each harness, with no config of its own and in the agent's workspace, would offer. The agent owns them; neither list is derived from the other.

- **Who reads them.** The daemon runs each harness as a probe, outside any session: in the agent's workspace, with a home of its own per harness that persists across probes and daemon restarts, with no tool server and no system prompt, and with the harness opened as a probe (`Options.Probe`, section 6.2), so no hook and no MCP server runs. It opens with what defines commands and subagents alone: the marketplaces, plugins and skills of the agent's config. Then it reads the two from the facts. Codex and Native report an empty command list. Codex does not support a subagent list; Native reports its built-in subagent (262 §4.5).
- **Nothing billable.** The probe gets the agent's model endpoint for the harness built for no session, which the daemon's model route refuses, so no model call can be made.
- **Limits.** Starting the harness, with the apply, has no deadline of its own, as for a session. Reading the two lists has 10 seconds; a read that times out fails the probe. A failed probe sends nothing, so the last facts stay with their `checkedAt`. A change that fails in the apply does not fail the probe: the lists report what loaded.
- **Not work, not activity.** A probe takes no turn, writes no event, is not a hold, and does not change the agent's last activity. Sleep and self-update can interrupt it; the next trigger runs it again.
- **When.** At daemon start, on a new live version with other marketplaces, plugins or skills, when the setup script has run, which catches files it wrote in the workspace, and once when the daemon goes idle after its last turn, which catches files a turn wrote there. Probes of one harness run one at a time, with at most one queued rerun. Files changed outside a turn show up at the next trigger.
- **Stored and served.** The daemon sends the lists with the time it read them, and sends its last lists again after each reconnect; the server keeps the last report per agent and harness, by epoch (263 §5.6) and then `checkedAt`, and serves it without asking the daemon, in every sandbox state (264 §3.1).
- **What `null` means.** `checkedAt` `null`: the harness has not been probed yet, and both lists are `null`. `checkedAt` set and a list `null`: the harness does not support that list. `checkedAt` set and a list empty: the harness supports the list and offers none. Claude Code's MCP prompts are not in the agent's lists.

### 10.3 The session

The session resource carries these facts beside the session's own data (its id, external id, harness, cwd, metadata):

```go
// SessionFacts are the facts on the session resource. Their fields are
// written in JSON under camelCase names, as event data is (section 9.3);
// the types of sections 6.4 and 6.5 follow the same rule.
type SessionFacts struct {
	// Summary is the session's state in brief, so a list of sessions shows
	// each session's state without reading its view. All its fields are the
	// same facts as the session's view (section 10.5).
	Summary SessionSummary `json:"summary"`
	// Config is the session's desired config: the agent's config with the
	// session's own on top (section 7.3, step 1), each skill without its
	// files. It is always present, whatever the sandbox's state.
	// What the harness actually runs is in its live facts.
	Config Config `json:"config"`
}

// SessionSummary is the session's state in brief.
type SessionSummary struct {
	// Running is true while the main thread has a turn in state running or
	// unknown in the session's view (section 10.5.5). A turn that has
	// ended, or that the view gives as killed, does not count, so a deleted
	// session is never running.
	Running bool `json:"running"`
	// LastTurn is the main thread's latest turn. nil before the first one.
	LastTurn *SessionLastTurn `json:"lastTurn"`
	// Queued is the number of inputs queued and not yet accepted.
	Queued int `json:"queued"`
	// PendingQuestions are the session's question items in state pending
	// in its view (sections 8.2 and 10.5.4), in the order they were asked:
	// no answer recorded, and a turn that has neither ended nor been killed.
	PendingQuestions []PendingQuestion `json:"pendingQuestions"`
	// Background counts the child threads and the tasks that the session has
	// started, in one list. A kind that it has had none of is left out, and
	// the groups come in a fixed order: subagent, workflow, workflow_agent,
	// each direct before not direct, then shell, monitor, other. When the
	// session's log cannot be read, each kind has one group, with Direct
	// true, Running nil and Total 0, so that nobody takes the session for
	// one that runs nothing.
	Background []BackgroundWork `json:"background"`
	// LastActivityAt is the recordedAt of the session's latest
	// session-level fact: a turn, an item, an input or a session-level
	// marker other than a metadata update; the recordedAt of its
	// session.lifecycle.created before any of these. Agent-level facts, such
	// as a sandbox transition, do not count; otherwise every session of an
	// agent would move together.
	LastActivityAt time.Time `json:"lastActivityAt"`
	// Turns counts the main thread's turns that have a session.turn.ended,
	// whatever their outcome.
	Turns int `json:"turns"`
	// TurnsDurationMs sums those turns' time from start to end, by the
	// gateway's clock.
	TurnsDurationMs int64 `json:"turnsDurationMs"`
}

// SessionLastTurn is the main thread's latest turn in brief: its id, its
// state and reason as the session view gives them (section 10.5.5), and its
// start and end. EndedAt is nil while the turn is open.
type SessionLastTurn struct {
	ID        string  `json:"id"`
	State     string  `json:"state"`
	Reason    *string `json:"reason"`
	StartedAt Stamp   `json:"startedAt"`
	EndedAt   *Stamp  `json:"endedAt"`
}

// BackgroundWork counts the session's child threads or tasks of one kind, as
// the session's view gives them (section 10.5.5).
type BackgroundWork struct {
	// Kind is a child thread's kind or a task's.
	Kind string `json:"kind"`
	// Direct is true for the child threads that the main thread spawned
	// itself (ParentThreadID "main"), and for every task.
	Direct bool `json:"direct"`
	// Running is how many are in state running now. A child thread that is
	// idle, and a thread or task whose state is unknown, are not counted.
	// It is the session resource's only count of running child threads and
	// tasks.
	//
	// nil while the daemon cannot be reached, if something of the kind is
	// open: the sandbox is awake, so it may be running, and the view cannot
	// tell. With nothing open it is 0 also then, because what never began
	// does not run. While the sandbox sleeps it is a number: a sleeping
	// sandbox runs nothing, and its open child threads and tasks (unknown,
	// sandbox_asleep, rule 5) run again after the wake. A child thread whose
	// turn waits on a pending question stays running in the view and is
	// counted.
	Running *int `json:"running"`
	// Total is how many there have been, whatever their state now. A thread
	// whose id the harness uses again counts once.
	Total int `json:"total"`
}

// PendingQuestion is one pending question request, taken from its
// session.question.asked.
type PendingQuestion struct {
	// ID is the request's id: the id of its session.question.asked.
	ID string `json:"id"`
	// ThreadID is the thread that asked.
	ThreadID string `json:"threadId"`
	// TurnID is the turn that asked.
	TurnID string `json:"turnId"`
	// Questions are the questions asked, whole, so that a client can answer
	// from a list of sessions.
	Questions []Question `json:"questions"`
}
```

**Live facts.** What the session's harness reported it runs is kept by the server and read on its own, never as part of the session resource (264):

```go
// LiveFacts are what the session's harness says that it runs with (Facts,
// section 6.2), which the daemon reports when it can change. A field that
// could not be read keeps what the running harness said last; it is nil until
// the harness first says it. The session's threads and tasks are not here: they are in
// the session view (section 10.5), and the counts of running ones in the
// summary.
type LiveFacts struct {
	// Model is the model the main thread runs (Model).
	Model *string `json:"model"`
	// SmallModel is the small model (SmallModel). nil also when the harness
	// has none.
	SmallModel *string `json:"smallModel"`
	// Effort is the effort level the main thread's model runs with
	// (Effort). nil also when the model gets no effort level.
	Effort *Effort `json:"effort"`
	// Speed is the speed the main thread's model runs at (Speed).
	Speed *Speed `json:"speed"`
	// PermissionMode is the permission mode the harness runs
	// (PermissionMode). nil also when that is none of the three.
	PermissionMode *PermissionMode `json:"permissionMode"`
	// Rules are the allow and deny rules the harness enforces (Rules).
	Rules *Rules `json:"rules"`
	// MCPServers are the MCP servers (MCPServers).
	MCPServers []LiveMCPServer `json:"mcpServers"`
	// Marketplaces are the plugin marketplaces (Marketplaces).
	Marketplaces []LiveMarketplace `json:"marketplaces"`
	// Plugins are the installed plugins (Plugins).
	Plugins []LivePlugin `json:"plugins"`
	// Skills are the skills (Skills).
	Skills []LiveSkill `json:"skills"`
	// Env is the harness's effective environment (Env), without paddock's
	// own credential variables, which Env leaves out. A variable named
	// after one of the agent's secrets, whether or not paddock.yaml lists
	// it, keeps its name, and its value is nil (JSON null), on
	// every provider: the placeholder on E2B and the real value on a file
	// provider are never shown. The daemon hides every secret the agent
	// has, and every one it has set since it started, so a secret removed
	// while a harness still holds it stays hidden.
	Env map[string]*string `json:"env"`
	// Context is the main thread's context usage. An automatic report uses
	// the harness's lightweight summary where available (262 §6.12), including
	// the breakdown and memory files that answer supplies.
	Context *LiveContext `json:"context"`
	// Commands are the slash commands the harness offers (Commands).
	Commands []Command `json:"commands"`
	// Subagents are the subagents the harness can call (Subagents); null
	// on a harness that does not report them.
	Subagents []Subagent `json:"subagents"`
}
```

- **`config` and the live facts are kept apart.** `config` is what the session should run, and is always there. The live facts are what the harness actually runs, and win where the two differ (section 7.1).
- **The last known facts.** The daemon reports a session's live facts when they can change: when its harness starts, after each config apply and at each turn's end. The server keeps the latest report with `checkedAt`, the time the daemon read it, and serves it without asking the daemon, also while the sandbox sleeps or is lost. They are `null` only for a session that has never reported. Reading them never wakes the sandbox.
- **Threads and tasks are not live facts.** The state of child threads and tasks, also while the sandbox sleeps or is lost, is in the session view (section 10.5.5).

- **The agent's own lists.** What a new session of each harness would offer, with no config of its own and in the agent's workspace, is an agent fact (section 10.2), not derived from any session's live facts.

### 10.4 What is not a fact on a resource

- There is no `retrying` or `failed` fact. paddock never re-runs a failed turn (section 4.5), and a failure is a turn's outcome on `session.turn.ended`.
- Which version of the agent's directory a session runs is not a fact on a resource. It is in the log, as the `commit` of the session's latest `session.config.applied`; the agent's live version is on the agent (section 10.2). The daemon's version is in the log too, in `agent.daemon.upgraded`.
- Queued messages are in the session view's queue, and each input's state is on its input item (section 10.5.2). Their number is in the summary.
- Harness information (`session.harness.changed`) is information. The current state of each of its sections (model, MCP servers, skills, plugins, effort) is in the live facts.
- The adapter's capabilities (section 6.2) are not a fact on a resource. The daemon uses them to decide which adapter methods it calls; a client sees their effect in the session view and in the live facts.
- Intermediate sandbox states while waking or pausing (section 12) are not values of `sandbox.state`.
- Context usage is recorded once per turn in `session.turn.ended`, and read now through the live facts' `context`.

### 10.5 The session view

A session holds several lines of execution at once: the **main thread**, the only one that takes user messages; the **child threads** the main thread spawns (subagents, workflows and the agents of a workflow); and **tasks** that run in the background outside any turn, such as Claude Code's background Bash or Monitor, or a Codex command still open after its turn ended. Each thread is a series of **turns**. A thread has at most one open turn at a time, and turns of different threads may run at once (section 2.1).

The session view serves this structure as objects, built by paddock from the session's events and from what the daemon reports beside them (section 10.5.6):

| Object | What it is                                                                                                                                                                                                                                                                                                 |
| ------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Thread | One line of execution: `main`, or a child thread with its kind (`subagent`, `workflow`, `workflow_agent`), parent, spawning call, the harness's facts about it (agent type, description, prompt, background, model, usage, workflow phases, result, error, latest plan), its state and its reason |
| Turn   | One turn on a thread: its items, origin, triggers, state and reason, statistics, error, run records, model message stops and who stopped it |
| Item   | One entry of the conversation, in order: a message, or an event that is content, as the log has it, with its state and what came later, such as a call's result or a question's answer (section 10.5.1). Most items belong to a turn; some happen outside any turn (below) |
| Task   | One background task, on the thread that owns it, with its command, state, exit code and the end of its output. It can outlive the turn and the thread that started it                                                                                                                                      |
| Queue  | The inputs queued and not yet accepted, in queue order                                                                                                                                                                                                                                                     |
| Marker | A notice of the infrastructure, the agent's directory or the config at a place on the timeline: its event as the log has it (below) |

**Items and markers, by the kind of fact.** What the harness and the user produce is content, and content is always an item: an input, an error, the start of a task and a harness fact are items wherever they happen. An item that happens outside any turn (an input cancelled, refused, or taken with no turn running; an error, a task start or a harness fact the harness reports for no turn) is an item with `turnId` null, at its place on the timeline. What happens to the sandbox, the daemon, the agent's directory and the config is a notice, and a notice is always a marker. Markers have a place in the conversation but are no item. A marker's `type` is its event's:

- Agent-level markers are of agent-level events: each `agent.sandbox.*`, `agent.daemon.upgraded`, `agent.commit.accepted`, `agent.commit.rolled_back` and `agent.metadata.updated`. They appear in the agent's own subscription, and all but `agent.sandbox.slept` and `agent.sandbox.woke` in the view of each of the agent's sessions, from its creation on (section 9.1 rule 1), each at that session's own place and with the main-thread turn running in that session then.
- Session-level markers appear only in their session's view: `session.config.updated`, `session.config.applied`, `session.harness.changed` and `session.metadata.updated`.

A marker's id is its event's id.

**What the view leaves out.** An item and a marker hold what the log says, and the view is for people who read a conversation. What only paddock's own work needs stays in the log: `previous` of an `agent.commit.accepted`, and `to` and `sessionId` of an `agent.commit.rolled_back`. An agent sleeps and wakes many times a day and its conversations lose nothing by it, so no session has a marker of either; the agent's state says whether it sleeps now. A marker of the config shows nothing that the session's `config` (section 10.3) would not show to the same reader.

**Background work is tasks and child threads only.** A background command is a task (`shell`, `monitor` or `other`); a background agent is a child thread. No other object or marker stands for background work.

The wire shapes, reading by page and the subscriptions are 264's. This section is their semantics.

#### 10.5.1 Items and where they come from

| Item | From | Meaning |
| ---- | ---- | ------- |
| `user.text`, `user.stop`, `user.compact`, `system` | `message.queued`, `message.accepted`, `message.cancelled`, and the session's deletion | One user or system input (section 10.5.2) |
| `assistant.text` | its `message.created`; while it is generated, `message.partial` | One text the model writes, the last one of a turn included. It keeps the harness's text facts (section 3.2); the view never marks a text as the answer or a repeat. Its state is `streaming`, `complete`, `superseded` or `unfinished` (section 10.5.7) |
| `assistant.reason` | as a text | Reasoning, only where the harness reports it. Its state is that of a text |
| `assistant.tool_call` | its `message.created`, that of the `assistant.tool_result` whose `replyTo` is the call, and `message.progress` | One call and its result in one item, at the place of the call; a result that comes later does not move it. `tool` is paddock's name for the tool, `other` when unmapped, with the harness's own name in `rawName`. The input and the output are what the harness reports, in its own shape. While the call runs, the item holds a snapshot of its latest output |
| `assistant.plan` | its `message.created` | The thread's whole plan at that moment. The latest one is also on the thread |
| `session.question.asked` | the event and its `session.question.answered` | Section 10.5.4 |
| `session.error.raised` | the event | A harness error; `retrying` is true when the harness retries by itself. The error a turn ends with is also on the turn. Outside a turn, its `turnId` is null |
| `session.context.compacted` | the event | A manual compaction is in its own turn; an automatic one is in the turn that was running |
| `session.task.started` | the event | Refers to the task, at the place it started. When the harness reports no turn that started it, its `turnId` is null |
| `session.thread.started` | the event, of a child thread with no spawning call | Refers to the child thread, such as an agent of a workflow. A thread spawned by a tool call is referred to by that call's item instead |
| `session.harness.emitted` | the event | A fact the harness reports and paddock does not map: the harness's type for it and the event as the harness sent it. Outside a turn, its `turnId` is null |

An item is named by its message's kind or its event's type. Where a state is not named here or below, it is `complete`.

**Model message stops are not items.** Text, reasoning and tool calls, and a call's nested result, carry their own block facts (section 3.2.1). Each `session.model_message.stopped` adds one entry to the turn's `modelMessageStops` (264 §4.1), leaving the items untouched.

**Run records are not items.** Each `session.run.ended`, Claude Code's `result` line, is a record on its turn, in order, in the turn's `results`; the SDK names one record `RunResult`, and "run record" here means the same object: its subtype, whether it is an error, its usage, cost and duration, and the result text, each with its place and time. Codex, Pi and Native turns have none.

#### 10.5.2 Inputs and steer

The turn an input belongs to is decided only by which turn accepted it:

| State       | Meaning                                                              | Where it is                                                                                                                                                      |
| ----------- | -------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `queued`    | Queued and not yet accepted by any turn                              | In the queue; in no turn                                                                                                                                         |
| `accepted`  | Accepted by a turn                                                   | An item of that turn, at the place it was accepted. The inputs a new turn takes are its first items; an input steered into a running turn is in the middle of it |
| `cancelled` | Cancelled by a stop while queued (section 3.5)                       | In no turn: `turnId` null, at the place of the cancellation |
| `refused`   | Will never enter a turn: the session was deleted while it was queued | In no turn: `turnId` null, at the place of the deletion |

`queued` changes to one of the other three, which are final. When a turn ends before an input reaches the harness, the input stays queued for the next turn.

- **Stop and compact.** A `user.compact` is the first item of its own turn. A `user.stop` is executed by the session (section 3.5). A stop that names no target, or that names a thread with an open turn, is an item of the turn it stops; any other stop (no turn running, a task as the target, a target not known) is an item with `turnId` null at the place it was accepted.
- **Steer.** Each input carries `queuedDuringTurn`, the main-thread turn that was running when it was queued (null when the main thread was idle). The input was steered exactly when that turn accepted it, that is, when its `turnId` equals `queuedDuringTurn`. With `queuedDuringTurn` set and another `turnId`, a later turn took the input: the harness refused the steer, the turn ended before the input reached it, the running turn was a compact turn, or the input was behind one not yet accepted. The view does not say which.
- **Ids.** An input's id is its message id. A client that chose the id when it sent the message finds its message by that id in every state.

#### 10.5.3 Child threads

- **Spawning.** A child thread is spawned by a tool call (a subagent) or by a workflow. The spawning call's item names the thread, and the thread names the call; the call always comes first (section 6.3). An agent of a workflow has the workflow as its parent and no spawning call, so an item of its own, its `session.thread.started`, refers to it.
- **A child thread's output is in its own turns**, never in its parent's turn, even when the parent's turn has ended (section 2.1).
- **Started, with no turn yet.** The thread is `running` and has no open turn. While nobody can tell what runs it is `unknown`, as an open turn of it would be (section 10.5.5).
- **Continued.** When a subagent's run succeeds, only its turn ends; the thread is `idle`. When the parent continues it, a new turn starts on the same thread, and the continuing call's item names the thread it continued. The thread keeps its id and is `running` again.
- **A reused thread id.** When the harness reuses the id of a thread that ended, it is a second life of that id: a new **generation**. The generation grows by one, and the thread's start, end, state, model, usage, result, error and plan start again from the new start. The turns of earlier generations stay, each with its own generation; each turn's index counts across generations.
- **The end.** A thread is `completed`, `failed` or `stopped` only when the harness reports its end. When the system kills it, there is no end event, and the view decides its state by section 10.5.5.

#### 10.5.4 Questions

- A question is asked by a running turn, on the main thread or on a child thread, and is an item of that turn. The item's id is the id an answer names.
- **States:** `pending`, then `answered`, `dismissed` or `timed_out` (its config's `askUserTimeout`, 24 hours when it is not set; the author is then the system); or `closed`, when its turn ended first (stopped, interrupted or killed) or the session was deleted. A closed question can no longer be answered, and no answer event is written for it (section 8.2).
- Only a pending question lets the sandbox sleep with its turn open: the turn stays `running` and the question `pending`, and an answer wakes the sandbox. If the wake is a cold boot or a rollback, the turn ends `interrupted (cold_boot)` and the question is `closed`.
- The summary's pending questions and the view's question items are the same facts.

#### 10.5.5 States, and the rules for killed and unknown

Every turn, thread and task has a state and a **reason**, one field whose meaning the state gives: for a `failed` turn the error type, for an `interrupted` turn the interruption's cause, for a `killed` object how paddock knows it no longer runs, for an `unknown` object why paddock cannot tell. In every other state the reason is null.

**Turn**

| State                                           | When                                                                                                                           |
| ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| `running`                                       | The turn started, has no end event, and nothing shows it is gone                                                               |
| `completed`, `stopped`, `failed`, `interrupted` | The turn has an end event; `interrupted` only on the main thread. A `failed` or `interrupted` turn's reason is the event's    |
| `killed`                                        | No end event, but paddock knows it no longer runs, by rules 1–4, 6 and 7 below; the reason is the killed reason              |
| `unknown`                                       | No end event, and paddock cannot tell now whether it still runs; the reason is `daemon_unreachable` or `sandbox_asleep` (rule 5) |

A turn goes from `running` to an end state, `killed` or `unknown`; and from `unknown` to `running`, an end state or `killed`. A state from an end event is final. If the real end event of a `killed` turn arrives later, for example when a daemon sends it again after it reconnects, the end event wins: the state and the reason become the ones it gives.

A main-thread turn that the system interrupts always gets an end event, `interrupted` (section 5.4). Until it is written, while the daemon cannot be reached, the turn is `unknown (daemon_unreachable)`. When the session is deleted, an open main-thread turn is `killed (session_deleted)`.

**The rules for killed and for unknown while asleep.** They apply to open turns with no end event and to tasks; and rules 1, 2 and 4 to 6 also to a child thread that started and has no turn yet, as to an open turn of it.

1. The session's main-thread turn ends `interrupted` → every open child-thread turn and every task of that session that has not ended (`running` or `unknown`) is `killed`, with the interruption's cause as the reason.
2. An agent-level daemon upgrade, sandbox reboot, loss, recreation or rollback → every open child-thread turn and every task that has not ended (`running` or `unknown`) in each of the agent's sessions is `killed`, with the reason `daemon_update`, `daemon_hung` or `cold_boot`, `sandbox_lost`, `recreated` or `rolled_back`.
3. A new turn starts on the same thread, or the thread starts again or ends → the thread's earlier open turn is `killed (superseded)`.
4. The session is deleted → everything open is `killed (session_deleted)`.
5. The sandbox is asleep while a child-thread turn or a task is still open and not waiting on a question → it is `unknown`, reason `sandbox_asleep`. A sleep is a pause and does not prove that anything was killed: on E2B the memory is kept and the processes go on after the wake; on a provider whose sleep keeps no memory, such as SSH, the wake is a cold boot, which rule 2 covers. The wake makes it `running` again. Rule 2 applies as always, and so does rule 6, to what does not run any more after the wake.
6. It is gone, and no event of rules 1–4 or 7 shows it → `killed (not_running)`, by a `session.thread.killed` or a `session.task.killed`. The daemon writes it. It knows what runs beside the main thread from the starts and the ends that the harness reports, and while anything does, it asks the harness every 10 seconds (262 §6.9). What the harness leaves out of two answers in a row is gone. A single omission changes nothing: listed again, it starts over; and an answer that fails is none. What still ran in a harness that was closed, or that ended by itself, is gone at once, because no child thread and no task outlives the process of its harness. For a daemon that is gone itself, because it crashed or was restarted as planned, the gateway writes it when the next one connects (263 §5.4): it ends everything that is open in a session whose main thread is idle; and beside a main-thread turn that a stop is to end, everything but the foreground child threads inside that turn, which rule 7 ends. Beside any other open main-thread turn it writes nothing, because rule 1 ends all of it.
7. A stop forces the main-thread turn to end (`stopped`, with a null summary, section 3.5) → every open foreground child-thread turn inside it is `killed (stopped)`.

When rules 1 and 2 come from the same agent-level event, such as a rollback that ends the main-thread turn `interrupted`, the reason is rule 2's. Rule 1's reason is used only for an interruption with no agent-level event behind it.

`killed` is set only on direct evidence: the events of rules 1–4, 6 and 7. A daemon that crashes or restarts as planned while the main thread is idle interrupts no turn (section 5.4 rule 3), so what it took down in the background is `killed (not_running)` by rule 6, and the reasons `daemon_crash` and `daemon_restart` appear only through an interrupted main-thread turn.

Killed reasons: `daemon_restart`, `daemon_crash`, `daemon_update`, `daemon_hung`, `cold_boot`, `sandbox_lost`, `rolled_back`, `recreated`, `session_deleted`, `stopped` (rule 7), `superseded` (rule 3), `not_running` (rule 6). Unknown reasons: `daemon_unreachable` (the sandbox is awake, but its daemon has been disconnected for more than 5 seconds, or silent for three heartbeats) and `sandbox_asleep` (rule 5).

**Thread**

| State                            | When                                                                                                                                                                        |
| -------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `running`                        | Its open turn is `running`; or it started, has no turn yet and is not `unknown`                                                                                             |
| `idle`                           | No open turn and no end event; its latest run finished. A child thread can be continued, and the main thread takes the next message                                         |
| `completed`, `failed`, `stopped` | The harness reported the thread's end (never the main thread)                                                                                                               |
| `killed`                         | Its open turn is `killed`, or it had no turn yet when a rule killed it, and the thread has no end event; or the session was deleted while it was `idle` (`session_deleted`) |
| `unknown`                        | Its open turn is `unknown`; or it started, has no turn yet, and the sandbox sleeps (rule 5) or the daemon cannot be reached                                                 |

The rules close only what is open: an `idle` child thread stays `idle`, except when the session is deleted, the one way from `idle` to `killed`. The main thread exists from the session's creation, but its start time is set only when the harness conversation starts. After a lost conversation the main thread gets a new harness session id and keeps the id `main`.

**Task:** `running`, then `completed`, `failed` or `stopped` when the harness reports its end, with its exit code and output; `killed` by rules 1, 2, 4 and 6, from `running` or `unknown`; or `unknown` by rule 5, or while the daemon cannot be reached. As for a turn, a later end event wins over `killed`. A task can outlive the turn and the thread that started it, and its end is still recorded on that thread (section 2.1). While it runs, its output is the latest snapshot of its end the harness reports; after its end, the final one.

**Tool call:** `running` until its result arrives, then `done`, or `error` when the result is an error. A call that never got a result in a turn no longer `running` is `unfinished`.

**Text and reasoning:** `streaming`, then `complete` when the finished message arrives, `superseded` when a retry supersedes it, or `unfinished` when its turn ends first (section 10.5.7). These three are final.

#### 10.5.6 Unknown, null and freshness

When paddock really does not know a fact, the view says so instead of guessing:

- A state is `unknown`, with its reason in `reason`. No event proves the object gone. It is `running` again when the sandbox wakes or the daemon is heard again, unless an event ended it, or one of rules 1–4, 6 or 7 shows that it is gone.
- A field is `null` when the harness does not report the value (section 9.1 rule 8); for example, Codex never reports a turn's triggers or a thread's `background`.
- The view never shows `unknown` as `killed`, nor `null` as `false`.

**Freshness.** The view is the log, with what the daemon reported last beside it: a read and a subscription ask the harness nothing and wake nothing. Every state comes from the log, but for `unknown (daemon_unreachable)`, which comes from the connection. What only the harness knows and no event holds is in the daemon's reports: a child thread's model, usage, phases, result and error, and the output of a running task. The daemon reports them when they have changed (263 §5.4), so while it is connected they are at most 10 seconds old; while the sandbox is asleep the view shows them as they were last.

**What a report covers.** A report names the last event that the daemon had recorded when it asked the harness. It says something only of a child thread or a task whose current start is at or before that event. A thread id can be reused, and a task id too: it is the latest start that matters. One that started later shows none of these facts until a report covers it. After its end event, a task's output is the one of that event.

#### 10.5.7 Streaming and superseded

- **One object, one id.** A text or reasoning being generated is an item in state `streaming` whose text is the whole text so far. Its id is the id of the message it becomes, from its first fragment to its end (section 9.6.5). When the finished message arrives, the same item becomes `complete`; the view never holds both.
- **Superseded by a retry.** When the harness reports an error it retries by itself (a `session.error.raised` with `retrying` true), the texts and reasoning of the same thread that are still `streaming` will never finish. Each becomes `superseded` and keeps the text generated until then: its `message.created` with that state comes right before the error (section 9.6.4), so a superseded item is in the view of every later reader. This is a fact about the harness's retry, not a display rule: whether and how to show a superseded item is the client's choice. A superseded item stays in the view like any other; what the retry generates is new items.
- **A stream with no end.** When a turn is no longer `running` and one of its texts or reasoning items is neither finished nor superseded, paddock sets it to `unfinished`, keeping the text generated until then, the same as a tool call with no result. Only the daemon holds the text being generated, so only the daemon can record it: when it ends the turn, the `message.created` of each such item comes right before the `session.turn.ended` (section 9.6.4), and the item is in the view of every later reader. A turn that ends without the daemon that ran it, by an end written after a crash, a reboot or a lost sandbox or by a kill under the rules of section 10.5.5, records no text. The item then exists only for a subscriber that held the stream, who sees it become `unfinished`; a later read, which is made from the log, does not have it.

#### 10.5.8 Positions and time

- **Order is the position.** Every thread, turn, item, task, marker and run record has a **position**. Within one session, comparing positions as strings gives their order. Threads, turns, items, markers and the queue are each ordered by position. A client shows things in position order and does not sort them by time. The order in which changes reach a subscriber is not the display order.
- **A position is the order in which paddock recorded the facts.** For an item, it is the moment the item appeared: a tool call's item is at the place of the call and does not move when the result arrives later; an input's item is at the moment a turn accepted it; a turn is at its start. Main-thread turns never overlap, so a turn that a daemon sends again after a reconnect is still placed among the other main-thread turns by its start, with the inputs it accepted inside it.
- **Every time has two clocks.**

```go
// Stamp is the time of one fact on both clocks.
type Stamp struct {
	// OccurredAt is when it happened, on the writer's clock. It is not
	// ordered: a fact a daemon sends again after a reconnect keeps its
	// original time (263 §5.6), which may be earlier than the facts before
	// it and much earlier than RecordedAt. For a fact still streaming, it
	// is the time of its latest update.
	OccurredAt *time.Time `json:"occurredAt"`
	// RecordedAt is when paddock recorded it, consistent with the position
	// and never decreasing. nil while the fact is still streaming or live
	// progress, which is not recorded yet.
	RecordedAt *time.Time `json:"recordedAt"`
}
```

- **The end of a killed object.** Its end is the stamp of the event that is the evidence; under rule 6, of the `killed` event. A `running` or `unknown` object has no end.
- **Which clock.** To show when something happened, use `occurredAt`; to know when paddock learned it, use `recordedAt`. A turn's start and end may be recorded by different writers, for example its start by the daemon and a `sandbox_lost` interruption by the gateway, so the difference of their `occurredAt` is approximate; the duration the harness measured is in the turn's statistics.
- **Catching up.** A turn that happened while a client was away shows up, when the client returns, with its original position and its original `occurredAt`, never stamped with the time of the catch-up.
- **Opaque cursors.** The API gives two kinds of opaque strings for the view (264). A **Cursor** names a place to continue from: a place in a session's view, which a subscriber stores and passes back to resume after it, or a page of a list, such as a thread's turns, which a reader passes back to read on. A **Position**, above, orders the view's objects. Both are opaque: a client stores them and passes them back, and never parses them or computes with them. Only positions may be compared, and only within one session.

#### 10.5.9 Ids

Every id is stable from the moment it appears, so a client may key its own records by it.

| Object                                                 | Id                                                                                                                       |
| ------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| An item that holds a message | The message's id (`msg_`). While a text or reasoning is generated, its item already has the id of the message it becomes; a tool call's result keeps its own message id |
| An item that holds an event | The event's id (`evt_`): of a question, the id that an answer names; of a reference to a task or a thread, the id of its start |
| Run record                                             | The id of its `session.run.ended` (`evt_`)                                                                               |
| Marker                                                 | The id of its event (`evt_`)                                                                                             |
| Turn                                                   | paddock's turn id                                                                                                        |
| Thread, Task                                           | The harness's id (1 to 255 bytes); the main thread's is `main`                                                           |

---

## 11. Fork and rewind

**Agent fork** (509) gives a new agent a copy of an agent's directory with its whole history, of its log, under new event and session ids, and of its `/home/user`. Message, turn and thread ids are unique within an agent's log, so the copy keeps them.

Session fork, rewind and checkpoints are not built. Only the constraints that must hold now so that they stay possible are part of the model. Their events, fields (such as a fork's origin) and capability flags are left out until they are built (section 1.2).

- **Session fork:** a new session starts from session S at message X, with S's history up to X.
- **Rewind:** session S goes back to message X and continues from there.

**Constraints**

1. **The cut point is paddock's own message id**, and it names a user message. Mapping it to each harness is adapter work (262): Claude's uuid, the Codex turn that holds it, a Pi entry id.
2. **The log stays immutable.** A session fork within one agent will reference its parent's history rather than copy events, because message ids are unique within the agent's log. A rewind will mark later events as superseded rather than delete them.
3. **Thread ids are unique within a session.** The envelope carries both `sessionId` and `threadId`.
4. **Conversation and files rewind separately.** The workspace is shared by all of an agent's sessions, so files can only be restored at the agent level.

---

## 12. Deferred to implementation

**262 (adapters, mechanism inside the sandbox)**

- How each adapter delivers a message into a running turn.
- All "to wire" and "partial" items and the adapter bugs in Appendix A, including `StopThread` via `stop_task` / `turn/interrupt`.
- Mapping the fork/rewind cut point to each harness (Claude uuid, Codex turn, Pi entry id).
- Implementing `Facts()`, the live context usage and the commands among them, and `Work()` (Appendix A).
- Config changes the agent makes inside a session (for example `codex mcp add`).
- How the daemon ends the harness process when the harness ignores a stop (section 3.5).
- How each change is confirmed to have taken effect, per change kind (section 7.3).
- How each adapter reports its harness's questions and passes the answers back (section 8.2), including Pi's `ask_user` tool and the Claude Code `workspace` mode on `default` (section 6.5).
- How each adapter builds `assistant.plan` from its harness's plan tools (section 3.2).
- How each adapter matches native blocks and reports text facts, model message stops and CLI run records (262 §4).
- `paddockd sandbox`, the in-sandbox process that serves sandbox access (section 5.6).

**263 (daemon–gateway protocol and server side)**

- Delivery of messages from the gateway to the daemon.
- How a sandbox reboot is done, the threshold for judging the daemon hung, and what happens when a reboot fails.
- How the runtime proves a sandbox gone, and the rollback check on wake (section 5.2).
- How a cold boot is detected (section 5.3).
- How a daemon crash is detected (section 5.4 rule 3).
- Intermediate sandbox states (waking, pausing) and closing the race between the idle check and the sleep: a message arriving after the idle check or while a pause is starting must keep the agent awake; a message arriving during wake backoff stays queued until the wake.
- The hold of sandbox access: the hold period, and how a PTY's activity reaches the sleep decision (section 5.1).
- Timing pending questions and writing their timeout answers; delivering answers to the daemon (section 8.2).
- How the runtime reaches `paddockd sandbox` for each primitive (section 5.6).
- Runtime leases, E2B calls and the supervisor (with 262).
- Throttling of live `message.partial` and `message.progress` frames: how often a frame is sent and how much unsent text triggers one.
- How much recent tool output a `message.progress` snapshot keeps.

**264 (API / SDK)**

- The API and SDK that serve the agent and session resources, their facts included, and the session view: its wire shapes, reading by page, and the subscriptions that push the agent, its sessions and each session view (section 10).
- The answer API for questions, and who may answer (section 8.2).
- How long a retried send with the same message id is recognized (section 3.2).

**265 (security)**

- How secrets reach the harness. Secrets are not part of `Env`.

**Later, in no spec yet**

- A cap on how long tasks keep the agent awake (can be added without conflict).
- Carrying history over after a lost conversation (can be added without conflict).
- Built-in extensions on top of human in the loop.
- Blocking requests: a tool call held until the answer to its request arrives, with a timeout (section 8.1).
- Tools for the agent to read its own log.
- Session fork, rewind and checkpoints.

**Unverified fact:** whether a foreground Claude subagent can be continued.

---

## Appendix A. Per-harness support

This appendix covers the external CLIs, Claude Code, Codex and Pi, in the versions of `harness-versions.json`. For Native, see 262 §4.5. How each adapter speaks its harness's protocol is in the adapter's own document: [Claude Code](../../agentsdk/internal/claudeadapter/AGENTS.md), [Codex](../../agentsdk/internal/codexadapter/AGENTS.md), [Pi](../../agentsdk/internal/piadapter/AGENTS.md).

Legend: **done** = the harness supports it and the adapter does it · **to wire** = the harness supports it, the adapter does not use it yet · **partial** = only part is possible · **cannot** = the harness has no way to do it · **n/a** = no such concept (declared in `Capabilities`) · **unverified** = not yet checked.

### A.1 Calls, settings and facts

| Part of the contract | Claude Code                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | Codex                                                                                                                                                                                               | Pi                                                                                                                                                       |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Capabilities                                       | done                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | done                                                                                                                                                                                                | done                                                                                                                                                     |
| `Options.SystemPrompt` | done (`--system-prompt-file` on every process start, including a resume) | done (`baseInstructions` on `thread/start` and `thread/resume`)                                                                                                                                     | done (`--system-prompt <file>` on every process start)                                                                                                   |
| The model of a process that starts | done (`--model` on every process start, including a resume)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | done (`model` on `thread/start` and `thread/resume`)                                                                                                                                                | done (`--model` on every process start)                                                                                                                  |
| `Options.Conversation`, `ErrConversationLost` | done                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | done                                                                                                                                                                                                | done                                                                                                                                                     |
| StartTurn with message ids | done (`uuid`) | done (`clientUserMessageId`, one per `turn/start`; when a turn starts with several messages, no per-message id is sent)                                                                             | partial: **cannot** pass an id; the messages are joined into one `prompt`, which Pi takes whole or not at all                                        |
| Deliver: taken | done (fold)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            | done (`turn/steer` with `expectedTurnId`)                                                                                                                                                           | done (`steer`, confirmed through `queue_update` and the user `message_start`)                                                                            |
| Deliver: refused | done (refuses while stopping or after the turn ended: `command_lifecycle` refused, cancelled or discarded, or process exit)                                                                                                                                                                                                                                                                                                                                                                                        | done (any `turn/steer` refusal, such as `activeTurnNotSteerable`)                                                                                                                                   | done (`steer`; refused when the turn ends before Pi takes the message, after a `clear_queue`)                                                            |
| StopTurn                                           | done                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | done                                                                                                                                                                                                | done (`abort`, then the process is ended if the turn does not end in time); an abort without a stop request ends the turn `failed` with `harness_failed` |
| Compact                                            | done (the user line `/compact`, with `uuid`; a failed `/compact` ends the turn `failed`)                                                                                                                                                                                                                                                                                                                                                                                                                                                               | done (`thread/compact/start`; the next `turn/started` is the compact turn)                                                                                                                          | done (`compact`; the adapter reports the turn around the command, with usage and cost from its result)                                                   |
| StopThread                                         | done (`stop_task`); a workflow agent returns `ErrUnsupported`: Claude Code acknowledges `stop_task` on its id and does nothing, and stops it only with its workflow                                                                                                                                                                                                                                                                                                                                                                                    | done (`turn/interrupt` on the child's running turn; a stop of a child whose first turn has not started is held until that turn starts; a thread that is not running returns nil)                    | n/a                                                                                                                                                      |
| StopTask                                           | done (`stop_task`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | done (`thread/backgroundTerminals/terminate`)                                                                                                                                                       | n/a (`abort_bash` cannot target one command)                                                                                                             |
| AnswerQuestion | done (answers the `can_use_tool` request with `allow` and the answers in `updatedInput`) | done (answers `item/tool/requestUserInput` with its `answers`)                                                                                                                                    | done (the result of the `ask_user` tool call)                                                                                                         |
| Threads of `Work`                                  | partial: no list query; done from `task_*` events plus `background_tasks_changed` (live background set only, re-sent on a repeated `initialize`), and workflow phases and agents (model, phase, token total, result preview, error) from `task_progress.workflow_progress`; **cannot** a child usage breakdown (only a token total); a subagent rests after a completed run | done (followed children, `thread/loaded/list`, then `thread/read` per id); a child that Codex does not run rests | done (main thread only)                                                                                                                                  |
| Tasks of `Work`                                    | partial: only `background_tasks_changed` plus `task_*` events; output of shells and monitors from `get_task_output`; the command, the exit code and the last output are in the events (from the starting tool call, the notification summary and the `output_file`)                                                                                                                                                                                     | done (`thread/backgroundTerminals/list` per thread, child threads included); **cannot** output; exit code from `item/completed`, in the event                                              | n/a                                                                                                                                                      |
| `context` | done (`get_context_usage`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | partial: no on-demand request, only the latest `thread/tokenUsage/updated`; **cannot** threshold, breakdown or memory-file tokens; memory files only from the `thread/start`/`resume` response      | partial (`get_state`, `get_session_stats`); **cannot** threshold or breakdown                                                                            |
| `commands` | done (the `commands` list of the `reload_plugins` reply) | unverified                                                                                                                                                                                          | done (`get_commands`)                                                                                                                                 |
| `subagents` | done (the `agents` list of the `reload_plugins` reply) | **cannot**: no app-server request lists agent roles (0.162.1 protocol schema; `Thread.agentRole` only labels a spawned child)                                                                                                                          | **cannot**: no subagents                                                                                                         |
| `model`: the fact / the setting | done / done (`set_model`, live)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        | done / done (`thread/settings/update`, next turn)                                                                                                                                                   | done (`get_state`) / partial: restart only (`--model`, confirmed with `get_state`)                                                                       |
| `smallModel`: the fact / the setting | done (`ANTHROPIC_DEFAULT_HAIKU_MODEL` or `ANTHROPIC_SMALL_FAST_MODEL` of the environment) / done (`settings.json` `env`, live) | **cannot**: no general small model, so the setting is refused                                                                                                                          | **cannot**: no small or auxiliary model, so the setting is refused                                                                          |
| `effort`: the fact / the setting | done (`get_settings` `applied.effort`) / done (checked against `ModelInfo` (675 §5.4), or read back for a model that has none; `apply_flag_settings` `effortLevel`, live) | done (`thread/read`) / done (checked against `ModelInfo.Efforts`; `thread/settings/update`, next turn; taking it out restarts, 262 §4.3)                                                               | done (`get_state` `thinkingLevel`) / done (checked against `get_available_thinking_levels`; `set_thinking_level`, live)                                  |
| `speed`: the fact / the setting | done (`fast_mode_state`) / done (fast only when `ModelInfo` has it (675 §5.4), or read back for a model that has none; `apply_flag_settings` `fastMode`, live) | done (`threadSettings.serviceTier`) / done (fast is the `priority` tier, checked against `ModelInfo.Fast`; `thread/settings/update`, next turn)                                                    | partial: only `standard`; `fast` is refused                                                                                        |
| `permissionMode`: the fact / the setting | done / done (`bypass`, `auto`, `workspace`; `set_permission_mode`, live)                                                                                                                                                                                                                                                                                                                                                                                                                                                                               | done / done (`bypass`, `auto`, `workspace`; `thread/settings/update`)                                                                                                                               | partial: only `bypass`; the other modes are refused                                                                                  |
| `rules`: the fact / the setting | done (`list_permission_rules`) / done (`apply_flag_settings`, live, read back with `get_settings`)                                                                                                                                                                                                                                                                                                                                                                                                                                                     | done (read `CODEX_HOME/rules/paddock.rules`) / done (rules file written after `codex execpolicy check` read it; loaded once per thread, so a restart)                                               | **cannot**: no rule system, so the setting is refused                                                                                            |
| `mcpServers`: the fact | done (the `mcpServers` list of the `reload_plugins` reply) | done (`mcpServerStatus/list`)                                                                                                                                                                       | partial: only text through `/mcp`; config files read directly                                                                                            |
| an MCP server that is new, other or gone | done (`mcpServers` in the home's `.claude.json`, which Claude Code looks at every second, then `mcp_toggle`) | done (`config/batchWrite` + reload)                                                                                                                                                                 | partial: edit `mcp.json`, then restart; to wire `switch_session` (aborts a running turn)                                                                 |
| an MCP server switched on or off | done (`mcp_toggle`) | done (`mcp_servers.<name>.enabled` through `config/batchWrite` + reload)                                                                                                                            | partial: config file only, then restart                                                                                                                  |
| `marketplaces`: the fact | done (`plugins/known_marketplaces.json` of the home) | done (`plugin/list`, with the source from `config/read`)                                                                                                                                            | **cannot**: no marketplaces                                                                                                                              |
| a marketplace that is new, other or gone | done (`claude plugin marketplace add`/`remove`, then `reload_plugins`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 | done (`marketplace/add` / `marketplace/remove`, then a `config/batchWrite` reload)                                                                                                                  | **cannot**: no marketplaces, so the setting is refused                                                                                                      |
| `plugins`: the fact | done (`reload_plugins`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | done (`plugin/list`)                                                                                                                                                                           | done (Pi packages: `settings.json` of the home and the project)                                                                                          |
| a plugin that is new, other or gone | done (`claude plugin install`/`uninstall`, then `reload_plugins`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      | done (`plugin/install` / `plugin/uninstall`)                                                                                                                                                        | done (`pi install`/`remove` in the home, then restart)                                                                                                   |
| a plugin switched on or off | done (`claude plugin enable`/`disable`, then `reload_plugins`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | done (`plugins."<id>".enabled` through `config/batchWrite` + reload)                                                                                                                                | done (settings resource filters, then restart)                                                                                                           |
| `skills`: the fact | done (the skills' folders of the home and the project, and `reload_skills`) | done (`skills/list`)                                                                                                                                                                                | done (`get_commands`)                                                                                                                                    |
| a skill that is new, other or gone | done (write or delete the folder, then `reload_skills`)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | done (write or delete the folder, then `skills/list` with `forceReload`)                                                                                                                            | done (write or delete the folder, then restart)                                                                                                          |
| a skill switched on or off | done (`skillOverrides` in the home's `settings.json`, live) | done (`skills/config/write`, then a `config/batchWrite` reload; effect on a loaded thread unverified)                                                                                               | done (the folder is there only while the skill is on, then restart)                                                                                      |
| `env`: the fact | done (the env of the start, and `get_settings`) | done (what the process was started with + config set)                                                                                                                                                                           | done (what the process was started with)                                                                                                                 |
| `env`: the setting | done (`settings.json` `env`, live; one that is no longer set through the flag settings) | partial: restart only                                                                                                                                                                               | partial: restart only                                                                                                                                    |
| Close                                              | done                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   | done                                                                                                                                                                                                | done                                                                                                                                                     |

### A.2 Events

| Event                         | Claude Code                                                                                                                                                      | Codex                                                                                                                                  | Pi                                                                                                                      |
| ----------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| session.thread.started | done (`task_started`), workflow agents included; `parent_task_id`, `tool_use_id` and `prompt` kept                                                               | done (`subAgentActivity started`), grandchildren included                                                                              | n/a                                                                                                                     |
| session.thread.ended | done: a stopped run, a finished workflow or a finished workflow agent; a completed subagent run ends only its turn; without an end signal, `stopped` when it runs no more (262 §4.2) | done: `subAgentActivity` or its own turn interrupted, or that turn failed; a completed run ends only its turn; grandchildren included  | n/a                                                                                                                     |
| session.turn.started / `triggers` | done / done                                                                                                                                                      | done / **cannot**                                                                                                                      | done / n/a                                                                                                              |
| `summary` of session.turn.ended | done                                                                                                                                                             | partial: **cannot** cost, stop reason, round trips                                                                                     | partial: **cannot** duration                                                                                            |
| session.run.ended | `result` line (262 §4.2) | — | — |
| session.model_message.stopped | 262 §4.2 | — | 262 §4.4 |
| message.created, message.partial | done on the main thread and child threads (`--forward-subagent-text`); workflow agents done (tail transcripts)                                                   | done                                                                                                                                   | done                                                                                                                    |
| `assistant.text` facts        | — | `phase` | — |
| message.progress | done (`tool_progress`)                                                                                                                                           | done (`item/commandExecution/outputDelta`)                                                                                             | done                                                                                                                    |
| session.task.started, session.task.ended | done; **cannot** exit code as a field                                                                                                                            | done, child threads' terminals included                                                                                                | n/a                                                                                                                     |
| session.error.raised | done (`api_retry` from `error_status`, then `error`; API-error assistant lines from `error`)                                                                     | done (`codexErrorInfo` and its `httpStatusCode`)                                                                                       | done (retries and final provider errors, all `harness_failed`: Pi reports them only as text)                            |
| session.context.compacted | done (`compact_boundary`)                                                                                                                                        | done (`contextCompaction`; `manual` inside the turn `thread/compact/start` started, otherwise `auto`)                                  | done (`compaction_start` / `compaction_end`; `tokensAfter` is null, since Pi learns the size after from the next reply) |
| session.harness.changed | done                                                                                                                                                             | done                                                                                                                                   | partial: model, effort and failed MCP servers                                                                           |
| session.harness.emitted | done                                                                                                                                                             | done                                                                                                                                   | done                                                                                                                    |
| session.question.asked | done (`can_use_tool` for AskUserQuestion; Claude Code started with `--permission-prompt-tool stdio`) | done (`item/tool/requestUserInput`)                                                                                                 | done (the adapter's `ask_user` tool)                                                                                  |
| `assistant.plan` | done (Claude Code's own files of the checklist, read after `TaskCreate` and `TaskUpdate`) | done (`update_plan`)                                                                                                                | n/a (no plan tool)                                                                                                      |

### A.3 Adapter and transport bugs and gaps

Items 3 to 6, 9 to 12, 14 to 17 and 19 are faults that an adapter or the link must not have; 262 §4 and §6.8 and 263 §3.1 say how that is kept. The others are how it is.

1. Not used. The numbers of this list are kept fixed because code comments cite the items by number.
2. **The Codex child `thread/started` branch never runs.** Codex sends no `thread/started` for a child thread; the link comes only from the parent's `subAgentActivity` item.
3. **Codex idle children are recorded as completed**, even after an interrupt or an error.
4. **Codex grandchildren and their terminals are not tracked.** Only `subAgentActivity` on the main thread is followed, and background terminals are counted only on the main thread.
5. **Claude drops `parent_task_id`, `tool_use_id`, `run_id` and `prompt`** from the `task_*` lines, so a child thread has no parent, spawning call or prompt.
6. **A failed config apply is recorded as applied and never retried.** After a failed apply, the daemon's own record of the session's config still holds the new config, so the change is not tried again.
7. **A model the harness refused is kept.** Claude Code and Codex start their next process on the refused model instead of the previous one.
8. Not used.
9. **The Claude Code process is restarted for env and permission changes**, although Claude Code can take both live (Appendix A.5).
10. **Pi allow/deny rules are reported as applied but never enforced.** Pi has to refuse them (section 6.2).
11. **The small model is silently ignored on Codex and Pi.** Both have to refuse it (section 6.2).
12. **An MCP toggle within about a second of adding the server is silently skipped.**
13. **Live frames are dropped during a link outage.** While the daemon is disconnected from the gateway, `message.partial` and `message.progress` frames are dropped and never resent.
14. **Nothing live is replayed for a client that joins mid-stream.** It sees the in-progress message only at the next snapshot; if generation pauses, it sees nothing until then.
15. **No layer streams reasoning.** Every adapter drops the harness's reasoning pieces, so reasoning appears only once its `message.created` is stored.
16. **Only Pi sends tool progress.** Claude Code and Codex send none.
17. **Claude subagent text does not stream.** A child thread's text arrives only as its finished message.
18. **An unfinished stream leaves its in-progress message until the turn ends.** When the harness never sends the finished message, for example after a Claude Code interrupt mid-block, the in-progress message stays until `session.turn.ended`.
19. **Pi stream keys can collide.** Pi's keys are built from a millisecond timestamp. When two messages in one turn get the same key, the second message is dropped as a duplicate.
20. **Snapshot frames cost grows quadratically with message length.** Each frame carries the whole text so far.

### A.4 Permission modes

1. **The `auto` mode** (section 6.5) is Claude Code's `--permission-mode auto` and Codex's `approvalsReviewer: auto_review`.
2. **`workspace` on Claude Code is permission mode `default`** (section 6.5), with Claude Code always started with `--permission-prompt-tool stdio`: the adapter allows the `can_use_tool` request of an MCP tool that no rule asks for, makes a question of AskUserQuestion (section 8.2), and denies every other one.
3. **The agentsdk permission constants** are the three modes of section 6.5: `PermissionBypass` (`"bypass"`), `PermissionAuto` (`"auto"`) and `PermissionWorkspace` (`"workspace"`).

### A.5 Per-harness timing of config changes

Each change takes effect **as early as the harness allows**; how is the adapter's business (section 7.3).

- **live:** mid-turn, from the next step.
- **next turn:** at the next turn, with no restart.
- **restart session:** with the next process of that session's harness. When nothing runs in it, the daemon starts the new one at once.
- **new sandbox:** only a newly created sandbox picks it up.

| Change                                            | Claude Code                                                                                                                                                                                                                                 | Codex                                       | Pi                                                                             |
| ------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------- | ------------------------------------------------------------------------------ |
| model                                             | live                                                                                                                                                                                                                                        | next turn                                   | restart session                                                                |
| small model | live (ANTHROPIC_DEFAULT_HAIKU_MODEL in settings.json env is used from the next small-model call, mid-turn) | not supported (no general small model)      | not supported (no small model)                                                 |
| effort                                            | live                                                                                                                                                                                                                                        | next turn; taken out: restart session | live                                                                           |
| speed                                             | live (fast mode only on models that offer it, such as `claude-opus-5-5`)                                                                                                                                                                    | next turn                                   | only `standard` is supported                                                   |
| permission mode                                   | live                                                                                                                                                                                                                                        | next turn                                   | only `bypass` is supported                                                     |
| allow/deny rules                                  | live                                                                                                                                                                                                                                        | restart session (fixed at thread creation)  | not supported (no rule system)                                                 |
| env | live (settings.json env reaches the process and later tool commands; a key that is no longer set has the value of the process's start again) | restart session                             | restart session                                                                |
| MCP                                               | live                                                                                                                                                                                                                                        | next turn, no restart (mid-turn unverified) | restart session                                                                |
| plugins                                           | live                                                                                                                                                                                                                                        | next turn, no restart                       | restart session                                                                |
| marketplaces                                      | live (through `reload_plugins`)                                                                                                                                                                                                             | next turn, no restart (mid-turn unverified) | not supported                                                                  |
| skills                                            | live                                                                                                                                                                                                                                        | next turn, no restart                       | restart session                                                                |
| instructions                                      | restart session                                                                                                                                                                                                                             | restart session                             | restart session                                                                |
| setup script                                      | new sandbox                                                                                                                                                                                                                                 | new sandbox                                 | new sandbox                                                                    |
