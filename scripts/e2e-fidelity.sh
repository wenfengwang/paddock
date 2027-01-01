#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only

set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# Prime a cold module cache with: CGO_ENABLED=0 go list -deps -test ./internal/models >/dev/null
export CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off
run='^Test(Replay.*|SameProtocolIsNeverTranslated|Translated.*)$|^TestStreamRecordsTheVendorsLastReportedUsage$/^translated$'
if ! result=$(go test -count=1 -v -run "$run" ./internal/models); then
  printf '%s\n' "$result" >&2
  exit 1
fi
printf '%s\n' "$result"

# go test succeeds when a filter matches nothing, even for a whole family of recordings.
required=(
  TestReplayRecordedHarnessRequests
  TestSameProtocolIsNeverTranslated
  TestTranslatedGeminiCatalogEffort/{codex-gemini,claude-code-gemini-tools}
  TestTranslated{Requests,Responses}/claude-code-openai-{reasoning,text,json,namespace}
  TestTranslated{Requests,Responses}/claude-code-gemini-{tools,signature,json}
  TestTranslated{Requests,Responses}/codex-anthropic{,-cache,-max-tokens,-thinking,-thinking-json}
  TestTranslated{Requests,Responses}/{codex-gemini,codex-gemini-signature,pi-gemini}
  TestTranslatedErrors/error-{codex,claude-code}-gemini-429-retryinfo
  TestTranslatedErrors/error-{codex-anthropic,claude-code-openai}-429
  TestTranslatedErrors/error-{pi,claude-code}-gemini-400
  TestTranslatedPromptBlocked
  TestTranslatedStreamFailure
  TestTranslatedInputOverflow{,Scope,Evidence,Privacy,Usage}
  TestTranslatedAnswerReplaysOnEveryVendor
  TestTranslatedMessagePhases
  TestTranslatedGeminiSignaturePairing
  TestTranslatedReasoningSummaries
  TestTranslatedEncryptedReasoningIsFinal
  TestStreamRecordsTheVendorsLastReportedUsage/translated/codex-gemini/{complete,ended-by-vendor,cancelled-by-harness}
)
for name in "${required[@]}"; do
  if [[ $result != *"--- PASS: $name ("* ]]; then
    echo "e2e-fidelity: missing required replay: $name" >&2
    exit 1
  fi
done
