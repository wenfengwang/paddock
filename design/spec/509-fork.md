# Agent fork (509)

## Contents

1. Purpose and scope
2. The API
3. The stop of the source
4. What the new agent gets
5. The new agent starts quiet
6. The file copy
7. paddock's own files
8. How a caller learns the outcome
9. Failure
10. What is not copied, and what is left out

---

## 1. Purpose and scope

An agent is two things. Its records live in paddock's databases: its directory with the whole history (351), its secrets, its sessions, and its event log. Its files live in its sandbox: the workspace, the memory, and each session's harness home, where Claude Code, Codex, Pi and Native keep their own conversation files.

Sometimes an agent has to continue somewhere else, such as on an SSH machine of the project's own instead of an E2B sandbox. Recreating the sandbox does not do that: a recreate gives the agent an empty disk and starts every session's conversation over (261 §5.2). A fork does. It makes a new agent from an existing one, with a copy of the records and of the files, and each of the new agent's sessions carries on the same harness conversation from where the source's stood.

This document says what a fork does, end to end. 264 §3.1 lists the route, 261 §5.2 the sandbox transitions it writes, 263 §2.3 the internal calls, and 395 §2 how the files move between sandboxes.

A fork works within one deployment: the source and the new agent are in the same project of the same deployment.

## 2. The API

| Operation     | Method and path               | Request       | Response |
| ------------- | ----------------------------- | ------------- | -------- |
| Fork an agent | `POST /agents/{agentId}/fork` | `ForkRequest` | `Agent`  |

`ForkRequest` has one field, `sandboxProvider`: the provider instance the new agent's sandbox is created on, named as for an agent create (264 §3.1, sandbox provider). Left out, it is the source's own `sandboxProvider`.

- The route is the api's. It takes a deployment credential; a client token is `403 forbidden`. It asks the auth plugin `agents.write` on the source and `agents.write` on the source's project, the check a create makes.
- It takes an `Idempotency-Key` and stores a receipt (264 §5.3): a retry with the same key returns the same new agent and starts nothing. While the runtime has the claim but the gateway's part of it is not confirmed yet, the retry is `503 unavailable(busy)`. A claim that the gateway never confirmed is taken back as if nobody had asked, and a retry claims anew. A fork that ended `lost` is returned as the new agent with `sandbox.state` `lost`. A fork goes on when its caller goes away, and when the request is cut before the runtime answered it, the api asks the runtime again under the same ids until it has an answer (264 §3.1). Once the fork is claimed, the runtime alone brings it to its end (section 9).
- The response is `200` once the new agent's records are claimed: before the source is stopped. The stop, the log copy and the file copy run afterwards, as one step of the runtime (sections 3 to 6). The `Agent` has a new `agt_` id, its `createdAt` is the time of the fork, it carries the source's metadata and live version, it has no sessions until the log copy is in, and its `sandbox.state` is `sleeping` (section 8).

| HTTP | `code` / `reason` | When |
| --- | --- | --- |
| 404 | `not_found` | No such source, or one the credential may not read |
| 403 | `forbidden` | A client token, or a credential without `agents.write` on the source or on its project |
| 400 | `invalid_request`, `details.field` `agentId` | The path's agent id is not an `agt_` id |
| 400 | `invalid_request`, `details.field` `sandboxProvider` | The value names no instance an agent create could use (264 §3.1, sandbox provider) |
| 409 | `conflict(sandbox_provider_in_use)` | An SSH instance another agent names (395 §3.5), the source itself included: an SSH source must name another instance |
| 409 | `conflict(sandbox_lost)` | The source's sandbox is lost: there is nothing to stop and no file to read |
| 503 | `unavailable(busy)` | Another operation holds the source's sandbox, such as a wake, a pause or another fork in progress, or a retry finds this fork's claim not confirmed yet. Retryable, with `Retry-After: 1` |
| 503 | `unavailable(disconnected)` | Any other transient failure between the services, such as a claim whose fork operation the gateway has already ended. Retryable |

On each of these, nothing is created and the source is not stopped, except a retry's `busy`, which keeps the claim the first attempt made.

The server SDKs have the call on the agent handle: `Fork` in Go and `fork` in the JavaScript server package. The client SDK has no fork: a fork creates an agent in a project, which a client token never does. The CLI has `paddock agents fork <agent> [--sandbox-provider <instance>]`, where `--sandbox-provider` takes the same value as `agents create`'s.

## 3. The stop of the source

The source's files are read from a stopped sandbox, so that nothing changes them while they are copied and the copy matches the log. A fork therefore stops the source for real: not a sleep, which on E2B and InstaBox keeps the sandbox's memory, but a stop of every process with no memory kept.

Before the response, the runtime lends the source to the new agent: until the copy has ended, nothing else touches the source's sandbox, and what is asked of it meanwhile waits. The gateway puts a hold owned by the fork's operation on the source and on the new agent. The hold closes the source's links, and while it stands the gateway accepts no `Hello` and no daemon append for either agent (263 §5.4). Only the operation that set a hold releases it. The stop runs after the response:

1. The runtime calls the provider's `Reboot` (395 §4.1), which ends every process paddock and the agent started and keeps the disk: E2B boots the sandbox from its disk, InstaBox kills every process, SSH and the local provider stop every process of `user` and of paddock.
2. It appends `agent.sandbox.rebooted` with reason `cold_boot` to the source's log, and, when the source was awake, `agent.sandbox.slept`. From then on the source reads `sleeping`.
3. What the stop cut off follows the existing rules of a cold boot (261 §5.3, §4.5). A turn still open ends `interrupted (cold_boot)` when the source's daemon next starts, and a turn whose origin is `user` or `system` is then continued once in the same conversation. Queued messages stay queued and are delivered then (261 §5.4 rule 7). Child threads and tasks get no end event.
4. While its files are copied, only the source's sandbox service runs, to serve the read; its supervisor and daemon do not, and under the hold no daemon of the source is welcomed or writes anything.
5. When the copy has ended, whether it worked or not, the source is free again: its hold is released and its sandbox paused. A wake asked for in the meantime, by a message, an answer, a file operation, an exec or a terminal, runs then. The next start of its sandbox begins with a reboot, which ends what still ran for the copy. The source behaves as after any reboot.

The time the source's sandbox runs for the fork, from the stop until it is free again, and the time the new sandbox runs for the copy, from its create on, are both recorded as usage.

## 4. What the new agent gets

A fork copies the source as it stands in one consistent snapshot taken after the stop of section 3.2. A message sent to the source between the stop and the snapshot is in the copy, and is closed there as section 5 says.

| What                                                                                                                         | Where it lives                                             | The new agent's copy                                                                                                                                                                            |
| ---------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Registry entry                                                                                                               | `api_agent_registry`                                       | A new row with the name of the source's template; the provider instance of the request, or the source's                                                                                         |
| Secrets                                                                                                                      | `api_things`                                               | Every secret, with its name, value, hosts and `setAt`. A secret is sealed with its agent's id (265 §4), so each value is opened under the source's id and sealed again under the new agent's    |
| Own idle sleep and `selfEdit`                                                                                                | `gw_agent_lifecycle`, `gw_agent_directory`                 | Copied when the fork is claimed, and again from the snapshot of the log copy                                                                                                                    |
| The directory: every commit with its author, message and status, the template's versions, the live and the last good version | `gw_agent_commits`, `gw_agent_skills`, `gw_agent_packs`, `gw_agent_directory` | Copied from the snapshot of the log copy, with the new ids of the sessions that made the commits; then the commit of section 5. Until that is in, the new agent shows the source's live version |
| Event log                                                                                                                    | `gw_events`                                                | The source's events from `seq` 1 to its head in the snapshot, in order, under the rules below, followed by the closes of section 5                                                              |
| Metadata, sessions with their own configs, turns, queued messages, questions, message ids                                    | The gateway's projection                                   | Copied from the snapshot of the log copy, under the new ids (263 §3.7); then the closes of section 5 are applied                                                                                                                 |
| Session system prompts                                                                                                       | `gw_sessions.system_prompt`                                | Copied to the mapped session                                                                                                                                                                    |
| Files                                                                                                                        | The source's sandbox                                       | `/home/user` (section 6)                                                                                                                                                                        |

Each copied event keeps what is unique only within its agent's log, and gets a new value for what the deployment keeps unique across agents:

- `agentId` is the new agent's.
- `id` is a new `evt_` id, and `cause` is the new id of the event it names. An event's new id is made from its old one and the new agent's id.
- `sessionId` is the session's new `ses_` id, which is made in the same way. Every session is copied, deleted ones included.
- Inside `data`, ids are rewritten by field: each event type has a fixed list of the fields that hold an event or a session id, and only those are rewritten. Text is never rewritten, even when it equals an id.
- An inbox event's entry and number are kept as they are. They name the source's events, which the new agent does not have.
- Commit ids, message ids, turn ids, thread ids, task ids, `harnessSessionId`, `cwd`, the actor, `occurredAt` and the rest of `data` are kept. Model message ids (261 §3.2.1) stay paired with their stop reasons under the new session id: a copied block in group `m1` still looks up `m1` on its copied turn, not on the source turn. `seq` is the same, since the copy is the log from its start. `recordedAt` is kept from the source, so the copy keeps the source's activity times, order and turn durations. Only what the fork appends as section 5 says is recorded at the time of the copy, and the new log's latest recorded time follows it.

The new session keeps the source session's harness session id and cwd, so its harness resumes the same conversation in the same working directory.

**How the gateway writes it.** The new agent's log waits for its copy and reads as empty until all of it is there. The gateway copies the events page by page, each page in a transaction of its own that takes no lock on the source's log, so the source's reads and appends and every other agent's work go on meanwhile. Its time grows with the size of the log. The transaction of the last page ends the copy: at one snapshot, which holds the stop's `agent.sandbox.rebooted`, it reads the rest of the log and everything else that the table names, copies the rows of the projection as they are, but for the ids in them, and appends the closes of section 5 as any events are appended (263 §3.3). The new agent's sessions enter their project's session list with it. Because the new ids follow from the old ones, a copy that was cut goes on behind its last page, and a repeat of a copy that is done answers the same session map.

## 5. The new agent starts quiet

At the stop, the source may still have main-thread turns open and messages queued. They are the source's: it continues and delivers them when it next runs (section 3.3). The new agent starts with nothing to continue, nothing to deliver and no event to handle. In the transaction that ends the copy, the gateway closes each of them, in the live sessions, in the new agent's log, with the events a stop of the session writes (261 §3.5):

- each queued message gets `message.cancelled` with reason `stopped`, which takes it out of the queue;
- each open main-thread turn ends `session.turn.ended` with outcome `stopped`, actor `system`, which also closes the turn's pending questions.

A `stopped` turn is never continued (261 §4.5), and a cancelled message is never delivered, so the new agent's daemon finds no work when it connects.

**Its inbox is empty.** When the source's live version lists inbox entries, `paddock` makes a commit as the last step of the log copy that takes them out of `inbox` in `paddock.yaml`: two agents would otherwise handle the same events (351 §13). It is the new agent's live version. The functions' files stay, and a commit that lists one opens it, under an address of its own. The source's entries, their addresses and their events stay the source's.

## 6. The file copy

**What is copied.** The whole of `/home/user`, at the same paths: the workspace, `/home/user/.paddock`, which is the working copy of the agent's directory with its uncommitted changes, the memory and every session's harness home, and everything else the agent and its harnesses keep there. Only `README.md` and `status/` in `/home/user/.paddock` are left out. They are paddock's, and the new agent's daemon writes them itself: the records in `status/` are the source's events, and an entry the new agent opens counts its own from 1. No system directory is copied: `/etc`, `/usr`, `/opt`, `/var` and the rest come from the new sandbox's own image or machine, and what the setup script puts there is put there again by the setup of the new agent's first boot (below). Regular files, directories and symbolic links are copied, files and directories with their permission bits and modification times; setuid, setgid and sticky bits are dropped; sockets, FIFOs and devices hold no content and are not recreated. Every copied file is owned by `user`.

**The one rename.** A session's harness home is `/home/user/.paddock/sessions/<sessionId>`, and the harness keeps its conversation there (262 §6.11): Claude Code's `CLAUDE_CONFIG_DIR`, Codex's `CODEX_HOME`, Pi's agent directory and the private store of Paddock Harness (`native`, 262 §4.5). The framework copies the contents without interpreting the transcript. The new agent's sessions have new ids, so the copy writes each source session's harness home under the new session's id. Without it the harness would not find the conversation and would start a new one. The old name stays, as a relative symbolic link `/home/user/.paddock/sessions/<oldSessionId> -> <newSessionId>`, so the absolute paths a harness recorded inside its own files, such as a saved tool output or a workflow record, still resolve. Old session ids are unique across the deployment, so a link never takes the name of one of the new agent's sessions.

**How the files move.** No provider method reads or writes the sandbox user's files (395 §2), so the copy goes through the two sandbox services, `paddockd sandbox`, which run as `user` on every provider. The runtime reads the source's tree from one as a tar stream and writes it into the other (`ReadTree` and `WriteTree`, 263 §2.3), with the renames. The bytes pass through the runtime, which is the one path between any two providers; a fork between providers is no different from one within a provider. The programs of the source's sandbox go on while its tree is read. What vanishes meanwhile is left out, a file that grows or shrinks is copied with the size it had when its turn came, and nothing outside the directory is read, also when a link takes a file's or a directory's place. A file that cannot be read ends the copy, with its name. The writing side unpacks the stream with the machine's `tar`: GNU's on Linux, libarchive's on macOS. The stream comes from a sandbox whose programs the agent can replace, and whatever it says, unpacking it changes nothing outside the directory: an absolute name is read as one below it, and a name with `..`, one that leads through a link, or a hard link to a file outside ends the copy with an error. The new names come once every file is there.

**Limits.** Both sides count against one cap, 50 GiB: the reading side each entry's size plus 512 bytes for its header, before it reads the entry, and the writing side the size of the stream. So a sparse file counts at its full size, and many small files count through their headers. The whole step, from the stop of the source on, runs under a deadline, 2 hours. Both are fixed limits of the runtime. Passing either ends the fork `lost` with the reason (section 9).

**The destination.** The new sandbox's `/home/user` must hold nothing of its own before the copy: every entry must be a directory whose tree holds only directories, such as those paddock's services create when they start, or a top-level file identical to the file of the same name in `/etc/skel`, such as an image's skeleton dotfiles. Otherwise the copy is refused with the path named, and the fork ends `lost`. A fresh cloud sandbox always passes. An SSH machine that held another agent's files does not, until its owner empties `/home/user`.

**The new agent's sandbox.**

1. The runtime creates the new agent's sandbox on its provider instance and writes its daemon's environment, keys, credentials and secrets.
2. It starts only the new sandbox's sandbox service, not its daemon, and the source's sandbox service (section 3.4).
3. It checks the destination and copies the source's `/home/user` into the new sandbox.
4. With the last file the copy is complete. In one transaction the runtime writes that down and gives the source back. From here on the new agent is an agent like any other, and nothing undoes the fork.
5. The new agent's hold is released, and its sandbox is started as at any wake (263 §6.2), with the trigger `fork`: a start that fails is tried again. The daemon's first `Hello` appends `agent.sandbox.woke`, its `Welcome` carries each session's harness session id and cwd from the copied log, and its first-boot setup runs over the copied home.

The new sandbox is a first create, not a recreate: no `agent.sandbox.recreated` is written and no harness session id is cleared. The daemon fetches the agent's commits from the gateway, as on any new sandbox, brings the copied working copy up to the live version as after any commit of the developer (351 §4), and runs the setup script over the copied home; the script has to tolerate a `/home/user` that already exists, as it does on an SSH machine after a recreate (395 §7.4).

## 7. paddock's own files

A sandbox holds paddock's own per-sandbox identity and state in three directories, which belong to root (262 §6.1):

- `/etc/paddock`: the daemon's environment with its agent id, the credentials the runtime signs for the agent, `secrets.json`, the runtime's public keys, and on SSH the provider's record of the sandbox;
- `/var/lib/paddock`: the first-boot marker, the wake number, sockets, locks and logs, the accepted versions of the agent's directory, and what the sources of its inbox entries keep (351 §14.2);
- `/opt/paddock`: the `paddockd` releases.

None of them is under `/home/user`, so none is copied. The new sandbox gets its own, for the new agent, from the runtime and the provider, as every new sandbox does.

## 8. How a caller learns the outcome

The response comes once the fork is claimed. Until the log copy is in, every write to the new agent, such as a message, a `PATCH`, a session create or an answer, is refused with `503 unavailable(forking)`, which is retryable; reads and the watch work. After it, a message sent to the new agent is queued while its sandbox sleeps and delivered once the files are in. The new agent's sandbox state tells how the fork ends:

| Outcome | What the caller sees |
| --- | --- |
| The files are in | Once the sandbox has started, `sandbox.state` becomes `awake`, and the log gets `agent.sandbox.woke` with trigger `fork` |
| The copy failed | `sandbox.state` becomes `lost`, and the log gets `agent.sandbox.lost` whose message names the reason |

Both reach the agent watch as an `agent` frame and every session view as a marker (264 §4).

## 9. Failure

A fork that is refused creates nothing in any service: no registry row, no secrets, no runtime record, no gateway state and no hold.

A failure after it, or an interruption of any kind, ends the new agent `lost` as long as not every file is in, with a message that names the cause: the deployment refused to start the sandbox, the sandbox could not be created or reached, a sandbox service did not answer, a stream broke, a file under `/home/user` cannot be read by `user`, the new sandbox's disk is full, the destination is not empty, the cap or the deadline was passed, or the runtime restarted or crashed. A copy is not tried again, because the source has gone on since: a request with the same `Idempotency-Key` only answers from the state the fork is in.

The runtime writes down before the copy begins that it was interrupted, so another process that takes the record over (263 §6.1) ends the fork as one that failed. Whoever ends it gives the source back and pauses its sandbox, after its log says that it was stopped, if it was awake; then it deletes the new sandbox, appends `agent.sandbox.lost` and has both holds released. If the log copy had not ended, what it had written is deleted, and the new agent's log holds only `agent.sandbox.lost`. On SSH, deleting the sandbox does not empty `/home/user` (395 §7), so the partial copy stays and a later fork onto that instance is refused until it is emptied (section 6).

The gateway records each fork operation it ends, and never begins an ended operation again, so a claim that reaches it after the fork was taken back or ended changes nothing.

**A delete.** When the source is deleted while its files are copied, the new agent ends `lost`; one that has every file goes on without the source. When the new agent is deleted, the source is given back at once.

`lost` is the right state: the new agent's history names conversations whose files are not in its sandbox. The client chooses as for any lost sandbox: recreate it, which keeps the history and starts each session's conversation over, or delete the new agent and fork again.

## 10. What is not copied, and what is left out

Not copied: the source's usage, which records work the source did; idempotency receipts; client tokens, which name their agent; inbox entries with their addresses and events; each session's `live` facts, which the new agent's harness reports anew when it opens; and the source's sandbox record, since the new agent's sandbox is its own.

Left out, each addable later without conflict: a fork-origin field on `Agent` or a fork event in either log; a fork at a past point, of one session, or a rewind; a provider's own fast path for a fork within one provider; a retry of a failed copy; a CLI that waits for the copy.
