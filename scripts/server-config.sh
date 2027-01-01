#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# server-config.sh FILE HTTP_PORT GRPC_PORT [POSTGRES_PORT]
#
# Writes a paddock-server.yaml for a paddock server on 127.0.0.1 with new keys,
# mode 0600, the embedded PostgreSQL, and the local sandbox instance as the
# default. The file has two model providers: anthropic, with ANTHROPIC_API_KEY
# and ANTHROPIC_BASE_URL, offering PADDOCK_ANTHROPIC_MODELS; and openai, with
# OPENAI_API_KEY and OPENAI_BASE_URL, offering PADDOCK_OPENAI_MODELS. A key that
# is not set is a placeholder, which the fake harness never sends. With
# GEMINI_API_KEY set it has a third, gemini, with GEMINI_BASE_URL, offering
# PADDOCK_GEMINI_MODELS. PADDOCK_MODELS_PUBLIC_URL replaces the model
# endpoint's public URL, the server's own /models.

set -euo pipefail

file="$1" http="$2" grpc="$3"
key() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }
secret() { key | tr '+/' '-_' | tr -d '='; }
mkdir -p "$(dirname "$file")"
umask 077
models=(anthropic "${PADDOCK_ANTHROPIC_MODELS:-claude-opus-5-5, claude-sonnet-5-5, claude-haiku-5-5}" openai "${PADDOCK_OPENAI_MODELS:-gpt-5.5}")
if [[ -n "${GEMINI_API_KEY:-}" ]]; then
  models+=(gemini "${PADDOCK_GEMINI_MODELS:-gemini-4-hydrogen, gemini-4-carbon}")
fi
catalog="$(python3 -I - "$(dirname "$0")/../internal/modelcatalog/paddock-models.yaml" "${models[@]}" <<'PYTHON'
import json, sys
with open(sys.argv[1]) as draft:
    facts = json.load(draft)["local"]
catalog = {}
for provider, ids in zip(sys.argv[2::2], sys.argv[3::2]):
    for model in ids.split(","):
        model = model.strip()
        if not model or model in catalog:
            sys.exit("empty or duplicate model id")
        catalog[model] = dict(facts.pop(model, {}), provider=provider)
print(json.dumps({**catalog, **facts}))
PYTHON
)"
{
  echo "deployment: { name: local, public_url: \"http://127.0.0.1:$http\" }"
  echo "database: { embedded: { port: ${4:-15432}, password: \"$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')\" } }"
  echo "keys: { token: [\"$(key)\"], runtime: [\"$(key)\"], encryption: \"$(key)\", deployment_secret: \"$(secret)\" }"
  echo "server: { listen: { http: \"127.0.0.1:$http\", grpc: \"127.0.0.1:$grpc\" } }"
  echo "gateway: { public_addr: \"127.0.0.1:$grpc\" }"
  echo "sandbox: { providers: [{ name: local, kind: local, default: true }] }"
  echo "models:"
  echo "  public_url: \"${PADDOCK_MODELS_PUBLIC_URL:-http://127.0.0.1:$http/models}\""
  echo "  catalog: $catalog"
  echo "  providers:"
  echo "    - name: anthropic"
  echo "      kind: anthropic"
  echo "      api_key: \"${ANTHROPIC_API_KEY:-unused}\""
  if [[ -n "${ANTHROPIC_BASE_URL:-}" ]]; then echo "      base_url: \"$ANTHROPIC_BASE_URL\""; fi
  echo "    - name: openai"
  echo "      kind: openai"
  echo "      api_key: \"${OPENAI_API_KEY:-unused}\""
  if [[ -n "${OPENAI_BASE_URL:-}" ]]; then echo "      base_url: \"$OPENAI_BASE_URL\""; fi
  if [[ -n "${GEMINI_API_KEY:-}" ]]; then
    echo "    - name: gemini"
    echo "      kind: gemini"
    echo "      api_key: \"$GEMINI_API_KEY\""
    if [[ -n "${GEMINI_BASE_URL:-}" ]]; then echo "      base_url: \"$GEMINI_BASE_URL\""; fi
  fi
} >"$file"
