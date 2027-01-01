# Security Policy

## Reporting a vulnerability

Please report security vulnerabilities privately to **security@paddockai.dev**, or through GitHub's [private vulnerability reporting](https://github.com/wenfengwang/paddock/security/advisories/new). Do not open a public issue, discussion, or pull request for a vulnerability.

Include:

- the affected component (server, daemon `paddockd`, `paddock` CLI, an SDK, or the sandbox image) and version;
- a description of the issue and its impact;
- the steps or a proof of concept that reproduces it.

We acknowledge a report within 3 business days and keep you updated until it is resolved. Once a fix is released, we publish an advisory and credit you unless you prefer otherwise. Please give us a reasonable time to fix the issue before disclosing it.

## Supported versions

Paddock is in early development. Security fixes are released only in the latest version; upgrade to the latest release to receive them.

## Scope

In scope: the code in this repository and the artifacts released from it (the `paddock` and `paddockd` binaries, the npm packages `@paddockai/*`, the Go modules `go.paddockai.dev/*`, and the sandbox image).

Out of scope: vulnerabilities in Claude Code, Codex, Pi, or other third-party harnesses and dependencies themselves (report those upstream), and findings that need a compromised host or stolen credentials.
