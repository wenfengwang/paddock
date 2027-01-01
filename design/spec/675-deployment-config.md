# paddock deployment configuration (675)

## Contents

1. Purpose and scope
2. The file
3. The keys
4. Validation and start
5. Deployment providers and project providers
6. The model endpoint
7. `paddock server`
8. Security
9. What is not configuration

---

## 1. Purpose and scope

### 1.1 What this document covers

A paddock deployment runs three services, the api, the gateway and the runtime (263 §1), and the model endpoint that every harness calls its models through (section 6), either as separate processes on a cluster or together in one `paddock server` process. Each needs to know where it listens, where the others are, how the outside reaches it, which database it uses, the keys it signs, verifies and seals with, and the model vendors and sandbox backends the deployment offers every project.

All of that is one file per deployment, `paddock-server.yaml`. No service reads an environment variable for its settings, and no other paddock file. An api binary built with a deployment's own auth plugin reads that plugin's configuration as the plugin decides (371 §4.2). This document says:

- what the file is, where a binary finds it and how it is protected (section 2);
- every key, its type, its default, whether it is required and which service reads it (section 3);
- how every binary checks the file when it starts, and what it reports (section 4);
- the model providers and sandbox provider instances the file gives every project, beside those a project adds over the API (section 5);
- the model endpoint, which serves both (section 6);
- what `paddock server` writes for a new home, how it starts, and how it serves remote sandboxes (section 7);
- the security rules that follow from one file holding every secret (section 8);
- the values that stay outside the file (section 9).

"261" to "265", "371", "395" and "529" below are the other documents of `design/spec/`.

### 1.2 Terms

| Term                | Meaning                                                                                                                                                       |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| The file            | `paddock-server.yaml`, the deployment's configuration (section 2)                                                                                             |
| Service section     | The section of the file named after one service, `api`, `gateway`, `runtime` or `models`, which holds that service's addresses                                |
| Origin URL          | A URL of a scheme and a host, with an optional path prefix, never ending in `/v1` (section 3.2)                                                               |
| Deployment provider | A model provider in `models.providers` or a sandbox provider instance in `sandbox.providers`: configured in the file and offered to every project (section 5) |
| Project provider    | A model provider or a sandbox provider instance a project adds over the API (264 §3.2, 395 §3.5), offered to that project only                                |
| Remote kind         | A sandbox provider kind whose sandboxes run on another machine: `e2b`, `instabox` and `ssh`. `local` is the only other kind                                   |

---

## 2. The file

### 2.1 What it holds

A deployment's settings fall into kinds that change at different times and are changed by different people. Only the first kind is in the file:

| Kind                                                                                                           | Where it lives                          | Examples                                                                                                                                        |
| -------------------------------------------------------------------------------------------------------------- | --------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| Deployment configuration: where the deployment runs, its identity and keys, the providers every project shares | The file                                | Listen, internal and public addresses, the database, the signing and sealing keys, `models.providers`, `models.catalog`, `sandbox.providers` |
| Runtime configuration: what users add and change while the deployment runs                                     | The API, stored in the database         | A project's model providers and sandbox provider instances, an agent's idle sleep and config, secrets, templates                                |
| Tuning values nobody sets                                                                                      | Constants in the code                   | Timeouts, retries, retention periods, function limits, the default idle sleep (section 9)                                                       |
| What paddock passes between its own parts                                                                      | Internal files and process environments | The files the runtime writes into a sandbox, the environment the daemon gives a harness (section 9)                                             |

A tuning value that nobody sets, and whose default serves every deployment, is a constant and not a key. A key can be added later without conflicting with anything here.

### 2.2 One file for every service

Every paddock binary of a deployment reads a file of the same schema: the api, the gateway, the runtime, the model endpoint (`paddock models serve`) and `paddock server`. Each service's file carries only the keys of `keys` its role reads: the api `keys.token`, `keys.encryption` and, with the default auth plugin, `keys.deployment_secret`; the gateway `keys.runtime_public`; the runtime `keys.runtime`; the model endpoint `keys.encryption` and `keys.runtime_public`; `paddock server` `keys.token`, `keys.runtime`, `keys.encryption` and `keys.deployment_secret`.

- **Each value is written once.** A service's own addresses are in its own section, and every other service that needs them reads them from there: the gateway dials the runtime at `runtime.internal_addr`, and so does the api. No value has a second name.
- **The services already share one trust domain.** They share the database's credentials, the runtime reads the agents' secret values in the clear, and the model endpoint opens the project providers' keys. A schema per service would add rendering steps and isolate nothing (section 8.1).
- **Only the runtime holds the runtime's signing key.** The gateway and the model endpoint only verify the runtime's machine credentials, so their files can carry the runtime's public keys, `keys.runtime_public`, in place of the seeds of `keys.runtime` (section 3.2). On a cluster the Secrets of the gateway and the model endpoint hold that form of the file.

The file is named `paddock-server.yaml`. `paddock.yaml` lists what is on in an agent's directory or a template (351 §2.2, 264 §9.1), which is a different thing.

### 2.3 Format

YAML, with keys in `snake_case`, grouped in sections. A list is a YAML list, never a string of values separated by commas or spaces.

### 2.4 How a binary finds it

Every binary takes one flag, `--config PATH`, and nothing else locates the file.

| Binary                                                                         | Default of `--config`                                                                      |
| ------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------ |
| The hosted binaries: the api, the gateway, the runtime, `paddock models serve` | `/etc/paddock/paddock-server.yaml`                                                         |
| `paddock server`                                                               | `<home>/paddock-server.yaml`, where `--home` is the server's home, `~/.paddock` by default |

### 2.5 It is a secret

The file holds the database's credentials, every signing and sealing key and the providers' API keys, so the whole file is treated as a secret:

- on a cluster it is a Kubernetes Secret, mounted read-only at `/etc/paddock/` for the service's user and group only, such as with `defaultMode: 0440` and the pod's `fsGroup`;
- on one machine it is a file of mode `0600`, which `paddock server` writes.

A binary refuses to start when the file's mode grants any permission to others.

### 2.6 When it takes effect

The file is read once, when a binary starts. A change takes effect when the services restart: a cluster restarts them when the file changes, for example by putting the file's hash in an annotation of the pod template; `paddock server` restarts with `paddock server restart` (section 7.3). The api reads the sandbox instances from the runtime (section 5.3), so a change to `sandbox.providers` in the runtime's file reaches the api within 30 seconds of the runtime's restart, without a restart of the api.

---

## 3. The keys

### 3.1 The sections

```yaml
deployment:
  name: production
  public_url: https://api.example.com
  log_level: info
database:
  url: postgres://…
keys:
  token: [<seed>, <public key>]
  runtime: [<seed>]
  encryption: <32 bytes, base64>
  deployment_secret: …
api:
  listen: { http: ":8080", grpc: ":9090" }
  internal_addr: "api:9090"
gateway:
  listen: { http: ":8080", grpc: ":9090", daemon: ":9443" }
  internal_addr: "gateway:9090"
  public_addr: "gateway.example.com:443"
  daemon_release_version: "0.2.0"
runtime:
  listen: { http: ":8080", grpc: ":9090" }
  internal_addr: "runtime:9090"
  daemon_releases_url: https://releases.example.com/paddockd
  provider_blocked_cidrs: [127.0.0.0/8, ::1/128, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, fc00::/7]
models:
  listen: ":4000"
  public_url: https://models.example.com/models
  providers:
    - { name: anthropic, protocols: [anthropic], api_key: … }
    - { name: openai, protocols: [openai], api_key: … }
    - { name: relay, protocols: [openai, anthropic], base_url: https://llm.example.com, api_key: … }
  catalog:
    claude-opus-5-5: { provider: anthropic, context_window: 1000000, max_output_tokens: 128000 }
    gpt-5.5: { provider: openai, context_window: 1050000, max_output_tokens: 128000 }
    gpt-6.3-astra: { provider: relay, efforts: [low, medium, high, xhigh] }
sandbox:
  providers:
    - { name: e2b, kind: e2b, default: true, api_key: …, image: <template id>, idle_sleep_seconds: 600 }
```

A service section has up to three kinds of address:

| Key                           | Meaning                                                                                                                                                                  |
| ----------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `listen`                      | Where this process listens                                                                                                                                               |
| `internal_addr`               | Where the deployment's other services dial it                                                                                                                            |
| `public_addr` or `public_url` | Where everything outside the deployment reaches it: sandboxes, browsers, apps and the senders of webhooks. The runtime has none: nothing outside the deployment calls it |

`paddock server` reads the same file with one more section, `server`, and `database.embedded` (section 3.4). It runs every service in one process, so it rejects `listen` or `internal_addr` in a service section, `models.listen` and `models.shutdown_seconds`: none would take effect. A hosted binary in turn refuses `server` and `database.embedded`.

### 3.2 Value rules

**Origin URLs.** A public URL is an origin: a scheme and a host, optionally with a path prefix, as in `https://api.example.com` or `https://example.com/paddock`. It never ends in `/v1`; a value that does is an error. The API's paths are under `/v1` (264 §2.1), which whoever calls it adds: the SDKs and the CLI append `/v1` to the origin they are given. The server, the CLI, the SDKs and every client of paddock write a deployment's URL in this one form.

**Key lists.** `keys.token` and `keys.runtime` are lists, newest first. The first entry is the newest key, the base64 of a 32-byte Ed25519 seed, which signs every new token; each later entry is the base64 public key of a previous key, which verifiers still accept until the tokens it signed have expired (265 §5.3). To rotate, the operator puts a new seed first and replaces the previous seed with its public key, which the issuer logs when it starts. A service that only verifies derives its public keys from the list.

**The runtime's public keys.** `keys.runtime_public` is the list of `keys.runtime` with each seed replaced by its public key: the base64 public keys, in the same order, newest first. The gateway and the model endpoint only verify the runtime's machine credentials, and read either key; a service whose file has `keys.runtime_public` holds no seed. The runtime signs, so it reads `keys.runtime`, and `paddock server`'s file has `keys.runtime`. A file never has both keys.

**Secret fields.** A field that holds a credential is named for it: `api_key` for a vendor's API key, `secret_key` for a vendor's secret key, `<purpose>_secret` for a shared secret, such as `deployment_secret`; a private key is `private_key` and a password `password`.

**Names.** The `name` of a deployment provider is 1 to 32 of `[a-z0-9-]`, unique within its list, `models.providers` or `sandbox.providers`.

### 3.3 Every key

"Required" means a binary that reads the key does not start without it. "Conditional" means the key is required when another key selects it. A default is the same for every binary that reads the key (section 4.1).

| Key                                        | Type                                            | Required / default                                                                                                 | Read by                                                                                 | Meaning                                                                                                                                                                                           |
| ------------------------------------------ | ----------------------------------------------- | ------------------------------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `deployment.name`                          | Label: `[a-z][a-z0-9-]*`, at most 63 characters | Required                                                                                                           | The runtime                                                                             | The deployment's name. The runtime writes it into each sandbox's metadata and lists only its own deployment's sandboxes by it                                                                     |
| `deployment.public_url`                    | Origin URL                                      | Required                                                                                                           | The gateway                                                                             | The public API's origin. The gateway builds the addresses of inbox entries from it (351 §5.6)                                                                                                     |
| `deployment.log_level`                     | `debug`, `info`, `warn` or `error`              | `info`                                                                                                             | Every binary                                                                            | The lowest level written to the log                                                                                                                                                               |
| `database.url`                             | PostgreSQL URL, its password percent-encoded    | Required; `paddock server` uses its embedded database when it is left out                                          | The api, the gateway, the runtime, the model endpoint                                   | The deployment's database. Pool settings may go in the URL's query; without `pool_max_conns`, each service's pool holds at most 8 connections, and closes one idle for a minute                   |
| `database.embedded.port`                   | Port                                            | Required in `paddock server` when `database.url` is absent; written by the starter file                            | `paddock server`                                                                        | The port of the embedded PostgreSQL, on `127.0.0.1`                                                                                                                                               |
| `database.embedded.password`               | String, secret                                  | Required in `paddock server` when `database.url` is absent; written by the starter file                            | `paddock server`                                                                        | The embedded PostgreSQL's password                                                                                                                                                                |
| `keys.token`                               | Key list                                        | Required                                                                                                           | The api                                                                                 | The keys of client tokens (265 §5.3)                                                                                                                                                              |
| `keys.runtime`                             | Key list                                        | Required; the gateway and the model endpoint require it or `keys.runtime_public`                                   | The runtime signs; the gateway and the model endpoint derive the public keys and verify | The keys of the machine credentials (265 §5.3)                                                                                                                                                    |
| `keys.runtime_public`                      | List of base64 32-byte public keys              | Conditional: the gateway and the model endpoint require it or `keys.runtime`; refused together with `keys.runtime` | The gateway, the model endpoint                                                         | The public keys of `keys.runtime`, in the same order, for a service whose file holds no seed (section 3.2)                                                                                        |
| `keys.encryption`                          | 32 bytes, base64, secret                        | Required                                                                                                           | The api, the model endpoint                                                             | The AES-256-GCM key that seals model provider keys, sandbox provider configurations and agent secrets at rest (section 8.1)                                                                       |
| `keys.deployment_secret`                   | String of at least 32 characters, secret        | Required with the default auth plugin                                                                              | The api's default auth plugin                                                           | The deployment credential the default plugin accepts (371 §3.7)                                                                                                                                   |
| `api.listen.http`, `api.listen.grpc`       | Listen address                                  | `:8080`, `:9090`                                                                                                   | The api                                                                                 | The public HTTP listener and the internal gRPC listener                                                                                                                                           |
| `api.internal_addr`                        | host:port                                       | `api:9090`                                                                                                         | The gateway, the runtime, the model endpoint                                            | Where the services dial the api's internal API (263 §2.3)                                                                                                                                         |
| `gateway.listen.http`, `.grpc`, `.daemon`  | Listen address                                  | `:8080`, `:9090`, `:9443`                                                                                          | The gateway                                                                             | The public HTTP listener, the internal gRPC listener, and the listener of the daemons                                                                                                             |
| `gateway.internal_addr`                    | host:port                                       | `gateway:9090`                                                                                                     | The api, the runtime                                                                    | Where the services dial the gateway's internal API                                                                                                                                                |
| `gateway.public_addr`                      | host:port                                       | Required                                                                                                           | The runtime                                                                             | Where a sandbox's daemon reaches the gateway. The runtime writes it into the sandbox's daemon environment and names its host in the gateway credential (263 §6.2)                                 |
| `gateway.instance_addr`                    | host:port                                       | Computed at start: the host's first non-loopback IP address with the port of `gateway.listen.grpc`                 | The gateway                                                                             | Where the other gateway instances dial this one (263 §5.6)                                                                                                                                        |
| `gateway.daemon_release_version`           | Version: `[0-9A-Za-z.+-]+`                      | None: daemons do not update themselves                                                                             | The gateway                                                                             | The daemon self-update target (263 §5.5). Requires `runtime.daemon_releases_url`                                                                                                                  |
| `runtime.listen.http`, `.grpc`             | Listen address                                  | `:8080`, `:9090`                                                                                                   | The runtime                                                                             | The HTTP listener, for the health check, and the internal gRPC listener                                                                                                                           |
| `runtime.internal_addr`                    | host:port                                       | `runtime:9090`                                                                                                     | The api, the gateway                                                                    | Where the services dial the runtime's internal API                                                                                                                                                |
| `runtime.daemon_releases_url`              | URL                                             | Conditional: when `sandbox.providers` has an instance of a remote kind, or `gateway.daemon_release_version` is set | The runtime, the gateway                                                                | Where daemon releases are published, as `<url>/<version>/paddockd`. The runtime's release check installs from it (395 §7) and the gateway names it for self-update                                |
| `runtime.provider_blocked_cidrs`           | List of CIDRs                                   | Empty                                                                                                              | The runtime                                                                             | Ranges the runtime never connects to for a sandbox provider instance, besides those always blocked (395 §3.8)                                                                                     |
| `models.listen`                            | Listen address                                  | `:4000`                                                                                                            | `paddock models serve`                                                                  | Where the hosted model endpoint listens                                                                                                                                                           |
| `models.shutdown_seconds`                  | Integer from 2 to 86400                         | `20`                                                                                                               | `paddock models serve`                                                                  | Total shutdown budget in seconds, including usage writes (section 6.1)                                                                                                                            |
| `models.public_url`                        | Origin URL                                      | Required                                                                                                           | The runtime                                                                             | Where harnesses reach the model endpoint. The runtime names its host in the model credential, and the gateway gives it to the daemon (`GetSandboxWelcome`, 263 §2.3)                              |
| `models.providers`                         | List, section 5.2                               | Empty                                                                                                              | The model endpoint; the api                                                             | The deployment's model provider instances                                                                                                                                                         |
| `models.catalog`                           | Mapping, section 5.4                            | Empty                                                                                                              | The model endpoint; the api                                                             | Model facts and deployment offerings                                                                                                                                                              |
| `sandbox.providers`                        | List, section 5.3                               | Empty: every agent then names a project's instance                                                                 | The runtime                                                                             | The deployment's sandbox provider instances. The api reads them from the runtime (section 5.3)                                                                                                    |
| `server.listen.http`, `server.listen.grpc` | Listen address                                  | `127.0.0.1:8080`, `127.0.0.1:9443`                                                                                 | `paddock server`                                                                        | The one HTTP listener, which serves `/v1` and `/models`, and the one gRPC listener, which serves the daemons and nothing else                                                                      |

### 3.4 `paddock server`'s keys

`paddock server` reads every key a service reads, with these differences:

- `server.listen` takes the place of every service section's `listen`, and the services reach each other in the process, so `listen` and `internal_addr` in a service section are errors (section 3.1);
- `models.listen` and `models.shutdown_seconds` are errors: the model endpoint is mounted at `/models` on `server.listen.http` and shares the process's lifetime (section 6.1);
- `database.url` may be left out, and then the server runs its embedded PostgreSQL with `database.embedded`, which is then required; a file that sets both `database.url` and `database.embedded` is an error, since only one database is used;
- a sandbox instance of kind `local` is accepted, and only here (section 5.3).

---

## 4. Validation and start

### 4.1 One schema

The file has one JSON Schema, `internal/platform/config/paddock-server.schema.json` in the paddock repository. Every paddock binary checks the file against it, so every service applies the same rules:

- **What the schema checks.** Types, enumerations, formats, defaults, conditional keys and unknown keys, for the whole file, by every binary: a binary refuses a file that is wrong anywhere.
- **What each binary adds.** Which keys are required depends on the binary: each requires the keys it reads itself, and reports a missing one in the same single report (section 4.2). The gateway does not fail for a missing `keys.token`, and refuses a misspelled one. The gateway and the model endpoint require `keys.runtime` or `keys.runtime_public`, and every binary refuses a file with both. The api requires `keys.deployment_secret` when it runs the default auth plugin. A hosted binary refuses `server` and `database.embedded`, and a binary that does not run the runtime refuses `sandbox`; `paddock server` refuses `listen` and `internal_addr` in a service section, `models.listen` and `models.shutdown_seconds` (section 3.1), and refuses `database.url` and `database.embedded` together (section 3.4).
- **An unknown key is an error**, so a misspelled key is found when the binary starts, not when the setting it was meant for is missed.
- **Every key is one of three kinds.** A required key has no default. An optional key has a default, written in the schema and the same for every reader; a default the schema cannot state, such as that of `gateway.instance_addr`, is marked as computed at start. A conditional key is required when another key selects it, such as `runtime.daemon_releases_url` when a deployment sandbox instance is of a remote kind. Conditional keys are checked when the binary starts too.

### 4.2 Every problem at once

A binary checks the whole file before it does anything else, and reports every problem it finds in one go, one line each, starting with the key's YAML path and in the order of the paths, and then exits with a non-zero status:

```text
database.url: must be a PostgreSQL URL, postgres://…
gateway.public_addr: required
models.catalog.claude-opus-5-5.provider: not in models.providers
```

### 4.3 Formats

Formats are checked when the binary starts, not when a value is first used:

- an origin URL is an absolute `http` or `https` URL that does not end in `/v1`;
- a host:port has both parts, the port in range; a listen address may leave out the host;
- a CIDR parses as one;
- `deployment.name` is a label;
- a key has its length: 32 bytes for a seed, a public key and `keys.encryption`, at least 32 characters for `keys.deployment_secret`;
- the file's mode grants no permission to others (section 2.5).

An internal address is checked for its format only and never dialed at start: the services of a cluster start in no fixed order, and one must not fail because another is not up yet.

### 4.4 Warnings

Some settings are valid but leave part of the deployment unusable. Each is a warning, which must reach whoever runs the deployment:

- no model in `models.catalog` has a provider, so agents can only use the models of project providers;
- a public address, `gateway.public_addr` or `models.public_url`, is a loopback address while `sandbox.providers` has an instance of a remote kind, `e2b` or `instabox`, whose sandboxes then cannot reach the deployment; the warning names the address and the instance. A file whose only instance is `local` gets no such warning, since a local sandbox reaches loopback.

A hosted service logs each warning that concerns it once, at `WARN`, when it starts. `paddock server` prints them in the terminal (section 7.3).

### 4.5 git

The gateway keeps each agent's repository with the git program (351 §14.1), version 2.38 or later. It takes the `git` on its `PATH`, which the services' images have; no key names another. The gateway, and so `paddock server`, does not start without it: the error says which version is needed, which was found, and how to install one.

---

## 5. Deployment providers and project providers

### 5.1 Two places, one shape

A deployment offers models and sandboxes in two ways. Some providers serve every project: a hosted service's own model vendor keys and its E2B account, or the keys a team shares on its own server. Others belong to one project, which adds them with its own keys. Both have the same fields; what differs is who changes them and who sees them.

|                                 | Deployment provider (`models.providers`, `sandbox.providers`)                                                                                                                        | Project provider (the API)                                    |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------- |
| Who changes it                  | The operator, in the file, then restarts                                                                                                                                             | A user, over the API, the CLI or a console, effective at once |
| Fields | `name`, and the fields of section 5.2 or 5.3 | The same, 264 §3.2 and 395 §3.5 |
| How a model is named            | Its bare id, such as `claude-opus-5-5`                                                                                                                                               | `name/model`                                                  |
| How a sandbox instance is named | Its `name`, in the agent's `sandboxProvider`; the instance with `default: true` when the agent names none                                                                            | Its `sbp_` id                                                 |
| Who sees it                     | Every project: its models in each project's model catalog, its instances in each project's `sandbox-providers` list, marked `scope: deployment`, read-only and without secret fields | Its own project                                               |

A deployment provider has no route that changes it: a write to it over the API is refused.

### 5.2 Model providers

Paddock forwards model requests and changes nothing in them that a vendor or a harness could tell apart (section 6.4). So a harness needs a provider that serves the harness's own API, and whoever adds a provider says which APIs its endpoint serves. Each entry of `models.providers`:

| Field | Type | Required / default |
| --- | --- | --- |
| `name` | Name (section 3.2) | Required |
| `protocols` | List of `anthropic` and `openai`, each at most once | Required, not empty |
| `api_key` | String, secret | Required |
| `base_url` | Origin URL (section 3.2) | With one protocol, its official address: `https://api.anthropic.com` or `https://api.openai.com`. Required with two |

`anthropic` is the Anthropic Messages API and `openai` the OpenAI Responses API. The order is the provider's preference: a harness that speaks both uses the first. The protocols are the operator's word, or the user's for a project provider, and no name of a vendor or a model implies them. They hold for every model of the provider: an endpoint that serves some models over one API and some over the other is two providers.

| Harness | Needs |
| --- | --- |
| Claude Code | `anthropic` |
| Codex, Native | `openai` |
| Pi | Either |

This table is in one place in the code, `internal/modelcatalog`, and everything else asks it: the model catalog, whose `Model.harnesses` names what can run each model (264 §3.2), the endpoints of each harness (263 §5.5), and every place that sets a model. A model that no provider offers to the harness is refused wherever it is set: in a session's create, in the config of a session or an agent, in a commit and in a template version. Running a model on another vendor's harness, such as GPT in Claude Code, takes a provider whose endpoint translates: a gateway or a relay that serves both protocols. Paddock sees one provider, and knows nothing of what is behind it.

**The address.** A base URL is an origin; paddock adds `/v1` and the path of the request. The model endpoint, and the api when it tries a provider (section 5.8), connect to it directly, over HTTP/1.1, and check each address that a name resolves to at the time of the connection, so that neither a name nor a redirect leads around the rule:

| | Link-local and metadata addresses (395 §3.8) | Private addresses | Public and loopback addresses |
| --- | --- | --- | --- |
| Deployment provider | Refused | Allowed: an operator may run a gateway in the deployment's own network | Allowed |
| Project provider | Refused | Refused: a user must not reach the deployment's network | Allowed |

A provider holds only the connection settings. Which models it offers is decided solely by `models.catalog`. A provider without any bindings serves no models. A model id contains neither whitespace nor `/`; the slash separates a project provider's name from its model id.

### 5.3 Sandbox provider instances

Each entry of `sandbox.providers` has `name`, `kind`, `idle_sleep_seconds` and the kind's fields. Its kind is `e2b` or `instabox`, or `local` in `paddock server`. Only `paddock server`'s file accepts `local`, since only `paddock server` runs it. Only the runtime's file, or `paddock server`'s, lists the instances: the api gets them from the runtime over the internal API and reuses the answer for up to 30 seconds. While the runtime does not answer, a request that needs them is refused with `503 unavailable`. An SSH instance is one machine for one agent (395 §7.4), so it is a project instance only. A project instance has the same fields over the API, in the API's own case (`apiKey`, `idleSleepSeconds`, 264 §2.3). The base image is `image` in every kind that has one.

| Kind       | Fields                                                                                                                                    |
| ---------- | ----------------------------------------------------------------------------------------------------------------------------------------- |
| `e2b`      | `api_key` (required, secret); `domain`, default `e2b.app`, from which the E2B API's address follows; `image`, the E2B template (required) |
| `instabox` | `api_key` (required, secret); `endpoint`, an `https` URL, default `https://api.instabox.sh`; `image`, the InstaBox snapshot (required)    |
| `local`    | None. Only in `paddock server`                                                                                                            |

Every kind has `idle_sleep_seconds`: 300 to 86400, or 0 for never. Left out, the kind's default applies: 600 on `e2b` and `instabox`, where a sleep keeps the sandbox's memory and stops its compute billing, and 0, never, on `local`, where a sleep stops every process and saves nothing (395 §3.7). A deployment instance also has `default`, a boolean, `false` by default; at most one instance has `default: true`. When no instance has it, an agent that names no instance is refused at create with `400 invalid_request` and `details.field` `sandboxProvider`.

### 5.4 The model catalog

`models.catalog` is an inline mapping from original model id to facts and an optional `provider`, the name of a `models.providers` instance. A repeated key, an unknown instance or a model list on the instance is an error. The api and model endpoint each construct an immutable index from these same inputs at startup. A bare id is available exactly when its entry has a provider. The api lists deployment models in provider order, then in the order the ids appear in the mapping for each provider. The project's own models follow, from the database (264 §3.2). They look up the same facts by unqualified id, even when that id has no deployment offering. Facts alone do not grant access. An id without facts uses harness and protocol defaults.

All entry fields are optional. `context_window`, `max_input_tokens`, `max_output_tokens` and `non_streaming_max_output_tokens` are positive integer token counts. The last must not exceed the ordinary output limit. `efforts` and `speeds` are lists without duplicates; absent or `null` means unknown, `[]` means no fixed choices. `default_effort` must belong to the list when the list is known.

The catalog reports the total context window, any independently documented input limit (never inferred by subtracting output from the window), and the maximum output of one ordinary response, without continuation. A narrower transport limit still applies: a vendor may allow 65,536 tokens streamed but 32,768 in a non-streaming response. The model information sent to adapters precedes any individual request and must work for either transport, so it carries the lower limit.

`efforts` lists fixed reasoning levels, lowest first. `defaultEffort` is the documented API default, not a setting paddock applies. `speeds` lists standard and the modes the vendor explicitly defines as Fast or Ultrafast. Scheduling and capacity tiers such as Claude Priority do not count; OpenAI defines `priority` as a spelling of `fast`, not a separate speed. Neither list is a config enum, a harness or route guarantee, or evidence that the account can use a paid mode. Only the levels representable in config reach the adapters, with fast mode subject to the route (263 §5.5).

#### Building and installing a catalog

`paddock-admin` is a separate, offline tool, not an agent command or an authorization mechanism. Its input is a YAML draft, not a server file. The distributed `paddock-models.yaml` is a draft of facts without any offerings. The tool takes no credentials, reads no database, and has no service control or network interface.

- `paddock-admin models set ID --file DRAFT --from ENTRY` replaces `local.ID` with the contents of an entry file. Removing the entry from the draft removes the override.
- `paddock-admin models build --file DRAFT [--source SNAPSHOT] [--provider NAME]... --out CATALOG` validates against the instance names supplied by the deployment and writes a deterministic JSON object for `models.catalog`. The ids are in lexical order. Neither command replaces a file on validation failure.
- `sources` maps instance names to explicit provider keys in a local snapshot of `https://models.dev/api.json`. A binding requires a readable, valid snapshot containing the selected provider and its models. Import models with text input and text-only output, excluding deprecated models and those declaring `tool_call: false`. Read `limit.context`, `limit.input`, `limit.output`, the `effort` values from `reasoning_options` and the `fast` and `ultrafast` entries of `experimental.modes` (alongside standard). Absent lists or no recognized modes leave choices unknown. Never copy prices or request parameters. A deployment can fetch a snapshot separately, or explicitly reuse a known good one. With no bindings the draft works without a snapshot.
- `local` maps ids to fields of an entry. It overrides individual facts, replacing lists as units. Its `provider`, when given, offers the model on that instance. `exclude` maps instance names to lists of ids; it removes those offerings last, including local offerings, without removing the facts. Multiple surviving providers for an id are an error; there is no renaming or implicit preference.

Only the deployment may install the result. It combines the object with trusted connection settings, validates the complete file (at most 1 MiB), and keeps the previous file and matching secrets. During a maintenance window, block new work, drain active turns, then block new model calls and verify that all requests and streams have drained. Keep readers isolated until all replicas agree. Abort if draining cannot be confirmed. Replace a self-hosted file atomically in a protected directory with mode 0600 and restart the server; on a cluster restart all model endpoints before the api replicas with read-only configuration. Verify readiness, identical catalogs and instance names and protocols before reopening. On failure restore the previous configuration and secrets and verify again while isolated. There is no live reload. A running adapter takes new facts only on a subsequent open with the refreshed endpoint.

### 5.5 No provider

A deployment may have no model provider at all, as a new `paddock server` does. Then:

| When                                                                                             | What happens                                                                                                                                                                   |
| ------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| The deployment starts                                                                            | It starts, with the warning of section 4.4                                                                                                                                     |
| A project lists its models                                                                       | The list is empty                                                                                                                                                              |
| A model no provider offers, or none offers to the harness, is set | `400 invalid_request`. For a model nobody offers the message names the two ways to add one: a deployment provider in the file and a restart, or a project provider with `paddock model-providers create`. For one that another harness could run it says so: `relay/gpt-6.3-astra cannot run on claude-code: its provider serves only openai` |
| A harness calls a model no provider offers, such as its own default when the agent names none | The model endpoint answers `400` (section 6.4), and the turn fails with that reason |

### 5.6 The CLI

The CLI manages project providers only; deployment providers are the file's.

```text
paddock model-providers list|get|delete [NAME] [--project P]
paddock model-providers create NAME --protocols P1,P2 --models M1,M2 [--base-url URL] [--test-model M] (--api-key-env VAR | --api-key-stdin) [--project P]
paddock model-providers update NAME [the flags of create] [--project P]
paddock sandbox-providers list|get|delete [ID] [--project P]
paddock sandbox-providers create --kind e2b|instabox|ssh --config JSON|@FILE [--name NAME] [--idle-sleep S] [--project P]
paddock sandbox-providers update ID [--config JSON|@FILE] [--name NAME] [--idle-sleep S|none] [--project P]
```

`--name` defaults to the kind and is unique in the project. `--idle-sleep none` in an update removes the instance's idle sleep, so its kind's applies (395 §3.7). A key comes from an environment variable of the CLI's own or from standard input, never from an argument, which other users of the machine could read. `sandbox-providers list` shows the deployment's instances beside the project's, marked read-only. `model-providers list` shows the project's model providers only; the deployment's models are in the model catalog (264 §3.2). `paddock agents create` and `update` take in `--sandbox-provider` a deployment instance's name or a project instance's `sbp_` id.

### 5.7 Checking sandbox instances

An instance of a remote kind that cannot work is refused when it is added or when the deployment starts, never left to fail at its first wake. The checks apply only to instances of a remote kind; a `local` instance has none.

- **A project instance.** At create and update, the api calls the runtime's `CheckSandboxProvider(kind, config)` over the internal API. The runtime opens the provider with the same code a wake uses and checks, in order:
  1. that the gateway's daemon address and the model endpoint are not loopback addresses; for E2B also that the daemon address uses port 443;
  2. that `runtime.daemon_releases_url` is set. Which release a sandbox needs depends on its image, so whether that one is published shows at a wake (395 §7);
  3. that the instance itself works: for E2B and InstaBox, a list call with its key; for SSH, a login with the configured key, the host key matching, and `paddockd` installed on the machine. The check only reads: it creates nothing on the backend, and on SSH it closes its connection when it is done.

  The api calls it outside its transaction, before it seals and stores the configuration; a rename alone, with an empty `config`, is not checked. The whole check has 15 seconds. A fault of the configuration or of the deployment is `400 invalid_request` with `details.field` naming the `config` field, such as `config.apiKey` for a key the backend refuses, `config.privateKey` for a refused login or `config.hostKey` for a machine that shows another host key, or the file key at fault, such as `gateway.public_addr`; the message names it too, with what the backend answered. A backend that refuses with another `4xx` than `401` or `403` names `config.domain` or `config.endpoint`. A backend that does not answer, does not answer within the 15 seconds, or gives an answer that asks to try again (395 §4.6) is `503 unavailable(provider_unreachable)`, which is retryable. Nothing is stored when a check fails.

- **A deployment instance.** The runtime runs the same checks for each instance of a remote kind in `sandbox.providers` when it starts. A failed format check or check 1 or 2 stops the start, reported with the problems of section 4.2. A failed check 3 is only a warning, so a short outage at a vendor does not keep the deployment from starting.

### 5.8 Trying a model provider

A provider whose endpoint does not do what it declares would fail in the middle of a user's conversation, so each of its protocols is tried with what a harness does: a short streamed conversation with a tool.

1. **Tool call.** A request with one tool, which asks the model to call it.
2. **Tool result.** The same conversation with the model's tool call and the tool's result, which asks for an answer. On Messages the result carries `cache_control`, as Claude Code's newest one does.

A step fails on an HTTP error, a stream that does not reach its end or ends in an error, an address that is refused or does not answer, and an answer without usage or with a zero count of input or output tokens, since paddock could not meter the provider. A model that does not call the tool is no failure: the second step then holds a call that paddock writes itself. Nothing is concluded from the text of an error. The protocols are tried at the same time, in 45 seconds at most, with at most 1,024 output tokens a step.

| When | What a failure does |
| --- | --- |
| A project provider is created, or an update gives a key, a base URL or protocols | The request is refused and nothing is stored (264 §3.2) |
| `POST …/model-providers/{name}/test` | The answer has the outcome of each protocol, and the provider's status says it (264 §3.2) |
| `paddock models check [--config FILE]` | For every provider of the file and each of its protocols it prints a line with the outcome, and it exits with an error when one failed. It uses the first model bound to the provider; a provider without one is listed as not checked. It runs where the model endpoint runs, whose network it needs |

An error names the protocol, the step and what the provider itself said, such as `anthropic, tool result: the provider answered 400: cache_control is not supported`. A start tries nothing: a vendor's outage does not keep a deployment from starting.

---

## 6. The model endpoint

### 6.1 One implementation, two ways to run it

Every model request of every harness goes through paddock's model endpoint (263 §6.2, 529 §3.1), which checks the agent's credential, forwards the request to the provider's vendor with the provider's key, and records usage. It has one implementation, the package `internal/models`, which serves deployment and project providers alike:

- `paddock server` mounts it at `/models` on `server.listen.http`, in its own process;
- a hosted deployment runs it from the same image as its other services, as `paddock models serve --config /etc/paddock/paddock-server.yaml`, in a deployment of its own, listening on `models.listen`.

On a stop signal, `paddock models serve` stops admitting requests. It lets active responses, streamed or not, finish within `models.shutdown_seconds`, reserving a quarter of that budget, up to five seconds, for cancellation, usage writes and cleanup. This is one deadline for the process, not a limit on a normal request. The deployment allows more time than any pre-stop hook plus this budget before killing the process.

If the drain expires, the endpoint breaks the remaining connections, cancels the upstream calls and reports the interruption even if it sent HTTP `200`. It never replays a generation. Usage reflects reports already received (529 §2.1); the HTTP status alone does not establish success. A drain or cleanup timeout makes the process exit with an error.

### 6.2 Forwarding only

The vendor gets the harness's request byte for byte, as it stands after the rewrite of section 6.4 step 4, and the harness gets the vendor's bytes. The endpoint parses a request only for what it routes by, and an answer only for what it records. A request reaches the vendor with everything the harness put there, such as Codex's `client_metadata`, its session headers and the grammar of its custom tools, and a new field of a vendor's API works without a change of paddock.

Recorded requests of the pinned Claude Code, Codex and Pi are sent through the endpoint in its tests, and the body the vendor receives must equal the recorded body after the rewrite, byte for byte.

**The smoke matrix.** Before every release `scripts/e2e-matrix.sh` runs the pinned harness CLIs against the real vendors through a `paddock server`: Claude Code and Pi on Claude, Codex and Pi on GPT, each on coding with tests, parallel tool calls, a subagent and an image where the harness has them. A relay records both sides of every call, and a case fails when the harness did not get the vendor's bytes, or when the recorded usage is not what the vendor reported. A case whose model stays unavailable is unverified, which stops a release too.

### 6.3 Providers, keys and models

| What                                   | Where the endpoint finds it                                                                                                                                      |
| -------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| A deployment provider                  | An entry of `models.providers`, with its `api_key`                                                                                                               |
| A bare model id's provider             | The binding of the id in `models.catalog`                                                                                                                        |
| A project provider, for `name/model`   | The api's model provider table, read at every request, and its key opened with `keys.encryption`, bound to `<project>/<name>`                                    |
| The vendor's address | The provider's `base_url`, or the official address of its one protocol |
| The credential's keys                  | `keys.runtime` or `keys.runtime_public`                                                                                                                          |
| The answer to `models.use`             | The api, at `api.internal_addr`                                                                                                                                  |
| Whether the agent exists, and usage    | The database, at `database.url`                                                                                                                                  |

The endpoint keeps nothing between two requests. A deleted agent, a changed provider and a changed answer to `models.use` count from the next request on.

It serves `POST /v1/messages`, `POST /v1/messages/count_tokens` and `POST /v1/responses`, the only routes the harnesses call, and answers any other with `404`.

### 6.4 A request

1. **Authenticate.** The endpoint verifies the `pdk_at_` credential, audience `models`, with the public keys of `keys.runtime_public`, or those derived from `keys.runtime` (265 §5.4).
2. **Route.** A bare id goes to its deployment provider, `name/model` to the project's provider `name`. A model no provider offers is answered `400` with the message `no model provider offers <model>`, and a request whose protocol, by its path, is not among the provider's `400` with `<model> cannot be called with the <protocol> protocol: its provider serves only <protocol>`.
3. **Allow.** The endpoint uses the same requested `mode` for `models.use` (371 §3.4) and usage (529 §2.1). Responses `service_tier: priority` and `fast` and Messages `speed: fast` mean `fast`. Other supported requests use the empty mode. Requests for `ultrafast` or unrecognized speed options get `400 invalid_request_error`. The details carry `scope: deployment` or `scope: project`. A denial returns `403`; if the api cannot answer, the request goes through. Rejected requests neither reach the provider nor count as calls.
4. **Rewrite.** The `name/` prefix is removed from the body's model, and `thinking.display` is removed. The credential's headers, `Paddock-Session`, `Accept-Encoding`, the hop-by-hop headers and those that say through which proxies the request came, `Forwarded` and `X-Forwarded-*`, are removed; every other header is forwarded as it came. `Accept-Encoding` is removed so that the vendor answers uncompressed: usage is read from the response body as it passes, which a compressed body would hide.
5. **Forward.** The request goes to the vendor with the provider's key, and the vendor's status, headers and bytes go back to the harness, the bytes of a stream as they arrive. A vendor that cannot be reached gives `502`, and one that has not answered within 600 seconds `504`; the endpoint logs the reason. A stream that the vendor breaks off, or in which nothing comes for 600 seconds, is broken off for the harness too. A Responses stream is over with its ending event, even when the vendor keeps the connection open. An error response to `POST /v1/messages/count_tokens` carries `X-Should-Retry: false` even when the vendor asks for a retry. This keeps background token counting from delaying user messages during a provider outage. The endpoint preserves the status, error body and any `Retry-After` value. Generation requests keep their own retry policy.
6. **Record.** The endpoint reads the vendor's own bytes as they pass: the reported counts, cache reads and writes among them, the speed, and whether the answer came to its end. Of a stream it reads each complete event, so what was reported is there even when the harness goes away. The speed of a Responses stream is the one its ending event states, whichever event brought the counts. When the harness has its answer, the endpoint records the call under the provider's name, its scope and the session, as the last step of the request (529 §3.1). A project provider whose vendor answers `401` or `403` is marked `failing`, and marked `ok` again on its next `2xx` answer; 264 §3.2 has every writer of the provider's status.

A usage record's `provider` is the provider's name, and the record also carries its scope, `deployment` or `project`, since a deployment provider and a project provider may share a name.

---

## 7. `paddock server`

### 7.1 The starter file

The first `paddock server start` or `run` on a home without a file writes one, mode `0600`, and starts from it. It holds:

- every key, generated: `keys.token`, `keys.runtime`, `keys.encryption` and `keys.deployment_secret`;
- the embedded PostgreSQL's password and a free port for it, in `database.embedded`;
- the local addresses: `server.listen`, and the public addresses on `127.0.0.1`;
- one sandbox instance, `local`, the default;
- an example model provider, commented out.

```yaml
deployment:
  name: local
  public_url: http://127.0.0.1:8080
database:
  embedded: { port: 25432, password: … }
keys:
  token: [<seed>]
  runtime: [<seed>]
  encryption: …
  deployment_secret: …
server:
  listen: { http: "127.0.0.1:8080", grpc: "127.0.0.1:9443" }
gateway:
  public_addr: "127.0.0.1:9443"
models:
  public_url: http://127.0.0.1:8080/models
  # providers:
  #   - { name: anthropic, protocols: [anthropic], api_key: … }
  catalog: { … }
sandbox:
  providers:
    - { name: local, kind: local, default: true }
```

The starter catalog (abbreviated above) contains only the distributed draft's facts. The file is the only place the server keeps its keys. An existing file is never rewritten. To change a port, change it in each key that holds it: the HTTP port in `server.listen.http`, `deployment.public_url` and `models.public_url`; the gRPC port in `server.listen.grpc` and `gateway.public_addr`.

### 7.2 Commands and flags

`paddock server start | run | stop | status | restart`. `--home` names the server's home, `~/.paddock` by default; `--config` names the file, `<home>/paddock-server.yaml` by default. `start` runs `paddock server run` in the background and waits until it is healthy; `restart` stops the server and starts it again, which is how a changed file takes effect.

`start` first installs the pinned harness CLIs that the home lacks, with `npm`, into `<home>/harnesses`; `run` does so only with `--install-harnesses`, before it serves. A harness that cannot be installed is a warning, and the server starts without it. The image `paddockai/paddock` runs `paddock server run --install-harnesses` with its home on a volume. It ships no harness CLI, because Claude Code's license grants no right to redistribute it: each deployment downloads the CLIs from the npm registry itself, once per pinned version.

### 7.3 What `start` and `status` report

- **Warnings in the terminal.** `start` prints every warning of section 4.4 in the terminal, and `status` prints them again. A new home, whose only sandbox instance is `local`, has one warning, about no model provider, which names the two ways to add one: `models.catalog` and `models.providers` in `<home>/paddock-server.yaml` and `paddock server restart`, or `paddock model-providers create`, effective at once.
- **The reason a start failed.** `paddock server run` writes the error that stopped it into the home's `run/` directory, and `start` prints it, so the reason is in the terminal and not only in the log.
- **The log.** The server writes its log to standard output and to `<home>/logs/server.log`, a fixed path in the home; `start` names it. At 50 MB the file is set aside with its date in its name, and the one that was set aside before it is removed.
- **What runs.** A server holds the lock `run/server.lock` as long as it runs, and every process of the embedded PostgreSQL holds `postgres/postgres.lock`. The locks end with the processes that hold them, so `start`, `status` and `stop` go by them alone: after a crash, a process number in a file may be another process's. A `start` that finds the home's lock held by another `start` that is still at work fails and says so. A PostgreSQL that a killed server left running is stopped by the next start.
- **Its own server.** `/healthz` answers the server's instance nonce, which `run` also writes into `run/server.json`. `start` takes the server for healthy only when the two match. When they do not, another process answers on the port: `start` fails with that error, and writes no credential file.
- **A changed file.** When the server is running and the file's hash differs from the one it started with, `start` and `status` say that the configuration file has changed and that `paddock server restart` applies it.

### 7.4 Remote sandboxes

A sandbox of a remote kind needs three things from the deployment, and the defaults of `paddock server` give none of them:

- a published daemon release to install: `runtime.daemon_releases_url`, which the starter file leaves out;
- a daemon address the sandbox can reach: `gateway.public_addr`, which is on loopback; E2B also needs it on port 443, on another host than the model endpoint (395 §7.1);
- a model endpoint the sandbox can reach: `models.public_url`, on loopback.

These are facts of the deployment, so they are the file's keys, and they are what a server must set for remote instances. A server on a machine the sandboxes can reach, such as a VPS, sets them, with a TLS reverse proxy in front of both listeners, and its remote instances work. For E2B the proxy has a host name each for the daemon address, the model endpoint and the public API (395 §7.1).

The checks of section 5.7 refuse a remote instance that these settings do not serve.

---

## 8. Security

### 8.1 One encryption key, protected by the file and the sandbox boundary

`keys.encryption` seals three kinds of data at rest: the keys of model providers, the configurations of sandbox provider instances, and agent secrets. The model endpoint opens project providers' keys with it. Only the files of the api, the model endpoint and `paddock server` hold it; the files of the gateway and the runtime do not.

One key per kind of data would isolate no service. The services share the database's credentials, and the runtime reads the agents' secret values in the clear; the boundary that matters is between the deployment and everything outside it. So there is one key, and the protection is in two places:

1. **The file**, readable only through the Kubernetes Secret's access control and its read-only mount for the service's user and group, such as `defaultMode: 0440` with the pod's `fsGroup`, or as a `0600` file on one machine; a binary refuses a file that grants any permission to others (section 2.5);
2. **The sandbox boundary**: what a harness can see of the deployment (sections 8.2 and 8.3).

Each kind of data is sealed with its own additional data, bound to its project and row, so a sealed value moved to another kind or another row does not open.

### 8.2 The environment of a harness

A harness, the setup script and the functions of the agent's inbox get an environment built from a whitelist, not the daemon's environment:

- the basics: `HOME`, `USER`, `LOGNAME`, `PATH`, `SHELL`, `LANG`, `LC_*`, `TZ` and `TMPDIR`;
- the CA variables the provider sets;
- the `env` of the agent's config, and for a harness that of the session's own (261 §7.1);
- the agent's secrets and the `GIT_CONFIG_*` of its git credentials (265 §4);
- the variables each harness itself needs.

No `PADDOCK_*` variable of the daemon's own reaches a harness (the model token variables of 265 §4.4 are the harness's own). Nor does any variable the sandbox image sets for itself, such as `JAVA_HOME` or the paths of a tool manager: an agent that needs one has it in the `env` of its config, which reaches all three.

### 8.3 The model token

A harness gets its session's token for the daemon's model forwarder (395 §6) through its process environment. Claude Code gets the model route's base URL and headers the same way, and its `settings.json` holds none of the three. The daemon never gives the harness the model credential itself.

### 8.4 Blocked ranges for every instance

Deployment and project instances are built by the same code, and both are subject to the always-blocked ranges and `runtime.provider_blocked_cidrs` (395 §3.8). The daemon releases are downloaded from `runtime.daemon_releases_url`, which only the operator sets, and are not filtered.

---

## 9. What is not configuration

These values are outside the file, on purpose:

| Kind                  | What                                                                                                                                                                                                                                                                 |
| --------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Constants             | Timeouts, retries and backoffs; the raw usage retention, 72 hours (529 §4); the limits of a function run; the default idle sleep of each sandbox kind (395 §3.7). A key is added when a deployment needs to set one                                                  |
| paddock's own passing | What the runtime writes into a sandbox (`/etc/paddock/daemon.env`, `credentials/*`, `secrets.json`, 395 §5), the variables the supervisor sets for the daemon, the environment the daemon gives a harness (section 8.2)                                              |
| Clients               | The SDKs' options and the CLI's credential file (264 §9.4), with `PADDOCK_BASE_URL`, `PADDOCK_CREDENTIAL` and `PADDOCK_PROJECT` as their fallback. They belong to whoever calls a deployment, not to its services; `PADDOCK_BASE_URL` is an origin URL (section 3.2) |
| The platform          | The operating system's variables, such as `PATH`, `HOME`, `TMPDIR` and `XDG_RUNTIME_DIR`                                                                                                                                                                             |
| Build time            | Arguments of image builds and the secrets of CI                                                                                                                                                                                                                      |

**A hosting product's own services.** A product that hosts paddock may run services of its own beside paddock's, with a configuration file of their own. paddock's binaries read nothing from it, and paddock's schema has no key for it: whatever such a service needs is its own file's.
