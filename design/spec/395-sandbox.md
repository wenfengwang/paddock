# paddock sandbox providers (395)

## Contents

1. Purpose and scope
2. What a provider does, and what it leaves to `paddockd`
3. Provider instances
4. The provider interface
5. Secrets and credentials
6. The model forwarder
7. The implementations
8. Testing

---

## 1. Purpose and scope

### 1.1 What this document covers

Every agent runs in a sandbox: a machine, or on the local server a directory and a set of processes, in which the daemon `paddockd` drives the agent's harnesses. The runtime creates each sandbox on a **provider**, a backend such as E2B, and drives it through its life: it creates it, wakes and pauses it, reboots it, keeps it alive and deletes it (263 §6).

Backends differ in almost everything below that: how a sandbox is reached, whether a pause keeps its memory, whether the network path outside it can add a header to a request, how its processes are restarted. paddock is a framework, so these differences must stay inside each backend's implementation, and the runtime's lifecycle must work the same way on every one.

This document says:

- what a provider is responsible for, and why everything a user sees of a sandbox is `paddockd`'s instead (section 2);
- how a project adds provider instances of its own over the public API, which one each agent's sandbox is on, how long an agent stays awake while it is quiet, what the agent shows of its sandbox, and the sandboxes deleted agents leave on an instance until they are deleted (section 3);
- the interface every implementation provides, with no capability flags (section 4);
- how paddock's own credentials and an agent's secrets reach the sandbox, and the ways implementations differ that users see (sections 5 and 6);
- what each implementation does: E2B, InstaBox, the local provider and SSH (section 7).

The other documents refer here for these subjects: "261", "262", "263", "264" and "265" below are [261-core-model.md](261-core-model.md), [262-adapters-and-daemon.md](262-adapters-and-daemon.md), [263-server-and-protocol.md](263-server-and-protocol.md), [264-api-and-sdk.md](264-api-and-sdk.md) and [265-security.md](265-security.md). 263 §6 keeps the lifecycle: the record, wake, sleep, rollback, loss and reboot, written against the interface of section 4. 265 keeps the threat model, the token format and the rules of an agent's secrets, plain and host-bound.

### 1.2 Terms

| Term                | Meaning                                                                                                                                                                                                   |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Kind                | A backend paddock has an implementation for: `e2b`, `instabox`, `local` or `ssh`                                                                                                                          |
| Provider instance   | A kind together with its own configuration, such as E2B with one E2B API key, under an id. A project adds instances of its own, several of one kind if it wants (section 3)                               |
| Deployment instance | An instance the deployment configures in its file, addressed by its name, which every project can use; an agent that names no instance is on the one marked `default` (section 3.2)                       |
| Root channel        | A provider's way to run a command and write a file as root in a sandbox without `paddockd` (section 4.3)                                                                                                  |
| Injected            | A credential or a bound header that the provider adds to the sandbox's requests outside the sandbox, so its value never enters the sandbox. A value not injected is handed into the sandbox (section 5.2) |
| Idle sleep          | How long an awake agent stays awake while it is quiet: the agent's own, else its instance's, else its kind's (section 3.7)                                                                                |
| Model forwarder     | The daemon's local endpoint that forwards each session's model requests to the sandbox's model endpoint on every provider (section 6)                                                                     |
| Orphan              | The sandbox of a deleted agent that the runtime has not deleted yet, listed on its instance (section 3.10)                                                                                                |

---

## 2. What a provider does, and what it leaves to `paddockd`

There are two ways into a sandbox, and they serve different needs.

**`paddockd` serves everything a user sees.** The files API and the sandbox primitives, exec, PTY and file watch (264 §3.6, §7), are served by the sandbox service, `paddockd sandbox`, on every provider. The runtime wakes a sleeping sandbox and calls the sandbox service over the provider's connection, which registers the hold (263 §6.6). No provider serves a file operation, an exec or a terminal itself, so every provider exposes the same capabilities, with the same wake and hold, and the public API behaves the same whichever provider runs the agent. On the local provider a file operation wakes the sandbox like everywhere else.

**The provider serves only what the runtime needs before or outside `paddockd`.** The provider is what starts `paddockd`, so it cannot depend on it. The runtime needs the provider to:

- create, look up, resume, pause, reboot, keep alive and delete the sandbox;
- check that the installed `paddockd` is the release it claims to be;
- write the files `paddockd` reads when it starts and run `paddockd supervise` as root, before any `paddockd` process runs;
- carry a connection to `paddockd sandbox` once it runs;
- deliver paddock's credentials and the agent's secrets; on E2B the credentials and the host-bound secrets never enter the sandbox at all.

That is the whole interface (section 4). It has no method that reads or writes the sandbox's files as the sandbox user. A fork, which copies `/home/user` from one sandbox to another, goes through the two sandbox services too (509 §6): `ReadTree` and `WriteTree` count what they move against the runtime's cap, and the fork's `WriteTree` sets `require_empty`, which refuses a destination holding anything but empty directories and top-level files identical to those in `/etc/skel`.

---

## 3. Provider instances

### 3.1 Kinds and instances

A provider instance is a kind with its own configuration: for E2B, an API key and the E2B domain; for SSH, the machine it reaches and the key it logs in with. Two instances of one kind are independent: two E2B instances with different API keys create their sandboxes in different E2B accounts. A sandbox lives on exactly one instance, and its id is that instance's id for it. It is created from the instance's base image, paddock's image with `paddockd` (which can run a Paddock Harness worker, 262 §4.5) and the three external harness CLIs: for an E2B instance its `image`, an E2B template (section 7.1), for an InstaBox instance its `image`, an InstaBox snapshot (section 7.2), and for an SSH instance the machine as `setup-machine.sh` sets it up (section 7.4). The setup script of the agent's live version then runs in it.

An instance is something a project adds, as it adds a model provider: E2B with the project's own API key, or a machine of its own reached over SSH. Only the project's agents use it. Besides these, a deployment configures instances of its own, which every project can use (section 3.2).

### 3.2 The deployment's instances

A deployment lists its own instances in `sandbox.providers` of its file (675 §5.3): each with a `name`, a `kind` and the kind's fields, the same fields a project instance has, written in the file's `snake_case`. The operator changes them in the file and restarts; no route changes them. At most one is marked `default: true`, and it is the instance of every agent that names none. A deployment instance has no row in any table: the runtime reads it from its file, the api asks the runtime for it without its secret fields (`GetDeploymentInstances`, 675 §5.3), and no route returns those. Its kind is `e2b` or `instabox`; an SSH instance is one machine for one agent (section 7.4), so it is a project instance only; `local` is accepted only in `paddock server`, which runs it with the `paddockd` and harnesses it finds. A deployment may list no instance; then every agent names one of its project's.

The runtime checks each deployment instance of a remote kind when it starts, as it checks a project instance when one is added (section 3.5): the format and the deployment's settings it needs stop the start when they fail, and a backend that does not answer is only a warning (675 §5.7). A `local` instance is not checked.

### 3.3 Where instances are kept

The api keeps the instances a project adds, in its table `api_things`, because the api owns projects and everything a project adds with its own credentials: its model providers are in the same table, sealed by the api and served by the api's routes (263 §2.1). Of an instance the table holds:

| What            | Meaning                                                                                    |
| --------------- | ------------------------------------------------------------------------------------------ |
| Its project     | The project that added the instance                                                        |
| `id`            | `sbp_` and a 26-character ULID, unique in the deployment                                   |
| `name`          | 1 to 200 characters, unique in the project                                                 |
| `kind`          | `e2b`, `instabox` or `ssh`. `local` is only ever a deployment instance of `paddock server` |
| `createdAt`     | When it was added                                                                          |
| Its secret part | The kind's configuration (section 7), credentials included, as one JSON object, sealed     |

The configuration is sealed at rest as the api seals a model provider's key: AES-256-GCM under the deployment's `keys.encryption` (675 §8.1), bound to the instance's project and id, so a sealed value moved to another row does not open. No route returns its secret fields (section 3.5). An instance's kind never changes. It is deleted only by its route, never while an agent that is not deleted names it or has its sandbox on it (section 3.5), and a project that still has an instance cannot be deleted (264 §3.9).

The runtime needs an instance's configuration to open its provider (section 3.6), and reads it from the api (`GetSandboxProvider`, 263 §2.3), which answers the kind and the opened configuration over the internal API, as it answers an agent's secret values (`GetSandboxSecrets`). The runtime keeps it in memory only, and no longer than the provider is open.

### 3.4 The instance of an agent

The agent registry (`api_agent_registry`, 263 §2.1) names each agent's instance: one of its own project's by its `sbp_` id, or one of the deployment's by its name. It is set when the agent is created and changed by the agent's update (section 3.5).

The runtime takes an agent's instance when it creates the agent's sandbox: `GetAgentSandboxSpec` answers it (263 §2.3), and the sandbox is created from that instance's base image. The record (263 §6.1) keeps the id and the kind of the instance its sandbox is on, and every later call for that sandbox goes there. An agent whose registry entry names another instance than its record keeps its sandbox where it is; the entry takes effect at the next create, the recreate of a lost sandbox, which deletes what is left of the old sandbox on the record's instance and creates the new one on the registry's.

### 3.5 The routes

A project manages its instances over the public API, as it manages its model providers, and names an agent's instance when it creates the agent or later. The routes are served by the api, with a deployment credential; a client token is `403 forbidden` there. Each asks the auth plugin for its action in the route's project (371 §3.4).

| Operation                        | Method and path                                                                                    | Request                                    | Response              | Action            |
| -------------------------------- | -------------------------------------------------------------------------------------------------- | ------------------------------------------ | --------------------- | ----------------- |
| Add an instance                  | `POST /projects/{projectId}/sandbox-providers`                                                     | `CreateSandboxProviderRequest`             | `SandboxProvider`     | `sandboxes.write` |
| List the project's instances     | `GET /projects/{projectId}/sandbox-providers`                                                      | —                                          | `SandboxProviderPage` | `sandboxes.read`  |
| Get an instance                  | `GET /projects/{projectId}/sandbox-providers/{id}`                                                 | —                                          | `SandboxProvider`     | `sandboxes.read`  |
| Change its name or configuration | `PATCH /projects/{projectId}/sandbox-providers/{id}`                                               | `UpdateSandboxProviderRequest`             | `SandboxProvider`     | `sandboxes.write` |
| Delete it                        | `DELETE /projects/{projectId}/sandbox-providers/{id}`                                              | —                                          | 204                   | `sandboxes.write` |
| Name an agent's instance         | `sandboxProvider` in `POST /projects/{projectId}/agents` and `PATCH /agents/{agentId}` (264 §3.1)  | `CreateAgentRequest`, `UpdateAgentRequest` | `Agent`               | `agents.write`    |
| Set an agent's idle sleep        | `idleSleepSeconds` in `POST /projects/{projectId}/agents` and `PATCH /agents/{agentId}` (264 §3.1) | `CreateAgentRequest`, `UpdateAgentRequest` | `Agent`               | `agents.write`    |

```ts
// The read shape. It never holds a secret field of the configuration.
// A deployment instance has its name as its id, scope "deployment", default set,
// createdAt null and no orphans; a project instance has its sbp_ id, scope "project"
// and default false.
type SandboxProvider = SandboxProviderBase &
  (
    | { kind: "e2b"; config: E2BProviderConfig }
    | { kind: "instabox"; config: InstaboxProviderConfig }
    | { kind: "ssh"; config: SSHProviderConfig }
    | { kind: "local"; config: LocalProviderConfig }
  );
interface SandboxProviderBase {
  id: string;
  name: string;
  scope: "deployment" | "project";
  default: boolean;
  createdAt: string | null;
  orphans: SandboxOrphan[]; // section 3.10
}
interface SandboxOrphan {
  agentId: string; // the deleted agent
  lastError: string | null; // why its last delete failed; null while none has failed since the agent's delete or the instance's last change
}
interface LocalProviderConfig {
  idleSleepSeconds: number;
} // section 7.3, paddock server only
interface E2BProviderConfig {
  domain: string;
  image: string;
  idleSleepSeconds: number;
} // section 7.1
interface InstaboxProviderConfig {
  endpoint: string;
  image: string;
  idleSleepSeconds: number;
} // section 7.2
interface SSHProviderConfig {
  host: string;
  port: number;
  user: string;
  hostKey: string;
  idleSleepSeconds: number;
} // section 7.4

// The write shapes. Only they hold the secret fields, apiKey and privateKey.
type CreateSandboxProviderRequest =
  | { name: string; kind: "e2b"; config: E2BProviderConfigInput }
  | { name: string; kind: "instabox"; config: InstaboxProviderConfigInput }
  | { name: string; kind: "ssh"; config: SSHProviderConfigInput };
interface E2BProviderConfigInput {
  apiKey: string;
  image: string;
  domain?: string;
  idleSleepSeconds?: number;
}
interface InstaboxProviderConfigInput {
  apiKey: string;
  image: string;
  endpoint?: string;
  idleSleepSeconds?: number;
}
interface SSHProviderConfigInput {
  host: string;
  user: string;
  hostKey: string;
  privateKey: string;
  port?: number;
  idleSleepSeconds?: number;
}
// PATCH: a field given replaces the stored one; a field left out keeps its value; idleSleepSeconds set to null
// removes the instance's own, so its kind's applies (section 3.7); any other field set to null is 400 invalid_request.
type UpdateSandboxProviderRequest =
  | { name?: string; kind: "e2b"; config: ConfigUpdate<E2BProviderConfigInput> }
  | { name?: string; kind: "instabox"; config: ConfigUpdate<InstaboxProviderConfigInput> }
  | { name?: string; kind: "ssh"; config: ConfigUpdate<SSHProviderConfigInput> };
type ConfigUpdate<T> = Partial<Omit<T, "idleSleepSeconds">> & { idleSleepSeconds?: number | null };
```

**Reading.** A `SandboxProvider` holds the instance's id, name, kind and configuration and when it was added. The name is for people, to tell a project's instances apart, such as in a console's list; it is unique in the project and may change. The id is what addresses the instance: the routes and an agent's `sandboxProvider` take the id, never the name, so a rename changes nothing that refers to the instance. A model provider is different: it is addressed by its name, which never changes, because the name is part of every model id a config writes. Each kind's `config` is a type of its own, which holds every field of the kind with its effective value, a default included, `idleSleepSeconds` with its kind's when the instance has none of its own (section 3.7), and leaves out the secret fields, `apiKey` and `privateKey`, which no route returns. `orphans` lists the sandboxes of the project's deleted agents still on the instance (section 3.10). The list shows the deployment's instances first, in the order of the file, with `scope: "deployment"`, then the project's, newest first, with `scope: "project"`. It is whole: the route takes no `limit` and no `cursor`, and `nextCursor` is always `null`. A deployment instance is read-only: `GET` by its name returns it, and `PATCH` and `DELETE` of it are `403 forbidden`. An id of another project is `404 not_found`.

**Adding.** `name` is required: 1 to 200 characters, and a name another instance of the project has is `409 conflict(name_exists)`; instances of different projects may share a name. `kind` is `e2b`, `instabox` or `ssh`; any other, `local` included, is `400 invalid_request` with `details.field` `kind`. `config` holds the fields of the kind's input type (section 7) and `idleSleepSeconds` (section 3.7). The api checks the configuration's form: a required field left out, a field the kind does not have, or a value of the wrong type or outside its range is `400 invalid_request`, and `details.field` names it, such as `config.hostKey`. Then it asks the runtime to check the instance (`CheckSandboxProvider`, 263 §2.3), which opens its provider with the code a wake uses and checks that the gateway's daemon address and the model endpoint can be reached from a sandbox, that `runtime.daemon_releases_url` is set, and that the backend accepts the configuration (675 §5.7). A fault of the configuration or of the deployment is `400 invalid_request` whose `details.field` and message name the `config` field or the file key at fault, with what the backend answered, such as `config.apiKey: the sandbox provider answered 401 Unauthorized`; a backend that does not answer within the check's 15 seconds is `503 unavailable(provider_unreachable)`. Nothing is stored when a check fails. A key the backend refuses later makes it refuse the operations on the instance's sandboxes (section 4.6), and the ops logs carry the alert.

**Changing.** `PATCH` takes `kind`, `config` and, to rename the instance, `name`. `kind` is required and names the instance's kind, which never changes: another kind is `400 invalid_request` with `details.field` `kind`. A `name` given renames the instance under the rules of its create: another instance's name is `409 conflict(name_exists)`, and `null` is `400 invalid_request`. A rename alone, with an empty `config`, changes nothing of the configuration and does not reach the runtime. Each field of `config` given replaces the stored one, a field left out keeps its value, as a model provider's update does, and `idleSleepSeconds: null` removes the instance's own, so its kind's applies (section 3.7). The result is checked whole as at creation, `CheckSandboxProvider` included. Every field of `config` may change at any time, also while sandboxes live on the instance. A change can point the instance at another service or machine: another E2B `domain`, another InstaBox `endpoint`, an SSH `host` and `hostKey` of another machine. The instance's sandboxes are not there, so the provider answers that it has no such sandbox (section 4.6), as for one deleted on the backend: the runtime proves each one gone, and its agent's sandbox is lost (263 §6.5). The proof takes several minutes, so a change undone within them loses nothing: the proof's next check reaches the sandbox again. A change undone later does not end a loss: a lost sandbox stays lost, and a recreate makes a new one. The api cannot tell whether a new `apiKey` belongs to the same account as the old one; a key of another account points the instance at that account, where the instance's sandboxes are not, so they are not found in the same way. On SSH, a new `hostKey` is the key the runtime pins and checks from then on: a machine that shows another is refused (section 7.4). A change reaches the runtime as section 3.6 says, and retries the deletes of the instance's orphans at once (section 3.10).

**Deleting.** `DELETE` is `409 conflict(sandbox_provider_in_use)`, with `details.agentId` naming an agent, while an agent that is not deleted names the instance or has its sandbox on it, a lost one included: without the instance the runtime could reach that sandbox no more. The instance's orphans do not hold it: the delete succeeds and leaves them where they are (section 3.10). Deleting a project never deletes an instance: a project with an instance is not empty, and its delete is `409 conflict(project_not_empty)` (264 §3.9).

**Naming an agent's instance.** `sandboxProvider` on the agent's create and update is an instance id of the agent's project, or the name of a deployment instance. Left out at create, it is the deployment's default instance, whose name the agent then holds; with no default instance, the create is `400 invalid_request` with `details.field` `sandboxProvider`. Left out of an update, it stays as it is. An unknown id or name and an id of another project are all `400 invalid_request` with `details.field` `sandboxProvider`, so a key learns nothing of another project's ids. The `Agent` resource shows the instance the agent names in `sandboxProvider`, and the instance its sandbox is on now in `sandbox.provider` (section 3.9); the two differ from a change until the next create. A change takes effect at the agent's next create (section 3.4): its first sandbox, when it has none yet, or the recreate of a lost one. It writes no event.

**One agent per SSH instance.** An SSH instance is one machine and holds one sandbox (section 7.4). Naming an SSH instance on an agent, at its create or by its update, is `409 conflict(sandbox_provider_in_use)`, with `details.agentId` naming the other agent, while another agent that is not deleted names the instance or has its sandbox on it, or a deleted agent's sandbox is still on the machine, one of the instance's orphans (section 3.10). For an orphan the message says why it is still there, the error of its last delete or that its delete is in progress, and the two ways to free the machine: change the instance's configuration so that the sandbox can be deleted, or delete the instance. That conflict passes once the orphan is gone, so it is not stored (264 §5.4).

**Where a sandbox lives.** The api asks the runtime which agents have a sandbox on an instance (`GetProviderSandboxes`, 263 §2.3). The runtime answers every record that names the instance, a record whose sandbox is being created there included: it writes the instance on the record before it creates the sandbox. A deleted agent's record is marked so, with the error of its last delete: it is an orphan. The api asks with the instance's row locked, and every transaction that names the instance on an agent, changes it or deletes it takes that lock, so two of them never pass the checks together. After it writes the record, and before it creates the sandbox, the runtime reads the instance with `GetSandboxProvider`, which answers once a transaction that holds the lock has ended, so no sandbox is created on an instance deleted meanwhile.

### 3.6 Routing and start

Every provider call the lifecycle makes for a record goes to the provider of the record's instance: wake, pause, keepalive, reboot, the loss checks, recreate, delete, the delivery of secrets, and the connection for sandbox access. The record, its steps and every rule of 263 §6 are the same on every instance.

The runtime keeps no provider. Each operation on a record opens the provider of the record's instance, with the instance's configuration as it is at that moment, and closes it when the operation ends: a deployment instance's comes from the runtime's file, a project instance's from `GetSandboxProvider`, which answers once a transaction that changes the instance has ended. So a changed configuration counts from the next operation, in every runtime process, and an operation that runs finishes with the one it started with. The connection to a sandbox's service (section 4.4) is opened in the same way, and keeps its provider for as long as it is open.

When it starts, the runtime checks the instances of its file (section 3.2). It refuses to start when a record with a sandbox of an agent that is not deleted names a deployment instance that the file does not list, or lists with another kind: such a sandbox could be reached by nothing, and a sandbox that cannot be reached must never be taken as lost. A project's instance does not hold up the start. When the api has no such instance or its kind is not the one the record keeps, the operations on its sandboxes fail, with an alert, and are tried again; a configuration that its kind does not take is a refusal (section 4.6). None of these sandboxes is taken as lost.

**A changed configuration.** Inside the transaction that changes an instance's configuration, and inside the one that deletes the instance, the api calls the runtime's `SandboxProviderChanged` (263 §2.3), which retries the deletes of the instance's orphans at once (section 3.10); a failed call fails the change or the delete.

### 3.7 Idle sleep

An awake agent sleeps once it has been quiet, with no hold, for a while (261 §5.2): the gateway decides when, and the runtime pauses its sandbox with the kind's `Pause` (263 §6.3). What a sleep keeps and what it saves is the kind's, and each implementation section states it (section 7). So how long the while is, the idle sleep, has a default for each kind; an instance may set its own, which overrides its kind's, and an agent may set its own, which overrides its instance's.

| Field              | Meaning                                                                                                                  |
| ------------------ | ------------------------------------------------------------------------------------------------------------------------ |
| `idleSleepSeconds` | How long the agent stays awake while quiet: 300 to 86400, or `0` for never. Left out, the kind's default applies (below) |

**The kind's default.** A sleep is worth its wake only where it saves something:

| Kind              | What a sleep does                                                                                   | Default idle sleep |
| ----------------- | --------------------------------------------------------------------------------------------------- | ------------------ |
| `e2b`, `instabox` | Keeps the sandbox's memory, and the backend stops billing the sandbox's compute (sections 7.1, 7.2) | 600                |
| `ssh`, `local`    | Stops every process of the sandbox and saves nothing: the machine stays on (sections 7.3, 7.4)      | `0`, never         |

The default is defined once, with the kind, and everything that needs an instance's idle sleep takes it from there: the api for the instance's `config` and the agent's `sandbox.idleSleepSeconds`, the runtime for the value it gives the gateway, and each binary for a deployment instance. An instance stores only the value it is given: left out at creation, or removed by an update with `null`, the instance has none, and its kind's default applies, so a change of a kind's default reaches every instance that sets none.

**The agent's own.** `idleSleepSeconds` in the agent's create and update requests (264 §3.1) has the same range; another value is `400 invalid_request` with `details.field` `idleSleepSeconds`. The gateway keeps it in `gw_agent_lifecycle` (263 §3.7). Left out at create, the agent has none; in an update, `null` removes it and leaving it out keeps it. The `Agent` resource shows it in `idleSleepSeconds`, `null` when the agent has none. The agent's idle sleep, the one its sandbox sleeps after, is its own when it has one, else that of the instance its sandbox is on (section 3.4), and the `Agent` shows it as `sandbox.idleSleepSeconds` (section 3.9). A change writes no event.

The shortest is 5 minutes, so that an agent does not sleep between the messages of one conversation, which would make each next message wait for a wake, and a file transfer that outlasts its hold is still covered by the idle sleep after it (263 §6.6). Every kind has the field; a deployment instance has it as `idle_sleep_seconds` in the file, with the same range and its kind's default, and every binary refuses to start with a value outside it (675 §4).

**How the gateway learns it.** The gateway decides the sleep and keeps both values in `gw_agent_lifecycle` (263 §3.7). The agent's own reaches it from the api: `CreateAgent` carries it when the create request sets it, and an update that sets or removes it calls `UpdateAgent` (263 §2.3), which the sleep decision uses at once. The instance's reaches it from the runtime, since the gateway knows nothing of instances: before it stages a wake (`StageWake`) and before it appends `agent.sandbox.recreated`, the runtime gives the gateway the idle sleep of the record's instance, its own or its kind's (`SetInstanceIdleSleep`, 263 §2.3), and keeps the value on the record. A changed instance value reaches an awake agent with the runtime's next operation on its record, its keepalive at the latest: when the instance's idle sleep differs from the record's, the runtime tells the gateway again. Until then the gateway decides the sleep with the value it was last given, while `sandbox.idleSleepSeconds` already shows the new one. The gateway uses the agent's own when it has one, else the instance's. It has no default of its own: an agent with neither value has no sleep check, and every wake gives the instance's first, so such an agent is not awake. The agent watch pushes a change of the agent's own value at once; a change of the instance's reaches the watch at its next check (263 §4.3).

**How the agent shows it.** The api computes `sandbox.idleSleepSeconds` itself, at every read of the agent, and does not take it from the gateway: the agent's own, else that of the instance in `sandbox.provider`: for a project instance, the `idleSleepSeconds` in its configuration from `api_things`, else its kind's default; for a deployment instance, its `idle_sleep_seconds`, which the api reads from the runtime. So a new agent and one that never woke show their instance's value, and a change of the instance's shows at the next read.

**Never.** With `0` no sleep check is ever due, and the agent stays awake; it is the default on SSH and the local provider. The runtime keeps its sandbox alive as for every awake agent. On E2B, runs still end, and the runtime still rotates each run before its end (263 §6.1): the sandbox is paused and resumed with its memory, its connections to the outside drop, and no event is written. On SSH and the local provider the processes keep running. `paddock server` still puts every local sandbox to sleep when it stops (section 7.3).

### 3.8 The addresses an instance reaches

A project chooses the address the runtime dials for its instance: the E2B `domain`, the InstaBox `endpoint`, the SSH `host` and `port` (section 7). The runtime runs inside the deployment's network, so an address a project chooses could reach what only the deployment should: the cloud's metadata service at `169.254.169.254`, the runtime's own host, or the deployment's internal services. And from the error a connection returns, a project could tell an open port from a closed one.

**What is blocked.** The runtime refuses to connect, for any instance, the project's or the deployment's, to an address in a blocked range:

- always: the link-local ranges `169.254.0.0/16` and `fe80::/10`, which hold the cloud metadata services; the other metadata addresses `100.100.100.200`, `fd00:ec2::254` and `fd20:ce::254`; the unspecified addresses `0.0.0.0/8` and `::`, which reach the local host; and the names `metadata` and `metadata.google.internal`, refused before they are resolved;
- besides those, the ranges the deployment lists in `runtime.provider_blocked_cidrs`, a list of CIDRs (675 §3.3). A value that is not a CIDR stops the start. It is empty by default, so a self-hosted deployment reaches loopback and private addresses: a machine on the same network as the server is a fair SSH instance. A hosted deployment lists loopback and the private ranges, `127.0.0.0/8`, `::1/128`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10` and `fc00::/7`.

An IPv4 address written as IPv6 (`::ffff:a.b.c.d`) is checked as the IPv4 address, and an IPv6 address with a zone as the address without it. The local server reads the same setting.

**Where it is checked.** On the IP address each connection is made to, at the moment it is made, after the name is resolved: a check of the name when the instance is created would not hold, since a name can resolve to another address later. It covers every connection the runtime opens for an instance: the E2B and InstaBox API calls and every redirect they follow, the WebSockets to the sandbox service through their port proxies, the E2B envd calls, and the SSH connection. Those connections use no HTTP proxy, so the address checked is the one connected to. A name that resolves to several addresses is connected to on an address that is not blocked, if it has one.

**The error.** A blocked connection fails before anything is sent, refused (section 4.6) with one message, `the deployment blocks connections to this address`, whether anything listens at the address or not, so it tells nothing about the address beyond its being blocked. It is never retried: the operation fails as with a refused key, a failed wake goes to the ops log, and a lost sandbox on the instance is not looked for again.

**The deployment's instances and the releases.** A deployment instance is opened by the same code as a project's, so its connections are checked the same way: an operator who points one at an address inside the deployment's network leaves that range out of `runtime.provider_blocked_cidrs`. The daemon releases come from `runtime.daemon_releases_url`, which only the operator sets, and are not checked.

### 3.9 The sandbox on the agent

paddock manages the sandbox: it creates it at the agent's first wake, wakes it when there is work or a sandbox operation (263 §6.2), puts it to sleep after the agent's idle sleep (section 3.7, 263 §6.3), and deletes it with the agent (263 §3.6). No route wakes it, puts it to sleep or changes it. A client reads it on the agent, `Agent.sandbox` (264 §3.1), and follows it with the agent watch (264 §4.4). Its operations are the recreate of a lost sandbox, with a deployment credential only, which on a sandbox that is not lost is `409 conflict(not_lost)` (263 §6.5), and the fork of its agent, which stops it and gives another agent's first sandbox a copy of its `/home/user` (509).

| Field              | Source                                                                                                                                                   |
| ------------------ | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `state`            | The runtime's record: `sleeping`, `awake` or `lost` (263 §6.1)                                                                                           |
| `provider`         | The instance the record names: the one the sandbox is on now (section 3.4)                                                                               |
| `scope`            | The scope of the instance in `provider`: `deployment` for one of the file's, `project` for one of the project's                                          |
| `holds`            | The daemon's `Work` reply while the sandbox is awake (263 §5.5); `null` while it is not awake, while the daemon cannot be asked, and in a list of agents |
| `idleSleepSeconds` | The agent's idle sleep: the agent's own `idleSleepSeconds`, else the idle sleep of the instance in `provider` (section 3.7)                              |

What is set on the agent is beside it: `sandboxProvider`, which the next create uses (section 3.5), and `idleSleepSeconds` (section 3.7).

### 3.10 Orphans

Deleting an agent never waits for its sandbox: the agent is deleted at once, and the runtime deletes its sandbox afterwards, in the background (263 §6.9). Until it has, the sandbox is an **orphan** of its instance. Most orphans last a moment. One lasts while the instance's provider cannot delete it: the machine of an SSH instance is gone or down, the instance's address is blocked (section 3.8), its key is refused or its account is at a limit. The runtime keeps the orphan until cleanup succeeds or the instance is removed. It retries temporary and uncertain failures with backoff: it cannot tell a machine gone for good from one down for maintenance (section 7.4). A confirmed blocker that requires an external change stops scheduled attempts (263 §6.9), not the protection of the machine.

**Where they are seen.** A project instance lists its orphans in `orphans`, each with the deleted agent's id and `lastError`, the error of its last delete, or `null` while none has failed since the agent's delete or the instance's last change. A deployment instance lists none: its orphans are its operator's. The ops logs alert at once when a delete needs an external change, and after three consecutive failures otherwise.

**How they end.**

- The provider deletes the sandbox, and the orphan is gone.
- A project instance's configuration update retries its orphans at once (section 3.6). After restoring access to the same machine or account, an owner can resubmit a configuration field with its existing value. A rename alone does not retry cleanup.
- Loading the deployment configuration at runtime startup retries blocked deployment deletes once (263 §6.9).
- Deleting the instance leaves its orphans where they are (section 3.5): paddock deletes nothing more on the instance and lists them no more. What is left is the owner's to remove: on E2B and InstaBox the sandbox in the account, on SSH, when the machine still runs, paddock's processes and the files the runtime wrote into `/etc/paddock`, `secrets.json` with the agent's secret values among them (section 7.4).
- A deployment instance the operator removes from the file leaves its orphans the same way.

An orphan reaches nothing of paddock's: once the agent is deleted, its credentials are refused everywhere (265 §5.4). It still holds a machine: an orphan on an SSH instance keeps another agent off it (section 3.5).

---

## 4. The provider interface

### 4.1 The methods

```go
// Provider is a provider instance as it was configured when it was opened
// (section 3.6). Every method may be retried: a retry after any error does
// no harm.
type Provider interface {
	// Create makes a sandbox from Image and returns its id. The same Key
	// gives the same sandbox.
	Create(ctx context.Context, req CreateRequest) (id string, err error)
	// List returns the ids of the instance's sandboxes whose metadata holds
	// every given key with its value.
	List(ctx context.Context, metadata map[string]string) (ids []string, err error)
	// KeepAlive keeps a running sandbox running, and says of any sandbox
	// what state it is in, when its run ends and how large it is.
	KeepAlive(ctx context.Context, id string) (Sandbox, error)
	// Resume makes the sandbox run.
	Resume(ctx context.Context, id string) (Resumed, error)
	// Pause stops the sandbox and keeps its disk.
	Pause(ctx context.Context, id string) error
	// Reboot ends the processes of a sandbox, running or paused, and keeps
	// its disk. A Resume follows it.
	Reboot(ctx context.Context, id string) error
	// Kill deletes the sandbox.
	Kill(ctx context.Context, id string) error

	// Check compares the paddockd installed in the running sandbox with
	// its release, and repairs it (section 7).
	Check(ctx context.Context, id string) error
	// Inject injects some or all of these credentials and secrets into the
	// running sandbox's requests, replacing every set given before, and
	// returns them with those marked Injected (section 5.2).
	Inject(ctx context.Context, id string, s Secrets) (Secrets, error)
	// Upload puts a file into the running sandbox for a script of RunRoot,
	// which removes it, and returns its path, a new one at every call. It
	// is closed to the sandbox's other accounts (section 4.3).
	Upload(ctx context.Context, id string, data []byte) (path string, err error)
	// RunRoot runs a shell script as root in the running sandbox.
	RunRoot(ctx context.Context, id, script string) (RunResult, error)

	// Connect returns a connection to `paddockd sandbox` in the running
	// sandbox. It ends with the provider.
	Connect(ctx context.Context, id string) (net.Conn, error)

	// Close ends what the provider holds open.
	Close()
}

type CreateRequest struct {
	Image    string
	Metadata map[string]string
	Key      string
}

type Sandbox struct {
	State    State  // running or paused
	Reported string // the provider's own state, verbatim
	// RunEnd is when the provider pauses the running sandbox whatever
	// the runtime does. Zero when the provider never does.
	RunEnd time.Time
	// The size, when the provider knows it.
	VCPUs, MemoryGiB *float64
}

type Resumed struct {
	// Env holds the variables the implementation adds to the daemon's
	// environment, each as NAME=value. One whose value is a path is added
	// only when the sandbox has that file.
	Env []string
	// The size, when the provider knows it.
	VCPUs, MemoryGiB *float64
}

type RunResult struct {
	ExitCode       int
	Stdout, Stderr string
}

// Secrets is everything the sandbox gets that the sandbox must not mint:
// paddock's own credentials and every secret of the agent (265 §4.2).
type Secrets struct {
	Credentials []Credential
	Bound       []BoundSecret
}

// Credential is one credential of machine identity (265 §5.4). It goes
// in Authorization: Bearer <token> to its host.
type Credential struct {
	Audience string // gateway or models
	Host     string // the host of the host set it is for (263 §6.2)
	Token    string
	// Injected is set by the provider when it adds the credential to the
	// sandbox's requests outside the sandbox.
	Injected bool
}

// BoundSecret is one secret of the agent. A plain secret has no Headers: it
// is a variable with its real value on every provider.
type BoundSecret struct {
	Name    string // the secret's name, which is its variable's name
	Value   string
	Headers []BoundHeader // one per host it is bound to
}

// BoundHeader is one host of a host-bound secret, with the agent's binding
// (265 §4.2) and the header value the runtime built from it.
type BoundHeader struct {
	Host     string
	Header   string // the header's name
	Auth     string // bearer, basic or raw
	Username string // the user name of a basic header
	// HeaderValue is the header's full value: Bearer <value>,
	// Basic <base64 of username:value>, or the value.
	HeaderValue string
	// Injected is set by the provider when it adds the header to the
	// sandbox's requests outside the sandbox.
	Injected bool
}

// Files is what the runtime writes into a sandbox (section 4.3).
type Files struct {
	Env     []string // for daemon.env; none leaves that file as it is
	Keys    string   // for runtime-keys
	Secrets Secrets
}

// Upload is the framework's one delivery into the sandbox: it has the
// provider inject what it can, and uploads one script that writes the
// files, the values not injected among them.
func (f Files) Upload(ctx context.Context, p Provider, id string) (path string, err error)

// Run is the script for RunRoot that runs the uploaded one and, only when
// that has ended well, the script then.
func Run(upload, then string) string
```

No other method exists, and the runtime never asks which kind a provider is. What differs between implementations is inside these methods.

### 4.2 Lifecycle

`KeepAlive` reports a sandbox as `running` or `paused`, with the provider's own state beside it in `Reported`. Every implementation maps the same way: `running` while the provider reports the sandbox running or on its way to running, `paused` for every other state the provider reports, a state it has not documented included. `paused` means the sandbox needs a `Resume` before `paddockd` can run in it, whoever paused it: the runtime, or the provider itself at the end of a run. The runtime resumes an awake record's sandbox that it finds paused (263 §6.1), so a sandbox the provider paused on its own comes back without any method that names the reason.

`RunEnd` is the end of the current run. A provider that ends runs pauses the sandbox itself at that time, however often it is kept alive, and the runtime rotates the run before it (263 §6.1). A provider that never does reports zero, and nothing is rotated.

`Resume` does whatever the implementation needs before a command can run in the sandbox: connect a paused VM, or nothing at all. It says nothing of a memory that was lost: the daemon finds a cold boot and records it (263 §5.4, `Hello`). On a running sandbox it changes nothing. A `Resume` that fails may leave the sandbox running, as when the answer of the provider is lost. During a wake, the runtime then pauses it again with `Pause` (263 §6.2), as it does when a later step fails, so `Pause` must succeed on a sandbox in any state, a paused one included. For an agent that is awake already, the start is tried again (263 §6.1).

`Reboot` ends every process paddock and the agent started, and keeps the disk, each implementation in its own way (section 7). The runtime then calls `Resume`, which makes the sandbox ready as after a pause.

### 4.3 The root channel

Before `paddockd` runs, the runtime checks its binary (`Check`), writes the files it reads at start and starts its supervisor (263 §6.2 steps 4 and 5):

- `/etc/paddock/daemon.env`, the daemon's environment: the agent's id, the gateway's daemon address of the host set, and the variables of `Resumed.Env`;
- `/etc/paddock/runtime-keys`, the runtime's public keys (265 §5.3);
- the credentials that are not injected and `/etc/paddock/secrets.json` (section 5.3);
- `paddockd supervise --wake=<n>`, or `paddockd restart --wake=<n>` when the daemon's restart is owed.

A sandbox that slept with its memory gets each part of it back when it is first touched. After a long sleep a request into it takes several times as long as in a sandbox that just ran, whatever it does. So a start asks for little, and lets nothing wait that need not wait: one script that writes all the files goes into the sandbox with `Upload` while the check runs, and one command of `RunRoot` runs that script and then starts the supervisor. The command waits for both. When the check fails, neither the script nor the supervisor runs.

The script holds secrets, so they are in no command line and no command's environment, which other processes of the sandbox could read. The upload is in `/etc/paddock/credentials`, which only root can enter, so nobody else reads it at any moment; InstaBox's is elsewhere (section 7.2). The shell reads the script whole and then removes it before anything else, with every upload that never ran. The script replaces each file whole: a reader sees the old content or the new, never a part. When it cannot write one, it ends with an error, and the supervisor is not started.

The implementations use the same channel for what they do inside their methods, such as the release check of section 7. "Root" is the account that owns paddock's directories (262 §6.1): root on a machine, and the developer on the local provider.

A command that prints more than 1 MiB on one stream has no result: `RunRoot` returns an error once the command has ended, and holds no more than that in memory.

### 4.4 The connection

The runtime reaches `paddockd sandbox` for sandbox access (263 §6.6). `Connect` returns one connection to it, over which the runtime runs gRPC, with a `sandbox` credential on every call (265 §5.5). How the connection is carried is the implementation's: a WebSocket through E2B's or InstaBox's port proxy, a forwarded channel of an SSH connection, a unix socket on the local machine.

The runtime opens one connection to a sandbox at the first call that needs it. It closes the connection once nothing has used it for 15 minutes, and opens a new one at the next call after it broke or closed.

### 4.5 Secrets

`Inject` takes the whole set at once: at every wake, at every renewal of the credentials, and whenever the agent's secrets change while it is awake (263 §6.2). For each credential and each bound header, the implementation either injects it or leaves it to be handed into the sandbox, and may do the one for some and the other for the rest; a plain secret's value is always handed in. After it returns, every injected one is added to the sandbox's requests. The script of section 4.3 then hands in the rest: `/etc/paddock/secrets.json` holds every value handed in and says, for each credential and header, whether it was injected; the daemon does the rest (section 5).

### 4.6 Errors

Three things can be wrong with a call, and they mean the same on every implementation:

| Error         | Meaning                                                                                                                                                                                                                                                             |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `ErrNotFound` | The provider answered that it has no such sandbox. Only a definite answer is this error: the loss proof rests on it (263 §6.5)                                                                                                                                      |
| `*Refused`    | The answer stays the same until somebody changes the configuration, the account, a release or the deployment: a key the provider does not take, an account at its limit, a `paddockd` version that is not published, an address the deployment blocks (section 3.8) |
| Any other     | Another try may help: no answer, a call that timed out and may have taken effect, a provider that is overloaded or fails. It is retried with backoff and never taken as a loss                                                                                      |

`Refused` has the sentence that people read, `Reason`, with the status of the answer, such as `the sandbox provider answered 402 Payment Required`, and `Field`, the field of the instance's configuration to look at, when one is known. The provider's own words are in the ops log only. A refused resume, wake or hung-daemon reboot stops automatic recovery (263 §6.1, §6.2, §6.7), and the ops log carries an alert.

A provider with an HTTP interface is read by the status of its answer, in one place for all of them: 404 is `ErrNotFound`; 408, 409, 425, 429 and everything outside 4xx may go better at another try; any other 4xx is refused, 401 and 403 with the field `apiKey`. An answer that is not the provider's own, such as a proxy's 404 without its body, or that says itself that another try may do, as E2B does with `Should-Retry: true`, is tried again, whatever its status is.

An implementation does not retry a failed call itself: the lifecycle retries the operation with its backoff.

---

## 5. Secrets and credentials

### 5.1 What is delivered, and who does what

Two kinds of value must reach the sandbox's requests without the agent minting them:

- **paddock's own credentials**: the gateway and model credentials of machine identity, signed tokens of the runtime, each for one audience and the host of that audience in the sandbox's host set (265 §5), each sent as `Authorization: Bearer <token>`;
- **the agent's secrets**: each a value, and for a host-bound secret, for each of its hosts, the header it goes in. A plain secret, one without hosts, is an environment variable with its real value on every provider (265 §4.2).

Backends differ in what they can do with these: E2B can add a header to one sandbox's requests outside the VM, while an SSH machine has nothing between the agent and the internet. So delivery has three layers, each doing one thing, and this is the whole of it:

- **The framework defines what a secret is**, once, in 265 §4.2: its name, its value, and for a host-bound secret its hosts, each host's header, `auth` (`bearer`, `basic` or `raw`) and the `username` of a `basic` header, and the limits. The runtime issues the credentials, reads the agent's secrets (`GetSandboxSecrets`), builds each header's value, and gives the whole set, bindings included, to the provider (`Inject`). It never decides which value is injected.
- **The provider injects what it can**, and reports for each credential and each bound header whether it did (section 5.2). The framework hands every other value into the sandbox, in the same way on every provider (section 5.3).
- **The daemon does everything inside the sandbox**, driven only by what `/etc/paddock/secrets.json` says (section 5.3). It never asks which provider runs it, and decides nothing from whether a file exists.

### 5.2 Injected or handed in

For each credential and each bound header, the provider decides between two things:

- it **injects** it: its network path outside the sandbox adds the header, with the real value, to the sandbox's HTTPS requests to the host. The value never enters the sandbox;
- or the value is handed into the sandbox, where the daemon makes it usable (section 5.3).

The choice is per credential and per header, not per provider, and a provider may mix the two: one whose network path can add headers for a limited number of hosts per sandbox injects the headers of those hosts and has the rest handed in. E2B injects every credential and every header (section 7.1). InstaBox, SSH and the local provider inject none (sections 7.2 to 7.4). A plain secret has no header, so on every provider its value is handed in.

### 5.3 The sandbox's side

**The files.** Values get into a sandbox in one way on every implementation, the framework's `Files.Upload` (section 4.1), so no implementation writes files of its own. Its script writes each credential not injected into `/etc/paddock/credentials/<audience>`, then replaces `/etc/paddock/secrets.json`, then removes every other file of `/etc/paddock/credentials`, the one of a credential that is now injected among them. Every file is root-owned and readable by root only. `secrets.json` holds every credential and every secret, with the binding of each header and whether it was injected:

```json
{
  "credentials": [
    { "audience": "gateway", "host": "gw.example.com", "injected": false },
    { "audience": "models", "host": "models.example.com", "injected": false }
  ],
  "secrets": [
    {
      "name": "GH_TOKEN",
      "value": "<the real value, or the placeholder>",
      "hosts": [
        { "host": "api.github.com", "header": "Authorization", "auth": "bearer", "injected": false },
        {
          "host": "github.com",
          "header": "Authorization",
          "auth": "basic",
          "username": "x-access-token",
          "injected": false
        }
      ]
    },
    { "name": "OPENAI_API_KEY", "value": "<the real value>", "hosts": [] }
  ]
}
```

A secret's `value` is its real value when it is plain or one of its headers is not injected, and its placeholder (265 §4.2) when it has headers and every one is injected. A credential's token is never in `secrets.json`: one not injected is in its own file, and an injected one is nowhere in the sandbox.

**What the daemon does.** The same on every provider, from the file alone:

- **Every credential** not injected: the daemon reads its file at every call to the gateway or the model endpoint, and sends `Authorization: Bearer <token>`. For an injected one it sends a placeholder, which the provider replaces on the way out.
- **Every secret**: the daemon sets its variable to `value` for the harnesses, the setup script, the inbox functions and every command they run, before each of them starts (262 §6.11). In an MCP server entry, where the api has put the secret's placeholder for each `${secrets.X}` (265 §4.2), it puts `value` in the placeholder's place before the harness opens. Where every header is injected, `value` is the placeholder itself, so this is one path on every provider.
- **A `basic` `Authorization` header not injected**: the daemon configures a git credential helper for the harnesses, the setup script, the inbox functions and every command, which answers `username` and `value` for `https://<host>`. git over HTTPS then works as it does where the header is injected.
- **A `bearer` or `raw` header not injected**: nothing adds it. A program that uses the secret reads its variable and sends it itself (section 5.4).
- **An injected header**: nothing; the provider adds it.
- **Model requests**: every harness uses the daemon's model forwarder (section 6).

So every implementation delivers every secret, and what users see differs only where a value is not injected.

### 5.4 Differences users see

The agent's directory, the API and sandbox access (section 2) are the same on every implementation, and so is a plain secret: its real value is in the environment of the harness and of every command, so the agent can read it, and a prompt-injected agent can copy it out. Whether to bind a secret to hosts is the developer's choice (265 §4.2). Users see four differences, and the docs state them for each kind:

- **Host-bound secrets.** Where a secret's header is not injected, on InstaBox, SSH and the local provider, the agent can read its value: it is in the environment of its harness and of every command it runs, and in its MCP servers' configuration. A prompt-injected agent can copy it out (265 §2.3). On E2B it cannot, because the value never enters the sandbox.
- **Who sends a bound header.** An injected header is added to every request to its host, whatever program sends it. Where a header is not injected, git over HTTPS still gets a `basic` header's value from the daemon's credential helper, but a `bearer` or `raw` header is sent only by a program that reads the secret's variable and sends it itself, as most API clients do with a token in their environment.
- **Root and paddock's credentials.** Where the sandbox user has passwordless `sudo`, on E2B, InstaBox and SSH, the agent can become root. Where a credential is not injected, on InstaBox and SSH, root can read it in its file (section 5.3), good for one service as this agent until it expires (section 5.5); on E2B there is none to read. On the local provider the agent runs as the developer and can read them.
- **Processes across a sleep.** Where a pause keeps the sandbox's memory, on E2B and InstaBox, a PTY, a running command and a harness waiting on a question carry on when the sandbox wakes. On SSH and the local provider a pause stops every process: each wake is a cold boot, which ends every PTY and command and interrupts a turn that slept waiting on a question (263 §6.7). So their agents sleep only when an instance or an agent sets an idle sleep (section 3.7).

### 5.5 Every credential expires

Every credential of machine identity carries an expiry on every implementation, with the lifetimes of 265 §5.4, and every service that checks one refuses a credential without it. The runtime issues them again at half the shortest lifetime while the sandbox is awake, every 30 minutes, and delivers them with the agent's secrets (263 §6.2). A credential not injected is read from its new file at the next call; an injected one is carried by the next connection.

### 5.6 What the api refuses

An agent may move to another provider instance later (section 3.5), so the api holds the rules of every implementation, E2B's included, for each host-bound secret, at the agent's create and at a set (265 §4.3):

- the limits of 265 §4.3 on hosts, headers and values;
- no secret bound to a host of paddock's own credentials, which the runtime names to the api (`GetReservedHosts`, 263 §2.3).

A plain secret has none of these rules. Nothing else is refused because of the provider: every implementation delivers every secret.

---

## 6. The model forwarder

A harness can outlive both a model credential and a connection to the model endpoint. On every provider the daemon owns the upstream connections for every harness. This lets it use renewed credentials (section 5.5) and retire its own connection pool on a resume (262 §6.2), without closing connections of other programs.

The daemon's tool server (262 §6.11) serves `/models/<session>/` beside `/mcp/<session>`. The harness gets that route on `127.0.0.1` and the session's tool-server token, not the model credential. The forwarder accepts requests only for a live session of the daemon with that session's token. It sends them only to the model endpoint of the sandbox's host set (263 §6.2), never to a host supplied by the caller or a redirect. It streams the response, passes on refusals and does not replay requests.

The forwarder removes `X-Api-Key`, keeps `Paddock-Session` (263 §6.2), and replaces `Authorization` according to the `models` mark in `secrets.json` (section 5.3). For an injected credential it sends `Bearer placeholder`; the provider replaces the header outside the sandbox. Otherwise it reads `/etc/paddock/credentials/models` at each request and sends `Bearer <credential>`.

---

## 7. The implementations

Each implementation section says how the kind is configured, with the fields of its instance's `config` beside `idleSleepSeconds` (section 3.7); a field without a default is required. It says what a sleep means on the kind, with its default idle sleep, and how its methods resume, pause and reboot the sandbox, carry the root channel and the connection, and deliver secrets.

Three implementations install `paddockd` from releases and share one **release check**, their `Check`, which the runtime runs at every start of a sandbox, before the supervisor starts (section 4.3, 265 §7.3). The check verifies only the version that `/opt/paddock/bin/current` links to. It never changes that link or selects a version from the gateway's self-update setting: to another version the daemon moves by itself, also when the gateway refuses the one that it has (262 §6.10).

The check compares the SHA-256 of `/opt/paddock/bin/<version>/paddockd` with that of `<runtime.daemon_releases_url>/<version>/paddockd` (675 §3.3). It keeps the published hash per version and downloads the same release again on a mismatch, so a release published again under the same version is the one it installs. If the binary is missing or still differs, the check uploads the download, stops every process started from `/opt/paddock/bin`, copies the upload beside the installed binary as root, verifies the copy against the download's SHA-256 and moves it over the installed binary. A copy that fails verification is removed and the method fails with a retryable error.

A link that names no version or a 404 fetching the release, for verification or repair, is refused (section 4.6). On a 404 the check stops no process and writes nothing. The error names the version to restore and the configuration key for the release store, not its URL or the response body. The wake fails for good (263 §6.2): after the operator restores access to that version, a new wake request after the backoff checks it again. A temporary download failure, such as a 5xx response or no answer, fails the check too, but the wake is retried with backoff.

### 7.1 E2B

E2B runs each sandbox as a VM, and can pause it with its memory. It injects every credential and every bound header (section 5.2).

| Field    | Meaning                                                                     |
| -------- | --------------------------------------------------------------------------- |
| `apiKey` | The E2B API key. Secret: never returned                                     |
| `domain` | The E2B domain, from which the E2B API's address follows. Default `e2b.app` |
| `image`  | The E2B template paddock's base image is built as                           |

- **Configuration.** The fields above; a deployment instance writes them as `api_key`, `domain` and `image` (675 §5.3).
- **Create.** With `secure: true`, so that `envd`, E2B's agent in the VM, refuses every call without the sandbox's access token, and with paddock's metadata. A create retried with the same key finds the sandbox by its metadata.
- **Resume.** `POST /v2/sandboxes/{id}/connect`, which resumes the sandbox with its memory. When it can only boot from disk (`envd` unresponsive, or a 409 for an unresponsive guest), it connects with `memory: false`. `Env` holds `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE` and `SSL_CERT_FILE`, set to `/etc/ssl/certs/ca-certificates.crt`, so they are added only when that file exists in the sandbox (section 4.1, 265 §4.3).
- **Pause and Reboot.** Pause runs `sync` in the sandbox, so its writes reach its disk, and then E2B's pause, which keeps the memory as a snapshot. So a sandbox that is later booted from its disk, such as the source of a fork that slept (509 §3) or one whose guest no longer responds, has everything it wrote. A sandbox whose `sync` fails or takes longer than 30 seconds is paused all the same. A paused sandbox that was resumed and reached its timeout without a new pause reverts to the snapshot it was resumed from, which the wake number finds (263 §6.4). Reboot is Pause, then a connect with `memory: false`, which boots the sandbox from its disk. A sandbox that E2B paused by itself had no `sync`: one that is forked before the runtime has noticed the pause can lose what it wrote in the 30 seconds before it.
- **Sleep.** A sleep keeps the sandbox's memory, and E2B bills no compute for a paused sandbox. The kind's idle sleep is 600 seconds (section 3.7).
- **KeepAlive and the run end.** KeepAlive extends E2B's timeout. E2B ends each run at a limit of its plan, an hour on the Hobby tier, however often the timeout is extended, and then pauses the sandbox with its memory: `RunEnd` is that end. E2B answers "not found" to a keepalive of a sandbox it paused at its run's end, so KeepAlive then looks the sandbox up: paused, it reports `paused`; running, the call fails and is tried again; absent from the lookup too, it is `ErrNotFound`.
- **Root channel.** `envd`'s process and file calls as root, with the access token, which the provider keeps in memory only. `envd` writes a file readable for everybody, so `Upload` first makes the directory that only root can enter.
- **Connection.** E2B's port proxy, which passes WebSockets but not HTTP/2: a WebSocket to the URL of port 7780 carries the connection. `paddockd sandbox` listens on `:7780`.
- **Secrets.** E2B's network rules, with literal values in each sandbox's own rules, the header values built by paddock, the full set written at once, while the sandbox runs (265 §4.3). The rules survive a pause. Every credential and header is marked injected, so `secrets.json` holds placeholders for the host-bound secrets and the real values of the plain ones only, and no credential file exists.
- **Hosts.** A rule sets one value of `Authorization` for every request to its host. So the gateway's daemon address and the model endpoint each need a host of their own, neither of them the host of the public API. The daemon dials TLS only on port 443, and E2B adds headers only to TLS, so the daemon address uses port 443. The E2B implementation refuses its instance, so the runtime does not start, when it uses another port; `Inject` is refused, so the wake fails, when the model endpoint shares its host, or a bound secret names a credential's host.

### 7.2 InstaBox

InstaBox runs each sandbox as a VM. Its egress injection uses secrets shared by the whole organization, which cannot hold one sandbox's own value, so it injects nothing (265 §4.5).

| Field      | Meaning                                                           |
| ---------- | ----------------------------------------------------------------- |
| `apiKey`   | The InstaBox workspace key. Secret: never returned                |
| `endpoint` | The InstaBox API's `https` URL. Default `https://api.instabox.sh` |
| `image`    | The InstaBox snapshot of paddock's base image                     |

- **Configuration.** The fields above; a deployment instance writes them as `api_key`, `endpoint` and `image` (675 §5.3).
- **Create.** A machine of its `image` snapshot's size, with no maximum run time and no idle pause. A create whose plan imposes either fails and deletes the machine. `RunEnd` is always zero.
- **Resume.** InstaBox's resume.
- **Pause and sleep.** Pause is InstaBox's suspend, which keeps the machine's memory, and InstaBox bills no compute for a suspended machine. The kind's idle sleep is 600 seconds (section 3.7).
- **Reboot.** InstaBox has no boot from disk, so Reboot resumes the machine when it is suspended, and kills every process in it through InstaBox's exec call. This is only for InstaBox's own VMs, which run nothing but the agent.
- **Root channel and connection.** InstaBox's exec call as root; its port proxy carries the connection as on E2B. InstaBox writes files as the sandbox user, so an upload is a file in `/tmp` that this user can read too, and nobody else but root; with its passwordless `sudo` it can read root's files as well (265 §7.1).
- **Secrets.** Every value handed in (section 5.3). The sandbox user has passwordless `sudo` (265 §7.1), so the agent can read paddock's credentials as well as its secrets.

### 7.3 Local

The local provider runs each sandbox as a directory and a set of processes of the developer's own user, under `paddock server` (265 §8.3). Nothing outside it sees its requests, so it injects nothing.

- **Configuration.** Only `idle_sleep_seconds` (section 3.7). It is only ever a deployment instance of `paddock server`, whose starter file lists one, `local`, as the default (675 §7.1).
- **Paths and root.** Every path in a sandbox is under the sandbox's directory, and the daemon runs with that directory as its root (262 §6.1). The root channel runs scripts and writes files as the developer, there, with the server's own `paddockd`. There is no release check: the server's binary is the one it runs.
- **Asleep.** The supervisor, the daemon and the sandbox service each hold a lock file that names their process. A local sandbox is asleep when nobody holds one of the three, and Pause, Reboot and Kill return only then. They ask the supervisor to end, which ends the two others first. Whoever still holds a lock is killed with every process under it: a supervisor after 5 seconds, and at once a process that runs without one, as the sandbox service of a fork's source does (509 §3). When a lock is held even so, the call fails, so no agent is recorded as asleep while its sandbox runs.
- **The tool server.** The daemon's tool server (262 §6.11) takes a free loopback port at every start, because another program of the machine may have the one of an earlier start.
- **Resume and KeepAlive.** Resume has nothing to start: the processes start with `paddockd supervise`, and the daemon records the boot from disk itself. KeepAlive reports a sandbox whose supervisor does not run as `paused`, so one whose processes died while it was awake is resumed (section 4.2). `RunEnd` is always zero. When `paddock server` stops, it first puts every local sandbox to sleep (263 §1.3), and what asks for a wake from then on wakes it at the next start (263 §6.2).
- **Sleep.** A sleep stops the sandbox's processes and saves nothing: the developer's machine stays on. The kind's idle sleep is `0`, never (section 3.7), so a local agent sleeps only when `paddock server` stops, or after an idle sleep its instance or the agent sets.
- **Connection.** A unix socket in `paddock` under `$XDG_RUNTIME_DIR` on Linux, else in `/tmp/paddock-<uid>`, a directory of the developer alone. It is not in the sandbox's directory, whose path may be longer than a socket's may be (103 bytes on macOS).
- **Secrets.** Every value handed in (section 5.3). The agent runs as the developer and can read them, as it can read everything else of the developer's.

### 7.4 SSH

The SSH provider runs an agent's sandbox on a machine a project provides and keeps on: a VM or a server of its own, reached over SSH, often with a disk far larger than a hosted sandbox has. An SSH instance is one machine, and holds one sandbox: only one agent that is not deleted names it at a time (section 3.5). The machine may run other things: the provider touches only paddock's processes and the agent's. Nothing between the machine and the internet is paddock's, so it injects nothing.

**Setting a machine up.** The machine runs Debian 12 or Ubuntu 22.04, or newer, because paddockd needs git 2.34. The operator runs `deploy/ssh/setup-machine.sh` on it once, as root, and again to upgrade. When apt has an older git, the script stops before it changes anything. Else it gives the machine what paddock's base image gives a hosted sandbox:

- the packages, Node.js and the pinned harnesses of the base image;
- the account `user`, with its home `/home/user`, which runs the sandbox service, the harnesses and every command they run, with passwordless `sudo`, as in an E2B sandbox;
- paddock's directories owned by root, and `paddockd` installed as `/opt/paddock/bin/<version>/paddockd` with `/opt/paddock/bin/current` linking to it;
- a login account for the runtime, other than `user`, with the runtime's public key in its `authorized_keys` and passwordless `sudo`.

It prints the machine's host key, which goes into the instance's configuration.

**After a failed fork.** Deleting the sandbox does not empty `/home/user`, so a fork onto an SSH instance that fails leaves its partial copy there, and a later fork onto that instance is refused with the path named until the machine's owner empties `/home/user` (509 §6, §9).

**Configuration.**

| Field        | Meaning                                                                                                   |
| ------------ | --------------------------------------------------------------------------------------------------------- |
| `host`       | The host name or address the runtime dials                                                                |
| `port`       | The SSH port. Default 22                                                                                  |
| `user`       | The login account                                                                                         |
| `privateKey` | The private key the runtime logs in with, in OpenSSH format. Secret: never returned                       |
| `hostKey`    | The machine's host key, as `setup-machine.sh` prints it. The runtime refuses a machine that shows another |

**The root channel.** A command runs over an SSH session as the login account, through `sudo -n` unless that account is root. `Upload` sends the file on a command's standard input.

**The SSH connection.** An operation logs in at its first call to the machine and closes the connection when it ends. The connection to the sandbox service (section 4.4) has an SSH connection of its own, for as long as it is open. A connection that breaks is dialed again by the next call that needs it. A machine that does not answer a keepalive, sent every 30 seconds, within 15 seconds has its connection closed.

The daemon's own traffic, its stream to the gateway, the harnesses' turns and their model calls, never uses this connection: the daemon reaches its services directly (below), so a broken connection does not stop a running turn. The renewal of the credentials needs it, though. When the machine cannot be reached for so long that the gateway credential, which lives an hour (265 §5.4), expires, the gateway refuses the daemon until a renewal succeeds. Every provider call that fails meanwhile is tried again, and none is taken as a loss.

**The connection.** `paddockd sandbox` listens on `127.0.0.1:7780` only, so nothing else on the network reaches it: `Resumed.Env` sets `PADDOCK_SANDBOX_ADDR` so. `Connect` opens a forwarded channel of the machine's SSH connection to that address.

**The sandbox on the machine.** The sandbox is the machine's disk and paddock's processes on it, under an id the provider records in `/etc/paddock/sandbox.json` with the sandbox's metadata.

- **Create** clears paddock's own state on the machine, `/var/lib/paddock` and the files the runtime writes into `/etc/paddock`, records a new id derived from the request's key, and returns it. A retry with the same key finds its id recorded and returns it. Create is refused while the machine records another sandbox: an instance holds one at a time.
- **KeepAlive** reports the sandbox `running` while paddock's supervisor runs on the machine, and `paused` otherwise; `RunEnd` is always zero. A machine the operator rebooted is therefore resumed by the runtime when its record is awake (section 4.2). **List** returns the recorded sandbox when its metadata matches.
- **Resume** only makes sure that the machine records the sandbox; the daemon records the boot from disk itself.
- **Pause, Reboot and Kill** stop every process started from `/opt/paddock/bin` and every process of `user`. Nothing else is stopped: not `sshd`, not the login account's sessions, not the machine's other processes. The machine is never rebooted, and InstaBox's way of killing every process is never used. Kill also removes the files the runtime writes into `/etc/paddock`, the agent's credentials and `secrets.json` among them, and then `/etc/paddock/sandbox.json`, so a deleted agent's credentials and secret values do not stay on the machine. It leaves the machine and its disk, `/home/user` and `/var/lib/paddock` included.
- **Sleep.** A sleep is Pause: it stops every process of the sandbox, and saves nothing, since the machine stays on and its owner pays for it all the same. The kind's idle sleep is `0`, never (section 3.7); an agent on an SSH instance sleeps only after an idle sleep its instance or the agent sets.

**Loss and recreate.** A sandbox is not found only when the machine answers and records no sandbox of that id: it was set up again from scratch, its record was removed, or the instance's configuration now reaches another machine (section 3.5). A machine that does not answer, refuses the connection or the login, or times out is tried again, however long that lasts: a machine that is down for maintenance is not lost. A host key that differs from the configured one is refused (section 4.6). So a loss on SSH means the machine is there and paddock's sandbox on it is not. A recreate on the same instance kills what is left and creates a new sandbox on the same machine: paddock's state starts anew and every session opens a new conversation (263 §6.5), while the files in `/home/user` stay as they are.

**Secrets.** Every value handed in (section 5.3). `user` has passwordless `sudo`, so the agent can read paddock's credentials as well as its secrets' values (section 5.4). Passwordless sudo for `user` is accepted for a machine that serves one agent, as on E2B and InstaBox (265 §7.1).

**The network.** The daemon on the machine reaches the gateway at its daemon address and the model endpoint directly, with the credentials from its files.

---

## 8. Testing

- **The interface.** One conformance suite runs against each implementation's fake and, behind a build tag, against the real backend: a create retried with its key returns one sandbox; `ErrNotFound` only for a sandbox that is gone, and another try for an unreachable backend; a resume of a paused sandbox makes it ready for `paddockd supervise`; a reboot of a running and of a paused sandbox keeps what was written right before; an upload is closed to other accounts and gone once its script has run, well or not, and what follows a script that failed does not run; each file of section 4.3 is replaced whole, with its owner and its mode; a new set of credentials and secrets replaces the whole set; `Connect` reaches the sandbox service.
- **A start's one command.** A check that fails keeps the script and the supervisor from running until a later one has ended well, and so does a repair until it is done. No command names a credential or the value of a secret.
- **Instances.** A created instance's configuration is sealed and opens only for its own row; no route returns `apiKey` or `privateKey`. Creation refuses `local` and an unknown kind, a required field left out, an unknown field and a value out of range, each with its `details.field`. `PUT` keeps the fields left out, refuses another `kind`, and accepts a change of every `config` field while a sandbox lives on the instance; after a change that points the instance at another backend, the instance's sandboxes are proven lost; a change undone within the loss proof loses nothing, and one undone after it leaves each lost sandbox lost until a recreate. `DELETE` is refused while an agent that is not deleted names the instance or has its sandbox on it, a lost one included, and succeeds while only orphans are on it, which are then listed no more and dropped by the runtime's next attempt. A project with an instance is `409 conflict(project_not_empty)`, and its instance stays. A name is required at creation; a second instance of the same name in a project is `409 conflict(name_exists)` at create and by `PATCH`, while another project may use it; a rename reads back from get and list and does not reach the runtime. The deployment's instances are listed with `scope: "deployment"`, without secret fields, and `PATCH` and `DELETE` of one are `403`; an instance of another project is `404` by id and `400` as an agent's `sandboxProvider`. A second agent on an SSH instance is `409`, at create and by update, also while a deleted agent's orphan is on it, with the orphan's last error or its delete in progress in the message and nothing stored; two such requests at once let at most one through. A sandbox is created on the agent's instance, else the deployment's default instance, and stays there when the agent names another, until a recreate; each call goes to its record's instance; the runtime refuses to start with a record on a deployment instance that its file does not list, or lists with another kind, and starts with a record on a project's instance that is gone. After a configuration change, the next operation of every runtime process uses the new configuration, and one already running finishes with the old; a change whose transaction fails leaves the providers' configuration as it was.
- **Orphans.** A deleted agent's sandbox on a provider that does not answer is listed in its project instance's `orphans` with the error, and in a get and a list alike; a change of the instance lists it with `lastError` `null` and retries it at once; once the provider answers it is gone; a deployment instance lists none.
- **Blocked addresses.** The always-blocked ranges and names are refused with no setting; a listed range is refused and an address outside every range is reached; a name that resolves to a blocked address, an IPv4 address written as IPv6 and an IPv6 address with a zone are refused; a redirect to a blocked address is refused; a blocked connection is refused, with the same message for a listening port and a closed one. An SSH instance on `127.0.0.1` with `127.0.0.0/8` listed fails its wake with that message, and the machine runs nothing.
- **Idle sleep.** An agent sleeps once quiet for its instance's idle sleep, not before, and for its own when it has one, set at create or by an update; `null` in an update brings back the instance's; a change of the agent's own reaches an awake agent by its next keepalive and the agent watch at once; an agent value outside the range is `400` with `details.field` `idleSleepSeconds`; with `0` it never sleeps, and on a fake that ends runs it is still rotated; a change of the instance's value reaches an awake agent on it by its next keepalive and the agent watch at its next check; an agent the gateway was never told of has no sleep check; an instance created without `idleSleepSeconds` stores none and shows its kind's default, 600 on E2B and InstaBox and `0` on SSH, and its agents sleep after it; `null` in an instance's update removes its own and brings back its kind's; a deployment instance takes its `idle_sleep_seconds`, else its kind's, `0` on local, and the runtime refuses to start with a value out of range.
- **Lifecycle on every kind.** The lifecycle cases of 263 §10 run against a fake of each kind, the run end and the rotation against a fake that reports one.
- **The agent's sandbox.** `Agent.sandbox` gives the record's state and instance and the agent's idle sleep, its own over its instance's: an agent on an instance reads the instance's value from its create on, before any wake, and a change of the instance's at the next read; an agent on a deployment instance reads that instance's `idle_sleep_seconds`, not a default of its own; after a change of `sandboxProvider`, `sandboxProvider` names the new instance and `sandbox.provider` the old one until a recreate. A recreate of a sandbox that is not lost is `409 conflict(not_lost)`, and no route wakes or sleeps a sandbox.
- **Delivery.** On E2B, the cases of 265 §11, and `secrets.json` marks every credential and header injected and holds only placeholders and the plain secrets' values. On every kind a plain secret is a variable with its real value, listed in `secrets.json` with no hosts. With values not injected: the credential files and `secrets.json` are root-only and replaced at each renewal; the daemon's next call carries the new gateway credential; a bound secret's variable and its MCP entries hold its value; a `git push` over HTTPS to a `basic` host succeeds through the credential helper. A fake that injects some headers and hands in the rest gets each handled as its mark says, and a secret with one header not injected holds its real value. The daemon acts on the marks alone: a credential file marked injected is not read. Every service refuses a credential without an expiry.
- **The forwarder.** Each harness calls `/models/<session>/` and receives a streaming response. A request with another session's token, or none, is refused. The upstream request carries the current file credential or the placeholder for injection. A resume retires only the forwarder's upstream pool, without interrupting an active stream.
- **SSH.** Against an in-process SSH server: a command as root and through `sudo`, an upload cut short as an error, a forwarded channel, a pinned host key refused when it differs, a changed `hostKey` pinned from the next connection with the old key then refused, an unreachable machine tried again, a broken connection dialed again by the next call, one connection until the provider is closed, a running turn unaffected while the connection is down. A create retried with its key, a second create refused while a sandbox is recorded, a machine with no record as `ErrNotFound`, a kill that removes the runtime's files in `/etc/paddock` and keeps `/var/lib/paddock` and `/home/user`. End to end, on a throwaway VM set up by `deploy/ssh/setup-machine.sh`: a wake, a sleep, a reboot that leaves `sshd` and the login account's processes running, a kill that removes the agent's credentials and `secrets.json` and leaves `/home/user`, a recreate on the same machine, sandbox access through the forwarded channel, and the sandbox service unreachable from outside the machine.
