# paddock server and protocol (263)

## Contents

1. Purpose and scope
2. Services and ownership
3. The event log
4. Facts, views and watches
5. The daemon–gateway protocol
6. The runtime lifecycle
7. Inbox
8. Consistency guarantees
9. Database migrations
10. Testing

---

## 1. Purpose and scope

### 1.1 What this document covers

paddock's server side is three services that share one Postgres database:

- the **api** serves the control plane: projects, templates and agents, and asks the deployment's auth plugin who each credential belongs to and what it may do ([371-projects-and-auth-plugin.md](371-projects-and-auth-plugin.md), "371" below);
- the **gateway** keeps every agent's event log and the repository of its directory ([351-agent-directory.md](351-agent-directory.md), "351" below), holds the connection to each agent's daemon, runs the inbox, and serves the session resources, their facts and their views, the agent and session watches, and an agent's commits and inbox;
- the **runtime** runs the agents' sandboxes on providers (E2B, InstaBox, SSH, or the local machine): it creates, wakes, pauses, reboots and deletes them, and serves sandbox access, the file operations and the sandbox primitives of 261 §5.6, through `paddockd sandbox`.

Inside each sandbox runs the daemon, `paddockd`, which drives the harnesses ([262-adapters-and-daemon.md](262-adapters-and-daemon.md), "262" below). How a provider runs a sandbox, and the interface the runtime drives every provider through, are in [395-sandbox.md](395-sandbox.md) ("395" below). The core model ([261-core-model.md](261-core-model.md), "261" below) says what must hold. This document says how the server side achieves it.

| Document                 | Owns                                                                                                                                                                                                                                              |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 261, the core model      | Semantics and contracts: events, states, lifecycle rules, facts                                                                                                                                                                                   |
| 262, adapters and daemon | The mechanism inside the sandbox: adapters, harness processes, the daemon's orchestration                                                                                                                                                         |
| 263, this document       | The daemon–gateway protocol; the three services, what each owns and how they call each other; the log's storage; facts on resources, the session view and the watches; the sandbox lifecycle mechanism; running the inbox; database migrations    |
| 351, the agent directory | The agent's repository, commits and live version; inbox entries, their events and schedules; the developer's routes over them; the tables they use (351 §14.1)                                                                                    |
| 395, sandbox providers   | Provider instances, the provider interface the lifecycle calls, how secrets and credentials reach a sandbox, and each provider's implementation                                                                                                   |

It covers what 261 §12 leaves to it.

### 1.2 Terms

| Term           | Meaning                                                                                                                                                                                                 |
| -------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Link           | The daemon's one gRPC stream to a gateway instance (section 5.3)                                                                                                                                        |
| EventStore     | The gateway's store of the agents' logs, in Postgres (section 3)                                                                                                                                        |
| Append         | Adding events to an agent's log, in a transaction that holds the log (section 3.3). Only the gateway appends                                                                                            |
| Projection     | Tables the gateway writes in the transaction that appends, holding what the resources' facts and the daemon's recovery need, so nobody has to re-read the log (section 3.7)                             |
| Epoch          | A per-agent counter the gateway raises whenever a daemon process may have been replaced. A connection whose epoch is old can append nothing (section 5.6)                                               |
| Provider       | A sandbox backend with its own configuration, a provider instance (395 §3): E2B, InstaBox, SSH, or the local provider of `paddock server`. Each agent's sandbox is on one                               |
| Ops log        | The structured logs of a service or the daemon, read by operators and alerts. Never part of the agent's event log                                                                                       |

### 1.3 Ground rules

1. **Three services, not merged.** api, gateway and runtime stay separate services with their own binaries. `paddock server` (`internal/localserver`) already runs all three in one process with an embedded Postgres; that stays the local setup. Each service has one constructor, used by its hosted binary and by the local server. When `paddock server` stops, the runtime first puts every local sandbox to sleep while the gateway still serves, because a local sandbox is a set of processes that would otherwise outlive the server.
2. **The log is behind the EventStore, and the gateway is its only appender.** The writers named in 261 §9.2 (api, runtime, daemon, gateway) are logical writers. Their events reach the gateway through its internal API (section 2.3) or the link (section 5).
3. **The projection is written in the transaction that appends**, and every session's state with it (section 3.7). It is also the cache of the facts that come from the log (section 4).
4. **Proto is the single source of the types that cross a process boundary** (section 5.2).
5. **Each service migrates its own tables at startup.** It checks the recorded history of each migration set before extending it (section 9).

---

## 2. Services and ownership

### 2.1 Who owns which tables

Each service owns its tables. No service reads or writes another service's tables; what it needs from another service it gets through that service's internal gRPC API (section 2.3).

The model endpoint (section 6.2) is the one exception. It is a separate deployment with its own connection to the api's database, and it reads the agent registry and the project's model providers in `api_things`, whose status it sets, and writes the usage tables, all directly (529 §3.1); their schema is the api's migrations'.

**The rule that decides ownership:** state that an event records lives with the log, in the gateway's projection, and is written in the transaction that appends the event. The api keeps only what no event records.

| Service | Tables                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| api     | `api_projects` (the projects: id, name), `api_template_versions` (immutable versions: a bundle of the version's files, its digest, the secrets its `paddock.yaml` lists and what its publisher says changed), `api_template_numbers` (the last version number each template name has given out), `api_agent_registry` (the agent registry: id, project, the name of its template or none for a bare agent, its provider instance: a project instance's `sbp_` id or a deployment instance's name (395 §3.4), its state, creating, active, deleting or deleted, and while it is being made or deleted the request that does it, 264 §3.1), `api_things` (what a project adds, its model providers and its sandbox provider instances, and each agent's secrets: each one the message the API answers for it, and beside it, sealed, a model provider's key, an instance's configuration, 395 §3.3, or a secret's value), `api_receipts` (the idempotency receipts of the api's public writes, each written in the transaction of its write, 264 §5.3), the usage tables (529 §4): `api_usage_records`, the raw records, and `api_usage`, their sums by the minute |
| gateway | The log, used only through the EventStore (section 3): `gw_agents`, `gw_events`, `gw_live`. The projection: `gw_agent_state`, `gw_sessions`, `gw_view_objects`, `gw_message_ids` (section 3.7). The agent's directory (351 §14.1): `gw_agent_commits`, `gw_agent_skills`, `gw_agent_packs`, and `gw_agent_directory`, the live version, the last good version and the switch, which the log cannot rebuild. What no event records: `gw_agent_lifecycle` (sections 3.7 and 6.3), `gw_agent_projects`, each agent's project, `gw_fork_ended`, the fork operations that have ended (509 §2), `gw_session_live` and `gw_agent_harness`, what daemons report live (section 5.4), and `gw_receipts`, the idempotency receipts of the gateway's public writes (section 3.7, 264 §5). The link registry `gw_links`. The inbox (351 §14.1): `gw_inbox_entries`, `gw_inbox_events` and `gw_inbox_ids`, the ids each entry has delivered                           |
| runtime | `runtime_sandboxes`: one record per agent, a document that says what is wanted and what is known of its sandbox, what the gateway has to be told of it, and who works on it (section 6.1). `runtime_usage_runs`: the ended sandbox runs not yet taken by the api (section 6.1)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |

Sessions belong to the gateway. An app creates them, and so does a message of an inbox function or of `session_send` to a name no session has, in the same append as its `message.queued` (261 §3.1 rule 3). A session's harness, own config, metadata, external id and cwd live on its `gw_sessions` row, and the agent's metadata in `gw_agent_state`, because events record them; the session's system prompt, which is in no event, is on its row too (section 3.7). The agent's config is part of its live version: the gateway reads it from `paddock.yaml` once, when it accepts the commit, and keeps it with the commit.

River's job tables belong to the gateway, which runs the questions' timeouts as River jobs. There is one River driver, `riverpgxv5`.

### 2.2 Who appends which events

| Logical writer (261 §9.2)       | Events                                                                                                                                                                                                                          | Physical path                                                                  |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------ |
| api                             | `agent.lifecycle.*`, `agent.metadata.updated`, `session.lifecycle.*`, `session.config.updated`, `session.metadata.updated`, `message.queued` of a send, `session.question.answered` (`user`, `dismissed`)                 | The gateway's internal API, or the gateway's own public endpoints for sessions |
| api (`agent.sandbox.recreated`) | `agent.sandbox.recreated`                                                                                                                                                                                                       | The runtime, during the recreate the api asked for (section 6.5)               |
| runtime                         | `agent.sandbox.slept`, `failed`, `lost`, `rebooted`; `woke` and `rolled_back` staged and appended at the daemon's `Hello`                                                                                              | The gateway's internal API                                                     |
| gateway                         | `agent.commit.accepted`, `rejected` and `rolled_back`, `agent.template.available`, `agent.daemon.upgraded`, `agent.inbox.*`, `message.queued` of a function's message, of `session_send` and of the gateway's own notices, with the `session.lifecycle.created` it needs, the turn ends of a sandbox that is lost or was stopped for a hung daemon, `session.question.answered` (`timeout`), `session.thread.killed` and `session.task.killed` for what a daemon that is gone left open | Inside the gateway                                                             |
| daemon                          | `session.*` and `message.*` of the harness, `session.question.asked` and the ends of turns that were cut off included, `agent.commit.start_failed`, `agent.setup.completed`, `agent.setup.failed`, `agent.sandbox.rebooted (cold_boot)` | The link (section 5)                                                           |

Whoever asks the gateway for an event mints its id, so a retried call appends nothing twice (section 3.4).

### 2.3 Internal APIs

Internal gRPC between the services. These replace every cross-service table read and write. A call carries no credential, and what it may read includes secrets, so only the services may reach these APIs. Each service of a hosted deployment serves its own on an address inside the deployment (675 §3.3), and the services of `paddock server` reach each other in the process alone. The daemons, which are outside, have a listener that serves nothing else (section 5).

| Caller → callee   | RPC                                                                                                                                                                          | Purpose                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| api → gateway     | `CreateAgent`, `DeleteAgent` | Start the agent's log with `agent.lifecycle.created`, carrying the agent's metadata, and its repository with its first version: the files of the template version the request names, or a bare agent's; a `config` in the request is a second commit on top (351 §12.3). All of it is one append, so a retried create appends nothing twice. Keep the agent's own idle sleep when the request sets one (395 §3.7), and the switch `selfEdit`. End the log with `agent.lifecycle.deleted` (section 3.6) |
| api → gateway     | `UpdateAgentConfig`, `UpdateAgent`, `GetAgentStates` | Change the agent's config with a commit of the developer (351 §12.1); change, in one transaction, what an update of the agent gives: append `agent.metadata.updated` and store the metadata, turn the agent's own commits on or off, set or remove its own idle sleep, which the sleep decision uses over its instance's at once (395 §3.7), after which the gateway sends the daemon `AgentLive` and the agent watches on every instance push the agent (sections 3.5 and 4.3); an update that gives nothing only tells them, once the change commits, that the agent's `sandboxProvider` changed; read, for the api's agent endpoints, one agent or a page of them: the live version with its config and default harness, the switch, the template version the agent has, the metadata, and the sandbox state, which the gateway reads from the runtime (`GetSandboxStates`); when the api asks for them, also the holds of each awake sandbox, from the daemon's `Work` reply |
| api → gateway     | `FindSession` | A session's agent, deleted or not, for a session token and for the session's usage (529 §6.7) |
| api → runtime     | `ForkAgent`, `RecreateSandbox`, `DeleteSandbox`, `GetReservedHosts`, `SetSandboxSecrets`, `GetProviderSandboxes`, `SandboxProviderChanged`, `CheckSandboxProvider`, `GetDeploymentInstances`, `GetSandboxStates`, the sandbox RPCs | Fork an agent: claim it synchronously, then stop the source, have its log copied, copy its files and start the new agent (509); recreate a lost sandbox; hand a deleted agent's sandbox to the runtime, which deletes it in the background (section 6.9); sandbox access: files, exec, PTY and file watch (section 6.6); the hosts that carry paddock's own credentials, to which no secret may be bound (395 §5.6), and an agent's secrets after they changed (265 §4.2); the records that name provider instances, a deleted agent's among them with the error of its last failed delete, and a change of an instance's configuration or its delete, both inside the api's transaction (395 §3.5, §3.6, §3.10); the checks of a project instance's configuration at its create and update, which the runtime runs with the same code a wake uses (675 §5.7); the deployment's instances of `sandbox.providers` (675 §5.3); which instance each sandbox is on, for the agent resource, and whether a fork that was answered with an error was claimed all the same                                                                                                                                                                                                                                                                            |
| runtime → api     | `GetAgentSandboxSpec`, `GetSandboxProvider`, `GetSandboxSecrets`, `RecordSandboxRun`, `AllowUse`                                                                          | Whether the deployment lets the agent's sandbox start or wake (`sandboxes.run`, 371 §3.4), asked before each; the agent's project, and the provider instance it names now, from whose base image a new sandbox is created (395 §3.4); a provider instance's kind and opened configuration (395 §3.3); every secret of the agent, with its value and the hosts it is bound to, at every wake (265 §4.2)                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| models → api      | `AllowUse` | Whether the deployment lets the agent make this model call (`models.use`, 371 §3.4), asked before each model request. The hosted model endpoint reaches the api at `api.internal_addr` (675 §3.3), the one in `paddock server` in the process |
| runtime → gateway | `AppendSandboxEvent`, `StageWake`, `ResumeDelivery`, `SetInstanceIdleSleep`, `BeginFork`, `CopyLog`, `EndFork`, `PurgeAgent`                                                                                    | Append a sandbox event (with the epoch raise and turn ends of section 6); stage the `woke` or `rolled_back` the gateway appends at `Hello`; deliver again after a failed pause (section 6.3); the idle sleep of the instance the agent's sandbox is on (395 §3.7); hold the source and the new agent for a fork's operation, write the new agent's log as a copy of the source's, and release an operation's hold, each by `op_id` (509 §3, §4); delete a deleted agent's log and its projection once no operation of the agent runs (section 3.6)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| gateway → runtime | `Wake`, `Sleep`, `Reboot`, `ProbeSandbox`, `GetSandboxStates`, `ListAwakeSandboxes`, `GetSandboxWelcome`, `ReadFile`, `WriteFile`                                                                                           | Wake for a message, an inbox event or a commit whose functions have to be loaded; pause a quiet agent; reboot a hung daemon's sandbox, or stop it once its reboots ran out; the sandboxes the runtime holds awake, with when it last started or resumed each one's processes, which hang detection runs over (section 5.6); run the keepalive of an awake sandbox whose daemon does not answer after a message (section 5.6); the real-time sandbox state, for the agent resource and the sweep that asks for wakes (section 6.3); the files of a message's attachments (264 §3.4); for every `Welcome`, the model endpoint of the host set the agent's sandbox woke with and the count of its resumes (sections 6.1 and 6.2)                                                                                                                                                                                                                                                                                                                                                                                                                  |
| gateway → api     | `Authorize`, `GetModelEndpoint`, `GetTemplateBundle`, `GetLatestTemplate`, `CheckDefinition`, `GetAgentUsage`, `GetAgent` | Decide on a request to one of the gateway's public routes: who sends it, and whether they may do what the route does with what its path names (371 §3.5); how each harness of the agent uses the model endpoint; the files of a template version, by its digest, for a new agent and for a newer version of its template (351 §10), and which version is the newest; what only the api knows about a commit: whether the agent can use its models, and which of its secrets have no value (351 §3.2); the tokens the agent has used today and this month, for `status/agent.json` (351 §7); the whole `Agent` resource, for the `agent` frames of the agent watch (section 4.3) |
| gateway → gateway | `Link.Request`                                                                                                                                                               | Route a request to the instance holding an agent's link (section 5.6)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |

Which public HTTP path each service serves is 264's. A public request is answered by the service that owns its data: sessions, their facts and views, the session and agent watches, question answers, the raw events and the raw stream, an agent's harnesses, its commits and the files of its directory, its inbox entries and their events, and the requests to an inbox address by the gateway; the rest by the api. The documentation of `paddock-server.yaml` (675) has the table of paths that a reverse proxy in front of the two follows, and a test holds it against the routes that they register.

**Enforcement.** A test in `scripts/` fails when a service package imports another service's package, or names another service's table in its SQL.

### 2.4 A process: what it is made of, and how it stops

Each service has a program of its own, `paddock-api`, `paddock-gateway` and `paddock-runtime`. The model endpoint has a fourth, `paddock models serve`, and `paddock server` runs all four in one process. One function, `Run` in `internal/platform/host`, puts each of these processes together. It gives every service a pool of database connections of its own and clients of the other services' internal APIs. Each service is built, which migrates its tables, and registers its routes, calls and health checks; then the process listens, and then the services start.

**A stop goes from the outside in**, so that whatever still runs finds what it needs:

1. A service does what it has to do while everything still answers. Under `paddock server`, the runtime puts the sandboxes on the machine to sleep.
2. The HTTP server takes nothing new and waits for the requests that are in. A webhook is one of them: its body is read to the end, its event is stored, and its function can still answer (351 §6.4). A watch, the raw stream and a terminal have no end of their own, so they end at once, and their clients connect again.
3. The gRPC servers do the same: the daemons' links, the file watches and the terminals end, and the calls that are in finish.
4. Each service ends its own loops and jobs.
5. The database pools close.

Steps 1 to 3 share one budget: 10 seconds, 25 under `paddock server`, and `models.shutdown_seconds` for the model endpoint (675 §6.1). When a quarter of it is left, 5 seconds at most, the requests that still run are told to end, and what is not over by the end of it is cut. Step 4 has 5 seconds of its own.

**A machine that vanishes**, with its power or its network, closes no connection. So each end of a connection between two services, or between a service and PostgreSQL, asks the other one when it has been silent, and gives it up within 30 seconds. The calls and queries that wait for it then fail. PostgreSQL ends the sessions of a service that is gone, which frees their locks, the one on an agent's log (section 3.3) among them.

---

## 3. The event log

### 3.1 The EventStore

Every agent has one event log (261 §9). Many parts of the gateway read it, on every gateway instance: the stream, the session events API, the watches and the link follower. The package `internal/gatewaysvc/eventstore` holds the logs, in the gateway's database; only the gateway imports it, and only the gateway appends.

An event is `paddock.core.v1.Event` everywhere in the gateway: what a writer hands in, what a reader gets and what the projection folds.

```go
// Store holds one event log per agent. The log id is the agent id.
func New(pool, writes *pgxpool.Pool, changes *changes.Changes, opts Options) *Store
func (s *Store) Log(agentID string) Log

// Hook writes what follows from events, in the transaction that appends
// them. Options.Hooks lists the gateway's: the projection.
type Hook func(ctx context.Context, tx *Tx, events []*corev1.Event) error

// Tx is a transaction that holds an agent's log: until it ends nobody else
// appends to it, so what is read in it still holds when the events are
// written. Its commit tells the log's readers.
type Tx struct {
	*changes.Tx
	AgentID string
	Epoch   int64           // the log's epoch (section 5.6)
	Head    int64           // the offset of the log's last event
	Events  []*corev1.Event // those that the transaction has appended
}

// Change runs do in a transaction that holds the log, and commits it when do
// returns no error.
func (l Log) Change(ctx context.Context, do func(tx *Tx) error) error

// Hold locks the log in a transaction of the caller's.
func (l Log) Hold(ctx context.Context, tx *changes.Tx) (*Tx, error)

// Append appends the events and writes what follows from them. It sets their
// offsets, the time they are recorded at and the type of their data and,
// when they are left out, id, time and actor.
func (t *Tx) Append(ctx context.Context, events ...*corev1.Event) error

// Repeated says whether the log has the events already, appended together,
// and sets their offsets then.
func (t *Tx) Repeated(ctx context.Context, events ...*corev1.Event) (bool, error)

// Raise gives the log its next epoch: whoever holds an earlier one is fenced
// off, and is told.
func (t *Tx) Raise(ctx context.Context) error

// Read reads a page of the log, forward from an offset or backward from one,
// and says whether more events match beyond it.
func (l Log) Read(ctx context.Context, opts ReadOptions) ([]*corev1.Event, bool, error)

// Follow begins to read the log after an offset. Each Look gives a page of
// the next events and, once there are no more, the live-only frames that were
// not given yet.
func (l Log) Follow(after int64, filter Filter) *Follower
func (f *Follower) Look(ctx context.Context) (items []Item, more bool, err error)

// Signal tells that the log may have something new.
func (l Log) Signal(ctx context.Context) <-chan struct{}

// Publish shows a live-only frame to the log's readers, if epoch is still
// the log's. Of each key only the latest frame counts.
func (l Log) Publish(ctx context.Context, epoch int64, f LiveFrame) error

// EndLive takes away, with the events appended, the live-only frames that
// they end.
func (t *Tx) EndLive(ctx context.Context, ends []LiveEnd) error

// Fork makes this log, which waits for it, a copy of another agent's log,
// page by page (509 §4).
func (l Log) Fork(ctx context.Context, opts ForkOptions) error

// Delete deletes the log, in the transaction in which do deletes what
// follows from it, and after that its events, page by page. Its id is never
// used again.
func (l Log) Delete(ctx context.Context, do func(tx *Tx) error) error

// Filter selects events: those of a session, the agent-level ones after an
// offset, or both, and of these the ones of some types.
type Filter struct {
	SessionID       *string
	AgentLevelAfter *int64
	Types           []string
}
```

A log comes into being with its first event or epoch. Every function of a deleted log but `Delete` fails with `ErrDeleted`. A log that waits for its fork's copy (509 §4) reads as empty and cannot be held: `ErrPending`.

**A session's view.** The session events API and a session's stream serve the session's view of the log (261 §9.1 rule 1): every event of that session, and the agent-level events whose offset is greater than that of the session's `session.lifecycle.created`. When the session is created, the projection stores that offset in `gw_sessions` as `created_seq`. The view is then the filter `{SessionID: s, AgentLevelAfter: created_seq}`. Earlier agent-level events are not in the view; they stay in the log, and the agent reads its whole log with an empty filter.

### 3.2 Postgres: tables

```sql
-- gw_agents is the head of each agent's log. Every append locks its row.
CREATE TABLE gw_agents (
  agent_id         text        PRIMARY KEY,
  last_seq         bigint      NOT NULL DEFAULT 0,  -- seq of the latest event
  last_recorded_at timestamptz NOT NULL,            -- recordedAt of the latest event; keeps recordedAt ordered like seq
  epoch            bigint      NOT NULL DEFAULT 0,  -- see section 5.6
  deleted_at       timestamptz,                     -- set by Delete; the row stays so the id is never used again
  pending          boolean     NOT NULL DEFAULT false, -- the log waits for its fork's copy (509 §4)
  fork_source      text                             -- the agent whose log it is a copy of
);

-- gw_events is every agent's log: one row per stored event. event is the
-- whole event of 261 §9.3 in proto (section 5.2); the other columns are what
-- the log is asked by.
CREATE TABLE gw_events (
  agent_id   text   NOT NULL,
  seq        bigint NOT NULL,
  id         text   NOT NULL UNIQUE,  -- evt_ + ULID; the same event is never appended twice
  type       text   NOT NULL,
  session_id text,
  place      text   NOT NULL,         -- the turn the event is shown in (section 3.7), '' for none
  event      bytea  NOT NULL,
  PRIMARY KEY (agent_id, seq)
);

CREATE INDEX gw_events_session ON gw_events (agent_id, session_id, seq);
CREATE INDEX gw_events_type    ON gw_events (agent_id, type, seq);
CREATE INDEX gw_events_place   ON gw_events (agent_id, session_id, place, seq);
```

Live-only frames are kept in the UNLOGGED table `gw_live`: one row per agent and key, holding the latest frame, an event in proto too, and the time it was published, until the event that ends it is appended or for 60 s (section 3.5).

### 3.3 Postgres: appending

Everything that changes an agent's log goes through one form: lock the log, read, decide, append, commit, tell. `Change` is the whole of it; a caller with a transaction of its own takes the lock with `Hold`.

1. **Lock.** `SELECT … FROM gw_agents WHERE agent_id = $1 FOR UPDATE`. If the row is absent, run `INSERT INTO gw_agents … ON CONFLICT DO NOTHING` and repeat the locking read.
2. **Read and decide.** The caller reads what it needs: whether the agent is there, whether it has these events already (section 3.4), the open turn, the live version, the number of the last inbox event. All of it still holds when the events are written, because every other append waits for the lock. So nothing is made from a state that is out of date. A refusal ends the transaction with nothing written.
3. **Append.** An event whose form is not that of 261 §9.3 is refused. A NUL character in a text of it becomes U+FFFD, because what follows from the event is kept in columns of text and `jsonb`, which take none. The events get `seq = last_seq + 1, + 2, …` and `recorded_at = greatest(now, last_recorded_at)`. Then the hooks write what follows from them: the projection checks the events against the state of their session (section 5.6 for daemon events; the same invariants for every writer), refuses every event after the agent's `agent.lifecycle.deleted` and before its `agent.lifecycle.created`, updates its tables (section 3.7) and ends the live-only frames the events finish (section 3.5). A caller may append more than once; the later events see what the earlier ones wrote.
4. **Write the rest.** The rows of the caller's own that belong to the change, such as an inbox event's or a request's receipt, are written in the same transaction.
5. **Commit**, which then tells the log's followers on every instance.

Because every append of an agent holds its `gw_agents` row until it commits, appends of one agent commit in seq order, and `seq` has no gaps (261 §9.1 rule 1).

**The epoch.** `Raise` adds one to the epoch on the same row, so it waits for the append before it. It runs in the transaction of the change that fences the earlier daemon off, and signals the log (section 5.6). A frame's append compares the epoch of its connection with the one the lock read, and appends nothing when they differ (`ErrFenced`).

**Keeping the lock short.** The per-agent serialization is required by the gap-free seq. What runs under it is kept short:

- no network call and no git command runs while a log is held: a commit's checks, provider calls and daemon requests run before or after, and only their results are appended. The one exception is the end of the sleep decision, which asks the runtime while it holds the log of a quiet agent, for 5 seconds at most (section 6.3). What git prepared from a live version that is no longer live is prepared again;
- a transaction appends to one agent's log only. A function's messages and `session_send` stay within their own agent (261 §3.1 rule 2), so their appends too lock one `gw_agents` row;
- **lock order:** a transaction that writes for an agent holds its log first, and writes the directory and inbox rows after. A transaction never holds the logs of two agents.

**Connections.** A transaction never waits for a second connection from the pool it holds one of: the hooks, and every read inside a snapshot, the live frames of a view read included, go through the transaction. What writes to a log and to `gw_live`, but for a fork's copy and the deletion of a log, and the sweep of `gw_live` take their connections from a write pool of their own, a quarter the size of the gateway's pool and at least 2, whose connections stay open, so neither readers nor a database out of connection slots hold back the recording of events. The transactions of the session views (section 4.3) take at most the gateway's pool less that same quarter at once, so however many sessions are read, the rest of the gateway, sends among it, never queues behind them.

### 3.4 Postgres: the same event twice

An event's id is unique across all logs, and whoever may send an event a second time mints its id before the first attempt and sends the same id again: the daemon (section 5.6) and every caller of the gateway's internal API (section 2.2).

- Such a change first asks `Repeated`, under the log's lock. When the log has the events, appended together and in this order, the change was applied before: it answers with their offsets and writes nothing. When the log has only some of them, or another log has one, it fails with `ErrKeyReused`.
- An event the gateway makes itself gets its id at the append.
- An id that is already in a log cannot be appended: the unique index refuses it, with `ErrKeyReused`.

### 3.5 Postgres: reading and following

**Read.** Every `Read` takes its events with one SQL statement: `agent_id = $1 AND seq > $after`, the filter, `ORDER BY seq`, and `LIMIT` one more than asked, which gives `hasMore`. `SessionID` becomes `session_id = $s`, `AgentLevelAfter` becomes `session_id IS NULL AND seq > $n`, the two are joined with `OR` when both are set, and `Types` becomes `type = ANY($types)`. The indexes `gw_events_session` and `gw_events_type` serve them. A statement sees one snapshot, and appends of one agent commit in seq order, so a read always sees a gap-free prefix of the log.

**Follow.** A reader that wants what comes takes the log's `Signal` first and then looks: at once, at each signal, and every 30 s without one, because a signal can be lost. A look reads the next page of events after the follower's place. A filter decides only what is given; it never changes offsets. Between two looks a follower holds nothing of the database, so a slow reader delays only itself.

**Telling.** Readers on every instance are told when there is something new. The package `internal/platform/changes` does it: a transaction notes the topics that it changes (`Tell`), and its commit tells each of them once.

| Topic | Told by | Watched by |
| --- | --- | --- |
| `log/<agentId>` | An append, a raised epoch, a live frame, the copy of a fork, the deletion of a log | Every reader of the log (`Signal`) |
| `agent/<agentId>` | A change of the agent that no event records: the api's `UpdateAgent` (section 2.3), a version that is proved (351 §9), a change in the inbox | The same readers. The agent watches (section 4.3) and the daemon's link (section 5.5) also take it alone (`AgentSignal`), to send what no event says |
| `live/<sessionId>` | New live facts (section 5.4) | The session watches |

On Postgres a topic is the payload of a `NOTIFY` on the channel `paddock_changes`, on which every instance listens with one connection. It is a statement of its own after the commit: inside the transaction it would hold a lock of the whole database until the commit is on disk. A signal says only that there is something to read, several may arrive as one, and one can be lost with its connection. So a reader is signalled again when the connection is back, and looks by itself after 30 s at the latest.

**Live-only frames.** `Publish` writes the frame to `gw_live`, replacing the earlier frame of its key, and tells the readers of the log. It takes the link's epoch and refuses the frame when that is no longer the log's (section 5.6), so a link that has been replaced publishes nothing more. A frame is a snapshot of a message or a tool call's output still in progress, so the stored event that finishes it ends it: in the append's transaction, the projection deletes from `gw_live` (`EndLive`) the frames that the events end:

| Event                                                                                                                           | Frames it ends                                                   |
| ------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------- |
| `message.created`                                                                                                               | of the message it stores, and of the call it answers (`replyTo`) |
| `session.turn.ended` on the main thread                                                                                         | of its turn; when its outcome is `interrupted`, of its session   |
| `session.turn.started`, `session.turn.ended`, `session.thread.started`, `session.thread.ended` on a child thread                | of its thread                                                    |
| `session.lifecycle.deleted`                                                                                                     | of its session                                                   |
| `agent.daemon.upgraded`, `agent.sandbox.lost`, `agent.sandbox.rebooted`, `agent.sandbox.recreated`, `agent.sandbox.rolled_back` | every frame of the agent                                         |

The gateway sweeps `gw_live` and deletes rows older than 60 s.

**Live frames come after the log.** When the page of a look reaches the head, the look also reads the unexpired `gw_live` rows in the same `REPEATABLE READ` snapshot. The query applies the filter and excludes versions already given for each key. Publications of different keys can commit out of order, so a single timestamp or position cannot identify all unseen frames. Stored events come first, then the matching frames. A new follower therefore gives the stored events after its offset first, then the latest frame of each key still in `gw_live`, so a client that subscribes or reconnects mid-turn sees the turn's stored events and then each message still in progress (261 A.3 bug 14). The one snapshot gives two guarantees. A daemon's frames and appends are handled in order on its link, so every event appended before a frame was published is in the snapshot that holds the frame, and is delivered before it. A frame that an event in the snapshot ends was deleted in that event's transaction, so no frame is delivered after the event that ends it, even to a client that begins past that event.

**Falling behind.** The log is never truncated, so a follower never misses a stored event: one that falls behind reads them from its place. Live frames expire, so one that does not look for 60 s, for example behind a slow client, may miss some, and nothing says so. Each frame is a whole snapshot, so the next one of its key, or the stored event that ends it, takes the place of the missed ones.

### 3.6 Deleting

Deleting a session keeps its events. Its `session.lifecycle.deleted` ends it, and its events stay in the agent's log.

**Deleting an agent deletes its log.** `agent.lifecycle.deleted` ends the agent's log: the projection refuses every later event. From then on the agent's inbox addresses answer 404 (351 §13). The api then hands the agent's sandbox to the runtime (`DeleteSandbox`), which marks its record as deleted and returns; the api deletes the rest of what it keeps of the agent, and the delete is done (264 §3.1). It never waits for the provider: an agent is deleted even when its instance cannot be reached, and its sandbox is deleted afterwards, in the background (section 6.9). There, once an operation that was in progress has stopped (at its next write or renewal of its lease, or by the lease's deadline when its process is gone), so that nothing of the agent writes to the gateway any more, the runtime calls the gateway's `PurgeAgent`. In one transaction, which holds the log (section 3.3), it deletes the agent's rows of every projection, directory, link, inbox, receipt, live-fact and harness-report table and its `gw_live` rows, and sets `deleted_at` on its `gw_agents` row. Then it deletes the agent's `gw_events` rows page by page, which nobody can read any more and which hold up nobody. A `PurgeAgent` that was cut is finished by the next one. An agent that was never created is refused, so its id stays free. What comes too late leaves nothing behind: a report of live facts locks the `gw_agents` row and looks at `deleted_at` before it writes, and what else changes a row of the agent's beside its log finds none. Nothing of a live agent's log is ever removed, so no live log has a gap. The log's first reader is the agent itself (261 §1.3), and once the agent is gone the log has no reader left.

### 3.7 The projection

These tables change in the transaction of every append (section 3.3), by the hook that folds the events.

| Table                  | One row per                      | Holds                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                | Updated by                                                                                                                                                                                                                                         |
| ---------------------- | -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `gw_agent_state`       | agent                            | The agent's metadata; the quiet clock's reset by events (`activity_at`, section 6.3); when its sandbox last woke for the inbox, and the latest event of the inbox (`woke_for_inbox_at` and `inbox_at`, section 6.3); the latest `agent.sandbox.rebooted` (`reboot_event`, `reboot_reason`); whether the sandbox is lost (`lost_event`: set by `agent.sandbox.lost`, cleared by `agent.sandbox.recreated`); the log position of the latest sleep, `agent.sandbox.slept` or `agent.sandbox.failed (daemon_hung)` (`slept_seq`); whether the agent is deleted | `agent.lifecycle.*`, `agent.metadata.updated`, `agent.sandbox.*`, `agent.inbox.*`, and the events that reset the quiet clock (section 6.3) |
| `gw_sessions`          | session                          | Agent, the `seq` of its `session.lifecycle.created` (`created_seq`, section 3.1), external id (unique among an agent's live sessions), harness, cwd, system prompt, its own config, metadata, deleted; `last_applied` config; its state, `state` with `fold`, the version of the fold that wrote it (below); the facts its lists sort and its watch reads: `project_id`, the project of its agent, `last_seq`, the `seq` of its latest event of any type, and `last_activity_at`, the `recordedAt` of its latest activity event (261 §10.3) | Every event of the session |
| `gw_view_objects`      | object of a session with a life of its own: a thread, a turn, a task, an input or a question | Its session and agent, its kind and id; `parent`, a turn's thread or the turn of an input or a question; `start`, the `seq` of the event that began it, `seq`, that of the event that changed it last; whether any event can still change it (`open`); and the object as the view serves it with what the fold needs to go on (`data`) | The events of the session that change the object |
| `gw_message_ids`       | incoming message id              | Agent, the message id of a `message.queued` or of a `session.question.answered` from the answer API, that event's id, `seq` and session, and whether its append created that session (always false for an answer), so a send or an answer with a message id already in the log is found and its receipt rebuilt (264)  | Added by `message.queued` and by `session.question.answered` with a message id |

**The session's state.** One fold, `internal/gatewaysvc/view`, makes a session's view of its events (261 §10.5), and with it everything else that the gateway has to know about a session before it takes the next event. What the fold keeps between two events is the session's state. `gw_sessions.state` holds the summary's counts and last turn; whether the session is deleted and its sandbox asleep; the latest agent-level event that killed child turns and tasks, with its reason; what a daemon is told of it (section 5.5): the harness session id, the latest main turn with its origin, opener, stop, end and whether a notice caused by that end is queued, whether the agent has said or done something in it and the positions of the messages that it took since then, and the latest sandbox change. Each object with a life of its own has a row in `gw_view_objects`; a thread's also names the turn that a daemon may still send events for. What is said once, such as a text, a tool call, the result of a run, the stop of a model message or a marker, has no row: it is in the log, and a read folds it from there. So neither the state nor a turn's row grows with what the turn says.

- An append reads the state of the sessions its events are in, with their open objects, in one batch; folds the events one after the other, and refuses the one that the state does not allow (section 5.6); then writes what changed in one batch. So a session's state always stands at the session's latest event, `last_seq`, and an append costs the same however long the session is.
- An agent-level event is written once and to no session's row. The next append to a session first folds what the agent went through after the session's `last_seq`, and so does every read, which then holds it without writing it. Of those events a session needs the last of each type, the last that put the sandbox to sleep (`slept_seq`) and, when it has something open, the first of each type that kills child turns and tasks; the ones between change nothing more. Each is one step in an index, so an idle session costs the same however often its agent slept and woke.
- An event is stored with the turn it is shown in (`gw_events.place`), which is its own turn for most: a tool's result is shown in the turn of its call, a subagent's start in the turn of the call that spawned it. The events shown in a turn are then one range of the log.
- `fold` names the version of the fold. A state that another version wrote, or that does not decode, is not read: the session is folded from its log in its place, by the read or the append that needs it, and the append writes the state anew. When a gateway starts, it renews every session of another version in the background. Only a session that has an event in its log which no longer decodes has no state then: its view answers `500 internal`, and section 4.2 says how a list shows it.

**A fork copies these rows with the log**, under the new ids (509 §4). They say what a fold of the copied events would.

**The session lists and the agent session watch.** Both read `gw_sessions` through indexes and keep no state of their own:

- A project's list is one index range on `(project_id, created_at, session_id)` or `(project_id, last_activity_at, session_id)` over the live sessions, skipping the sessions of a deleted agent through a partial index of the deleted agents in `gw_agent_state`. An agent's list is the same range on `(agent_id, created_at, session_id)` or `(agent_id, last_activity_at, session_id)`.
- An agent's session watch keeps a place in the agent's log. A watch without one, or with place 0, reads the log's head first and then the agent's list in pages, sends each session with place 0, and takes that head as its place, so what changed while it read is pushed after them. Each wakeup reads, in one snapshot, the log's head `L` (`gw_agents.last_seq`) and the sessions whose `last_seq` is in its place up to `L`, through `(agent_id, last_seq)`. When that range of the log holds `agent.commit.accepted` or `agent.lifecycle.deleted`, it pushes every live session of the agent; when it holds an event that changes only what is open (`agent.sandbox.slept`, `failed` and `woke`, the child kills of 261 §10.3), or when the daemon has gone silent or is heard again (section 4.3), it pushes the live sessions with something open. Its place then becomes `L`.
- An append writes the session's own row and nothing per project: an agent-level event writes no session row.

**The agent's directory.** `gw_agent_directory`, `gw_agent_commits`, `gw_agent_skills` and `gw_agent_packs` (351 §14.1) change in the same transactions as the projection, but they hold what no event does: the files, the config read from them, which version is the last good one, and the switch. `PurgeAgent` deletes them. `gw_agent_directory` has one row per agent with its live version, its last good version and `selfEdit`; the append that makes a commit live locks it and compares the live version again, so two commits at the same moment never both win.

**What `Welcome` reads.** `AgentLive` (section 5.5) is read from these tables, each version with the definition that the gateway read from it when it accepted it, so sending it takes neither a call to the api nor a run of git. From `gw_agent_state` it reads the latest `agent.sandbox.rebooted` (`reboot_event` and `reboot_reason`).

The projection does not keep model endpoints. At `Hello` the gateway reads the endpoints from the api (`GetModelEndpoint`) and their base URL from the runtime (`GetSandboxWelcome`). `Welcome` carries them, and a `ModelEndpoints` frame each later snapshot; section 5.5 defines refresh and failure handling. A provider change reaches the daemon before the next queued input, or on a periodic refresh; a turn that starts between refreshes uses the last snapshot sent. The base URL changes only when the sandbox wakes with another host set (section 6.2).

**`gw_agent_lifecycle`.** The projection is a pure function of the log: a replay of the log gives every table above, but for a session's `project_id` and `system_prompt`. What else no event records lives in `gw_agent_lifecycle`, one row per agent, which its creation or its fork makes and `PurgeAgent` deletes with the rest:

- `delivery_paused`: set when the gateway decides to sleep the agent (section 6.3) and by the append of `agent.sandbox.failed (daemon_hung)`, cleared by every accepted `Hello` and by `ResumeDelivery`. It gates delivery only; hang detection does not read it (section 5.6).
- `work_at`: the latest sleep check that found work or a hold, the quiet clock's other reset (section 6.3).
- `bound_reboot` and `bound_instance`: the daemon instance that answers an `agent.sandbox.rebooted`. A runtime's reboot is answered by the first new daemon instance whose accepted `Hello` has `start` `REBOOT`; a reconnecting daemon never takes it, so a hung daemon that reconnects after the reboot gets no `reboot`. A cold boot the daemon records itself is answered by the daemon that recorded it, bound in the append of its `Append` frame. `Welcome.reboot` is set only while `bound_reboot` is the latest `agent.sandbox.rebooted`, and only for `bound_instance`.
- `staged_wake` and `last_wake`: the wake event the next `Hello` appends (section 6.2), and the id of the latest one a `Hello` appended, so a retried `StageWake` stages nothing twice. The append of `agent.sandbox.failed (daemon_hung)` drops a staged wake: that wake never finished.
- `idle_sleep`: the idle sleep of the agent's instance, its own or its kind's, as the runtime last gave it (`SetInstanceIdleSleep`, 395 §3.7); unset until it is given, which every wake does first (section 6.3).
- `own_idle_sleep`: the agent's own idle sleep, as `CreateAgent` or `UpdateAgent` last set it; when set, the sleep decision uses it over `idle_sleep` (section 6.3).

**`gw_sessions.system_prompt`.** The session's system prompt is fixed when the session is created and is in no event. It is written with the session's row, and `Welcome` and `SessionChanged` hand it to the daemon in `SessionState.system_prompt`.

**The turn of a child thread.** The turn check of section 5.6 ("nothing lands on a turn after its end") covers child threads too. A child thread's turn often has no end event: a turn the harness never ends, and every turn the system kills (restart, crash, hung daemon, cold boot, lost sandbox), get none (261 §5.4 rule 4). It must not stay open for good and refuse the thread's next turn, so the state keeps the turn of each child thread until an event shows that it is over:

- `session.turn.ended`, `session.thread.started` or `session.thread.ended` on the thread. A thread that starts has no open turn yet, so a child thread id the harness uses again starts clean.
- `session.turn.started` on the thread, which records the new turn in its place, because the open one never got its end.
- `session.turn.ended (interrupted)` on the main thread, for every child thread of its session: the daemon or its sandbox went away, and the child threads with it.
- `agent.daemon.upgraded`, `agent.sandbox.rebooted`, `agent.sandbox.lost`, `agent.sandbox.recreated` and `agent.sandbox.rolled_back`, for every child thread of the agent: the daemon process that ran those turns is gone or was replaced.

`session.thread.killed` does not end it: the harness may still report what became of the thread, and its events count when they come. An event other than a thread's start, end or `killed`, a turn's start, or a task's end or `killed` that names a child thread and a turn is refused unless that is the thread's turn.

**Questions.** A question can be answered while its turn is open: until its main turn ends, or until its child thread's turn is over as above. After the answer it stays open until then, because `Welcome` hands the answers of open turns to a new daemon process in `SessionState.answers` (section 5.5). An answer is accepted only for an open question that has none (section 5.7.10).

**`gw_receipts`.** The idempotency receipts of the gateway's public writes (264 §5.3), of the same form as the api's: the key and its scope, the request's fingerprint, the seed of the ids that the write makes, the response's status and body, until when a write that makes a commit has the key, and when the receipt was made. It is written in the transaction of the write. No event records it; a sweep deletes receipts older than 24 hours, and `PurgeAgent` deletes the agent's with the rest.

Folding rules:

- `last_applied` is the `config` of the latest `session.config.applied`. At each path in its `refused`, the value from before stays.
- `agent.sandbox.recreated` clears the harness session id of every session and sets its sandbox change.
- `agent.sandbox.rolled_back` sets the sandbox change too, except on a session whose change is a recreate that is not noticed yet: no message has reached its harness since, so it knew nothing of what the rollback took away, and the recreate is what it still has to hear.
- `session.lifecycle.deleted` marks the session deleted, ends its questions and refuses its queued messages (261 §10.5). Everything that acts on sessions considers only sessions that are not deleted: the quiet check (section 6.3), the facts, `Welcome`, and the turn ends the gateway writes when no daemon comes back.
- `session.config.updated` replaces the session's own config with its `to` (261 §7.4). A commit made by the agent's config route with `resetSessions` has one in its append for each session whose own values it clears (351 §12.1); nothing else about a commit changes a session's own config.

A test replays the log and compares what it gives with the stored rows (section 10).

### 3.8 Later

These are left out, and can be added without conflict:

- **Snapshots, an HTTP form, jq filters.** The gateway is the only caller, in process; other services read through its internal API (section 2.3).
- **A distributed engine.** Logs kept outside Postgres, behind the functions of section 3.1. Appends cannot share a transaction with the gateway's tables then, so the projection moves to a consumer of the log.

---

## 4. Facts, views and watches

### 4.1 Pushed facts

The facts of 261 §10 are fields of the agent and session resources, and a session's content is its view (261 §10.5). The api serves the agent resource, and reads its live version, its switch, the template version it has, its metadata and its `sandbox` through the gateway's `GetAgentStates`, and the sandbox's instance from the runtime (section 2.3). The gateway serves the session resource, its live facts, its view, and the three watches: the session watch, the agent watch and the agent's session watch (264 §4.3, §4.4). paddock pushes facts: a watch gives the current state, then each change, and resumes from the subscriber's cursor after a disconnect. No client follows the log or fetches a resource again because of an event's type. The raw log and the raw stream are read with a deployment credential only (264 §4.5, §4.6).

### 4.2 Where each fact comes from

The projection is the cache of the facts that come from the log.

| Fact                   | Source                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Agent `sandbox`        | `state` from the runtime's sandbox record, through `GetSandboxStates`: `sleeping` until a wake is over; `awake` until a pause is, a reboot included; `lost` when the loss is proven (section 6.1). `provider`, the record's instance, comes with it. The api computes `idleSleepSeconds`: the agent's own, else the idle sleep of that instance, from its configuration in `api_things` or else its kind's default, for a deployment instance its `idle_sleep_seconds` from the runtime (395 §3.7, §3.9). `holds` come from the daemon's `Work` reply while the sandbox is awake (section 5.5), only for a read of one agent and in the agent watch (section 4.3) |
| Agent `commit`, `selfEdit`, `template` | The first two are `gw_agent_directory`'s. `template` has its name from there too, as `version` the highest `template-N` in the history of the live version (351 §10), and as `latest` the newest version in `api_template_versions` |
| Session `summary`      | The session's state (section 3.7) with the agent-level events after it: the counts and the last turn from `gw_sessions.state`, and what runs, waits and is asked from the open rows of `gw_view_objects`. `lastActivityAt` is the `recordedAt` of the session's latest activity event; it does not move for `session.thread.killed` or `session.task.killed`. A list, `GET /sessions/{sessionId}` and an agent's session watch read all their sessions in one `REPEATABLE READ` snapshot; a write's response reads its session inside the append's transaction, or after it when a create sends a first message, so it sees the write. None of them asks the daemon. `background` counts what the session's view shows as `running` (261 §10.5.5); while nobody hears the daemon, it is null where something is open (section 4.3). A session whose log cannot be read keeps its place in a list and its resource, with the summary paddock gives when it cannot tell: `running` false, no `lastTurn`, `queued` 0, no `pendingQuestions`, a `background` that has every kind with `running` null (261 §10.5), and its `lastActivityAt`; the gateway logs the cause |
| Session `config`       | The agent's config, which the gateway keeps with the live version, and the session's own from `gw_sessions`, merged as the daemon merges them (262 §6.8), and each skill without its files (264 §3.8) |
| Session `live`         | The last facts of a `LiveReport` for the session (section 5.4), kept in `gw_session_live` with its `checkedAt`; served in the session's snapshot (`/view`) and watch frames, never with the `Session` resource (264 §3.3), without asking the daemon, in every sandbox state. `null` only when the session has never reported any. The harness's threads and tasks are not live facts: they are in the view                                                                                                                                                                                                                                                                                                                                                  |
| Agent harnesses        | The last `HarnessReport` the daemon sent for each of the agent's harnesses (section 5.4), kept in `gw_agent_harness` by agent and harness with its `checkedAt`, by epoch and then `checkedAt`; served on `GET /agents/{agentId}/harnesses` (264 §3.1), one entry per harness with `null` lists and `checkedAt` before the first report, without asking the daemon, in every sandbox state. No session's live facts change it |
| Session view           | Section 4.3                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |

The projection facts of one read are taken in one `REPEATABLE READ` snapshot, so they describe one committed prefix of the log (section 8.2).

### 4.3 The session view and the watches

**History and watch concurrency.** A gateway limits concurrent history reads. A waiting read holds no database connection and leaves the queue on cancellation. History can use all but one of the gateway's view transaction slots, with a minimum of one. Each read releases its slot before the answer is written to the client. For incremental batches of up to 500 changes, a watch reads changed thread and turn headers in the same snapshot as the cursor. Larger batches fall back to a session snapshot.

**What the view is built from.** The gateway builds a session's view (261 §10.5) from the session's state and its log (section 3.7), and from what no event holds: the live-only frames `Partial` and `Progress` (section 5.4), which the view shows as streaming items and tool progress; what the daemon reported last of the session's child threads and tasks (`LiveReport`, section 5.4); and whether anybody hears the daemon (`gw_links`, section 5.6). The agent-level events of the sandbox's sleep and wake decide `unknown (sandbox_asleep)` (261 §10.5.5 rule 5). The view's order, its positions, follows the order of the log (261 §10.5.8). A read takes everything from one `REPEATABLE READ` snapshot: the state with the open threads, turns, tasks, inputs and questions; the agent-level events after it that change something in the session (section 3.7); the rows of the page of turns that it serves; and the events shown in those turns and between them, from which it folds their items and markers. It adds the live-only frames, the report and the state of the link. So its cost follows the page and what is open, not the length of the session. A cursor that a read or a watch hands out is the `seq` of the last event it folded, so a resume from it misses no later change.

**A turn's header.** Beside what its row holds, a turn's header shows the results of its runs and `modelMessageStops`, the stop reasons of its model messages, keyed by `modelMessageId` with the first reason for each key (264 §4.1, 261 §9.5.21). Both are read from the turn's `session.run.ended` and `session.model_message.stopped` events. A new one changes just the turn, not its items, and a frame that shows a turn without its items reads these two types alone.

**What no event says.** A read and a watch ask the daemon nothing and wake nothing: they show the log with the daemon's last report beside it. What only the harness knows of a child thread (its model, usage, tokens, phases, result and error) and of a running task (its output) the daemon reports when it has changed, every 10 seconds at most (section 5.8), so while it is connected they are at most 10 seconds old. A report changes no state: a child thread and a task run until the log says otherwise. It is of the event that it names (`LiveReport.as_of`): it says something only of a thread or a task whose current start is at or before that event (261 §10.5.6), and one that names an event which the log does not have yet is left out until it does.

**A daemon that nobody hears.** The daemon of an awake sandbox is away when its link has been closed for more than 5 seconds, or when nothing has been heard of it for 45 seconds, three heartbeats, because a gateway instance may have ended with the links it held. What is open in the agent's sessions is then `unknown (daemon_unreachable)`, and `background` is null in each of its groups with something open. Every read takes this from the agent's row of `gw_links`, in the same snapshot, so every gateway instance says the same. Once the daemon is heard again, what is open is `running` again. A daemon that never connected is not away: nothing of it is open.

**The session watch** (264 §4.3). The start of a watch, a resume and each event that wakes it are one step: the gateway reads, in one snapshot, the rows whose `seq` is after the subscriber's cursor and the events of the session's view after it (section 3.7), so it misses no change and repeats none; when that is more than 500 changes, it sends a snapshot instead. Live, it pushes the objects each event changes, whole. Catching up from a cursor, it pushes each thread, turn, item, task, marker, the queue and the summary that the events past the cursor changed once, with its state at the head, in the order of 264 §4.3: a thread before its turns, a turn before its items, a turn's last item before the `turn` frame that shows the turn ended, and otherwise the order of each object's latest change. It relays the session's live frames from the log's live channel (section 3.5) as `delta` frames and tool progress, and pushes each change that a report of the daemon, its silence or its return makes to a thread, a turn or a task the watch has given its subscriber, never the same state twice: each watch keeps a digest of the last state it gave of each such object. A report tells the session's topic (section 3.5); silence tells nobody, so a watch looks again at what no event says at least every 30 seconds. On every subscribe, after the events past the cursor and before `synced`, it also pushes the current state of every open child thread, with its open turn, and of every open task (264 §4.1): what a report or the daemon's silence changed of them is in no event, so the log after the cursor does not carry it. An `idle` thread is not open and is not pushed unless it changed. A snapshot holds the main thread's newest page and the open work (264 §4.2), so neither a snapshot nor a resume reads or sends every thread and task of a long session. Then come the live frames still in `gw_live` (section 3.5): each still-streaming item whole, with its current text, before any later `delta`. The snapshot carries the session's stored live facts (section 5.4); a watch resumed from a cursor pushes them as one `live` frame before `synced`, and every watch pushes a `live` frame each time the session's facts change (section 3.5) and differ from the last it pushed. A cursor names its watch and a place in the agent's log and nothing else, so any gateway instance resumes it; a frame built from live facts alone carries none.

**The agent's session watch** (264 §4.4). An event of a session pushes that session's whole resource, with its summary from the session's view as a list gives it; an agent-level event pushes the whole resource of each session that it can change: a new live version, whose config every session takes, all of them; an event that changes what is open (rules 2 and 5 of 261 §10.5.5), the sessions with something open, and so does a daemon that goes silent or is heard again. None of this asks the daemon anything. A client token narrowed to one session gets the frames of its own session only (264 §4.4). Section 3.7 says how the watch reads what changed.

**The agent watch** (264 §4.4). The gateway reads the agent-level events of the agent's log after the cursor. One that has a marker (264 §4.1) pushes it, and one that changes the agent (a sandbox transition, a new live version, a newer template version, the metadata) pushes an `agent` frame. A client token narrowed to one session gets every frame of it. Some of the `Agent` comes from no event: `sandboxProvider`, which the api keeps; `idleSleepSeconds` and `selfEdit`, which the gateway keeps; the idle sleep of the sandbox's instance; and the holds. So the gateway reads the `Agent` of each `agent` frame from the api (`GetAgent`, section 2.3), which puts it together from its own tables, the gateway and the runtime, with the holds of a `Work` answer while the sandbox is awake, and pushes it:

- once on every subscribe, after the events past the cursor and before `synced`, whatever the cursor: a whole `Agent` received twice is harmless, so a change made while the subscriber was away is never missed;
- when the api changes the agent or reports a change of its `sandboxProvider` (`UpdateAgent`): the instance that takes the call tells it (section 3.5), and each agent watch of the agent, on every instance, reads the `Agent` and pushes the frame when it differs from the last one pushed;
- at its check, at least every 30 seconds while the watch is open: the gateway reads the `Agent` again and pushes the `agent` frame when it differs from the last one pushed. The check bounds the delay of every change no event and no call reports, such as a new idle sleep of the instance, a change of the holds, or a report of the api's that failed.

An agent cursor names a place in the agent's log, so any gateway instance resumes it; a frame that comes from no event carries the cursor of the latest event pushed.

---

## 5. The daemon–gateway protocol

### 5.1 Principles

**What the protocol is for.** The daemon runs one adapter per session (261 §6). Everything the adapters report must end up in the agent's log (261 §9), and everything the log says the daemon must do (queued messages, stops, answers, config changes) must reach the daemon. The gateway also needs to ask the daemon what holds the sandbox and get an answer (section 6.3), and what no event says, a session's live facts (261 §10.3) and what the harness says of its threads and tasks (261 §6.4), the daemon reports when it changes. The agent's commits and the runs of its inbox functions go both ways: the daemon hands in a commit or a result, and the gateway says what is live and what to run (351 §14.3). The protocol carries these four kinds of traffic.

**One stream.** The daemon dials the gateway and opens one gRPC bidirectional stream, `DaemonGateway.Connect`. Reports, deliveries, acks, requests and replies, live frames and heartbeats travel on it. Only what the daemon asks about the agent's directory and its inbox is a call of its own, beside the stream (section 5.4, "The calls beside the stream"). Authentication is the bearer gateway credential, a signed token the runtime issues (265 §5.2–§5.5): it verifies with one of the runtime's keys, names the audience `gateway`, has not expired, and its subject equals `Hello.agent_id`. The gateway checks it when the stream opens. On E2B the daemon sends a placeholder, and E2B's egress rule replaces it with the credential on the way out; E2B fixes the value for each connection when it opens. Elsewhere the daemon reads the credential from its file (395 §5). When the gateway refuses the credential, the daemon closes its connection and dials a new one, which carries the credential the runtime wrote last.

**The version.** The first daemon frame is `Hello`. It carries an integer `protocol_version`, which is 3. The gateway accepts only the version it speaks and refuses any other with a `Refused` frame before `Welcome`, which names the release that the daemon then moves to. A daemon that sends no version reads as version 0 and is refused. There is no compatibility across versions: a change that the other side would not understand raises the number. Only the refusal is the same in every version (section 5.5, "Refused").

**The gateway is the only appender.** The daemon's events reach the log through this protocol. Each append updates the projection (section 3.7), which is also the daemon's recovery state: `Welcome` serves it.

**Two kinds of daemon reports.**

- **Stored-event frames** become events in the log. They are numbered, acknowledged after the append commits, and sent again until acknowledged. Each carries the ids of the events it produces, so a frame sent twice is appended once (section 3.4).
- **Live-only frames** (`message.partial`, `message.progress`) are never stored. They are not numbered, not acknowledged and not sent again. Heartbeats and request replies are not numbered either.

**What the daemon owns.** The daemon decides message acceptance (261 §3.3), mints turn ids, ends every main turn that the log has open and that it does not run (section 5.4, "A turn that was cut off"), decides `interrupted` for the ends it writes (261 §4.1), and applies the config (261 §7.3); nothing else gives a harness settings. It queues the `system` notices of section 5.4 and judges "at most once per cause" (261 §4.5) from the recovery state in `Welcome`. It records a cold boot that only it can see (section 5.4, `Hello`), and it tries a new version of the agent and says whether it starts (351 §9). The gateway never second-guesses these; it checks only the log's invariants (section 5.6).

**What the gateway owns.** The gateway decides quiet and sleep (section 6.3), detects a hung daemon, writes the ends of main turns when no daemon comes back to do it (261 §4.4), accepts and refuses commits and decides when an inbox event runs (351 §3.2, §6.2), and is the source of truth for the log and for the agent's directory: queued messages, main turns, each session's own config, the live version and the last good one.

**Epoch fencing.** Each accepted `Hello` raises the agent's epoch, and the connection holds the new one. An append relayed from a connection compares that epoch with the log's, under the log's lock, and writes nothing once the agent's epoch has moved on. A connection with an older epoch, from an earlier daemon process or a stale stream on another gateway instance, can append nothing.

**Gateway requests.** The gateway asks the daemon through correlated `Request` and `Reply` frames on the same stream: `Work` for the decision on sleep and update and for the agent's holds, and `CheckCommit` for a developer's commit. A request made on any gateway instance is routed to the instance that holds the daemon's link. When no reply arrives by the deadline, the answer is null, meaning unknown.

### 5.2 Encoding

Proto snippets use two packages. `paddock.link.v1` holds the stream and its frames. `paddock.core.v1` holds the 261 types that cross a process boundary.

**Proto is the single source of the cross-process types.** These are the event data of 261 §9 (`paddock.core.v1.EventData`, one case per data type), the live facts of 261 §10.3, the config types of 261 §6.5 and §7.2, and the types they use (`Message`, `Actor`, `TurnStats` and so on). The gateway, the api and the daemon use the generated Go types. The Go blocks of 261 describe these types; the proto files define them.

An adapter speaks the generated types itself: what it reports, its facts and the settings that it takes are `paddock.core.v1` messages (261 §6.2, §6.3). The few hand-written Go types beside them (`agentsdk/types`) never cross the wire.

**The log's JSON matches 261 exactly.** The log keeps an event in proto (section 3.2). Its JSON is written from the generated types when somebody reads it, and so are the resources' facts, with one codec that writes what 261 §9.3 writes: camelCase names, `null` for an unset nullable field, a field left out where 261 omits it (`previous` of an agent's first `agent.commit.accepted`), integers as JSON numbers, and what a message's kind defines beside the message's other fields. A golden test checks the codec against every JSON example in 261. For the JSON to match without conversion rules, the proto types follow 261's JSON:

- **Strings stay strings.** A field 261's JSON writes as a string is `string` in proto. This covers enum-like values (`outcome`, `kind`, `reason`, `origin`, `action` and the like) and timestamps.
- **Timestamps** are strings in RFC 3339 in UTC with exactly millisecond precision and a trailing `Z`, as in 261 §9.3. This applies to every time that reaches the log or a client, including the envelope's `occurred_at`. A time used only by the protocol itself (`Request.deadline`) is a `google.protobuf.Timestamp`.
- **Nullable fields** use `optional` (scalars) or message presence (messages).
- **Schema-free values** (`Message.metadata`, a tool call's `input`, a value in `had` of `session.config.applied`, `session.harness.emitted` data) are `google.protobuf.Value` or `google.protobuf.Struct`.

**Stored JSON is read without the fields that the reader does not know.** This holds for every `jsonb` column and for a sealed configuration, also when another service reads it than the one that stored it. Instances of two releases can work on one database, while a deployment rolls out and after it has gone back to the release before, and the codec writes every field of a message, so a field that a release adds is in every row that this release writes. The body of a request is read strictly: a field that the route does not have is `400 invalid_request`, which shows a misspelt name.

**Frame headers are typed proto.** The frames of `paddock.link.v1` (ids, frame numbers, `Start`, epochs and the like) are ordinary proto fields. No frame carries a JSON payload.

### 5.3 The stream and its shared types

```proto
service DaemonGateway {
  rpc Connect(stream DaemonFrame) returns (stream GatewayFrame);

  // The calls beside the stream (section 5.4).
  rpc PushCommit(stream PushCommitRequest) returns (PushCommitResponse);
  rpc GetPacks(GetPacksRequest) returns (stream PackPart);
  rpc ReportVersion(ReportVersionRequest) returns (ReportVersionResponse);
  rpc ReportInboxEntries(ReportInboxEntriesRequest) returns (ReportInboxEntriesResponse);
  rpc FinishInboxRun(FinishInboxRunRequest) returns (FinishInboxRunResponse);
  rpc SendToSession(SendToSessionRequest) returns (SendToSessionResponse);
  rpc RerunInbox(RerunInboxRequest) returns (RerunInboxResponse);
}

message DaemonFrame {
  oneof frame {
    Hello hello = 1;                     // first frame on every connection
    Append append = 2;                   // stored: the events the daemon writes (section 5.4)
    Partial partial = 5;                 // live: message.partial
    Progress progress = 6;               // live: message.progress
    Reply reply = 7;                     // answer to a Request
    Heartbeat heartbeat = 8;             // liveness, and the release to move to
    LiveReport live_report = 9;          // live: a session's live facts, and what its harness says of its work
    HarnessReport harness_report = 10;   // live: what a new session of one harness would offer
  }
}

message GatewayFrame {
  oneof frame {
    Welcome welcome = 1;                    // answer to Hello: ends the recovery state
    Refused refused = 2;                    // Hello refused; the stream then closes
    Ack ack = 3;                            // stored frames appended
    SessionDeleted session_deleted = 6;     // session.lifecycle.deleted
    Request request = 10;                   // a query
    ModelEndpoints model_endpoints = 13;    // the api's model endpoints changed
    AgentLive agent_live = 15;              // the live version, the last good one, the switch or the template changed
    InboxEvent inbox_event = 16;            // an inbox event to run
    InboxState inbox_state = 17;            // what the entries' files in status/ show
    AgentUsage agent_usage = 18;            // what the agent has spent
    SessionChanged session_changed = 19;    // before Welcome an active session; then session.lifecycle.created, message.queued, session.question.answered, session.config.updated
    Update update = 20;                     // move to the release that the daemon's Heartbeat named
  }
}
```

```proto
// Event is one stored event as the daemon writes it: the envelope of 261 §9.3
// without the fields the gateway fills when it appends (seq, agentId and
// recordedAt).
message Event {
  string id = 1;                       // evt_ + ULID, minted by the daemon; the same when the frame is sent again
  string type = 2;                     // domain.object.verb; must match the case of data
  optional string session_id = 3;      // unset on an agent event
  optional string thread_id = 4;       // "main" or the harness's id
  optional string turn_id = 5;         // paddock's turn id, minted by the daemon
  paddock.core.v1.Actor actor = 6;
  optional string cause = 7;           // id of the causing event
  string occurred_at = 8;              // the daemon's clock; 261 time format
  paddock.core.v1.EventData data = 9;  // the type's data (261 §9.4–9.6)
}

// Queued is one queued incoming message, as the log holds it.
message Queued {
  string event_id = 1;                  // the message.queued event: cause of its accepted or cancelled
  paddock.core.v1.Actor actor = 2;      // that event's actor, copied onto what it causes (261 §9.3)
  paddock.core.v1.Message message = 3;  // user.text, user.stop (with or without a target), user.compact or system
  optional int64 inbox_event = 4;       // the number of the inbox event whose function sent it
}

// SessionState is one session as the daemon needs it: its settings and its
// recovery state. Every field comes from the projection, except
// system_prompt, which is a session setting fixed at creation.
message SessionState {
  string session_id = 1;
  optional string cwd = 2;
  paddock.core.v1.LayerConfig config = 14; // the session's own config, its enabled-only entries included
  optional string system_prompt = 4;       // handed to the harness at start; never in an event
  optional string harness_session_id = 5;  // unset: the next turn opens a new conversation
  MainTurn main_turn = 6;                  // the latest main-thread turn; unset when there has been none
  paddock.core.v1.Config last_applied = 7; // what the harness took of the configs in the session.config.applied events; unset before the first
  repeated Queued queued = 8;              // queued messages in log order
  SandboxChange sandbox_change = 9;        // unset when there is none
  string harness = 10;                     // claude-code | codex | pi | native; fixed for the session's life
  repeated Answer answers = 11;            // answered questions whose turn is still open
  optional string name = 13;               // the session's external id
}

// Answer is what a user, or a timeout, answered to the questions of one session.question.asked.
message Answer {
  string session_id = 1;
  string question_id = 2;                                  // the session.question.asked event
  map<string, paddock.core.v1.QuestionAnswer> answers = 3; // keyed by question id (261 §6.3)
  string event_id = 4;                                     // the session.question.answered event
}

// MainTurn is the session's latest main-thread turn: the facts the daemon
// needs to recover it and to judge its continuation (261 §4.5).
message MainTurn {
  string turn_id = 1;
  string origin = 2;                       // user | harness | system
  string started_at = 3;
  optional string continues = 4;           // the turn this one continues
  optional string continues_reason = 5;    // that turn's interrupt reason: the cause "at most once per cause" compares
  TurnEnd end = 6;                         // unset while the turn is open
  bool continued = 7;                      // a system message (reason interrupted) caused by its end is in the log
  Opener opener = 8;                       // unset when the harness started the turn itself
  TurnStop stop = 9;                       // the first stop that names no target accepted since the turn began; set only while the turn is open, or interrupted and not continued
  bool acted = 10;                         // the agent has said or done something in it
  repeated Queued taken = 11;              // what it took since the agent last did, in log order; set only as stop is
}

// TurnStop is an accepted stop: the cause and the actor of the end that it asks for.
message TurnStop {
  string event_id = 1;               // its message.accepted
  paddock.core.v1.Actor actor = 2;
}

// Opener is the message a turn started with, without its content.
message Opener {
  paddock.core.v1.Actor actor = 1;   // the message's
  optional string notice = 2;        // a system message's reason
  optional int64 inbox_event = 3;    // the number of the inbox event whose function sent it
}

message TurnEnd {
  string event_id = 1;           // its session.turn.ended
  string outcome = 2;            // completed | stopped | failed | interrupted
  optional string reason = 3;    // the error type or interrupt cause
}

// SandboxChange is the latest agent.sandbox.recreated or
// agent.sandbox.rolled_back appended after the session was created. A
// recreate that is not noticed yet stays when a rollback follows it.
message SandboxChange {
  string event_id = 1;
  string reason = 2;     // recreated | rolled_back: the reason of the notice it calls for
  bool noticed = 3;      // a system message caused by it is queued on this session in the log
}
```

`last_applied` lets the daemon tell an entry that was taken out of the config from one the harness has from elsewhere (261 §7.3). `name`, `opener` and `inbox_event` are what `status/sessions/` says of a session (351 §7).

### 5.4 Daemon to gateway

#### Hello

```proto
message Hello {
  string agent_id = 1;
  string daemon_version = 2;
  uint32 protocol_version = 3;  // 3
  string instance_id = 4;       // random, minted when this daemon process starts; the same on every reconnect
  Start start = 5;              // how this process started; read only for a new instance_id
  string previous_version = 6;  // the version before a self-update; set only with START_UPDATE
  repeated InboxRunRef inbox_runs = 7;  // the inbox runs this process still works on, or whose result was not answered
}

enum Start {
  START_UNSPECIFIED = 0;
  START_FIRST_BOOT = 1;  // first daemon on a fresh disk: a new or recreated sandbox
  START_REBOOT = 2;      // the sandbox's processes restarted and its disk was kept
  START_CRASH = 3;       // the supervisor restarted the daemon after an unplanned exit
  START_RESTART = 4;     // the supervisor restarted it after a planned restart whose ends were acked
  START_UPDATE = 5;      // the supervisor restarted it into a new version after a self-update
}
```

**When.** First frame on every connection.

**Why `instance_id` and `start`.** The gateway must tell a reconnect of a living daemon (which ends nothing, 261 §5.4 rule 8) from a new daemon process, and must know why the process is new: only an update has an event of its own. The supervisor knows the reason and passes it to the daemon it starts (262 §6.1).

**What the gateway does** before `Welcome`:

1. Refuses a `protocol_version` other than its own (`Refused`, then closes the stream).
2. Holds the agent's log (section 3.3) for the steps that follow, which are one transaction. In it, refuses the `Hello` while the agent's sandbox is lost (`lost_event` is set, section 6.5): a daemon may run on in a sandbox proven gone, when a provider instance's configuration pointed elsewhere, and it must not take queued messages or write into the log.
3. Raises the agent's epoch, and the connection holds the new one. Records the link in `gw_links` (gateway instance and its internal address, epoch, `instance_id`, and its last heard time; section 5.6), clears `delivery_paused` (section 6.3), and, after the events of steps 4 and 5, reads `Welcome` (section 3.7).
4. Completes a staged wake: appends the runtime's `agent.sandbox.woke` or `agent.sandbox.rolled_back` (section 6.2). The daemon ends the turns that a rollback cut off and queues the `rolled_back` notices (below).
5. If `instance_id` is the one of the previous link, this is a reconnect, and nothing else happens. Otherwise, by `start`:

| `start`      | The gateway appends                                                                                                                                                 |
| ------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `FIRST_BOOT` | Nothing                                                                                                                                                             |
| `CRASH`, `RESTART` | `session.thread.killed` and `session.task.killed` (`not_running`) for what the daemon before it left open (261 §10.5.5 rule 6): in a session whose main thread is idle, every open child thread and task; in one whose open main turn has a stop to end it, all but the foreground child threads inside that turn, which end with it; in one with any other open main turn nothing, because its end as `interrupted` ends them all (rule 1) |
| `REBOOT`     | Nothing: rule 2 ends what was open. `Welcome.reboot` names the `agent.sandbox.rebooted` recorded for this boot, or is unset when none is; the daemon then records the cold boot itself (below) |
| `UPDATE`     | `agent.daemon.upgraded {from: previous_version, to: daemon_version}`                                                                                                |

The gateway ends no turn at a `Hello`. A main turn that is still open is the daemon's to end, with what it wrote at its own exit and what it knows of its start ("A turn that was cut off", below).

A `Hello` sent again with the same `instance_id`, after a first attempt that committed but whose `Welcome` was lost, is a reconnect, so these appends happen once.

An inbox run that is marked running and that `inbox_runs` does not name goes back to its entry's queue and starts over (351 §14.3). A new daemon process names none.

**A `Hello` that is not accepted.** A wrong version gets `Refused`. Every other refusal ends the stream with a gRPC status, and the daemon dials again after its backoff:

| Status                | When                                                                                                                                                                                                                                                              |
| --------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `INVALID_ARGUMENT`    | The first frame is not `Hello`; `agent_id` or `instance_id` is empty; a new `instance_id` comes without a known `start`; a second `Hello` arrives on a stream. A `Hello` that is refused raises no epoch, so it fences no healthy link                           |
| `UNAUTHENTICATED`     | No gateway credential, or one that does not verify with the runtime's keys, names another audience or has expired. A gateway with no credential check configured refuses every stream with it rather than accept one unchecked. The daemon dials a new connection |
| `PERMISSION_DENIED`   | The gateway credential names another agent than `agent_id`                                                                                                                                                                                                        |
| `NOT_FOUND`           | The agent does not exist or is deleted                                                                                                                                                                                                                            |
| `FAILED_PRECONDITION` | The projection refused an event of the `Hello` (section 5.6), the agent's sandbox is lost (step 2), or a fork's operation holds the agent (`forking_op`, 509 §3); the hold also refuses every daemon append, and `BeginFork` closes the source's existing links                                                                                                                                                                  |
| `ABORTED`             | A newer epoch fenced the connection before it attached: two `Hello`s of one agent overlapped, and the one with the higher epoch keeps the link                                                                                                                    |
| `UNAVAILABLE`         | A transient failure, such as the database, or the sandbox does not have the files of its run yet (section 6.2, "No `Hello` before the files")                                                                                                                     |

**A cold boot that only `Hello` reveals.** The runtime knows of the cold boots it caused. A provider can also resume a sandbox from disk, for example when an E2B pause falls back to filesystem only, or because its pause keeps no memory (section 6.7). The new daemon then starts with `START_REBOOT`, and `Welcome.reboot` is unset. The daemon records the cold boot itself: it sends `agent.sandbox.rebooted {reason: cold_boot}`, actor `system`, in an `Append`, and then ends the turns that were cut off with that event as the reboot. The gateway does not infer a cold boot.

#### Append

```proto
message Append {
  uint64 frame = 1;              // the stored-frame number on this connection
  repeated Event events = 2;     // appended in this order, in one append
}
```

**When.** Whenever the daemon writes events. One frame holds the events that belong together, for example a stop's `message.accepted` with the `message.cancelled` of each message it cancels, or an interrupted end with its continuation notice.

**What the gateway does.** Checks each event (section 5.6), appends them, updates the projection, commits, then acks the frame. The event types the daemon may write:

| Event                       | The daemon sends it when                                                                                                                                                                                    | The gateway also                                                                                                                                                     |
| --------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `agent.sandbox.rebooted`    | Only `cold_boot`, for a cold boot that only `Hello` reveals (above)                                                                                                                                         | Nothing else; unlike the runtime's, it does not raise the epoch                                                                                                      |
| `agent.commit.start_failed` | An attempt to start a version on trial failed (351 §9) | — |
| `agent.setup.completed`, `agent.setup.failed` | The setup script ran in a new sandbox (262 §6.8) | — |
| `session.thread.started`    | The adapter reports it. For the main thread, each time a new conversation starts, with its `harnessSessionId`                                                                                               | Main thread: stores the harness session id                                                                                                                           |
| `session.thread.killed`, `session.task.killed` | A child thread or a task is gone without an end (262 §6.9; 261 §10.5.5 rule 6) | — |
| `session.thread.ended`      | The adapter reports it. A stop's foreground child, and a child a stop names, carry the stop's actor and cause                                                                                               | —                                                                                                                                                                    |
| `session.turn.started`      | The adapter reports it. The daemon mints the turn id and fills `origin`, `triggers`, `harnessTurnId`, `continues`, `via`                                                                                    | Main thread: records the latest main turn                                                                                                                            |
| `session.turn.ended`        | The adapter reports the end of a turn; it ended a harness that ignored a stop (stopped, summary null); a planned exit, or a turn that was cut off (below)         | Main thread: records the end                                                                                                                                         |
| `session.run.ended`         | The adapter reports it on the open main-thread turn (261 §9.5.18)         | — |
| `session.model_message.stopped` | The adapter reports it for a model message in its thread's open turn (261 §9.5.21)                    | — |
| `session.task.started`      | The adapter reports it                                                                                                                                                                                      | —                                                                                                                                                                    |
| `session.task.ended`        | The adapter reports it. A task a stop names carries the stop's actor and cause                                                                                                                              | —                                                                                                                                                                    |
| `session.context.compacted` | The adapter reports it                                                                                                                                                                                      | —                                                                                                                                                                    |
| `session.error.raised`      | The adapter reports it, a failed turn needs its cause, or a start leaves input queued (262 §6.3–6.4)                                                                                                                                                                                      | —                                                                                                                                                                    |
| `session.harness.changed`   | The adapter reports it                                                                                                                                                                                      | —                                                                                                                                                                    |
| `session.harness.emitted`   | The adapter reports it                                                                                                                                                                                      | —                                                                                                                                                                    |
| `session.question.asked`    | The harness asks its user something (262 §6.11)                                                                                                                                                             | Opens the question and schedules its timeout (section 5.7.10)                                                                      |
| `session.config.applied`    | The session took over a version of the agent, or a change of its own config was applied (261 §7.3; 262 §6.8)                                                                                                 | Sets `last_applied` (section 3.7)                                                                                                                                    |
| `message.queued`            | Only `system` notices, which the daemon writes in every case (below)                                                                                                                                        | Adds it to the queued set; delivers it back with `SessionChanged` (the daemon ignores a message id it holds); marks the main turn `continued` or the sandbox change `noticed` |
| `message.accepted`          | A turn took the message (262 §6.4), or the session takes a stop; a stop that names a thread or task is accepted on the target's thread                                                                      | Removes it from the queued set                                                                                                                                       |
| `message.cancelled`         | A stop cancels a queued message (`stopped`)                                                                                                                                                                 | Removes it from the queued set                                                                                                                                       |
| `message.created`           | The adapter reports it, or a retry or the turn's end cuts a text off (261 §9.6.4)                                                                                                                           | —                                                                                                                                                                    |

Every daemon-written event but the two `killed` and `agent.sandbox.rebooted` resets the agent's quiet clock (section 6.3).

**Accepted, refused and cancelled.** These are the daemon's reports on queued messages:

- **Accepted** is `message.accepted`, with the thread and turn that took the message and `cause` set to its `Queued.event_id`. Its actor is copied from `Queued.actor`.
- **Refused** writes nothing. When the harness answers `Deliver` with a `*RefusedError`, the message stays queued in the log (261 §3.3), the daemon keeps it for its next `StartTurn`, and the refusal goes to the daemon's ops log only.
- **Cancelled** is `message.cancelled` with reason `stopped`. Its cause is the stop's `message.accepted`.

**System notices.** The daemon queues these `system` messages (261 §3.2), each as a `message.queued` with actor `system`, whoever wrote the event that calls for it. It composes the text itself (262 §6.5). The three the gateway queues, `inbox_failed`, `version_start_failed` and `template_available` (351 §8, §9), are about what it learns or does itself.

| Reason              | Called for by                                                                             | Cause      | The daemon queues it when                                                                                                                                                                                                                                                           |
| ------------------- | ----------------------------------------------------------------------------------------- | ---------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `interrupted`       | A main turn's `session.turn.ended (interrupted)`, whoever wrote it                        | That end   | The turn's origin is `user` or `system`, the reason is not `sandbox_lost`, the turn is not already `continued`, and the turn does not continue a turn interrupted by the same cause (`continues_reason` differs from the end's reason). This is "at most once per cause" (261 §4.5) |
| `rolled_back`       | `agent.sandbox.rolled_back`                                                               | That event | The session's next turn starts, and the session's `sandbox_change` names it and is not `noticed` |
| `recreated`         | `agent.sandbox.recreated`                                                                 | That event | The session's next turn starts, and the session's `sandbox_change` names it and is not `noticed` |
| `conversation_lost` | Opening the adapter with the session's `harness_session_id` returns `ErrConversationLost` | —          | At once                                                                                                                                                                                                                                                                             |
| `change_not_live` | A turn that ended normally and left changes in `~/.paddock` that are not live (351 §8) | That end | The state of the files, which it tells from git, has had no notice yet |

- **Where the facts come from.** The daemon judges from what it knows of the turn: the `MainTurn` of its `Welcome`, or the turn it started itself, with its `continues` and the reason of the turn it continues. It sends the notice in the same `Append` as the end, so the end and its notice are appended together or not at all. An end that the gateway wrote (section 5.7.6) has no notice yet: the daemon sends it after the `Welcome` that shows the end, before it starts any turn, unless the turn has a stop. For the sandbox events it judges from the latest `Welcome` too, but only when it starts the session's next turn, and queues the notice in front of the messages that turn takes: the event alone starts no turn (262 §6.5).
- **Once.** The `continued` and `noticed` facts come from the log, so a new daemon process never queues a notice twice. A reconnecting process also skips a notice that is still in its resend queue.
- **Order.** `StartTurn` takes the notice first, then the user messages queued with it (261 §3.4, §4.5). A notice and the user messages queued since go into one continuation turn: origin `system` when it carries only the notice, otherwise `user`; `continues` is set to the interrupted turn in both cases.

**Planned exit.** A planned restart (`paddockd restart`) writes the end before the exit (261 §5.4 rule 2):

1. The daemon stops starting turns and stops taking queued messages.
2. For each session with an open main turn, it sends one `Append`: `session.turn.ended (interrupted, daemon_restart)`, actor `system`, summary null, and the continuation notice when the rule allows it; or, when a stop was accepted for the turn, `session.turn.ended (stopped)` with the stop's actor and cause. From then on it forwards nothing more from that session's adapter, so nothing lands on the ended turn.
3. It waits until every stored frame is acked and every `ReportVersion` is answered, for at most 30 s (section 5.8). It then closes its adapters and exits with the planned-restart code. If the wait runs out, it exits as a crash instead: the supervisor starts the new daemon with `START_CRASH`, and that daemon ends a turn whose end was not appended as `interrupted (daemon_crash)`.
4. After a planned-restart exit, the supervisor starts the new daemon with `START_RESTART`.

A self-update is not a planned exit of this kind, and writes no end. It waits until the agent is quiet (261 §5.4 rule 1), so no turn is open (section 5.5, "Update"); only a daemon that the gateway refuses does not wait (section 5.5, "Refused").

**A turn that was cut off.** `Welcome` may show a main turn open that the daemon does not run: the turn of a daemon before it, or, after a rollback, a turn from after the snapshot. Before it starts any turn, the daemon ends it with one `Append`: `session.turn.ended (interrupted, <reason>)`, actor `system`, summary null, and the continuation notice when the rule allows it (261 §4.5). The first of these that holds gives the reason and the `cause`:

| What cut it off                                                                                                                        | Reason                                     | Cause                       |
| -------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------ | --------------------------- |
| A rollback that the session has not been told of (`sandbox_change`)                                                                    | `cold_boot`                                | `agent.sandbox.rolled_back` |
| The reboot this daemon started after: `Welcome.reboot`, or the cold boot it recorded itself (above)                                    | The reboot's, `daemon_hung` or `cold_boot` | `agent.sandbox.rebooted`    |
| The daemon had a `Welcome` before, so it is as old as a snapshot                                                                       | `cold_boot`                                | —                           |
| A self-update (`START_UPDATE`)                                                                                                         | `daemon_update`                            | —                           |
| Anything else: a crash, or a planned restart that could not write the end                                                              | `daemon_crash`                             | —                           |

**A stop goes first.** When a stop was accepted for the turn (`main_turn.stop`), or one that names no target waits among the session's queued messages, the end is `session.turn.ended (stopped)` instead, with the stop's actor and its `message.accepted` as the cause, and no notice is queued: the turn does not go on. The same holds for a turn that already ended `interrupted` and is not continued yet.

**A daemon from an older snapshot** still has the harness and the turn that it ran then. The log has gone on without them, so when a `Welcome` brings a rollback, a turn or the end of a turn that the daemon does not know, it lets go of its own turn: it closes the harness and writes nothing for that turn, and a message that the harness had taken but that the log has as queued waits again. It does the same with an end that the gateway wrote while the daemon was hung (section 5.7.6). A turn that the daemon started since, and whose frames are still on their way, it keeps.

The daemon does not ask a harness how the turn ended. The continuation opens the harness on the conversation of the session's `harness_session_id` (262 §6.4), and its notice says what the agent has to know of the turn, with the messages that the harness may not have written down (262 §6.5).

Child threads and tasks get no end event (261 §5.4 rule 4).

#### Partial and Progress (live only)

```proto
message Partial {
  string session_id = 1;
  string thread_id = 2;
  string turn_id = 3;
  paddock.core.v1.MessagePartialData data = 4;   // messageId, kind, text so far, modelMessageId and blockIndex (261 §9.6.5)
  string occurred_at = 5;                        // 261 time format
}

message Progress {
  string session_id = 1;
  string thread_id = 2;
  string turn_id = 3;
  paddock.core.v1.MessageProgressData data = 4;  // callId, a snapshot of the call's most recent output
  string occurred_at = 5;                        // 261 time format
}
```

**When.** The daemon turns the pieces of text and of output that the adapter reports into snapshots and sends them throttled (section 5.8). It sends them only while connected and drops them otherwise.

**What the gateway does.** Publishes `message.partial` or `message.progress` (`Publish`, section 3.1), in the 261 §9.3 envelope without `id` and `seq`, actor `agent`, keyed by its message id or call id. It reaches the session's subscribers on every instance. The store keeps the latest frame of each key for 60 s, until the event that ends it is appended (section 3.5), so a client that subscribes mid-stream gets, after the stored events, the latest snapshot of each message still in progress (section 3.5; 261 A.3 bug 14). Nothing is appended, and nothing is acked.

#### LiveReport (live only)

```proto
message LiveReport {
  string session_id = 1;
  paddock.core.v1.LiveFacts facts = 2;  // the answers to the live facts' queries
  string checked_at = 3;                // 261 time format: when the daemon read the facts
  optional paddock.core.v1.LiveWork work = 4;
  optional string as_of = 5;            // the last event of the session that the daemon had stored when it asked for work; unset when it had none, then work says nothing
}

// LiveWork is what a harness says of its threads and tasks when it is asked. Threads are the main thread, and the child
// threads that the harness has or had; tasks are only those that run.
message LiveWork {
  repeated LiveThread threads = 1;
  repeated LiveTask tasks = 2;
}

message LiveThread {
  string id = 1;
  bool running = 2;
  optional string model = 3;
  optional Usage usage = 4;
  optional int64 total_tokens = 5;
  optional WorkflowPhaseList phases = 6;  // of a workflow, as is phase
  optional int64 phase = 7;
  optional string result = 8;
  optional string error = 9;
}

message LiveTask {
  string id = 1;
  optional TaskOutput output = 2;
}
```

**When.** The daemon asks the session's adapter for the live facts (261 §10.3), all of them, when they can change: when the harness starts, once the config apply that every adapter open runs is done, after each later config apply (`session.config.applied`), and at each turn's end. The adapter has 10 seconds for all of them. A fact that it cannot read keeps the value it last had since the harness started, and one that it has not read since is unset; when it has none to give, the daemon sends no facts. It sends each result, also one equal to the last, so `checked_at` is when it last read them, and sends every open session's facts again after each `Welcome`. `env` hides every secret's value. `work` goes with each of these reports, and in one of its own, without facts, when it has changed: while anything runs beside the main thread, the daemon asks the harness every 10 seconds (262 §6.9). It sends them only while connected and drops them otherwise.

**What the gateway does.** Upserts the session's row of `gw_session_live` with the facts, `checked_at`, the work, `as_of` and the frame's epoch, unless the row holds a later `checked_at` from the same epoch, the frame's epoch is not the agent's current one, or the session is deleted. What a report does not have stays as it was, and so does the work when `as_of` is unset: that daemon has stored no event of the session since it started. `checked_at` is the daemon's clock, so it is compared only within one epoch: a frame of a later epoch, such as from a sandbox resumed from a snapshot whose clock is behind, replaces the row whatever its `checked_at`. When something differs from what was stored it tells the session's topic (section 3.5), and every session watch of the session, on any instance, reads it again: it pushes the facts as a `live` frame when they differ from the last it pushed, and each child thread and task that shows something new (section 4.3), so changes close together may give one frame. Nothing is appended, and nothing is acked.

#### HarnessReport (live only)

```proto
message HarnessReport {
  string harness = 1;
  paddock.core.v1.CommandList commands = 2;
  optional paddock.core.v1.SubagentList subagents = 3;  // unset: the harness has no subagents
  string checked_at = 4;                                // 261 time format: when the daemon read them
}
```

**When.** The daemon's harness probe (261 §10.2) reads each harness's commands and subagents outside any session: at daemon start, after the first `Welcome`; on an `AgentLive`, in a `Welcome` or on its own, whose live version gives the probe a different config; when the setup script has run; and once when the daemon goes idle after its last turn. Probes of one harness run one at a time, with one queued rerun. A probe that fails sends nothing. It sends only while connected and drops the frame otherwise, and after each `Welcome` it sends each harness's last report again; the gateway's upsert makes the resend idempotent.

**What the gateway does.** Upserts the row of `gw_agent_harness` for the agent and the harness with the lists, `checked_at` and the frame's epoch, unless the row holds a later `checked_at` from the same epoch, the frame's epoch is not the agent's current one, or the agent is deleted. It does not touch the agent's last activity. Nothing is appended, and nothing is acked; the row is purged with the agent.

#### Reply

```proto
message Reply {
  string request_id = 1;
  oneof outcome {
    QueryResult result = 2;
    CallError error = 3;
  }
}

// QueryResult is the answer to the requested query.
message QueryResult {
  oneof result {
    Work work = 13;
    LoadedEntries loaded_entries = 19;           // what loading a commit's functions found (351 §3.2)
  }
}

message Work {
  bool hold = 2;                    // a file operation, a running exec, a live PTY, a commit on its way, a version on trial or the running setup script holds the sandbox
  paddock.core.v1.StringList holds = 3; // the holds by name: exec, pty, activity, commit, setup; empty when none; null in the agent's sandbox.holds while the daemon is not connected
}

message CallError {
  string code = 1;    // failed
  string message = 2;
}
```

**When.** The daemon has run a `Request`. It replies once per request; a request past its deadline gets no reply.

**What the gateway does.** Hands the reply to the waiting requester (section 5.6). A reply that arrives after the requester gave up is dropped.

#### Heartbeat

```proto
message Heartbeat {
  string release = 1;  // the release of Welcome.daemon_release, once the daemon has fetched it; empty while there is none to move to
}
```

**When.** Every heartbeat interval (section 5.8), sent from the daemon's main loop, so a heartbeat proves the loop is running, not only the gRPC transport. One more follows each `Welcome`, once the daemon has the release that it names.

**What the gateway does.** Any frame from the daemon, a heartbeat included, refreshes the link's "last heard" time, one of the hang detection inputs (section 5.6). The instance that holds the link keeps in memory whether the last heartbeat named a release: only such a daemon is told to update (section 6.3).

#### The calls beside the stream

What the daemon asks about the agent's directory and its inbox is a call of `DaemonGateway` of its own. 351 §14.3 says what each one carries and how it is answered; the messages are in `link.proto`. A pack travels in parts of at most 1 MiB.

| Call | When | What makes a repeat harmless |
| --- | --- | --- |
| `PushCommit` | A commit was pushed in the working copy, and its functions were loaded (351 §3.1) | The commit's id. A commit that is or was live is answered as it was the first time |
| `GetPacks` | The packs the daemon has end before `AgentLive.packs` | It only reads |
| `ReportVersion` | The model gave a word on the live version, or it gave one on the last good version and none on the live one, before and after that (351 §9), once the log has the failed attempts (262 §6.4) | The commit's id. A version is rolled back only while it is live |
| `ReportInboxEntries` | The daemon loaded entries that came without a digest, or a source's `open` or `close` ended (351 §5.5) | It says how things stand, not what changed |
| `FinishInboxRun` | A run of an inbox event ended (351 §6.1) | The numbers of the event and of the run. The result of a run that a later one replaced is answered `stale`, and nothing of it is applied |
| `SendToSession` | The model calls `session_send` (351 §11) | The id of the event, which the daemon mints |
| `RerunInbox` | The model calls `inbox_rerun` (351 §11) | The call's request id, which the daemon mints |

- The gateway credential of the call names the agent; no message does.
- The daemon repeats a call until it is answered, over a new connection when the old one is gone. For a tool (351 §11) it does so for 5 minutes, and then tells the model that the call may have arrived.
- The gateway applies a call in one append to the agent's log, with the events of 351 §15. A call carries no epoch. What the epoch does for a frame, the live version does for a commit and the run's number for a result: both are compared inside the append.
- A run's record, with its request, stays in the sandbox (351 §7). The gateway gets the result only.

### 5.5 Gateway to daemon

#### Welcome

```proto
// Welcome ends the recovery state. The active sessions come before it, in
// SessionChanged frames.
message Welcome {
  uint32 protocol_version = 1;        // the version this connection speaks
  uint64 epoch = 2;
  DaemonRelease daemon_release = 3;   // the current daemon release
  Reboot reboot = 4;                  // the agent.sandbox.rebooted recorded for this boot; unset when none is
  uint64 sandbox_resumes = 8;         // how many times the runtime resumed an existing sandbox of the agent (section 6.1)
  AgentLive agent_live = 9;           // the agent's directory: the live version, the last good one, the switch, the template
  map<string, ModelEndpoint> model_endpoints = 10; // keyed by harness name: where each harness reaches the model; operational, not config
  RunLimits run_limits = 11;          // the limits of one run of an inbox function (351 §16)
}

// RunLimits bounds one run of an inbox function. A run past any of them has
// failed; of its output only the last output_bytes are kept.
message RunLimits {
  int64 duration_ms = 1;
  int64 response_bytes = 2;
  int64 messages = 3;
  int64 message_bytes = 4;
  int64 output_bytes = 5;
}

message Reboot {
  string event_id = 1;   // the agent.sandbox.rebooted event
  string reason = 2;     // daemon_hung | cold_boot
}

message DaemonRelease {
  string version = 1;
  string url = 2;
}
```

**When.** Once, after `Hello` is accepted, behind the active sessions. The gateway reads what the log says of it from the projection in the transaction of the `Hello` (section 5.4), after its own writes, together with the log's head offset, and sends it after the commit. The transaction holds the agent's log, so `Welcome` describes the log exactly up to that offset: it includes what the `Hello` wrote, and every later change reaches the daemon as a frame (section 5.6).

**The active sessions.** Each comes before `Welcome` as a `SessionChanged` with its recovery state without the queued messages and those of `MainTurn.taken`, and after that one `SessionChanged` with only the session's id for each of them, in log order. So no frame grows with the number of sessions or of messages. The daemon puts them together and acts on nothing before `Welcome`; what came on a connection that ends before it is dropped. Where this document and 262 say that `Welcome` carries something of a session, it came in these frames.

**Where the recovery state comes from.** From the log, through the projection. For each session `Welcome` carries the harness session id (for opening the harness on its conversation), the latest main turn with its end, its stop, its continuation facts and what it took since the agent last said or did something in it (for a turn that was cut off and the system notices), the last applied config (for the config diff, 261 §7.3), the queued messages, the answered questions whose turn is still open (for a daemon that still holds them, for example after a sleep), and the latest sandbox recreate or rollback with whether it was noticed. It also carries each session's harness and own config. For the agent it carries its live version and `reboot`: the latest `agent.sandbox.rebooted`, for the daemon instance that answers it (`bound_instance`, section 3.7): the first new instance started with `START_REBOOT` whose `Hello` was accepted after the event, or the instance that recorded a cold boot itself. `Welcome.reboot` is set only for that `instance_id`, on its first `Hello` and on its reconnects. Any other instance gets `reboot` unset, a hung daemon reconnecting after the reboot included. The daemon keeps no recovery state on its disk, and the runtime keeps no harness session ids.

**What the daemon does.** Replaces its view of the log with `Welcome`. A reconnecting process keeps its own running turns and adapters, and each session's conversation and last applied config, since they are newer than the log; it then sends every unacked stored frame again (section 5.6). Any process ends a turn that was cut off (section 5.4) and queues the system notices `Welcome` calls for, each when it is due (section 5.4, "System notices").

**Connections left by a resume.** A sandbox resumed with its memory can still hold connections whose peers dropped them during the pause. The daemon dials its connection to the gateway anew when the runtime tells it of the resume (section 6.2, step 5). For the connections of its model forwarder, the gateway reads `sandbox_resumes` from the runtime at every `Hello` (`GetSandboxWelcome`, section 6.1). An increase tells the daemon to retire the forwarder's connection pool before it dispatches work (262 §6.2); it says nothing about the health of any particular connection. A request already in flight or sent before that `Welcome` may still fail.

#### Refused

```proto
message Refused {
  uint32 protocol_version = 1;       // the version the gateway speaks
  DaemonRelease daemon_release = 2;  // the current daemon release, as in Welcome; empty when the deployment names none
}
```

**When.** `Hello.protocol_version` is not the gateway's. The gateway looks at the version before anything else, the credential included, and closes the stream right after.

**What the daemon does.** Moves to the release at once, without an `Update` (262 §6.10). As long as there is none to move to, because the deployment names none, it is the version that runs, or it cannot be fetched, the daemon goes on dialing with its backoff (section 5.8), until a gateway of its version takes it. For the hang detector it is disconnected like any other (section 5.6).

**The same in every version.** The daemon and the gateway of a refusal can be of any two versions, so these keep their number and their meaning in all of them:

- `DaemonGateway.Connect`, whose first frame is `DaemonFrame.hello`, with `Hello.agent_id` and `Hello.protocol_version`;
- `GatewayFrame.refused` as the answer to it, with `Refused.protocol_version` and `Refused.daemon_release`, and in that `DaemonRelease.version` and `DaemonRelease.url`;
- what a release is: the one file `paddockd`, which the supervisor of any other version can start (262 §6.1).

#### Ack

```proto
message Ack {
  uint64 up_to_frame = 1;          // every stored frame up to this number on this connection is applied
  repeated Rejected rejected = 2;  // frames among them that were refused, not appended
}

message Rejected {
  uint64 frame = 1;
  string reason = 2;
}
```

**When.** After the append for a stored frame commits.

**What the daemon does.** Drops every acked frame from its resend queue. It logs a rejected frame to its ops log and does not send it again.

#### SessionChanged

```proto
// SessionChanged is a session with what one event of the log changed in it.
// Before Welcome it is an active session with its recovery state, or one more
// of its queued messages.
message SessionChanged {
  // Of the queued messages and the answers only the one that the event brings;
  // all of them for a new session.
  SessionState session = 1;
  optional string config_cause = 2;  // the session.config.updated event; unset when the event is another
}
```

**When.** Before `Welcome`, for the active sessions. After it, for each of these events of a connected, awake agent, whoever wrote it, in log order.

- `session.lifecycle.created`: the session is new, and what is queued in it already comes with it.
- `message.queued`: an app's send, an inbox function, `session_send`, or a notice of the gateway's or the daemon's own. `queued` has this message only, so a long queue makes no frame too large. `Welcome` carries the messages that were already queued.
- `session.question.answered` (261 §8.2): `answers` has this answer only. `Welcome` carries the answers to the questions whose turn is still open (section 3.7).
- `session.config.updated`: `config` is the session's own config after the change, and `config_cause` is the event.

**What the daemon does.** It adds a session that it does not have. When it starts the session's adapter, it hands the harness the session's `system_prompt` and applies the config (261 §7.3, no cause at start). The system prompt is a session setting fixed at creation; it appears in no event and in no `Append`. Of a session that it has, it takes only what is named here, because the other fields come from its own events:

- **The config**, when `config_cause` is set. It runs the config apply for that session (section 5.7.8), with this cause.
- **A queued message.** The daemon ignores a message id it already holds. Otherwise:
  - A `user.stop` is executed (261 §3.5; section 5.7.3).
  - A `user.compact` is held until the main thread is idle, then runs through `Compact` as its own turn (261 §3.6; section 5.7.11).
  - Any other message goes into the main thread's running turn through `Deliver` when one is open, it is not a compact turn, and the harness has `DeliverIntoRunningTurn` (261 §6.2). Otherwise it is held for the next `StartTurn`, which takes the held messages together, up to the first held `user.compact` (261 §3.4). Held `system` notices are the exception: they go into the next `StartTurn` even when they are held behind a `user.compact`, so a compact runs ahead of every user message held behind it (262 §6.4). The messages held behind a compact when a turn starts wait for that compact; they are not delivered into the turn.
- **An answer.** It passes the answers to the adapter's `AnswerQuestion` when it holds the question; it ignores them otherwise, and writes nothing either way (262 §6.11). An answer delivered twice is ignored the second time, because the daemon forgets a question once it has passed its answers.

#### SessionDeleted

```proto
message SessionDeleted {
  string session_id = 1;
  string event_id = 2;   // the session.lifecycle.deleted event
}
```

**When.** After `session.lifecycle.deleted`.

**What the daemon does.** It shuts the session's adapter down directly (`Close`), whatever runs in it, drops the messages it holds for the session, and appends nothing more for it. A main turn still open stays open in the deleted session's log. Frames for the session still in flight are acked as rejected with reason `session_deleted` (section 5.6).

#### AgentLive

```proto
// AgentLive is the agent as its repository and its settings have it now.
message AgentLive {
  Version live = 1;
  Version last_good = 2;       // the latest version that was proven; unset when none was
  bool self_edit = 3;          // false: the gateway refuses the agent's commits
  AgentTemplate template = 4;  // unset for a bare agent
  int64 packs = 5;             // the number of the latest pack; every commit and tag named here is in the packs up to it
  optional string cause = 6;   // the event of the change; unset in Welcome and for a change no event records
}

// Version is one accepted commit and what the gateway read from its
// paddock.yaml.
message Version {
  string commit = 1;
  string message = 2;
  Definition definition = 3;
  repeated VersionEntry inbox = 4;  // empty in last_good
}

// Definition is what the paddock.yaml of a version says. A path is one in the
// repository, without a leading ./; an empty one names nothing.
message Definition {
  string name = 1;                      // a template's
  string description = 2;               // a template's
  string harness = 3;                   // of a session created without one; empty when there is none
  string instructions = 4;              // the instructions file's path
  string setup = 5;                     // the setup script's path
  paddock.core.v1.Config config = 6;    // each skill without its files, and a placeholder for each secret of an MCP server
  map<string, string> skill_paths = 7;  // by skill name, its directory
  repeated Secret secrets = 8;          // names and descriptions
  map<string, string> inbox = 9;        // by entry name, its function's file
}

// VersionEntry is what the gateway knows of one inbox entry of a version.
message VersionEntry {
  string name = 1;
  string url = 2;      // empty for a schedule
  bool closed = 3;     // a one-time schedule that has run
  string digest = 4;   // of the code last reported for the entry; empty: the daemon loads it and reports
  bool connected = 5;  // open succeeded on that code, or the source has none
}

message AgentTemplate {
  string name = 1;
  int64 version = 2;               // the highest template-N in the live version's history
  int64 latest = 3;                // the highest template-N in the repository
  map<int64, string> commits = 4;  // the commit of every template-N in the repository
}
```

**When.** In `Welcome`, and after every change of the live version, the last good version, the switch or the template's versions, whoever made it.

**What the daemon does.** Fetches the packs it lacks with `GetPacks`, exports the version, and moves the working copy to it unless an uncommitted change is in the way (351 §4). It then runs the config apply for every session whose adapter is open, with this cause (section 5.7.8), and hands the version to the inbox functions: the entries without a digest are loaded and reported with `ReportInboxEntries`. The daemon takes its own commits over the same way, so there is one path for every author. The values of secrets are 265's and are not part of this frame.

#### ModelEndpoint

```proto
message ModelEndpoint {
  string base_url = 1;
  map<string, string> provider_protocols = 2;        // Pi only: the protocol Pi calls each of the project's model providers with, by name, "anthropic" | "openai"
  map<string, ModelInfo> models = 3;                 // what each model of the catalog offers, by the id the harness names it
  repeated string provider_models = 4;
}

message ModelInfo {
  repeated string efforts = 1;  // "low" | "medium" | "high" | "xhigh" | "max"
  bool fast = 2;                // the model offers the fast speed to this harness
  int64 context_window = 3;     // the model's context window in tokens
  int64 max_output_tokens = 4;  // the most tokens the model outputs in one response
  string protocol = 5;          // the protocol Pi calls the model with, "anthropic" | "openai"
  int64 max_input_tokens = 6;  // independent input limit, zero if unknown
}
```

`Welcome.model_endpoints` carries one per harness. `base_url` is the model endpoint of the host set the sandbox woke with (section 6.2), which the gateway reads from the runtime (`GetSandboxWelcome`); the same for every harness. Every harness runs every model of the catalog (811 §3.1). The api fills `models` for the models of the deployment's and the project's model providers alike: the effort levels expressible in config, whether the model offers fast mode to this harness, its context window and its input and transport-safe output limits from paddock's model metadata, looked up by model id (675 §5.4), and `protocol` from its provider's kind: `anthropic` for an `anthropic` provider's model and `openai` for an `openai` or `gemini` provider's, which is the protocol Pi calls it with; `provider_protocols` says the same of each project provider. `fast` is false for a model the harness reaches through translation, which offers no fast mode (811 §4.3): for Claude Code, every model that is not `anthropic`. Every entry carries `protocol`; for a model the metadata does not list, the other fields are empty. `provider_models` is complete only after reading every deployment binding and every provider of this project. The daemon matches bare deployment ids and project `provider/model` names exactly, without consulting the metadata or a page of the public catalog. What the endpoint offers for a model is the metadata's word, not Claude Code's judgement from the model's name, and Pi knows only what paddock registers for the model, so both get them (262 §4.2, §4.4). Codex lists the levels and service tiers of its own models itself; its adapter reads `models` only for a model Codex does not list, such as one the endpoint translates, and `fast` there is false for every model that is not `openai` (262 §4.3). For Native the adapter passes the model's effort levels and token limits to Paddock Harness. Its driver uses Responses like Codex but always has `fast: false` (262 §4.5).

#### ModelEndpoints

```proto
message ModelEndpoints {
  map<string, ModelEndpoint> endpoints = 1;  // keyed by harness name, as Welcome.model_endpoints
}
```

**When.** The instance reads the api's endpoints before a `SessionChanged` with a queued message and every heartbeat interval. If the snapshot changes it sends `ModelEndpoints` first, preserving the base URL read at `Hello`. A refresh that takes longer than the default request deadline (section 5.8) has failed, so an api that does not answer delays a message and does not hold it. After a refresh that failed nothing is sent: the daemon goes on with the endpoints that it has. An empty `provider_models` means that there are no routes.

**What the daemon does.** Replaces its model endpoints. It runs no config apply: the next turn of each session checks its merged config against them (section 3.7, 264 §3.3).

#### InboxEvent

```proto
// InboxEvent is one run of an event.
message InboxEvent {
  InboxRunRef ref = 1;
  string commit = 2;       // the version to run it on
  string received_at = 3;
  oneof input {
    InboxRequest request = 4;
    InboxTick tick = 5;
  }
  bool question = 6;       // a GET or OPTIONS (351 §6.4)
}

message InboxRunRef {
  string name = 1;    // the entry
  int64 number = 2;   // the event
  int64 run = 3;
}

message InboxRequest {
  string method = 1;
  string url = 2;
  repeated HttpHeader headers = 3;  // by name, in lower case; the values of one name in the order they came
  bytes body = 4;
}

message HttpHeader {
  string name = 1;
  string value = 2;  // each byte of the header as the character of that number, as fetch's Headers has it
}

message InboxTick {
  string scheduled_at = 1;
}
```

**When.** The instance that holds the link finds an event that may run, after a change of the log or of the link: the next one of an entry that has none running, at most 4 of the agent at once, the ones that run again first (351 §6.2). It marks the event as running, with the next run number and the live version, before it sends the frame. A question waits for none of them: at most 4 questions run beside the events.

**What the daemon does.** Runs the entry's function on that version and hands in the result with `FinishInboxRun`. When the event is done and runs again, its input is unset, because the gateway no longer has the request; the daemon takes it from the event's record (351 §7).

#### InboxState

```proto
message InboxState {
  repeated InboxEntryState entries = 1;  // every entry, when one of them changed
  repeated InboxEventState events = 2;   // the events whose status changed without a run
}
```

**When.** After an entry changed, or an event was stored or dropped, at most once a second.

**What the daemon does.** Writes the files of `status/inbox/` from it (351 §7). What it knows from a run itself is not in the frame.

#### AgentUsage

```proto
message AgentUsage {
  paddock.core.v1.Usage today = 1;  // since midnight UTC
  paddock.core.v1.Usage month = 2;  // since the first of the month UTC
}
```

**When.** After `Welcome`, and then every 5 minutes while the agent is awake, when it changed. The gateway asks the api (`GetAgentUsage`, 529 §6.7).

**What the daemon does.** Writes it into `status/agent.json`.

#### Request

```proto
message Request {
  string request_id = 1;
  Query query = 3;
  google.protobuf.Timestamp deadline = 4;    // the daemon drops the request after it
  CheckCommit check_commit = 5;              // set with QUERY_CHECK_COMMIT
}

message CheckCommit {
  string commit = 1;
  bytes pack = 2;                            // the objects the live version's history lacks
}

enum Query {
  QUERY_UNSPECIFIED = 0;
  QUERY_WORK = 13;
  QUERY_CHECK_COMMIT = 19;
}
```

**When.** A requester on any gateway instance calls the daemon (section 5.6): the decision on sleep and update (section 6.3), the check after a wake for a message (section 5.6), a read of one agent and the agent watch, for the holds (section 4.3), or a commit of the developer that changes an inbox function.

**What the daemon does.** Says what holds the sandbox, or loads a commit's functions, and replies with the result. Only `CheckCommit` has an argument.

| Query                                                                                                                                              | Result                                                                      | Caller                                                                                      |
| -------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------- |
| `Work`                                                                                                                                             | `{hold, holds}`                                                             | The decision on sleep and update, the check after a wake for a message, the agent's holds   |
| `CheckCommit` | `LoadedEntries`: what loading each entry of the commit found | A commit of the developer, before it is accepted (351 §3.2, §12.1) |

The `Request` frame changes no setting. Only the daemon's own config apply gives a harness settings (section 5.7.8); outside callers change config with a commit or through a session's config route, which reach the daemon as `AgentLive` and `SessionChanged`.

A query's error maps to `CallError.code` `failed`.

`Work` serves the decision on sleep and update (section 6.3), and its holds are also a fact on the agent resource (261 §10.2). It reports whether something holds the sandbox, and which holds there are (262 §6.9); what runs in the sessions is in the log. While the daemon is not connected, the agent's `holds` fact is null.

#### Update

```proto
// Update is sent when the agent is quiet. The daemon ends and starts again on
// the release that it has fetched. If there is work after all it stays, and
// gets another Update later.
message Update {}
```

**The release.** `daemon_release`, in `Welcome` and in `Refused`, names the current release: the version in `gateway.daemon_release_version`, at the URL `<runtime.daemon_releases_url>/<version>/paddockd` (675 §3.3), the place where the runtime checks the installed binary at every wake (section 6.2, step 4). The gateway refuses to start with a version and no releases URL. When its version differs from the running daemon's (an older one too: the deployment picks the release), the daemon downloads it at once beside the running version, without blocking new turns, and names it in its heartbeats.

**When.** The daemon has a release to move to, and the agent is quiet and not due to sleep (section 6.3). There is no maximum wait.

**What the daemon does.** It looks for work that the gateway could not know of yet and for stored frames that are not acked (262 §6.9), and stays when there is any. Otherwise it makes the downloaded release the current one in the same step and exits with the update code (262 §6.10); an `Update` never stops a running turn. The supervisor starts the new version with `START_UPDATE` and `previous_version`. The gateway appends `agent.daemon.upgraded` at that `Hello`, after the update, as 261 requires. A main turn still open at that `Hello` is ended `interrupted (daemon_update)`, and the new process queues its continuation notice when the rule allows it (261 §5.3): a turn of origin `harness` is not continued, and the harness does not run it again. A failed download or install goes to the ops log only, and the daemon tries again after a wait (section 5.8).

### 5.6 Reliability

#### Stored versus live

| Frame                                    | Numbered | Acked | Sent again after a reconnect | May be dropped                                           |
| ---------------------------------------- | -------- | ----- | ---------------------------- | -------------------------------------------------------- |
| `Append`                                 | yes      | yes   | yes, until acked             | no                                                       |
| `Partial`, `Progress`                    | no       | no    | no                           | yes: while disconnected, and between gateway and clients |
| `LiveReport`                             | no       | no    | after each `Welcome`         | yes: while disconnected                                  |
| `HarnessReport`                          | no       | no    | after each `Welcome`         | yes: while disconnected                                  |
| `Reply`                                  | no       | no    | no                           | yes: the requester times out and gets null               |
| `Heartbeat`                              | no       | no    | no                           | yes                                                      |

A dropped live frame does no lasting harm, because each `Partial` and `Progress` is a whole snapshot (261 §9.6.5): the next one repairs a gap, and `message.created` replaces the partial message. So at most one state of each text waits to be sent: a newer one takes its place in the queue, and a gateway that is slow gets fewer states, not older ones.

**A frame that is above the maximum size (section 5.8), or holds a text that is not UTF-8,** is not sent, whichever kind it is: it would end the connection, and every connection after it. The daemon writes its type and the reason to its ops log. So that a tool's result is never lost for its size, the daemon cuts one that is too large before it writes the event: it leaves out the harness's `report` first and then the end of `output`, and says in place of what is missing how large it was: `… (9437184 bytes in all)`.

#### Numbering and acks

- Stored frames are numbered per connection, starting at 1 after `Welcome`. Numbers only serve acks; what was applied before is told by the events' ids.
- The daemon keeps every unacked stored frame in order. After each `Welcome` it sends them all again, renumbered on the new connection, before any new stored frame.
- The gateway applies a connection's stored frames in arrival order, one append per frame, and acks cumulatively.
- The resend queue is bounded (section 5.8). A daemon that overflows it exits as a crash.
- A daemon that is told to update stays while the queue holds a frame, and exits in the step that finds it empty. A planned exit waits for at most the planned-restart wait (section 5.8) and otherwise exits as a crash.
- A daemon process that dies loses its queue. A crash loses at most the reports still in flight. The new process ends the main turn (`daemon_crash`) and queues its continuation notice (section 5.4). The child threads and tasks the crash killed get no end event anyway (261 §5.4 rule 4).

**Why the events are frames and not calls.** The calls beside the stream (section 5.4) are for what has an answer of its own: a commit, the packs, the result of a run. An event has none, and it needs its place in the order of the stream. A `message.created` comes after the `Partial` frames that it replaces. The `Reply` that says what holds the agent comes after every event that the daemon stored before it, so the sleep decision (section 6.3) sees them all in the log; a reply on the stream could overtake a call beside it. And the daemon sends an event without waiting for the one before it, so a call would need the same queue, the same numbers and the same acknowledgement to keep the order when a connection breaks.

#### Idempotency

The daemon mints the ids of the events in `Append` and sends the same ids again (section 3.4).

- **`Append`.** Its events are one append. When the log has them already, the frame was applied before: the gateway acks it and appends nothing.
- **Calls.** Each has its own key (section 5.4, "The calls beside the stream").
- **Gateway writes at `Hello`.** `agent.daemon.upgraded` and the `killed` events of what the daemon before it left open happen once per daemon `instance_id`, because a repeated `Hello` with a known `instance_id` is a reconnect. A staged wake event happens once, because the append that takes it clears it.
- **System notices.** A new process mints new event ids, so ids alone cannot keep it from queuing a notice twice. The `continued` and `noticed` facts in `Welcome` do, and so does the end of `main_turn` for a turn's end: they are read after every earlier append has committed or been fenced.
- **Rollback.** A rolled-back sandbox brings back an older daemon memory, which may send frames again that were applied before the rollback. Their event ids are already in the log, so they append nothing.
- **Delivery.** `SessionChanged` and `Welcome` may deliver a message twice. The daemon keys messages by message id and ignores one it holds or has accepted.

#### What the gateway checks

The gateway is the only appender, so it guards the log's invariants for every daemon event:

- the type is one the daemon may write (the `Append` table), and matches the case of `data`; a daemon-written `message.queued` is a `system` message, and a daemon-written `agent.sandbox.rebooted` has reason `cold_boot`;
- the session exists and is not deleted;
- the main thread has at most one open turn, and nothing lands on a turn after its `session.turn.ended` (261 §9.1 rule 4). A child thread's new turn replaces its open one instead of being refused: a killed child turn gets no end (261 §5.4 rule 4), so the open one is over (section 3.7);
- `message.accepted` and `message.cancelled` name a message that is queued and neither accepted nor cancelled.

A frame that fails a check is acked as `Rejected` and appended in no part. It does not block later frames: the gateway goes on to the next one, and the cumulative ack covers both. The rejection goes to the gateway's ops log. It is not retried, because a retry would fail the same way. Rejection is for bugs, with one expected case: frames for a session that was deleted while they were in flight (reason `session_deleted`). A correct daemon meets no other, because the gateway writes into a session only what no daemon is there to write (the end of a turn whose sandbox is gone or was stopped, the `killed` events at a `Hello`), and only after fencing the old process.

#### Gateway to daemon

- `Welcome`, with the sessions before it, is the authoritative state: on every connection the daemon gets every queued message, the live version, the session list and each session's recovery state.
- After `Welcome`, the instance holding the link follows the agent's log: it follows it from the head offset read with `Welcome` (section 3.5), with a `Types` filter of the event types below, and turns each event into a frame: `session.lifecycle.created`, `message.queued`, `session.question.answered` and `session.config.updated` into `SessionChanged`, `session.lifecycle.deleted` into `SessionDeleted`, `agent.commit.accepted` and `agent.template.available` into `AgentLive`. A change that no event records, of the last good version or of the switch, gives an `AgentLive` too. A queued message is preceded by `ModelEndpoints` when the model endpoints changed; the instance also sends them on its own when the read it makes every heartbeat interval finds them changed (section 3.7). The frames therefore follow log order. The stream is ordered and reliable while it lasts; anything lost when it breaks is in the next `Welcome`.
- These frames are not acked. They are idempotent: messages by message id, answers by question id, inbox events by the numbers of the event and the run, and `AgentLive` and a session's config by value. An `AgentLive`, or a `SessionChanged` with a `config_cause`, whose event a later change supersedes may be skipped: the later event's frame carries the values after both, with the later event as cause.
- While `delivery_paused` is set, because the gateway has decided to put the agent to sleep (section 6.3), no event of the log or of the inbox is sent. The follower reads `delivery_paused` after it receives each event and before it sends the frame. Queued messages stay in the log, and inbox events in their queues. The next `Hello` clears it, and is accepted only once the sandbox has the files of its run (section 6.2).

#### Epoch fencing

- The agent's epoch is raised at `Hello` (section 5.4), when a wake is staged (section 6.2), by `ResumeDelivery` (section 6.3), for the source at the start of a fork (509 §3), and with the runtime's `agent.sandbox.rebooted`, `agent.sandbox.lost` and `agent.sandbox.failed (daemon_hung)`. The runtime's events fence the link of a daemon that is about to be killed or is already gone. A daemon-written `agent.sandbox.rebooted` raises nothing: its writer is the current daemon, and the `Hello` that preceded it already fenced the old one. `agent.sandbox.slept` raises nothing either: the frozen daemon sends nothing, and the wake's staging fences its link (section 6.3, "Slept").
- The epoch is raised in the transaction that appends the runtime's event, so no frame of the old link can land after that event, and none is refused before it. The runtime's retry of an event that was appended raises nothing.
- Every append of a stored frame compares the connection's epoch with the log's, under the log's lock. When they differ nothing is appended, and the gateway ends the stream with gRPC status `ABORTED`.
- A connection ends by itself once it is fenced, on whichever instance it is: the instance that holds it reads the epoch with every look at the log, at the log's signal and at every heartbeat interval, and ends the stream with `ABORTED` when the epoch is no longer the connection's. A signal that got lost costs a heartbeat interval at most, and nothing else, because every append of the old link is fenced anyway.
- A late frame from a hung daemon, after the runtime's `agent.sandbox.rebooted`, is therefore never appended, and the new daemon's recovery sees a log that its predecessor can no longer change.

#### Requests

- **Routing.** The link registry `gw_links` records which gateway instance holds each agent's link, with that instance's internal address, written in the `Hello` append. A requester on any instance calls that instance with `Link.Request` over internal gRPC; the holder writes the request to the stream and returns the reply. Gateway instances must be addressable by one another.
- **No link.** When the agent has no link, the answer is null without asking.
- **Deadline.** The requester sets the deadline (section 5.8). When no reply arrives by then, the answer is null, meaning unknown. A request lost in a broken stream ends the same way.
- **Concurrency.** Requests are independent. The daemon may run several at once.
- **Not acked.** Requests and replies are neither numbered nor acked, and they change nothing in the log.

#### Between gateway instances

Every gateway instance serves the `Link` service to the others, at the internal address it records in `gw_links`. It routes requests to the instance that holds an agent's link.

```proto
service Link {
  rpc Request(LinkRequest) returns (LinkReply);
}

message LinkRequest {
  string agent_id = 1;
  Request request = 2;  // request_id is minted by the holder; deadline is the requester's
}

message LinkReply {
  Reply reply = 1;      // unset: null, meaning unknown (no link, or no reply by the deadline)
}
```

The requester reads the agent's `gw_links` row. When there is no row, or the link is disconnected, the answer is null without a call. Otherwise it sends `LinkRequest`, or writes the request to its own stream when it holds the link itself. The holder mints the `request_id`, writes the `Request` frame to the stream, and returns the daemon's `Reply` in `LinkReply`. The deadline travels as the gRPC deadline of the call, which is relative, so clock skew between instances does not move it; `Request.deadline` is used only by a call that carries no gRPC deadline. When the holder no longer has the link, the call fails, or no reply arrives by the deadline, `LinkReply.reply` is unset and the answer is null.

#### Heartbeat and hang detection

A hung daemon is "disconnected or silent too long" (261 §4.3). gRPC keepalive is answered by the transport even when the daemon's main loop is stuck, so it does not prove the daemon is alive. Each side owns one fact, and nothing else is an input:

- **Which daemons must be connected, and since when: the runtime's.** `ListAwakeSandboxes` lists every agent that is `awake` with a sandbox that is ready, so its supervisor runs, with `started_at`: when the runtime last started or resumed the sandbox's processes, at the end of a wake, a reboot, a recreate, or a resume of a paused awake sandbox, a rotation's included (section 6.1). A sandbox that is being started, rebooted or paused, one that sleeps and one that is lost is not listed: no daemon is due then.
- **Whether a daemon is connected and heard: the gateway's.** **Last heard** is the time of the last frame of any kind on the link. Heartbeats come from the main loop, so a stuck loop goes silent; the instance holding the link writes it to the link's `gw_links` row with a frame, once in a heartbeat interval. **Disconnected since** is set in `gw_links` when a link closes and cleared at `Hello`. An agent with no `gw_links` row has never connected, and a link not heard since `started_at` is that of a daemon from before the sandbox last started: both are disconnected.

A sweep runs over the runtime's list, whichever instance holds each link, so a link whose holding instance died is still found: its last heard time stops advancing. It has a loop of its own, so the sweeps for sleep and for wakes, which wait for daemons and for the runtime, do not hold it up. A daemon is hung when it has been disconnected for the disconnected threshold, or connected and silent for the silent threshold (section 5.8), each counted from the latest of its link's own time, `started_at` and the time since which this gateway process looks without a gap: a daemon gets the threshold to connect after every start or resume of its sandbox, whatever its link did before, and again after every gap, because while the gateway or its database was away nobody could hear it. A sweep begins that time anew when it is the first of its process, when the one before it failed, or when that one was longer ago than the longest gap (section 5.8). A sandbox that woke and whose daemon never says `Hello` is therefore hung once the disconnected threshold has passed since the wake. For a hung daemon the gateway asks the runtime to reboot the sandbox for `daemon_hung`, which may resume a paused sandbox instead, or stop it once its reboots ran out (section 6.7). The gateway's sleep decision is not an input: a sandbox the gateway decided to sleep is not listed, whether its pause is over or not. Slow request replies are not an input either: a slow `Work` is not a hung daemon.

**A message for a silent daemon.** The provider may pause an awake sandbox on its own (section 6.1). Its daemon then goes silent, and its link closes once gRPC keepalive fails, but the runtime's `Wake` for an `awake` agent does nothing, so a message or an answer for it would wait minutes for the thresholds. So after each `Wake` it asks for because of a message, an answer, a commit or entries that were never loaded (section 6.2), the gateway asks the daemon for its `Work`. When no reply comes within the `Work` deadline (section 5.8), because the link is disconnected or the daemon does not answer, the gateway calls the runtime's `ProbeSandbox`, which runs the sandbox's keepalive at once unless an operation works on the record (section 6.1). The keepalive resumes a paused sandbox with its memory, and its daemon reconnects and takes the message; the resume sets `started_at`, so the daemon gets its thresholds from there. The runtime logs that it checks a sandbox which does not answer, and then what it found when that is gone or paused; with nothing more in the log, the sandbox runs and its daemon is still silent. A probe changes no threshold: a daemon still silent is rebooted past them.

### 5.7 Flows

#### 5.7.1 First message on a sleeping agent

1. The gateway appends `message.queued`. The sandbox is sleeping.
2. The gateway asks the runtime to wake it, with trigger `message` and the `message.queued` as cause.
3. The sandbox resumes. The daemon process resumes with it, is told so (section 6.2, step 5), dials the gateway anew, and sends `Hello` with its own `instance_id`, which makes this a reconnect.
4. In the `Hello` append, the gateway appends `agent.sandbox.woke {trigger: message}`. If the wake found an older snapshot, it appends `agent.sandbox.rolled_back` instead.
5. `Welcome` carries the session with its queued messages. After a rollback, the `sandbox_change` of the sessions names the rolled-back event, not noticed (section 3.7).
6. The daemon opens the harness on the conversation of `harness_session_id`, or without one when it is unset, which starts a new conversation. A new conversation is reported as `session.thread.started (main)`. The harness opens with the session's system prompt and its config, and the daemon sends `session.config.applied`.
7. After a rollback, the daemon queues the session's `system` notice (`rolled_back`), caused by that event; the other sessions get theirs in front of their own next turns. It calls `StartTurn` with the queued messages, a notice first. As the harness takes them, the daemon sends `session.turn.started` with the first `message.accepted` in one `Append`, and then the `message.accepted` of each other message.
8. The turn streams `Partial` frames and appends `message.created` events, then `session.turn.ended`.

#### 5.7.2 A message during a running turn

1. The gateway appends `message.queued`. The instance holding the link reads it and sends `SessionChanged` with the message.
2. The main thread has an open turn, so the daemon calls `Deliver`.
3. Depending on what the harness answers:
   - It takes the message: the daemon sends `message.accepted` with thread `main` and the running turn's id; the gateway removes the message from the queued set.
   - `*RefusedError`: nothing is sent. The message stays queued in the log, and the daemon passes it to the next `StartTurn`.
4. A harness without `DeliverIntoRunningTurn` refuses every such message.

#### 5.7.3 Stop

1. A `user.stop` is queued like any message: the gateway appends `message.queued` and sends `SessionChanged`. Messages queued before it were delivered before it, because delivery follows log order. A sleeping agent is woken for it like for any queued message.
2. A stop that names no target: the daemon sends one `Append`: `message.accepted` for the stop (thread `main`, the running turn's id, or null when no turn runs), then `message.cancelled (stopped)`, caused by the stop's accepted event, for each message queued before it that it cancels: all of them when it says so (`cancelQueued`, 261 §3.5), and in any case the notice that would continue the turn. It then calls `StopTurn()`. While the harness has not answered every message of a turn that starts, the daemon calls `StopTurn()` at once and sends these entries after the last answer, in an `Append` of their own (262 §6.5).
3. The adapter reports the turn's end as stopped. The daemon sends `session.turn.ended (stopped)` with the stop's actor and the stop's accepted event as cause. The end of a foreground child thread that stops with it is sent the same way.
4. If the harness does not end the turn within the stop grace (section 5.8), the adapter ends the harness process and reports the end as stopped with no summary, and the daemon sends `session.turn.ended (stopped)` with summary null. Claude Code's adapter reports the end of the child thread before that; with the other harnesses it gets no end event.
5. Background child threads and tasks keep running. Messages queued after the stop are not cancelled.
6. A stop counts also when the daemon goes away before the turn has ended, or was away when the stop came: whoever writes the turn's end writes `stopped`, and the turn is not continued (section 5.4, "A turn that was cut off").

A stop that names a child thread or a task (261 §3.5) takes the same path through `message.queued`, `SessionChanged` and `Welcome`, and the daemon executes it as soon as it arrives (262 §6.5):

1. The daemon sends one `Append` with the stop's `message.accepted` on the target's thread: the thread's open turn, or a null turn for a task or a thread with no open turn. A target that is not running (262 §6.5), as far as the daemon knows, gets its accepted event with a null turn and nothing else; after a recreate that is every target. No message is cancelled unless the stop says so (261 §3.5), and the main thread's turn goes on.
2. For a running target, the daemon calls `StopThread` or `StopTask` off its loop. An error goes to the daemon's ops log only, and the target keeps running.
3. The adapter reports the end of the target, or of its turn, as stopped. The daemon sends each with the stop's actor and the stop's accepted event as cause.

#### 5.7.4 A planned restart

1. `paddockd restart` reaches the daemon through the supervisor.
2. The daemon stops starting turns and taking messages. For each open main turn it sends one `Append`: `session.turn.ended (interrupted, daemon_restart)` and, when "at most once per cause" allows it, the continuation notice: `message.queued` of a `system` message (reason `interrupted`) caused by the end. It then forwards nothing more from that session.
3. The gateway appends the end and the notice together.
4. Once every frame is acked, the daemon closes its adapters and exits with the planned-restart code. If the acks do not arrive within 30 s, for example because the link is down, it exits as a crash and the flow continues as 5.7.5.
5. The supervisor starts the daemon with `START_RESTART`. `Welcome` carries the notices as queued messages, and each session's `main_turn` ended `interrupted` and `continued`.
6. The daemon resumes each conversation and calls `StartTurn` with the notice first and any user messages queued since. The turn starts with origin `system` when it carries only the notice, otherwise `user`; `continues` is set to the interrupted turn in both cases.

#### 5.7.5 A crash

1. The daemon process exits unexpectedly. Its link breaks; the gateway records "disconnected since" and ends nothing (261 §5.4 rule 8).
2. The supervisor restarts it with `START_CRASH` and a new `instance_id`.
3. `Welcome` carries each session's `main_turn`, open where the crash cut it off. For each such session, the daemon sends `session.turn.ended (interrupted, daemon_crash)`, actor `system`, summary null, and in the same `Append` the continuation notice, when "at most once per cause" allows it, judged from `continues_reason`. It then continues as in 5.7.4 step 6.
4. The child threads and tasks that the crash took down are killed: with the interrupted end of their session's main turn, or, beside an idle main thread, by the events that the gateway writes at the `Hello` (section 5.4).

If the new process crashes again before this is appended, the next `Welcome` still shows the turn open, and the next process ends it. If the supervisor cannot bring the daemon back, the link stays down past the disconnected threshold, and the agent goes through 5.7.6.

#### 5.7.6 A reboot of a hung daemon

1. The daemon of a sandbox the runtime holds awake is silent past the silent threshold, or disconnected past the disconnected threshold, counted from no earlier than the sandbox's `started_at` (section 5.6).
2. The gateway asks the runtime to reboot the sandbox for `daemon_hung`.
3. The gateway appends the runtime's `agent.sandbox.rebooted (daemon_hung)` and raises the epoch with it, fencing the hung daemon's link. The runtime then restarts the sandbox's processes and keeps its disk (section 6.7).
4. The new supervisor starts the daemon with `START_REBOOT`. `Welcome.reboot` names the rebooted event. Each session carries its `main_turn` and `harness_session_id`.
5. For each session with an open main turn, the daemon ends the turn that was cut off (section 5.4): `interrupted (daemon_hung)` caused by the rebooted event, together with the continuation notice when the rule allows it.
6. The turn is continued as in 5.7.4 step 6: the continuation reopens the conversation with the session's `harness_session_id`.
7. Child threads and tasks get no end event.

A cold boot follows the same steps with reason `cold_boot`, after the daemon has recorded `agent.sandbox.rebooted (cold_boot)` itself, because `Welcome.reboot` is unset (section 6.7).

When the daemon is still hung after the reboot limit (section 5.8), or its reboot needs an external change, the runtime stops the sandbox (section 6.7):

1. The runtime pauses the sandbox and calls `AppendSandboxEvent` with `agent.sandbox.failed (daemon_hung)`.
2. The gateway raises the epoch and appends, in one append, the failed event and, for each session with an open main turn, `session.turn.ended (interrupted, daemon_hung)`, actor `system`, cause the failed event; or `session.turn.ended (stopped)` when the turn has a stop, with the stop's actor and the stop as cause: its `message.accepted`, or its `message.queued` while no daemon has accepted it. The append sets `delivery_paused` and drops a staged wake (section 3.7).
3. The agent is `sleeping` and its record held: the gateway's sweep does not wake it, and the next wake asked for runs. When a later wake succeeds, the daemon finds each interrupted turn ended and not continued in `Welcome`, and continues it at most once (section 5.4, "System notices").

#### 5.7.7 The sleep decision

The steps are in section 6.3.

#### 5.7.8 Config apply

1. A commit becomes live (351 §3.1), and the gateway sends `AgentLive`, caused by its `agent.commit.accepted`. A change of a session's own config arrives as `SessionChanged`, caused by `session.config.updated`. Outside callers change config only in these two ways.
2. For each session with an open harness, the daemon merges the live version's config with the session's own into the desired `Config`, and gives it to the harness as one value. The adapter changes what differs, and says what the harness had there and what it refused (261 §7.3; 262 §6.8).
3. The daemon sends `session.config.applied {commit, config, had, refused}` with that cause: the desired config, what the harness had where it was not so, and what it refused.
4. The gateway keeps the config, but for what was refused, as `last_applied` (section 3.7).
5. A session without an open harness gets the config with the harness that its next turn opens.
6. A session that a new version changes something for goes through steps 2 to 4, and starts its next turn, when the trial of that version is over. The daemon runs the trial beside the sessions, and reports what it showed with `ReportVersion` (351 §9). When the version did not start, the session goes on with the last good one. A rollback is a commit like any other and starts again at step 1.

#### 5.7.9 A read of a session

1. A client reads a session resource or its view (a snapshot, a page of turns, a turn, a thread or a task) (264 §4.2).
2. The gateway builds `config`, the summary and the view from the log and the projection, with the daemon's last report beside them (section 4.3). The daemon is asked nothing, and nothing is woken.
3. What is open shows by the state of the sandbox and of the daemon:
   - Asleep: the open child-thread turns, the child threads with no turn yet and the tasks are `unknown (sandbox_asleep)` (rule 5 of 261 §10.5.5). A child thread whose turn waits on a pending question stays `running` and is counted in the summary's `background`.
   - Lost: `killed (sandbox_lost)`, by the `agent.sandbox.lost` event (rule 2).
   - Awake: `running`, or `unknown (daemon_unreachable)` while nobody hears the daemon, with null in the groups of `background` that have something open.

#### 5.7.10 A question

1. The harness asks, and the daemon sends `session.question.asked` in an `Append`, on the asking thread and its open turn. The gateway schedules a River job for the time it was asked plus the session's merged `askUserTimeout` (261 §7.2).
2. The session's `pendingQuestions` now lists it. While every open turn of the session waits on a pending question and no task runs, the sandbox may sleep (section 6.3).
3. A person answers or dismisses it through the answer API (264 §6). In one append, the gateway checks that the question is open and has no answer, and refuses the answer otherwise (409: answered already, or its turn ended); then it appends `session.question.answered` with `by` `user` or `dismissed`. Appends of one agent are serialized (section 3.3), so of two answers at once exactly one wins.
4. When the River job runs and the question is still open with no answer, the gateway appends `session.question.answered` with `by` `timeout`, actor `system`, cause the asked event, and the empty answer for every question.
5. After either append, the gateway asks the runtime to wake a sleeping sandbox, with trigger `message` and the answered event as cause, and sends `SessionChanged` with the answer once the daemon is connected.
6. The daemon passes the answers to `AnswerQuestion`. The turn goes on, and what the harness does next is reported as usual.
7. When the turn ends, its questions are closed, answered or not. A child thread's turn the system kills gets no end event; section 3.7 says which events end it, and its questions with it. When the turn ended before an answer, a later answer is refused, and the River job writes nothing. A rollback ends a main-thread turn waiting on a question as section 6.4 describes.

#### 5.7.11 Compact

1. A `user.compact` is queued like any message: the gateway appends `message.queued` and sends `SessionChanged`.
2. The daemon holds it. While a main-thread turn runs, it is not delivered into it, and the messages that arrive while that turn runs, before or after it, still go into that turn (262 §6.4).
3. Once the main thread is idle, the daemon calls `Compact` with it. When the harness has taken it, the daemon sends one `Append` with `session.turn.started` (origin `user`) and the compact's `message.accepted`.
4. The harness compacts. The daemon sends `session.context.compacted (manual)` on that turn, then `session.turn.ended`: `completed`, or `failed` with the error type when the harness refused or failed to compact. The next turn then takes the messages still held behind the compact.
5. A stop ends a running compact turn `stopped`, and one that cancels the queued messages cancels a compact still held (section 5.7.3).

#### 5.7.12 A commit and an inbox event

The steps are in 351 §3.1 and §6.1.

### 5.8 Parameters

Parameter values. Those marked "261" are fixed by the core model; the others are implementation settings. Those marked "default" are the defaults of a gateway option that a deployment may change.

| Parameter                                                                                       | Value                                                                                                     |
| ----------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------- |
| Idle sleep                                                                                      | the agent's own, else its provider instance's: 5 min to 24 h, or never; by default its kind's, 10 min or never (261, 395 §3.7) |
| Planned-restart wait for acks                                                                   | 30 s, then exit as a crash                                                                                |
| Backoff of the daemon before it dials the gateway again                                         | from 100 ms up to 30 s, from the start again after a `Welcome` or a resume, which ends it (section 6.2)   |
| Wait of the daemon before it tries again to install a release                                   | from 1 s up to 1 min; none for another release                                                            |
| Heartbeat interval                                                                              | 15 s                                                                                                      |
| Silent threshold for "hung"                                                                     | silent for more than 2 min (default)                                                                      |
| Disconnected threshold for "hung"                                                               | disconnected for more than 5 min (default)                                                                |
| Longest gap between two hang sweeps that gives no daemon its threshold again                    | 1 min                                                                                                     |
| Default request deadline, and a refresh of the model endpoints                                  | 5 s                                                                                                       |
| Question of the daemon to a harness in which something runs beside the main thread              | every 10 s (261)                                                                                          |
| A daemon is away, and what is open `unknown (daemon_unreachable)`                               | its link closed for more than 5 s, or silent for more than 45 s (261)                                     |
| Look of a session watch at what no event says                                                   | at least every 30 s (section 4.3)                                                                         |
| Agent watch check: the `Agent` read again, with `Work` for the holds while the sandbox is awake | at least every 30 s (section 4.3)                                                                         |
| Question timeout, when neither the agent nor the session sets `askUserTimeout`                  | 24 h (261)                                                                                                |
| `Work` deadline (the decision on sleep and update, the check after a message)                   | 5 s                                                                                                       |
| Sleep of a sandbox that woke for an inbox event and did nothing else                            | due 30 s after its last event (351 §6.5)                                                                  |
| A developer's commit whose functions are loaded in the sandbox, its wake included               | 90 s, then `503 unavailable(sandbox)` (351 §12.1)                                                         |
| Search for a newer version of the agent's template                                              | when the daemon connects, then about every 10 min while it is connected (351 §10)                         |
| `AgentUsage`                                                                                    | when the daemon connects, then every 5 min while the agent is awake, when it changed                      |
| `Partial` throttle                                                                              | at most every 50 ms, or once 4 KiB of new text accumulates                                                |
| `Progress` snapshot                                                                             | the last 32 KiB of output                                                                                 |
| Page budget of the session view: the turns of one page or snapshot (264 §4.2)                   | 1 MiB, at least one turn                                                                                  |
| Hold period after the latest file operation or PTY input or output                              | 6 min                                                                                                     |
| Update settle: no activity of the agent before an `Update`                                      | 30 s                                                                                                      |
| Resend queue bound                                                                              | 100 000 stored frames                                                                                     |
| Maximum frame size                                                                              | 8 MiB, in both directions (section 5.6)                                                                   |
| Lease of the operation on a sandbox (section 6.1)                                               | 2 min, renewed every 30 s                                                                                 |
| Longest step on a sandbox; a fork's copy                                                        | 5 min; 2 h                                                                                                |
| What the gateway has not taken from the runtime                                                 | told again every 5 s                                                                                      |
| Keepalive of an awake sandbox                                                                   | every 10 min, and 5 min before the provider's run ends                                                    |
| No sleep after a sandbox operation has found the sandbox ready (section 6.6)                    | 15 s                                                                                                      |
| Wake backoff, also of the keepalive, the credentials' renewal and every other step              | from 60 s up to 10 min                                                                                    |
| Pause retry after a failed wake                                                                 | 30 s                                                                                                      |
| Reboot backoff, after a failed reboot                                                           | the wake backoff                                                                                          |
| Delete backoff for retryable failures (section 6.9)                                            | the wake backoff; an alert after 3 failures in a row                                                      |
| Reboot limit: a hang after it stops the sandbox instead (alert)                                 | 3 reboots of one agent within an hour                                                                     |
| Rotation margin before a provider's run ends                                                    | 5 min                                                                                                     |
| Stop grace before the adapter kills the harness                                                 | 30 s (262 §3.3)                                                                                           |
| A harness in whose session nothing goes on is closed                                            | after 30 min (262 §6.4)                                                                                   |

---

## 6. The runtime lifecycle

### 6.1 The sandbox record

The runtime keeps one record per agent, a document in `runtime_sandboxes`. Everything it does with a sandbox follows from this record, which says:

- **What is wanted of the sandbox:** a wake, with its trigger and cause; a pause; a look at it, because its daemon hangs; a start of its processes from the disk; a recreate, with the event that will tell it; the fork that makes the agent (509); its delete.
- **What is known of it:** the provider instance it is on, with its kind, and its sandbox id (395 §3.4); whether the agent is awake, whether the provider may be running the sandbox, and whether the sandbox is **ready**: its supervisor runs, with the environment, the keys and the credentials of this start; whether it may still have the files of the run before (section 6.2); whether it is lost, or missing, with the checks so far (section 6.5); the host set it woke with (section 6.2); its wake number and the times of its pauses (section 6.4); how often it was resumed (`resumes`, below); its `daemon_hung` reboots of the last hour (section 6.7); `started_at`, when its processes were last started or resumed, which hang detection counts from (section 5.6); when its credentials are issued again (section 6.2); the idle sleep the gateway was given last (395 §3.7); and since when it runs, for usage.
- **What the gateway has to be told** and has not taken yet, in order: events, that a failed pause lets it deliver again (section 6.3), that a fork has ended (509). Beside it stands the state that the gateway was told last.
- **Who works on it:** the lease of the operation in progress, when the next step is due, how often the last one failed, and why.

A client sees the state that the gateway was told last. So it never reads one that the log does not know:

| State      | Meaning                                                                                                                                                                                               |
| ---------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `sleeping` | Paused, or never started. A wake may be in progress, or the sandbox that a failed wake left running is being paused                                                                                   |
| `awake`    | The wake is over and its event staged (section 6.2). The sandbox runs, or a pause, a reboot, a rotation or a resume is in progress or waits to be tried again                                           |
| `lost`     | The sandbox is proven gone. Every wake is refused until a recreate (section 6.5)                                                                                                                      |

A deleted agent has none.

**One step after the other.** A request writes into the record what is wanted, in a transaction that calls nobody, and is answered then; only a recreate and a fork wait for more (sections 6.5 and 6.8). The record alone names the step that comes next, the first of these that applies:

| Step                      | It applies when                                                                                                                       | Section       |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------- | ------------- |
| Delete                    | The agent is deleted                                                                                                                  | 6.9           |
| Recreate                  | A lost sandbox is to be replaced                                                                                                      | 6.5           |
| Copy, or end the fork     | The agent is being made as a copy of another                                                                                          | 509           |
| Look for the sandbox      | The provider did not find it                                                                                                          | 6.5           |
| Pause                     | It is to sleep, its daemon hung too often, a wake that failed may have left it running, or a copy was made of it                      | 6.2, 6.3, 6.7 |
| Examine                   | Its daemon hangs                                                                                                                      | 6.7           |
| Upkeep                    | The agent is awake and its sandbox ready                                                                                              | below         |
| Start                     | The agent is awake and its sandbox not ready, or a wake is wanted                                                                     | 6.2           |

A step calls the provider, the gateway and the api, and then writes what it found out:

- **The log.** What the log has to say of a fact is written with the fact, in one transaction, with the event's id and time, and told afterwards. The gateway takes an event with the same id once (section 3.4), and stages no wake again that a daemon has taken. So each fact is in the log exactly once, however often it is told. A wake and a reboot wait until the gateway has taken what it has to be told, because a new daemon must find in the log what was before it. Nothing else waits: while the gateway does not answer, it is asked again every 5 seconds, sandboxes are kept alive, their credentials are renewed, and pauses are made.
- **The lease.** One operation at a time works on a record, step after step, under a lease: an operation id and a deadline of 2 minutes, renewed every 30 s. Every write checks that the lease is still its own, and a process that cannot renew it ends the step at the deadline, so two instances never drive one sandbox. When a process ends in the middle of a step, another one takes the record at the deadline and does the step again from its beginning. Each call of a step may therefore be made twice, and does nothing new the second time.
- **A failure.** A step that fails is done again from its beginning with the wake backoff (section 5.8). One that a provider refuses (395 §4.6) waits until something changes: the record keeps the reason, and the ops logs carry it with an alert. A step ends after 5 minutes, a fork's copy after 2 hours, so a provider that never answers holds up no other agent, and its own agent no longer than that.

**A record that cannot be read** holds up its own agent alone. What goes over many records goes on without it: the look for the steps that are due, the gateway's sweeps and the runtime's start. The ops logs name its agent, with an alert, at each look.

**Held.** A record is held when paddock stopped trying to run its sandbox: the deployment refused a start or a wake (`refused`, section 6.2), or the runtime stopped a hung daemon's sandbox (`daemon_hung`, section 6.7). Each is recorded as `agent.sandbox.failed` with that reason (261 §5.2). A held record does not run its sandbox: it is `sleeping`, or lost when a recreate was refused. The gateway sweep's wake, which is marked a retry, leaves it as it is (section 6.3), and only a wake asked for again, by a message, an answer, an inbox event, a commit, a file operation, an exec or a PTY, runs, and clears the hold.

**The upkeep.** The runtime keeps the sandbox alive while the agent is awake, with the provider's `KeepAlive` every 10 minutes (395 §4.2), which does what the provider needs (395 §7). There is no maximum awake time: work keeps the agent awake as long as it runs (261 §5.4 rule 9), and a hung daemon is handled by the reboot (section 6.7).

**The run's end.** A provider may end each run of a sandbox at a time of its own, however often it is kept alive, and then pause it: E2B does, at a limit of its plan, and keeps the sandbox's memory (395 §7.1). Every keepalive reads the run's end the provider answers (`RunEnd`, 395 §4.2), and when there is one, the next keepalive comes no later than 5 minutes before it. Within 5 minutes of the end, the runtime rotates the run: it pauses the sandbox and starts it again as a wake does (section 6.2, steps 3 to 5), with the same wake number, which starts a new run. The processes carry on, the daemon dials the gateway anew as after a wake (section 6.2, step 5), and no event is written: a rotation is not a wake. On every provider, an awake sandbox the runtime finds paused is started in the same way: because a rotation came too late, its keepalive or its loss check found it paused, a sandbox operation or a daemon that did not answer after a message ran its keepalive early (sections 6.6 and 5.6), or a reboot was asked for it (section 6.7). When the sandbox then holds an older wake number, it is a rollback (section 6.4). Each such start, like a wake, a reboot and a recreate, sets `started_at` once it has finished (section 5.6).

A rotation is not held off by work: the provider pauses the sandbox at the run's end anyway. While the sandbox is paused, the runtime's exec, PTY and file-watch streams to it end, file operations fail, and connections the sandbox keeps open to the outside may drop; the daemon and the harness carry on once it is resumed.

**The resume count.** Before it asks the provider to resume an existing sandbox that does not run, the runtime raises the record's `resumes` and commits it. The count is never lowered, and only its rises matter, not their size. The gateway gives it to the daemon in every `Welcome` (section 5.5).

**An awake agent whose sandbox is not ready.** A start that fails does not tell whether the provider runs the sandbox: the VM may have resumed before the installed release check failed. The agent stays `awake`, without a wake or failure event. Until the sandbox is ready, sandbox access waits (section 6.6), and no upkeep runs beside the start. A `Hello` of its daemon is not accepted until a try has succeeded (section 6.2). A completed sleep ends it: the pause leaves the agent `sleeping`, and the next wake writes everything anew.

- A missing sandbox follows the loss check (section 6.5). Temporary and uncertain failures are retried with the wake backoff, with an alert for repeated failures.
- When the provider refuses the start, neither a timer, a probe, the gateway's sweep nor a runtime restart retries it. After repair, a new request of the kinds that wake a sandbox (section 6.2) does. A new message, answer, inbox event or commit asks for one attempt after any remaining backoff. An operation that waits for access during the backoff gets `wake_failed` instead; one after it asks for one attempt. The retry uses the same sandbox, wake number and resume count, and checks the installed version again, even when the provider already runs the sandbox.

**Sandbox runs.** The runtime measures how long each sandbox runs, for usage (529 §3.2). A run starts when a wake makes the agent `awake`, and ends when it is so no more: its pause has finished, its sandbox is lost, or it is deleted; a rotation or a resume within `awake` does not end it. The two sandboxes of a fork count as well while its files are copied (509 §3). While a run goes on, the runtime ends it with each keepalive, about every 10 minutes, and starts the next at the same moment. Each ended run, with the record's instance, its scope and the sandbox's vCPUs and memory, goes to the api (`RecordSandboxRun`); one the api does not take is kept by the runtime in `runtime_usage_runs` and sent again, and the api counts a run sent twice once, by its agent and start (529 §4).

### 6.2 Wake

**Triggers.** The gateway asks for a wake (`Wake`, trigger `message`) when it appends a queued message for a sleeping agent, with the `message.queued` as cause, or a question's answer, with the `session.question.answered` as cause (section 5.7.10). It asks with trigger `inbox` when an inbox event waits, with the `agent.inbox.received` of the oldest one as cause, and, without a cause, for an agent whose entries were never loaded (351 §12.3). It asks with trigger `commit`, without a cause, when a commit of the developer changes an inbox function, which is loaded before the commit is accepted (351 §12.1). A file operation, an exec, or opening, attaching to or closing a PTY on a sleeping agent wakes it from inside the runtime (trigger `file`, `exec` or `pty`, no cause; section 6.6). A file watch wakes nothing. A wake is refused while the sandbox is lost. No route wakes a sandbox or puts it to sleep (395 §3.9): only these triggers wake it, and only the quiet decision puts it to sleep (section 6.3).

**The host set.** The daemon dials the gateway and forwards harness requests to the model endpoint, each with paddock's credential for its host (395 §5). The two addresses are the deployment's configuration (`gateway.public_addr`, `models.public_url`, 675 §3.3), which a deployment may change and restart with while sandboxes are awake. An awake sandbox keeps one host set, the one it woke with, which the runtime keeps on the agent's record: the daemon's environment and both credentials issued while it is awake name these hosts, and the gateway gives the daemon the record's model endpoint (`GetSandboxWelcome`) for every harness, including ones started later. A sandbox moves to another host set only when it wakes. The daemon reads its environment only when it starts and keeps running through a pause, so a wake that changes the host set restarts it: the record notes that the restart is owed until the wake ends, and every retry of the wake restarts a daemon that the supervisor already ran. The restart is a planned exit that the wake does not wait for: a daemon that still has turns open or frames unacknowledged when it loses the old gateway exits as a crash once the wait for acks runs out (section 5.7.4).

**Steps.** The wake is written into the record with its trigger and cause; when more ask while it waits, the first cause stays. Then the runtime:

1. Asks the api whether the sandbox may run ("A refused wake" below), unless the provider may be running it already.
2. Creates a sandbox for an agent that has none. It first deletes, on the record's instance, every sandbox that carries the agent's metadata, so none stays that an interrupted create left behind. Then it takes the instance that the agent names now (`GetAgentSandboxSpec`, 395 §3.4) and creates the sandbox from that instance's base image.
3. Writes down that the provider may be running the sandbox from now on, with the files of the run before, and raises the resume count of one that existed before (section 6.1). The record takes the configured host set; when it differs from the record's, the record notes that the daemon's restart is owed. Then it resumes the sandbox on the provider (`Resume`, 395 §4.2). While the provider does that, it does what needs no running sandbox: it issues paddock's credentials anew (265 §5), the gateway credential, which lives an hour, and the model credential, which lives 24 hours (265 §5.4); it reads the agent's secrets (265 §4.2) with `GetSandboxSecrets`; and it gives the gateway the idle sleep of the record's instance (`SetInstanceIdleSleep`, 395 §3.7).
4. Does two things at the same time. It has the installed `paddockd` checked (`Check`): a provider that installs `paddockd` from releases verifies the installed version, or repairs it (395 §7, 265 §7.3); a failed check is a failed wake. The gateway names its self-update target (section 5.5) under the same `runtime.daemon_releases_url`, so the operator must keep every version still in use there. And it brings what the daemon reads: it gives the credentials and the secrets to the provider as one set, which injects what it can (`Inject`, 395 §4.5), and uploads a script that writes the rest into the sandbox's files, with the daemon's environment, the variables the provider adds among it, and the runtime's public keys (395 §4.3).
5. Once both have ended well, runs one command as root through the provider's root channel. It runs the uploaded script, and when that has ended well, it makes sure the supervisor runs: `paddockd supervise --wake=<n>` (262 §6.1) starts a supervisor only when none runs, and also reads and writes the sandbox's wake number: it writes `n` and prints a line `wake=<found>`, 0 when the sandbox had none (section 6.4). When a supervisor already runs, as after a pause that kept the memory, the command tells the daemon that the sandbox was resumed (262 §6.1): the daemon closes its connection to the gateway and dials a new one at once. By itself it would find the old one dead only at its next heartbeat or later, and what woke the sandbox would wait until then. When the daemon's restart is owed, the command is `paddockd restart --wake=<n>` instead, with which a supervisor that already runs starts the daemon again, with the environment just written (262 §6.1). Any non-zero exit is a failed wake, 127 (no `paddockd` binary) included. The runtime checks the output for a rollback (section 6.4).
6. With that the wake is over: the runtime writes down that the agent is awake and its sandbox ready, with the files of this run, the new wake number, and the wake event; the restart is no longer owed.
7. Stages the wake event with the gateway (`StageWake`): `agent.sandbox.woke {trigger}` with its cause, or `agent.sandbox.rolled_back {snapshotAt}`. The gateway appends it in the `Hello` append of the daemon that connects next (section 5.4), so the event means "the wake finished and the daemon connected". After staging it, the gateway raises the epoch and tells the instance holding the link, which closes it: the resumed daemon may have kept its stream through the pause, or said `Hello` already once step 6 was over, and either way it says `Hello` again after the staging.

**No `Hello` before the files.** The processes of a sandbox that kept its memory go on as soon as the provider has resumed it, before step 5. A daemon that finds its connection dead then says `Hello`, and the work that it got with `Welcome` would run with the files and the secrets of the run before. So from step 3 until step 6 is over, the runtime answers `GetSandboxWelcome` with `UNAVAILABLE`, and the gateway does not accept the `Hello` (section 5.4). Nobody waits for the files meanwhile: the daemon dials again after its backoff, and at once in step 5. When a start fails in between, this lasts until a later one has succeeded. It holds for every start, an awake agent's too (section 6.1).

**Credentials while awake.** On every provider the runtime issues both credentials again at half the shorter lifetime, every 30 minutes, on the hosts of the host set the sandbox woke with, and delivers them with the agent's secrets as steps 4 and 5 do, without the check and the supervisor, and without the daemon's environment. Each request made after that carries a credential that has not expired (395 §5.5). The renewal is due until it has succeeded, whatever cuts it. A change of the secrets makes it due at once: the api calls `SetSandboxSecrets` once the change is committed, and the runtime reads them with `GetSandboxSecrets`. When a step is running, the renewal follows it.

**The runtime's keys.** Only the runtime signs with its keys (`keys.runtime`, 265 §5.3): its newest Ed25519 seed signs, and the public keys of its previous seeds verify. They are separate from the api's keys, which sign client tokens, and no service that checks the runtime's credentials holds the api's keys. The runtime logs its public keys when it starts. To rotate, the operator puts a new seed first and replaces the previous seed with its public key, which the runtime logs when it starts, and removes that public key once no credential it signed can still be accepted, after 24 hours (265 §5.3). The gateway and the model endpoint sign nothing: they verify with `keys.runtime_public`, the public keys of the same list, or with the public keys derived from `keys.runtime`; on a cluster their files hold only `keys.runtime_public`, so only the runtime holds its seeds (675 §2.2, §3.2). They and `paddockd sandbox` refuse a credential without an expiry.

**Hosts.** On E2B each credential is an egress rule on its host, which constrains the gateway's address and the model endpoint (395 §7.1).

**The session of a model request.** The model endpoint knows a request's agent from its model credential, and the daemon tells it the session: every model request of a session's harness carries the header `Paddock-Session` with the session's id. The daemon puts the id in the session's `ModelEndpoint.Session`, and the adapter has the harness send the header on every model request (262 §4); the model forwarder passes it on unchanged (395 §6). The endpoint records the call's usage under that session (529 §3.1).

**A wake while pausing.** `Wake` for a sandbox that is to be paused is written down; when the pause is over and the gateway has taken `agent.sandbox.slept`, the runtime starts the wake at once. `Wake` for an agent that is awake does nothing except for a new request to retry a start that the provider refused (section 6.1); the gateway then checks that the daemon answers (section 5.6).

**While the runtime stops.** Once the runtime of a stopping `paddock server` begins to put its sandboxes to sleep (section 1.3), it waits for the operations that run, and then pauses every sandbox that the provider may still run, one whose daemon hangs or whose start waits to be tried again among them. Only steps begin that end something, although the public routes still answer: a pause, what the gateway has to be told, a delete, and the end of a fork that failed or that the gateway has not confirmed.

- A wake that a message, an answer, an inbox event or a commit asks for, also one that waits behind a pause, is only written down with its trigger and cause, and the first tick of the next start runs it.
- A file operation, an exec or a PTY that begins then, or that waits for a sandbox, fails at once, and so do a fork and a recreate.
- A daemon that hangs is not rebooted, and one that does not answer is not checked (section 6.7). Changed secrets reach a sandbox at its next wake.
- What the end of the process cuts, the next start finishes.

The ops log names each sandbox that was not put to sleep, with its state. A hosted runtime that shuts down puts none to sleep, but a wake asked of it after its operations were cut is written down in the same way, for the tick of another instance.

**A refused wake.** Before a wake creates or resumes anything, the runtime asks the api `AllowUse` with `sandboxes.run` and the instance's id and the sandbox's size (371 §3.4). On a no, it starts nothing, the record is held with the reason (section 6.1), `agent.sandbox.failed (refused)` is appended with the reason, and no retry is scheduled: only a wake asked for again asks again, at once. A file operation, an exec or a PTY waiting on that wake fails with the reason; the gateway sweep's retry of a wake (section 6.3) leaves the record as it is. A recreate asks the same before it creates the new sandbox: on a no it creates nothing, the sandbox stays lost, `agent.sandbox.failed (refused)` is appended and the recreate fails with the reason; on a yes, the start that follows does not ask again. An error or no answer from the api allows, and is logged. That starts no sandbox past an api that is down: every start also needs the agent's secrets from the api, and a new sandbox its instance, and fails without them. A question that the end of the process cuts is asked again. An agent that is `awake` is never asked about.

**A failed wake.** No event is written (261 §5.2); the failure goes only to the ops logs, and the agent stays `sleeping`. A wake that created or resumed the sandbox may leave it running when it fails: `Resume` itself can fail after the provider resumed the sandbox (395 §4.2), and every later step can fail, as the release check does when it cannot verify or repair the version. So the runtime pauses that sandbox with `Pause` before anything else, and the failed wake's backoff starts from the pause. A failed pause is retried every 30 s (section 5.8), with an alert in the ops logs.

How a failed wake is retried depends on its error (395 §4.6):

- A provider that refuses needs a change to a credential, an account, the configuration or a release. The wake **failed for good**. The record keeps the reason, and the ops logs carry the error with an alert. Neither the runtime nor the gateway's sweep retries it. A new message, answer, inbox event or commit asks for one more wake, after any pause still owed and the failed wake's backoff. A file operation, an exec or a PTY within that backoff fails at once without scheduling another wake; one after it asks for a wake again.
- Every other error is retried with the wake backoff (section 5.8) until the wake succeeds. The ops logs carry an alert for an agent whose wakes keep failing.

Queued messages stay queued until a wake succeeds.

**Waiting on a wake.** A file operation, an exec or a PTY that needs the sandbox asks for a wake and waits until the sandbox is ready. It holds neither a lock nor a connection to the database meanwhile, so however many wait for one agent, they hold up no other. Once the wake has failed and no operation runs any more, all of them stop waiting and fail with `503 unavailable(wake_failed)`: `details.retryAt` is the end of its backoff (264 §2.7). A request during the backoff gets the same answer at once; one after it has the wake tried again. The message is the reason of the refusal when the wake failed for good, one sentence written for the caller (395 §4.6); any other failure reads "the sandbox did not wake", since its error may name internal hosts, addresses or calls. A wait that the file-operation timeout ends while a wake still runs, including the pause a failed wake owes and a failed pause retried after it, fails with `503 unavailable(provider_unreachable)`.

### 6.3 Sleep: the quiet decision

The gateway decides "quiet". Work is a queued message, an inbox event that waits or runs, an open entry of the inbox that was never loaded, an open turn, a running child thread or a running task, across all sessions, except a session whose only open thing is a pending question (261 §5.1). The gateway reads all of it in its own tables; the daemon is asked only for the holds, and its answer says that all it had to say is in the log.

**The quiet clock.** The agent's last activity time is the later of two resets. Every daemon-written event but `session.thread.killed` and `session.task.killed`, every `message.queued` and every wake event (`agent.sandbox.woke`, `rolled_back`, `recreated`, `rebooted`), except a `woke` with trigger `inbox` and a `rebooted` with reason `cold_boot`, which only says how a wake went, resets it to the event's `occurredAt`, which `gw_agent_state.activity_at` keeps; every sleep check that finds a turn, a child thread or a task at work, or a hold, resets it to the gateway's clock, which `gw_agent_lifecycle.work_at` keeps (section 3.7). A sleep check is due once the agent's idle sleep has passed since the last activity, and never when the idle sleep is never or the gateway has none; a sweep finds the agents that are due. The idle sleep is the agent's own, else that of its sandbox's instance, the instance's own or its kind's (395 §3.7); the gateway has no default of its own. The runtime gives it to the gateway before every wake and recreate, and again at its next operation on the record after either value changes, its keepalive at the latest; the gateway keeps it in `gw_agent_lifecycle`. Until then the sleep check uses the value last given, while the agent's `sandbox.idleSleepSeconds` already shows the new one (section 4.3).

**After a wake for the inbox.** Inbox events do not reset the clock, so they never keep a sandbox awake longer that is awake for another reason. When a sandbox woke with trigger `inbox` and nothing has reset the clock since, its sleep check is due 30 seconds after the later of that wake and the agent's latest `agent.inbox.*` event, instead of after the idle sleep; an idle sleep of never still means never (351 §6.5). The projection keeps the two times (`woke_for_inbox_at` and `inbox_at`, section 3.7). Once a function has sent a message, its `message.queued` resets the clock, and the idle sleep applies.

**The check.** Nobody waits while the daemon is asked: no lock is held then.

1. The gateway reads the log's head, then the projection. If a message is queued, an inbox event waits or runs, an open entry was never loaded, a wake is staged that the log does not have yet (section 6.2), or the quiet clock says that the sleep is not due, it stops. If a session has an open turn that waits on no pending question, a child thread that started and has no turn yet, or a running task, the agent is busy: the check resets the quiet clock and stops.
2. It sends `Work` to the daemon and waits until the deadline. A null answer (timeout, no link) means "not quiet", and it stops. A reply that shows a hold resets the quiet clock, and it stops. The gateway writes the hold, or the ids of the busy sessions of step 1, to its ops log, so a sandbox that stays awake can be explained from outside it.
3. The reply comes behind every stored frame the daemon sent before it, and the gateway has applied those frames by the time it reads the reply. Now it holds the log (section 3.3) and reads the head and the projection again. If nothing was appended since step 1, and nothing that step 1 looks for is there, the agent is quiet.
4. In the same transaction it sets `delivery_paused` in `gw_agent_lifecycle` and calls the runtime's `Sleep`, which writes the pause into the record, or refuses it while somebody opens the sandbox for a file or a terminal (section 6.6). A refusal, or no answer within 5 seconds, ends the check and leaves the flag as it was. The instance holding the link reads the flag before each event of the log or the inbox that it would send, and sends no more of them (section 5.6).
5. The runtime pauses the sandbox and has `agent.sandbox.slept` appended, with which the agent is `sleeping`. Nothing is sent to the daemon; the pause freezes it.

**An update.** The same check says when a daemon that has fetched a release moves to it (section 5.5, "Update"), so the sweep also checks every awake agent whose link its instance holds and whose daemon has named a release, one that never sleeps included. When the sleep is not due, such a check goes on if no question is pending and the last activity is at least the update settle ago (section 5.8). Work or a hold then ends it, and resets nothing. In place of step 4 the gateway puts an `Update` frame on the link, while it still holds the log, and stores nothing. The next sweep checks again as long as the daemon is there.

**The race.** Whatever brings work is written in a transaction that holds the log: a message, an answer, an inbox event, and the daemon's own frames, its system notices included. What was written before step 3 shows there, in the head or in the projection, and the agent stays awake. What comes during steps 3 and 4 waits until they are over. Its wake then finds the pause in the record, so the runtime wakes the sandbox again once that is over; the message stays queued until then (261 §12). Work that starts inside the sandbox needs a trigger that is already visible: a harness turn needs a child thread or task that ended, and its end event is in the log before the reply. A sandbox operation either finds the pause of step 4 in the record and has the sandbox woken again, or has said there that it comes, and step 4 is refused until its hold shows in step 2 (section 6.6). `Update` has its place in the order of the stream: what is written or acknowledged while it is being decided reaches the daemon behind it. A daemon that goes has not taken it, and the next `Welcome` brings it; one whose own frame came in the meantime finds that frame not acknowledged, and stays. When the gateway's process ends there, nothing is lost: either the daemon has the word, or it names its release to the next instance.

**A sleep that does not come about.** If the pause fails, the agent stays `awake`, a wake asked for during the pause is dropped (the delivery it waited for resumes), and the runtime calls the gateway's `ResumeDelivery`, again and again until the gateway has taken it (section 6.1). `ResumeDelivery` clears `delivery_paused` and fences the daemon's link: the daemon says `Hello` again, and its `Welcome` delivers the queued messages. Otherwise the flag is cleared at the next wake's `Hello`.

**A cut between the two services.** When the gateway's process ends in step 4 after the runtime said yes, the flag is not set and the sandbox sleeps all the same. What is sent to the daemon until it freezes stays queued in the log, and the next `Welcome` brings it again. A message has asked for its wake itself; an inbox event is woken for by the sweep.

**Slept.** The gateway appends `agent.sandbox.slept` without raising the epoch: the frozen daemon sends nothing, and the wake's staging fences its link (section 6.2), so the `Hello` that completes the wake comes after the staging.

**Waking for a message or an inbox event.** The gateway asks for a wake after every append that queues a message from outside, caused by that `message.queued`; the runtime's record decides what it does (section 6.2). Because that request can fail (the runtime restarting), the gateway's sweep also asks for a wake for every agent with a message queued in a session that is not deleted whose sandbox the runtime reports sleeping or has no record of, caused by the oldest queued `message.queued`. It does the same for a question answered after the agent's latest `agent.sandbox.slept` (past `slept_seq`) whose turn is open, caused by its `session.question.answered`: an answer from before the sleep was delivered while the sandbox was awake. For an inbox event, a request as well as a run of a schedule, the gateway asks for a wake once it is stored or a developer runs it again, unless a daemon is connected and delivery is not paused, so that an event costs the runtime nothing while the sandbox is awake. The sweep asks again for every agent with an event that waits or runs or with an open entry that was never loaded (section 6.2). The sweep and the sleep check read one list of what needs the sandbox, so no agent falls asleep with something that would wake it at once. Only an answer is different: an awake sandbox has it already, so it wakes an agent and does not keep one awake. The sweep's wake is marked a retry. It cannot undo a hold, even during a stop (section 6.1), or retry a wake that failed for good (section 6.2).

### 6.4 Rollback on wake

A provider can bring a sandbox back with older files: E2B keeps a paused sandbox as a snapshot, and a sandbox that was resumed and reached its timeout without being paused again reverts to the snapshot it was resumed from (395 §7.1).

The runtime counts its successful wakes of each sandbox. At each wake, `paddockd supervise --wake` writes the runtime's new number into the sandbox and prints the one it found there; the record takes the new number, and at each sleep the time of the pause under the number the sandbox holds, which is the number its snapshot holds. A wake that is tried again must find what its first try found, although that one has written the new number already. So the runtime gives every try of one wake the same id (`PADDOCK_WAKE_ID`), which the command writes beside the number, with the number it found: when it finds its own id, it prints that number again. A number lower than the runtime's latest means the sandbox came back from an older snapshot: the wake stages `agent.sandbox.rolled_back {snapshotAt}` instead of `woke` (261 §5.2), where `snapshotAt` is the pause time recorded for the number found. Each session's next turn begins with a `rolled_back` notice (section 5.4). A sandbox with no wake number yet, a new or recreated one, counts as not rolled back.

A start of an awake agent's paused sandbox (section 6.1) runs `paddockd supervise` with the record's wake number and checks the number it finds in the same way: a lower one stages `agent.sandbox.rolled_back {snapshotAt}`, and the record's wake number stays. A rotation writes no new wake number, so a sandbox that reverts to a rotation's snapshot within the same wake holds the record's number, and that rollback is not detected.

**A turn that slept waiting on a question.** The sandbox sleeps with a main-thread turn open only while that turn waits on a pending question (section 6.3). After a rollback, its harness process is the one of the older snapshot and no longer matches the log, so the turn is handled as after a cold boot: the daemon closes what its harness still holds of it and ends it `interrupted (cold_boot)`, caused by the rolled-back event, with one continuation, at most once per cause (section 5.4, "A turn that was cut off"), and the `rolled_back` notice before the session's next turn. That end closes the turn's questions: a later answer is refused (409), and the timeout job writes nothing. A child thread's turn that waited on a question is cleared with the agent's other child turns (section 3.7), and its questions with it.

**The directory and the inbox.** The agent's definition is on the server, so a rollback does not undo it: `Welcome` names the live version, and the daemon fetches the packs the older disk lacks and brings the working copy up to it (351 §4). A result that the older daemon still holds for an inbox run counts only while the event is on that run (351 §6.3).

### 6.5 Lost and recreate

**Proving a sandbox gone.** When the provider answers "not found" for the sandbox, the runtime notes since when it is missing and checks again, with a direct lookup and a lookup by paddock's metadata, at 30 s, then 2 min and 5 min later. Only when every check fails is the loss proven. A keepalive reports a sandbox the provider paused at its run's end as paused, not as gone (395 §4.2), and it is started again (section 6.1). While the sandbox is missing nothing else is done with it, and the agent's state stays. Once it answers again, what was wanted goes on: an awake sandbox stays awake, and is started again when the provider has paused it (section 6.1), a pause or a reboot runs again, a wanted wake starts. So a change of the provider instance's configuration that is undone within those minutes loses nothing: each check opens the provider with the configuration that stands (395 §3.6), and the first check after the undo finds the sandbox. A create that is answered "not found", because the instance's image is gone, has no sandbox to lose: it is a failed wake (section 6.2).

**Recording the loss.** The runtime writes down that the sandbox is lost, from when on every wake is refused, and calls `AppendSandboxEvent` with `agent.sandbox.lost`. The gateway raises the epoch and appends, in one append, the lost event and, for each session with an open main turn, `session.turn.ended (interrupted, sandbox_lost)`, actor `system`, cause the lost event, or `stopped` when the turn has a stop, as in section 5.7.6. Those turns are not continued (261 §4.5). The append sets `lost_event` (section 3.7), so the gateway refuses every `Hello` from then on (section 5.4).

**A configuration changed back after the loss.** The loss proof rests on the provider's answers, and every field of a provider instance's configuration may change at any time (395 §3.5). A wrong change points the instance at another service, account or machine. The instance's sandboxes are not there, so each answers "not found", and once the checks above have run out, its agent's sandbox is lost although it still exists. Changing the configuration back does not end the loss: the record stays lost until a recreate, which deletes what is left of the old sandbox on the instance.

**Recreate (by hand only).** A recreate is the one operation a client has on the sandbox (395 §3.9): `POST /agents/{agentId}/sandbox/recreate`, with a deployment credential only (264 §3.1). The api calls the runtime's `RecreateSandbox` with the requester's actor:

1. The runtime refuses unless the sandbox is lost (261 §5.2), and the api answers the refusal with `409 conflict(not_lost)`. It writes the recreate into the record with the event's id, which the api mints. From then on it goes on also when its caller goes away, and a request that is repeated with the same id waits for the same recreate, or gets the answer of the one that is over. A recreate that fails is not tried again by itself: its caller gets the error, and the sandbox stays lost. When it fails after step 2 has made the new sandbox, nobody keeps that one alive, and the next recreate or the agent's delete removes it.
2. It asks whether the sandbox may run (section 6.2), deletes what is left of the old sandbox on the record's provider instance, and creates a new one on the agent's instance, from that instance's base image (`GetAgentSandboxSpec`, 395 §3.4). It gives the gateway the idle sleep of the new sandbox's instance (`SetInstanceIdleSleep`, 395 §3.7).
3. The sandbox is lost no more, and `agent.sandbox.recreated` is appended through the gateway, with the requester as actor. With it every session's harness session id is cleared, and the recreate is each session's sandbox change (section 3.7). The new sandbox is then started like at a wake, but without a wake event, for which `recreated` stands: a failed start is retried with backoff like a failed wake.
4. The new daemon starts with `START_FIRST_BOOT`: it takes the agent's directory from the server (351 §4), runs the setup script (262 §6.8), and loads the inbox functions and reports them. Each session's next turn opens a new conversation and begins with a `recreated` notice.

### 6.6 Sandbox access and the hold

Every sandbox operation of an outside client goes through the runtime to the sandbox service, `paddockd sandbox`, which the supervisor runs beside the daemon, as `user` on a machine (262 §6.1). The operations are the files API's (list, read, write, delete) and the primitives of 261 §5.6: exec, PTY and file watch. Moving a file is an exec. Every provider serves them this way, the local provider included, so they behave the same on all of them (395 §2). The runtime reaches the sandbox service over a connection the record's provider opens (`Connect`, 395 §4.4). For each call it signs a credential with the audience `sandbox`, the agent as subject and its project, which the sandbox service checks against the runtime's public keys that the runtime writes into the sandbox at every wake (265 §5.4, §5.5). None of them writes an event.

An operation that wakes the sandbox (a file operation, an exec, opening, attaching to or closing a PTY; a PTY's process lives on through a sleep where the provider's pause keeps the sandbox's memory (395 §5.4), and closing it kills that process):

1. If the agent sleeps or its sandbox is about to be paused, the runtime wakes it (trigger `file`, `exec` or `pty`). If the agent is awake and its sandbox not ready, the operation can have the start tried again as in section 6.1. It waits until the sandbox is ready, up to the file-wait limit. On a failed start it gets `503 unavailable(wake_failed)` with the end of the backoff in `details.retryAt` and a safe explanation, including the version to restore for a missing release.
2. In the same look at the record that finds the sandbox ready, it notes there that somebody uses it for the next 15 seconds. Until then the runtime refuses to put it to sleep.
3. It tells the sandbox service that the operation starts, and the sandbox service tells the daemon, so the daemon holds (262 §6.9). The sandbox service serves the sandbox RPCs of the runtime's internal API (`paddock.svc.v1.Runtime`); the request is the telling, and the sandbox service sends the response headers once the daemon has the hold: before it carries a file operation out, and for an exec and a new PTY once the program has started, which waits for the daemon's answer (262 §6.9).
4. When the headers arrive, the operation goes on.

When the sandbox service of an awake sandbox has not answered step 3 within 5 seconds, the runtime runs the sandbox's keepalive at once (section 6.1), unless an operation works on the record. The provider may have paused the sandbox on its own, at its run's end or for its own reasons, and the agent is still `awake`: the keepalive finds that, and the sandbox is resumed with its memory, and the operation goes on once the sandbox service answers, within the file-wait limit. Without it, every operation would fail until the next keepalive or the gateway's hang detection (section 6.7).

So a sleep check either finishes before the operation starts, which then finds the pause in the record and has the sandbox woken again, or it is refused, or it sees the hold. The daemon holds while an exec runs or a client is attached to a PTY, and for the hold period after the latest file operation and the latest PTY input or output (section 5.8). A transfer that runs longer than the hold period is still covered by the idle sleep that follows the hold's last `Work` answer.

A file watch wakes nothing. Until the sandbox is ready it waits silently. Listing and getting PTYs wake nothing either, and are unavailable until then. Ports have no proxy: a client reaches a port through the address the provider gives it (E2B gives each port a URL of its own).

### 6.7 Reboot and cold boot

**Rebooting a hung daemon.** The gateway calls the runtime's `Reboot` for `daemon_hung` (section 5.6). The runtime:

1. writes into the record that the daemon hangs, and answers;
2. reads the sandbox's state on the provider (`KeepAlive`);
3. writes down the reboot, and appends `agent.sandbox.rebooted (daemon_hung)` through the gateway, which raises the epoch with it (section 5.6);
4. restarts the sandbox's processes and keeps its disk, with the provider's `Reboot`, which each provider does its own way (395 §7);
5. starts the sandbox as a wake does (section 6.2, steps 3 to 5), which sets a new `started_at`. The new daemon starts with `START_REBOOT` (section 5.7.6).

**A silent daemon in a paused sandbox.** The gateway sees only the link, and a daemon whose sandbox the provider paused is silent too. When step 2 finds the sandbox paused, the runtime resumes it instead (section 6.1): no `rebooted` event, and it does not count toward the reboot limit. A start that fails is retried (section 6.1); a reboot asked for while the sandbox is not ready does nothing. The start sets `started_at`, so the gateway gives the resumed daemon its thresholds from there (section 5.6). Only a running sandbox whose daemon is silent is rebooted.

**A reboot that fails.** A reboot is one `agent.sandbox.rebooted`, however often its restart is retried. The runtime retries temporary or uncertain failures with backoff (section 5.8). When the provider refuses the reboot, as for a wake that failed for good (section 6.2), it stops the hung daemon's sandbox as below without spending more reboots. The failure message is the reason of the refusal, not the provider's own words.

**A daemon that hangs again: the reboot limit.** A daemon that hangs again after a reboot is rebooted again, each time with a new `agent.sandbox.rebooted (daemon_hung)` and its continuation rule: at most once per cause, so the turn is not continued a second time (261 §4.5). The sandbox stays `awake` meanwhile: it still has work, so it does not sleep (261 §5.4 rule 1). The reboots are bounded (261 §5.4 rule 11): when `Reboot` is asked for a sandbox that had the reboot limit of `daemon_hung` reboots within the last hour (section 5.8), the runtime stops it instead of rebooting it again:

1. writes the pause into the record, holds it for `daemon_hung` (section 6.1), and raises an alert in the ops logs;
2. pauses the sandbox with the provider's `Pause`, which releases what the sandbox holds of the provider, such as a slot of the deployment's plan;
3. appends `agent.sandbox.failed (daemon_hung)` through the gateway, which raises the epoch, ends each open main turn, `interrupted (daemon_hung)` or `stopped`, in the same append, sets `delivery_paused` and drops a staged wake (section 5.7.6);
4. with that the agent is `sleeping`, still held. The time of the pause is recorded as at a sleep.

The decision and its message, including the count and window for a limit stop, stand across retries. A pause that fails leaves the agent `awake`: the runtime retries the pause with backoff, not the reboot, and does not report a stop until the provider confirms the pause. Only a new request, not the gateway's sweep, can ask for a wake during or after the stop. One asked for during it starts once the pause completes and clears the hold. A later request runs normally. Neither resets the reboot history; a new hang is subject to the same sliding window.

**Detecting a cold boot.** A cold boot is a boot from disk the runtime did not ask for, such as after an E2B auto-pause that fell back to filesystem only, or at a resume on a provider whose pause keeps no memory. The new daemon finds and records it (section 5.4, `Hello`): it knows whether it was started or went on, whatever the provider says of the boot.

**Detecting a daemon crash.** The supervisor restarts a crashed daemon and starts it with `START_CRASH`; the new daemon writes the ends (section 5.7.5). If the supervisor cannot bring it back, the link stays disconnected past the threshold, and the sandbox is rebooted.

---

### 6.8 Fork

`ForkAgent` only claims the fork, and returns. In one transaction it writes the new agent's record and lends it the source, which nothing else touches from then on; then it has the gateway hold both agents (`BeginFork`). Without the gateway's yes the claim is taken back as if nobody had asked. The operation of the new agent stops the source's sandbox, appends `agent.sandbox.rebooted (cold_boot)` and, if it was awake, `slept`, has the gateway copy the log and the agent's repository (`CopyLog`), creates the new sandbox, and copies the source's `/home/user` between the two sandbox services (`ReadTree`, `WriteTree`). With the last file, one transaction makes the copy complete and gives the source back. From there each of the two goes its own way: the gateway releases its hold (`EndFork`), and the new agent is started as at any wake, with the trigger `fork`. A failure or an interruption before that point appends `agent.sandbox.lost` with the reason. The whole flow, and what is copied, is 509.

### 6.9 Delete

When an agent is deleted, its sandbox becomes the runtime's alone: no event is written for it any more and no route reaches it, and the runtime deletes it in the background, so the agent's delete never depends on its provider (section 3.6). `DeleteSandbox` marks the record as deleted and returns. An operation that works on the record ends at its next write, or at the next renewal of its lease within 30 s, and goes on with the delete; when its process is gone, the delete begins once the lease has run out. A record already marked is left as it is, so a repeated call returns at once.

**The delete.** It is a step like any other (section 6.1), and:

1. when the agent was still being made as a copy, gives the source back and has the gateway end the fork (509 §9);
2. has the gateway purge what it keeps of the agent, its log, its repository and its inbox (`PurgeAgent`, section 3.6);
3. kills, on the record's instance, its sandbox and every sandbox carrying the agent's metadata, so none that an interrupted create left behind survives; a sandbox the provider has no more is gone;
4. removes the record.

A request for the agent that was on its way meanwhile, such as a wake, makes a new record when it arrives after that. Its wake learns from the api that there is no such agent, and the runtime deletes it once more.

**Retries.** A failed delete keeps its error on the record. Fork release, log purge and temporary or uncertain provider failures are retried with the wake backoff (section 5.8); the ops logs carry an alert after three failures in a row. A machine that does not answer cannot be told from one down for maintenance (395 §7.4). No number of attempts proves it gone.

When the provider refuses the cleanup (395 §4.6), the runtime alerts at once and leaves the record without a scheduled retry. The sandbox is still an orphan (395 §3.10). `SandboxProviderChanged` clears the errors of the instance's deletes and has each tried again at once; a failure from an operation already running cannot undo that request. A start of the runtime, which may bring another configuration of the deployment, gives each blocked delete on the deployment's instances one more attempt. It leaves a delete that waits for its backoff, and every delete on a project's instance, as they are.

**An instance that is gone.** When the record's instance no longer exists, deleted by its route (395 §3.5) or no longer listed by the deployment's file, nothing can reach its sandbox any more: the next attempt removes the record and leaves the sandbox where it is, with a warning in the ops logs. Until then such a record does not stop the runtime's start (395 §3.6).

Until the record is removed, the sandbox is one of its instance's orphans (395 §3.10).

## 7. Inbox

What an entry, an event and a message are, and what paddock guarantees about them, is in 261 §3.1 and 351 §5 and §6. This section says how the gateway keeps to it.

### 7.1 An app's messages

A send goes to an existing session and never creates one; a create may carry a first message (264 §3.3, §3.4). Either is one append: the `session.lifecycle.created` when a create makes a new session, and `message.queued`, with its message id in `gw_message_ids` (section 3.7). A message write stores no receipt (264 §5.3): a retried send finds its message id there and gets the answer of the first. A sleeping agent is woken (section 6.3).

### 7.2 Inbox entries

- **Entries follow the live version.** The rows of `gw_inbox_entries` change in the append that makes a commit live, so an address opens and closes, and a schedule's next run is set, in that moment, also while the sandbox sleeps (351 §3.4).
- **Receiving.** Any gateway instance takes a request to an address. It reads the body once there is a place for it (351 §16), and numbers and stores the event and appends `agent.inbox.received` in one transaction, which waits for neither the sandbox nor the function. It then waits for the result, until 2 seconds have passed since the request came.
- **Dispatch.** Only the instance that holds the daemon's link hands out events (section 5.5, `InboxEvent`). An event is marked as running, with its run's number, before its frame is sent. A frame that is lost with the link leaves a run that the daemon's next `Hello` does not name, so the event goes back to its queue (section 5.4).
- **Results.** A result is one append: `agent.inbox.handled` or `agent.inbox.failed`, the `session.lifecycle.created` of each session its messages create, and one `message.queued` for each message whose `id` the entry has not delivered to that session before. When anything about it is refused, none of the messages is written. The function's response is kept in the event's row until the sender has been answered; the signal that the log has changed (section 3.5) wakes the instance where the sender waits.
- **Schedules.** A loop on every gateway instance looks each second for the entries whose next run has come. One append per agent, under the lock of its log (section 3.3), stores the run as an event with the time it was planned for, moves the next run on, and gives up the run that still waits (`superseded`); another instance then finds the next run moved. Of several runs that were missed, only the latest is stored. A schedule without a next run, such as an `at`, closes in the append that records the end of its run, failed or not (`agent.inbox.closed` with `finished`), unless that run goes back to its queue because a later version changed the entry, or a newer one waits.
- **Notices.** The gateway queues `inbox_failed` and `template_available` itself, as a `system` message to the session that 351 §8 names, which it creates when there is none.
  - A `template_available` has a key, from which the id of its message is made. An agent takes a message id once (section 3.7), so a notice that is asked for again after a crash is not repeated, and a fork does not hear again what its source was told.
  - An `inbox_failed` is planned in the entry's row: when the agent is to be told next, which version of the entry it was last told about, and since when. A run that fails plans a notice for now, and an entry that does not load plans one for 2 minutes later, because the daemon tries again after one. When the agent was already told about this version, its next notice is planned and stays where it is. A loop looks each second for the notices that are due: if an event is still failed or the entry still does not load, it queues the notice and plans the next one for a day later, and stays silent once 30 days have passed since the first; otherwise it forgets the failure. A run that fails within 30 seconds of the agent's own commit or `inbox_rerun` that queued it counts as told, because their output says how it went.
- **Keeping.** A sweep every minute gives up the failed events past the limits of 351 §16, with an `agent.inbox.dropped` for each entry that lost some, and deletes what nobody needs any more: a finished event (done, a failed question, or given up) once its entry has 1,000 newer ones, and the rows of an entry 30 days after it was taken out, its address with them. An event that was given up after a run stays for 30 days in any case, because a sandbox that slept meanwhile learns of it when it connects (`InboxState`, section 5.5). The ids of the messages an entry delivered stay as long as the agent.

### 7.3 `session_send`

`SendToSession` queues its text as a function's message is queued, with the sending session as its actor (261 §3.1). The daemon mints the id of the `message.queued` event, so a repeated call sends nothing twice and gets the same answer.

---

## 8. Consistency guarantees

### 8.1 Reads see a gap-free prefix

Every `Read` sees a gap-free prefix of the log (section 3.1). On Postgres, each read takes its events with one statement, and appends of one agent commit in seq order (section 3.5). A follower's place is an offset, and it reads the next range the same way at each look, so a stream never skips an event.

### 8.2 Facts never run ahead of the log

A resource read takes its projection facts in one snapshot, and the projection is written in the transaction that appends, so they always describe a committed prefix of the log. A watch follows the log with `Look`, which sees only committed events (section 8.1), so a frame built from the log never runs ahead of it either.

### 8.3 What runs under the append lock

Every append of an agent serializes on its `gw_agents` row, because a gap-free per-agent `seq` requires it (261 §9.1 rule 1). What a change reads to decide, the append and what follows from it run under that lock; no network call or git command does, but for the end of the sleep decision, and the lock order is fixed (section 3.3).

---

## 9. Database migrations

Each service embeds its SQL migrations in sets. For each set, the names recorded in `schema_migrations`, in version order, must be a prefix of the embedded files' names. The service applies only the remaining files, in order: all of them for an empty database, none for a current one. Each file and its record commit in one transaction, which holds an advisory lock that every service takes, so servers that start together take turns.

A mismatch stops startup before any file in that set runs. The error names the set and lists the recorded names and the embedded ones. Only when the history matches every embedded file and adds solely higher versions does the error advise upgrading the binary. A mismatch does not establish how the database was created or that its data can be discarded.

---

## 10. Testing

- **Codec.** A golden test encodes every JSON example of 261 from the generated types and compares byte for byte, and decodes each back. A stored value with a field that the reader does not know decodes without it, on every read route and at a wake.
- **EventStore.** Offsets start at 1 and are consecutive; the events of one append are in the log whole or not at all, and a refusal by the caller or by a hook takes no offset; many writers and readers on one log, where every read is a gap-free prefix; a transaction of the caller's that is rolled back, whole or to a savepoint, leaves no event and no projection row, and is invisible to readers until it commits; events sent again are found with their earlier offsets, and some of them with others fail with `ErrKeyReused`; an epoch is never given twice, and an older one is refused; each filter, and the session view `{SessionID, AgentLevelAfter}` holding its own events and only the agent-level events after its creation; paging in both directions; a subscription resumed from an offset misses nothing and repeats nothing; live frames reach live subscribers, take no offset, and a new subscriber gets the latest frame of each key, as does one that looks again after frames have expired; after `Delete`, every call fails with `ErrDeleted` and the id is never reused; a fork's copy, its undo and a deletion that are cut before any of their statements are finished by the next call, and until then a reader sees the whole log or none of it.
- **Log.** On Postgres, commits and inbox results under load never deadlock.
- **Projection.** After every test, a replay of the log gives the projection as it is stored.
- **Protocol.** A scripted daemon drives the gateway through every frame and every call: each `Hello` start reason, a reconnect with the same instance, a resend after reconnect, a rejected frame, a refused version, a `Hello` refused while the sandbox is lost, a fenced old connection, a request routed between two gateway instances, a request that times out to null.
- **Lifecycle.** The runtime against a fake provider of each kind (395 §8): a message arriving at every step of the sleep check; a message and an inbox event arriving at every step of the decision on an update, each taken once, by the daemon that stays or by the next; a file operation, an exec and a PTY during a pause; a message and a file operation while the runtime puts every sandbox to sleep, and the next start waking for the message; a sleep with a pending question and its answer waking the sandbox; a sandbox woken by an inbox event sleeping again after 30 seconds, and after its idle sleep when the function sent a message; a rollback with a turn waiting on a question, which ends it `interrupted (cold_boot)`, refuses a later answer and continues the turn once; a failed wake writing nothing; the loss proof; a record that cannot be read beside the record of an agent that is awake; a provider instance's configuration pointed elsewhere and undone while the sandbox is missing, losing nothing; one undone after the loss, appending nothing and keeping the sandbox lost until a recreate, which deletes the old sandbox and makes a new one on the instance; a rollback; a reboot; a failed reboot retried; a fourth hang within an hour stopping the sandbox instead, held, its sweep retries ignored and a new wake running it; a woken sandbox whose daemon never says `Hello` rebooted once the disconnected threshold has passed since the wake; with a provider that reports a run's end, a rotation before the run's end and a failed one retried, a sandbox paused at its run's end resumed with its memory by the keepalive, by the loss check, by a reboot, by a file operation whose sandbox service does not answer and by a message whose daemon does not answer, a reboot while the sandbox is not ready doing nothing, a resumed daemon given its thresholds from the resume, a failed resume retried until it finishes, one that finds a rollback, a sleep ending one that failed; on every kind, a sandbox found paused while awake resumed, and a reboot of a paused sandbox resuming it; a deleted agent's sandbox: `DeleteSandbox` returning at once, the log purged once the operation in progress has stopped, an in-flight wake's create included, and before the provider answers, a failed delete retried with backoff, its error on the record and the alert after 3 failures, a change of the instance retrying it at once, a lost sandbox deleted, and the record of an instance that is gone removed without stopping the start. **Every step cut at every call.** Each flow of a sandbox (a wake, a sleep, a rotation, a renewal, a reboot, a loss, a recreate, a delete and a fork, with their failures) runs once and counts its calls to the provider, the gateway and the api; then once more for each call and each thing that can happen there: the process ends before the call takes effect, after it, or is told to stop; the call fails; somebody deletes the agent or its copy; somebody sends a message; somebody sets other secrets. At the end the state, the log and the sandboxes at the provider are those of the undisturbed flow, or those that this section names for it, a sandbox that is awake has the secrets as they stand then and no upload that is left over (395 §4.3), and no step was made more often than its backoff allows. Every timer reads an injected clock.
- **View and watches.** The view of a scripted session matches the one built from its log; a session whose state does not decode, or was written by another version of the fold, shows and takes the same as one folded from its log, and a gateway that starts renews it; a session whose log does not decode either has its place in a list and refuses nothing of its neighbours; the state of recorded sessions has a digest beside the version of the fold, so its form does not change without a new version; a child thread or task that the daemon ended as `not_running` is `killed (not_running)`, with the event's stamp as its `endedAt`, and when the harness reports its end after that, both events are in the log and the view shows the harness's end; a child thread killed by rule 6 whose thread then starts a new turn, or starts again, shows the new turn `running`, and a killed one stays killed with its `endedAt` across a sleep; while the sandbox sleeps, open child-thread turns and tasks are `unknown (sandbox_asleep)`; after the wake they are `running` again before anything is asked, and one that is gone gets its end; the `Hello` of a daemon that starts after a crash or a planned restart ends what the one before it left open: everything beside an idle main thread, all but the foreground child threads beside a main turn with a stop, nothing beside any other open main turn, and nothing after an update, a reboot or a reconnect; what is open is `unknown (daemon_unreachable)` once the daemon is away, on every instance, with null in its groups of `background` and in no other, and `running` again once it is heard; a report shows nothing of a child thread or a task that started after the event it names; no read and no watch of a session, or of an agent's sessions, sends the daemon a request, whether the sandbox sleeps or is awake, and none wakes it; a session's `background` counts the objects its view shows `running`; a session watch resumed from its cursor on another instance misses nothing and repeats nothing, pushes each changed object once in the order of 264 §4.3, and pushes a child thread killed by rule 6 while it was away and the whole text of each still-streaming item before its next `delta`; the agent watch pushes a sandbox transition, a session's creation, change and deletion, a change of `background`, a change of the holds at its check, and a change of `sandboxProvider`, `selfEdit` or the agent's `idleSleepSeconds` to a watch on another instance than the one the call reached, at once and not at its check; a narrowed token's agent watch gets no `session` frame of another session; an agent watch resumed across a change of `sandboxProvider` or `selfEdit` pushes the current `agent` frame; the raw log and stream refuse a client token.
- **Config and sessions.** The agent's config route with `resetSessions` clears, in the append of its commit, each session's own value at each field it changes and its entry of each name it changes, an enabled-only entry included, and one without `resetSessions` keeps them; a commit that changes no config leaves every session's own config as it was; a session create with a first message is one append, and one whose message id another session's message already uses creates no session; a create whose external id names an existing session creates nothing and handles its message as a send, a resend appending nothing; `GetSandboxSecrets` returns every secret of the agent, also one that `paddock.yaml` does not name.
- **The directory and the inbox.** Each step of 351 §3.1 and §6.1 is cut before and after it, with a lost answer, a daemon that restarts, a link that moves to another instance and a gateway that dies after its transaction: a commit is live whole or not at all, and an event's messages arrive once (351 §20).
- **End to end.** `paddock server` with a real daemon and fakeharness runs each flow of section 5.7, and one agent's life in its directory (351) from its template to its deletion. At every step of a commit, of an event, of the trial of a version that does not start and of the proof of one that does (351 §3.1, §6.1 and §9, listed in `internal/linkcut`) it kills the running daemon, takes the link away for a moment, puts the sandbox to sleep, or stops the server and starts it again, and then checks what 351 §20 asks for. An agent and its developer commit at the same time, in as many rounds as `PADDOCK_TEST_COMMITS` says, and no line of either is lost. An agent whose self-changes are off tries to change itself with all that a shell can do. The fakeharness is the daemon's fake adapter compiled into `paddockd` under the `fakeharness` build tag and scripted by the text of each message, so a flow can make the harness wait, ask, start a child thread, run a shell command, or call one of paddock's tools, and the name of a model says that a version does not start; a crash and a hang are signals to the daemon. Release builds never carry it.
- **Boundaries.** The table and import test of section 2.3.
