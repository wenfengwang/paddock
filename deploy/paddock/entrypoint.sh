#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only

set -eu
home=/var/lib/paddock
config="$home/paddock-server.yaml"
mkdir -p "$home"
if [ ! -e "$config" ]; then
  key() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }
  secret() { key | tr '+/' '-_' | tr -d '='; }
  (
    umask 077
    catalog="$(node -p 'JSON.stringify(JSON.parse(require("node:fs").readFileSync("/opt/paddock/paddock-models.yaml", "utf8")).local)')"
    cat >"$config" <<YAML
deployment:
  name: local
  public_url: http://127.0.0.1:8080
database:
  embedded: { port: 15432, password: "$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" }
keys:
  token: ["$(key)"]
  runtime: ["$(key)"]
  encryption: "$(key)"
  deployment_secret: "$(secret)"
server:
  listen: { http: "0.0.0.0:8080", grpc: "0.0.0.0:9443" }
gateway:
  public_addr: "127.0.0.1:9443"
models:
  public_url: http://127.0.0.1:8080/models
  # providers:
  #   - { name: anthropic, protocols: [anthropic], api_key: … }
  catalog: $catalog
sandbox:
  providers:
    - { name: local, kind: local, default: true }
YAML
  )
fi
exec paddock server run --home "$home" --install-harnesses "$@"
